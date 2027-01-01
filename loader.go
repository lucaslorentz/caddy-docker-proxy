package caddydockerproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"os"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/joho/godotenv"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/generator"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/utils"
	"github.com/moby/moby/client"

	"go.uber.org/zap"
)

var CaddyfileAutosavePath = filepath.Join(caddy.AppConfigDir(), "Caddyfile.autosave")

// DockerLoader generates caddy files from docker swarm information
type DockerLoader struct {
	options         *config.Options
	initialized     bool
	dockerClients   []docker.Client
	generator       *generator.CaddyfileGenerator
	timer           *time.Timer
	skipEvents      []atomic.Bool // per Docker host: an update is already due (set by events, cleared by update)
	lastCaddyfile   []byte
	lastJSONConfig  []byte
	localConfigID   atomic.Value // string: ID of the config the local Caddy has
	serversUpdating *utils.StringBoolCMap
	caddyLogging    *caddy.Logging
	// updateMutex serializes config generation and guards lastCaddyfile and
	// lastJSONConfig. update() runs from time.AfterFunc, and an
	// event can reset the timer while a previous update is still running.
	updateMutex sync.Mutex
	// pushConfig sends a config to a server; nil uses the real push.
	pushConfig func(server string, postBody []byte) error
}

// CreateDockerLoader creates a docker loader
func CreateDockerLoader(options *config.Options) *DockerLoader {
	return &DockerLoader{
		options:         options,
		serversUpdating: utils.NewStringBoolCMap(),
		caddyLogging:    buildCaddyLoggingConfig(options),
	}
}

func logger() *zap.Logger {
	return caddy.Log().Named("docker-proxy")
}

// Start docker loader
func (dockerLoader *DockerLoader) Start() error {
	if dockerLoader.initialized {
		return nil
	}

	dockerLoader.initialized = true
	log := logger()

	if envFile := dockerLoader.options.EnvFile; envFile != "" {
		if err := godotenv.Load(dockerLoader.options.EnvFile); err != nil {
			log.Error("Load variables from environment file failed", zap.Error(err), zap.String("envFile", dockerLoader.options.EnvFile))
			return err
		}
		log.Info("environment file loaded", zap.String("envFile", dockerLoader.options.EnvFile))
	}

	dockerClients := []docker.Client{}
	for i, dockerSocket := range dockerLoader.options.DockerSockets {
		// cf https://github.com/docker/go-docker/blob/master/client.go
		// set env to configure the Docker client
		// or manually

		os.Setenv("DOCKER_HOST", dockerSocket)

		if len(dockerLoader.options.DockerCertsPath) >= i+1 && dockerLoader.options.DockerCertsPath[i] != "" {
			os.Setenv("DOCKER_CERT_PATH", dockerLoader.options.DockerCertsPath[i])
		} else {
			os.Unsetenv("DOCKER_CERT_PATH")
		}

		if len(dockerLoader.options.DockerAPIsVersion) >= i+1 && dockerLoader.options.DockerAPIsVersion[i] != "" {
			os.Setenv("DOCKER_API_VERSION", dockerLoader.options.DockerAPIsVersion[i])
		} else {
			os.Unsetenv("DOCKER_API_VERSION")
		}

		dockerClient, err := client.New(client.FromEnv)
		if err != nil {
			log.Error("Docker connection failed to docker specify socket", zap.Error(err), zap.String("DockerSocket", dockerSocket))
			return err
		}

		wrappedClient := docker.WrapClient(dockerClient)

		// Not pinged here: each update pings every socket first (see below), uses those that
		// answer and logs when one stops or starts answering; the API version is negotiated on
		// its first answer.

		dockerClients = append(dockerClients, wrappedClient)
	}

	// by default it will used the env docker
	if len(dockerClients) == 0 {
		dockerClient, err := client.New(client.FromEnv)
		if err != nil {
			log.Error("Docker connection failed", zap.Error(err))
			return err
		}
		// DOCKER_HOST, or the default socket when it is not set: the name its logs give.
		dockerLoader.options.DockerSockets = append(dockerLoader.options.DockerSockets, dockerClient.DaemonHost())

		wrappedClient := docker.WrapClient(dockerClient)

		// Not pinged here either (see above).

		dockerClients = append(dockerClients, wrappedClient)
	}

	dockerLoader.dockerClients = dockerClients
	dockerLoader.skipEvents = make([]atomic.Bool, len(dockerLoader.dockerClients))

	dockerLoader.generator = generator.CreateGenerator(
		dockerClients,
		docker.CreateUtils(),
		dockerLoader.options,
	)
	// A host found down that answers again: update now, not at the next poll.
	dockerLoader.generator.OnHostAnswers(func() {
		dockerLoader.timer.Reset(dockerLoader.options.EventThrottleInterval)
	})

	// A socket that does not answer fails the start, unless told to start without it (a remote
	// host still booting, say): it is then skipped and picked up when it answers. This check is
	// the first update's: that update does not ping again.
	if !dockerLoader.options.StartWithUnreachableSockets {
		for i, err := range dockerLoader.generator.CheckReachability(zap.NewNop()) {
			if err != nil {
				log.Error("Docker ping failed", zap.Error(err), zap.String("DockerSocket", dockerLoader.options.DockerSockets[i]))
				return err
			}
		}
	}

	log.Info(
		"Start",
		zap.String("CaddyfilePath", dockerLoader.options.CaddyfilePath),
		zap.String("EnvFile", dockerLoader.options.EnvFile),
		zap.String("LabelPrefix", dockerLoader.options.LabelPrefix),
		zap.Duration("PollingInterval", dockerLoader.options.PollingInterval),
		zap.Bool("ProxyServiceTasks", dockerLoader.options.ProxyServiceTasks),
		zap.Bool("ProcessCaddyfile", dockerLoader.options.ProcessCaddyfile),
		zap.Bool("ScanStoppedContainers", dockerLoader.options.ScanStoppedContainers),
		zap.String("IngressNetworks", fmt.Sprintf("%v", dockerLoader.options.IngressNetworks)),
		zap.Strings("DockerSockets", dockerLoader.options.DockerSockets),
		zap.Strings("DockerCertsPath", dockerLoader.options.DockerCertsPath),
		zap.Strings("DockerAPIsVersion", dockerLoader.options.DockerAPIsVersion),
		zap.Bool("StartWithUnreachableSockets", dockerLoader.options.StartWithUnreachableSockets),
		zap.String("CaddyfileAutosavePath", CaddyfileAutosavePath),
	)

	ready := make(chan struct{})
	dockerLoader.timer = time.AfterFunc(0, func() {
		<-ready
		dockerLoader.update()
	})
	close(ready)

	go dockerLoader.monitorEvents()

	return nil
}

