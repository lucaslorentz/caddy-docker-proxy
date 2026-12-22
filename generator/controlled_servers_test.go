package generator

import (
	"bufio"
	"bytes"
	"net"
	"testing"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"github.com/moby/moby/api/types/swarm"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const controllerNetworkID = "controller-network-id"

func controlledServerTask(serviceID string, ip string, state swarm.TaskState) swarm.Task {
	return swarm.Task{
		ServiceID: serviceID,
		NetworksAttachments: []swarm.NetworkAttachment{
			{
				Network:   swarm.Network{ID: controllerNetworkID},
				Addresses: prefixes(ip + "/24"),
			},
		},
		DesiredState: swarm.TaskStateRunning,
		Status:       swarm.TaskStatus{State: state},
	}
}

func generateControlledServers(t *testing.T, dockerClient docker.Client) []string {
	_, controllerNetwork, err := net.ParseCIDR("10.200.200.0/24")
	assert.NoError(t, err)

	options := &config.Options{
		LabelPrefix:            DefaultLabelPrefix,
		ControlledServersLabel: DefaultLabelPrefix + "_controlled_server",
		ControllerNetwork:      controllerNetwork,
	}
	generator := CreateGenerator([]docker.Client{dockerClient}, createDockerUtilsMock(), options)

	var logsBuffer bytes.Buffer
	writer := bufio.NewWriter(&logsBuffer)
	logger := zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig()), zapcore.AddSync(writer), zapcore.InfoLevel))

	_, servers := generator.GenerateCaddyfile(logger)
	writer.Flush()
	return servers
}

// A server task with a healthcheck stays in state "starting" until the check
// passes. It must still receive the config, or a check that waits for the
// server to listen never passes.
func TestControlledServers_IncludeStartingTasks(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ServicesData = []swarm.Service{
		{
			ID: "SERVERS",
			Spec: swarm.ServiceSpec{
				Annotations: swarm.Annotations{
					Name:   "caddy",
					Labels: map[string]string{fmtLabel("%s_controlled_server"): ""},
				},
			},
		},
	}
	dockerClient.TasksData = []swarm.Task{
		controlledServerTask("SERVERS", "10.200.200.2", swarm.TaskStateRunning),
		controlledServerTask("SERVERS", "10.200.200.3", swarm.TaskStateStarting),
		controlledServerTask("SERVERS", "10.200.200.4", swarm.TaskStatePreparing),
		controlledServerTask("SERVERS", "10.200.200.5", swarm.TaskStateShutdown),
	}

	assert.Equal(t, []string{"10.200.200.2", "10.200.200.3"}, generateControlledServers(t, dockerClient))
}

// Upstreams keep using running tasks only: a starting task is not ready for traffic.
func TestServiceTasks_StartingTaskIsNotAnUpstream(t *testing.T) {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ServicesData = []swarm.Service{
		{
			ID: "SERVICEID",
			Spec: swarm.ServiceSpec{
				Annotations: swarm.Annotations{
					Name: "service",
					Labels: map[string]string{
						fmtLabel("%s"):               "service.testdomain.com",
						fmtLabel("%s.reverse_proxy"): "{{upstreams 5000}}",
					},
				},
			},
			Endpoint: swarm.Endpoint{
				VirtualIPs: []swarm.EndpointVirtualIP{{NetworkID: caddyNetworkID}},
			},
		},
	}
	dockerClient.TasksData = []swarm.Task{
		{
			ServiceID: "SERVICEID",
			NetworksAttachments: []swarm.NetworkAttachment{
				{Network: swarm.Network{ID: caddyNetworkID}, Addresses: prefixes("10.0.0.1/24")},
			},
			DesiredState: swarm.TaskStateRunning,
			Status:       swarm.TaskStatus{State: swarm.TaskStateRunning},
		},
		{
			ServiceID: "SERVICEID",
			NetworksAttachments: []swarm.NetworkAttachment{
				{Network: swarm.Network{ID: caddyNetworkID}, Addresses: prefixes("10.0.0.2/24")},
			},
			DesiredState: swarm.TaskStateRunning,
			Status:       swarm.TaskStatus{State: swarm.TaskStateStarting},
		},
	}

	const expectedCaddyfile = "service.testdomain.com {\n" +
		"	reverse_proxy 10.0.0.1:5000\n" +
		"}\n"

	testGeneration(t, dockerClient, func(options *config.Options) {
		options.ProxyServiceTasks = true
	}, expectedCaddyfile, commonLogs)
}
