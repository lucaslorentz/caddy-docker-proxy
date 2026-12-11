package generator

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/caddyfile"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"go.uber.org/zap"
)

// DefaultLabelPrefix for caddy labels in docker
const DefaultLabelPrefix = "caddy"

const IngressNetworkLabel = "caddy_ingress_network"

const swarmAvailabilityCacheInterval = 1 * time.Minute

// CaddyfileGenerator generates caddyfile from docker configuration
type CaddyfileGenerator struct {
	options              *config.Options
	labelRegex           *regexp.Regexp
	dockerClients        []docker.Client
	dockerUtils          docker.Utils
	ingressNetworks      map[string]bool
	swarmIsAvailable     []bool
	swarmIsAvailableTime time.Time
	swarmRecheck         bool
	down                 []atomic.Bool // per Docker host: did not answer the last check
	reachabilityChecked  []atomic.Bool // per Docker host: checked at least once
	probing              []atomic.Bool // per Docker host found down: a background ping is under way
	answered             []atomic.Bool // per Docker host found down: answered a background ping
	onHostAnswers        func()
	checkedAhead         bool // CheckReachability ran: the next generation uses its check
}

// CreateGenerator creates a new generator
func CreateGenerator(dockerClients []docker.Client, dockerUtils docker.Utils, options *config.Options) *CaddyfileGenerator {
	var labelRegexString = fmt.Sprintf("^%s(_\\d+)?(\\.|$)", regexp.QuoteMeta(options.LabelPrefix))

	return &CaddyfileGenerator{
		options:             options,
		labelRegex:          regexp.MustCompile(labelRegexString),
		dockerClients:       dockerClients,
		swarmIsAvailable:    make([]bool, len(dockerClients)),
		down:                make([]atomic.Bool, len(dockerClients)),
		reachabilityChecked: make([]atomic.Bool, len(dockerClients)),
		probing:             make([]atomic.Bool, len(dockerClients)),
		answered:            make([]atomic.Bool, len(dockerClients)),
		dockerUtils:         dockerUtils,
	}
}

// GenerateCaddyfile generates a caddy file config from docker metadata
func (g *CaddyfileGenerator) GenerateCaddyfile(logger *zap.Logger) ([]byte, []string) {
	var caddyfileBuffer bytes.Buffer

	if g.checkedAhead {
		g.checkedAhead = false
	} else {
		g.checkReachability(logger)
	}

	ingressNetworks, err := g.getIngressNetworks(logger)
	if err == nil {
		g.ingressNetworks = ingressNetworks
	} else {
		logger.Error("Failed to get ingress networks", zap.Error(err))
	}

	if g.swarmRecheck || time.Since(g.swarmIsAvailableTime) > swarmAvailabilityCacheInterval {
		g.swarmRecheck = false
		g.checkSwarmAvailability(logger, time.Time.IsZero(g.swarmIsAvailableTime))
		g.swarmIsAvailableTime = time.Now()
	}

	caddyfileBlock := caddyfile.CreateContainer()
	controlledServers := []string{}

	// Add caddyfile from path
	if g.options.CaddyfilePath != "" {
		dat, err := os.ReadFile(g.options.CaddyfilePath)
		if err != nil {
			logger.Error("Failed to read Caddyfile", zap.String("path", g.options.CaddyfilePath), zap.Error(err))
		} else {
			block, err := caddyfile.Unmarshal(dat)
			if err != nil {
				logger.Error("Failed to parse Caddyfile", zap.String("path", g.options.CaddyfilePath), zap.Error(err))
			} else {
				caddyfileBlock.Merge(block)
			}
		}
	} else {
		logger.Debug("Skipping default Caddyfile because no path is set")
	}

	for i, dockerClient := range g.dockerClients {
		if !g.Reachable(i) {
			continue
		}

		// Add Caddyfile from swarm configs
		if g.swarmIsAvailable[i] {
			configs, err := dockerClient.ConfigList(context.Background(), client.ConfigListOptions{})
			if err == nil {
				for _, config := range configs {
					if _, hasLabel := config.Spec.Labels[g.options.LabelPrefix]; hasLabel {
						fullConfig, _, err := dockerClient.ConfigInspectWithRaw(context.Background(), config.ID)
						if err != nil {
							logger.Error("Failed to inspect Swarm Config", zap.String("config", config.Spec.Name), zap.Error(err))

						} else {
							block, err := caddyfile.Unmarshal(fullConfig.Spec.Data)
							if err != nil {
								logger.Error("Failed to parse Swarm Config caddyfile format", zap.String("config", config.Spec.Name), zap.Error(err))
							} else {
								caddyfileBlock.Merge(block)
							}
						}
					}
				}
			} else {
				logger.Error("Failed to get Swarm configs", zap.Error(err))
			}
		} else {
			logger.Debug("Skipping swarm config caddyfiles because swarm is not available")
		}

		// Add containers
		containers, err := dockerClient.ContainerList(context.Background(), client.ContainerListOptions{All: g.options.ScanStoppedContainers})
		if err == nil {
			for _, container := range containers {
				if _, isControlledServer := container.Labels[g.options.ControlledServersLabel]; isControlledServer {
					ips, err := g.getContainerIPAddresses(&container, logger, false)
					if err != nil {
						logger.Error("Failed to get Container IPs", zap.String("container", container.ID), zap.Error(err))
					} else {
						for _, ip := range ips {
							if g.options.ControllerNetwork == nil || g.options.ControllerNetwork.Contains(net.ParseIP(ip)) {
								controlledServers = append(controlledServers, ip)
							}
						}
					}
				}
				containerCaddyfile, err := g.getContainerCaddyfile(&container, logger)
				if err == nil {
					caddyfileBlock.Merge(containerCaddyfile)
				} else {
					logger.Error("Failed to get Container Caddyfile", zap.String("container", container.ID), zap.Error(err))
				}
			}
		} else {
			logger.Error("Failed to get ContainerList", zap.Error(err))
		}

		// Add services
		if g.swarmIsAvailable[i] {
			services, err := dockerClient.ServiceList(context.Background(), client.ServiceListOptions{})
			if err == nil {
				for _, service := range services {
					logger.Debug("Swarm service", zap.String("service", service.Spec.Name))

					if _, isControlledServer := service.Spec.Labels[g.options.ControlledServersLabel]; isControlledServer {
						ips, err := g.getServiceTasksIps(&service, logger, false)
						if err != nil {
							logger.Error("Failed to  get Swarm service IPs", zap.String("service", service.Spec.Name), zap.Error(err))
						} else {
							for _, ip := range ips {
								if g.options.ControllerNetwork == nil || g.options.ControllerNetwork.Contains(net.ParseIP(ip)) {
									controlledServers = append(controlledServers, ip)
								}
							}
						}
					}

					// caddy. labels based config
					serviceCaddyfile, err := g.getServiceCaddyfile(&service, logger)
					if err == nil {
						caddyfileBlock.Merge(serviceCaddyfile)
					} else {
						logger.Error("Failed to get Swarm service caddyfile", zap.String("service", service.Spec.Name), zap.Error(err))
					}
				}
			} else {
				logger.Error("Failed to get Swarm services", zap.Error(err))
			}
		} else {
			logger.Debug("Skipping swarm services because swarm is not available")
		}
	}

	// Write global blocks first
	globalCaddyfile := caddyfile.CreateContainer()
	for _, block := range caddyfileBlock.Children {
		if block.IsGlobalBlock() {
			globalCaddyfile.AddBlock(block)
			caddyfileBlock.Remove(block)
		}
	}
	caddyfileBuffer.Write(globalCaddyfile.Marshal())

	// Write remaining blocks
	caddyfileBuffer.Write(caddyfileBlock.Marshal())

	caddyfileContent := caddyfileBuffer.Bytes()

	if g.options.ProcessCaddyfile {
		processCaddyfileContent, processLogs := caddyfile.Process(caddyfileContent)
		caddyfileContent = processCaddyfileContent
		if len(processLogs) > 0 {
			logger.Info("Process Caddyfile", zap.ByteString("logs", processLogs))
		}
	}

	if len(caddyfileContent) == 0 {
		caddyfileContent = []byte("# Empty caddyfile")
	}

	// controlledServers lists only the remote servers discovered from labels.
	// The loader pushes to the local in-process Caddy itself when this instance
	// runs in server mode, so the local target is not represented here.

	return caddyfileContent, controlledServers
}