// How long to wait before listening to a Docker host's events again, after its stream ended.
const eventsRetryInterval = 30 * time.Second

// monitorEvents listens to every Docker host's events at once, each in its own goroutine, so
// one host's stream never holds up another's.
func (dockerLoader *DockerLoader) monitorEvents() {
	for i := range dockerLoader.dockerClients {
		go dockerLoader.monitorHostEvents(i)
	}
}

// monitorHostEvents listens to Docker host i's events for ever: again after its stream ends, and
// only once an update found the host answering (an update logs a host that is down; the first
// update after it answers again lets this listen again).
func (dockerLoader *DockerLoader) monitorHostEvents(i int) {
	for {
		if !dockerLoader.generator.Answering(i) {
			time.Sleep(time.Second)
			continue
		}
		dockerLoader.listenEvents(i)
		time.Sleep(eventsRetryInterval)
	}
}

func (dockerLoader *DockerLoader) listenEvents(i int) {
	args := make(client.Filters)
	if !isTrue.MatchString(os.Getenv("CADDY_DOCKER_NO_SCOPE")) {
		// This env var is useful for Podman where in some instances the scope can cause some issues.
		args.Add("scope", "swarm")
		args.Add("scope", "local")
	}
	args.Add("type", "service")
	args.Add("type", "container")
	args.Add("type", "config")
	args.Add("type", "network")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	eventsChan, errorChan := dockerLoader.dockerClients[i].Events(ctx, client.EventsListOptions{
		Filters: args,
	})

	log := logger()
	log.Info("Connecting to docker events", zap.String("DockerSocket", dockerLoader.options.DockerSockets[i]))

	for {
		select {
		case event := <-eventsChan:
			if dockerLoader.skipEvents[i].Load() {
				continue
			}

			update := (event.Type == "container" && event.Action == "create") ||
				(event.Type == "container" && event.Action == "start") ||
				(event.Type == "container" && event.Action == "stop") ||
				(event.Type == "container" && event.Action == "die") ||
				(event.Type == "container" && event.Action == "destroy") ||
				(event.Type == "service" && event.Action == "create") ||
				(event.Type == "service" && event.Action == "update") ||
				(event.Type == "service" && event.Action == "remove") ||
				(event.Type == "config" && event.Action == "create") ||
				(event.Type == "config" && event.Action == "remove") ||
				(event.Type == "network" && event.Action == "connect") ||
				(event.Type == "network" && event.Action == "disconnect")

			if update {
				dockerLoader.skipEvents[i].Store(true)
				dockerLoader.timer.Reset(dockerLoader.options.EventThrottleInterval)
			}
		case err := <-errorChan:
			if err != nil && dockerLoader.generator.Answering(i) {
				log.Error("Docker events error", zap.Error(err), zap.String("DockerSocket", dockerLoader.options.DockerSockets[i]))
			}
			// The stream ends when the daemon stops (or its connection breaks): update now, which
			// checks the host, instead of serving its sites until the next poll.
			dockerLoader.timer.Reset(dockerLoader.options.EventThrottleInterval)
			return
		}
	}
}

func (dockerLoader *DockerLoader) update() bool {
	controlledServers, ok := dockerLoader.generateConfig()
	if !ok {
		return false
	}

	// Pushes run outside the lock, so a slow server delays only itself; the
	// next update skips it while it is still being updated.
	var wg sync.WaitGroup
	for _, server := range controlledServers {
		wg.Add(1)
		go dockerLoader.updateServer(&wg, server)
	}
	// When this instance also serves (standalone/server mode), push to the
	// in-process Caddy as well. The generator lists only remote servers, so the
	// local target is added here.
	if dockerLoader.options.Mode&config.Server == config.Server {
		wg.Add(1)
		go dockerLoader.updateServer(&wg, localServer)
	}
	wg.Wait()

	return true
}

// generateConfig regenerates the Caddyfile and, when it changed, the JSON config.
// Overlapping runs would race on lastCaddyfile and lastJSONConfig: one that
// read Docker state earlier could finish later and leave its older JSON as the
// latest config. If that happens after the newer Caddyfile was recorded, nothing
// looks changed afterwards and the stale config stays loaded until the next
// real change. So generation is serialized.
func (dockerLoader *DockerLoader) generateConfig() ([]string, bool) {
	dockerLoader.updateMutex.Lock()
	defer dockerLoader.updateMutex.Unlock()

	dockerLoader.timer.Reset(dockerLoader.options.PollingInterval)
	for i := range dockerLoader.skipEvents {
		dockerLoader.skipEvents[i].Store(false)
	}

	// Don't cache the logger more globally, it can change based on config reloads
	log := logger()
	caddyfile, controlledServers := dockerLoader.generator.GenerateCaddyfile(log)

	caddyfileChanged := !bytes.Equal(dockerLoader.lastCaddyfile, caddyfile)

	dockerLoader.lastCaddyfile = caddyfile

	if caddyfileChanged {
		log.Debug("New Caddyfile", zap.ByteString("caddyfile", caddyfile))

		tmpPath := CaddyfileAutosavePath + ".tmp"
		if err := os.MkdirAll(filepath.Dir(CaddyfileAutosavePath), 0700); err != nil {
			log.Warn("Failed to create autosave directory", zap.Error(err), zap.String("path", filepath.Dir(CaddyfileAutosavePath)))
		} else if err := os.WriteFile(tmpPath, caddyfile, 0640); err != nil {
			log.Warn("Failed to write temporary caddyfile", zap.Error(err), zap.String("path", tmpPath))
		} else if err := os.Rename(tmpPath, CaddyfileAutosavePath); err != nil {
			log.Warn("Failed to autosave caddyfile", zap.Error(err), zap.String("path", CaddyfileAutosavePath))
		}

		adapter := caddyconfig.GetAdapter("caddyfile")

		configJSON, warn, err := adapter.Adapt(caddyfile, nil)

		if warn != nil {
			log.Warn("Caddyfile to json warning", zap.String("warn", fmt.Sprintf("%v", warn)))
		}

		if err != nil {
			log.Error("Failed to convert caddyfile into json config", zap.Error(err))
			return nil, false
		}

		log.Debug("New Config JSON", zap.ByteString("json", configJSON))

		dockerLoader.lastJSONConfig = configJSON
	}

	return controlledServers, true
}

// localServer is the controlledServers entry that represents this in-process
// Caddy. It is pushed via caddy.Load instead of the admin API.
const localServer = "localhost"

func (dockerLoader *DockerLoader) updateServer(wg *sync.WaitGroup, server string) {
	defer wg.Done()

	// Skip servers that are being updated already
	if dockerLoader.serversUpdating.Get(server) {
		return
	}

	// Flag and unflag updating
	dockerLoader.serversUpdating.Set(server, true)
	configJSON, ok := dockerLoader.sendConfig(server)
	dockerLoader.serversUpdating.Delete(server)

	// A newer config generated meanwhile was not sent, as the server was busy:
	// update again rather than wait for the next poll. This is checked after
	// unflagging, so that no update can be missed in between.
	if ok && dockerLoader.configChanged(configJSON) {
		dockerLoader.timer.Reset(dockerLoader.options.EventThrottleInterval)
	}
}