func (g *CaddyfileGenerator) checkSwarmAvailability(logger *zap.Logger, isFirstCheck bool) {

	for i, dockerClient := range g.dockerClients {
		if !g.Reachable(i) {
			g.swarmIsAvailable[i] = false
			continue
		}
		info, err := dockerClient.Info(context.Background())
		if err == nil {
			newSwarmIsAvailable := info.Swarm.LocalNodeState == swarm.LocalNodeStateActive
			if isFirstCheck || newSwarmIsAvailable != g.swarmIsAvailable[i] {
				logger.Info("Swarm is available", zap.Bool("new", newSwarmIsAvailable))
			}
			g.swarmIsAvailable[i] = newSwarmIsAvailable
		} else {
			logger.Error("Swarm availability check failed", zap.Error(err))
			g.swarmIsAvailable[i] = false
		}
	}
}

func (g *CaddyfileGenerator) getIngressNetworks(logger *zap.Logger) (map[string]bool, error) {
	ingressNetworks := map[string]bool{}

	for i, dockerClient := range g.dockerClients {
		if !g.Reachable(i) {
			continue
		}
		if len(g.options.IngressNetworks) > 0 {
			networks, err := dockerClient.NetworkList(context.Background(), client.NetworkListOptions{})
			if err != nil {
				return nil, err
			}
			for _, dockerNetwork := range networks {
				if dockerNetwork.Ingress {
					continue
				}
				for _, ingressNetwork := range g.options.IngressNetworks {
					if dockerNetwork.Name == ingressNetwork {
						ingressNetworks[dockerNetwork.ID] = true
						ingressNetworks[dockerNetwork.Name] = true
					}
				}
			}
		} else {
			containerID, err := g.dockerUtils.GetCurrentContainerID()
			if err != nil {
				return nil, err
			}
			logger.Debug("Caddy ContainerID", zap.String("ID", containerID))
			container, err := dockerClient.ContainerInspect(context.Background(), containerID)
			if err != nil {
				return nil, err
			}

			for _, networkEndpoint := range container.NetworkSettings.Networks {
				networkInfo, err := dockerClient.NetworkInspect(context.Background(), networkEndpoint.NetworkID, client.NetworkInspectOptions{})
				if err != nil {
					return nil, err
				}
				if networkInfo.Ingress {
					continue
				}
				ingressNetworks[networkInfo.ID] = true
				ingressNetworks[networkInfo.Name] = true
			}
		}
	}

	logger.Debug("IngressNetworksMap", zap.String("ingress", fmt.Sprintf("%v", ingressNetworks)))

	return ingressNetworks, nil
}

func (g *CaddyfileGenerator) filterLabels(labels map[string]string) map[string]string {
	filteredLabels := map[string]string{}
	for label, value := range labels {
		if g.labelRegex.MatchString(label) {
			// Canonicalize label prefix to "caddy", to prevent any meta characters in the prefix from causing problem in block parsing
			label = strings.Replace(label, g.options.LabelPrefix, "caddy", 1)
			filteredLabels[label] = value
		}
	}
	return filteredLabels
}