// configChanged reports whether configJSON is no longer the latest config.
func (dockerLoader *DockerLoader) configChanged(configJSON []byte) bool {
	dockerLoader.updateMutex.Lock()
	defer dockerLoader.updateMutex.Unlock()
	return !bytes.Equal(dockerLoader.lastJSONConfig, configJSON)
}

// sendConfig makes sure server has the latest config. It returns that config,
// and whether the server has it.
func (dockerLoader *DockerLoader) sendConfig(server string) ([]byte, bool) {
	// Read the config and what is prepared from it together.
	dockerLoader.updateMutex.Lock()
	configJSON := dockerLoader.lastJSONConfig
	var postBody []byte
	var err error
	if configJSON != nil {
		postBody, err = dockerLoader.prepareServerConfig(server)
	}
	dockerLoader.updateMutex.Unlock()

	// Nothing to send until a Caddyfile has adapted
	if configJSON == nil {
		return nil, false
	}

	log := logger()

	if err != nil {
		log.Error("Failed to prepare configuration for", zap.String("server", server), zap.Error(err))
		return nil, false
	}

	id := configID(postBody)
	if server == localServer {
		// The local Caddy cannot restart without this process, so what was
		// loaded into it is remembered.
		if dockerLoader.localConfigID.Load() == id {
			return configJSON, true
		}
	} else {
		// A server that restarted has lost its config and may keep its address,
		// so ask it rather than remember what was sent.
		loaded, err := hasRemoteConfig(server, id)
		if err != nil {
			log.Error("Failed to check configuration of", zap.String("server", server), zap.Error(err))
			return nil, false
		}
		if loaded {
			return configJSON, true
		}
		postBody = withConfigID(postBody, id)
	}

	log.Info("Sending configuration to", zap.String("server", server))

	if err := dockerLoader.push(server, postBody); err != nil {
		log.Error("Failed to send configuration to", zap.String("server", server), zap.Error(err))
		return nil, false
	}

	if server == localServer {
		dockerLoader.localConfigID.Store(id)
	}

	log.Info("Successfully configured", zap.String("server", server))
	return configJSON, true
}

// push sends a prepared config to server. The local target loads in-process;
// remote targets POST to the admin API.
func (dockerLoader *DockerLoader) push(server string, postBody []byte) error {
	if dockerLoader.pushConfig != nil {
		return dockerLoader.pushConfig(server, postBody)
	}
	if server == localServer {
		return pushLocal(postBody)
	}
	return pushRemoteAdmin(server, postBody)
}

// prepareServerConfig builds the config to push to server from the loader's last
// generated config, with a single unmarshal/marshal round-trip.
func (dockerLoader *DockerLoader) prepareServerConfig(server string) ([]byte, error) {
	config := &caddy.Config{}
	if err := json.Unmarshal(dockerLoader.lastJSONConfig, config); err != nil {
		return nil, err
	}

	// The local instance loads in-process, so an explicit admin config ("admin
	// off" included) is respected and only an absent one is filled from
	// CADDY_ADMIN or the default. Remote servers always need a reachable admin
	// endpoint for controller pushes, so an absent or disabled one is overridden.
	if server == localServer {
		if config.Admin == nil {
			if dockerLoader.options.AdminDisabled {
				config.Admin = &caddy.AdminConfig{Disabled: true}
			} else if dockerLoader.options.AdminListen != "" {
				config.Admin = &caddy.AdminConfig{Listen: dockerLoader.options.AdminListen}
			} else {
				config.Admin = &caddy.AdminConfig{Listen: defaultAdminListen}
			}
		}
	} else if config.Admin == nil || config.Admin.Disabled {
		config.Admin = &caddy.AdminConfig{Listen: getServerAdminListen(dockerLoader.options, server)}
	}

	// Re-apply our logging only to the local Caddy (the standalone self-push),
	// so --log-level/--log-format survive its config reload. Remote servers run
	// their own instance and manage their own logging. Logging already defined
	// in the config (e.g. via labels) is respected.
	if server == localServer && dockerLoader.caddyLogging != nil && (config.Logging == nil || len(config.Logging.Logs) == 0) {
		config.Logging = dockerLoader.caddyLogging
	}

	return json.Marshal(config)
}

func getServerAdminListen(options *config.Options, server string) string {
	if options.AdminListen != "" {
		return options.AdminListen
	}
	return "tcp/" + net.JoinHostPort(server, "2019")
}
