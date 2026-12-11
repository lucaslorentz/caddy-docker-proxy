package caddydockerproxy

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/generator"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// A port nothing listens on: the connection is refused at once.
const refusedSocket = "tcp://127.0.0.1:1"

// isolate keeps Start from changing what the other tests see: it sets DOCKER_HOST and the like,
// and the update it starts writes the autosave file.
func isolate(t *testing.T) {
	for _, name := range []string{"DOCKER_HOST", "DOCKER_CERT_PATH", "DOCKER_API_VERSION"} {
		t.Setenv(name, "")
	}
	autosavePath := CaddyfileAutosavePath
	CaddyfileAutosavePath = filepath.Join(t.TempDir(), "Caddyfile.autosave")
	t.Cleanup(func() { CaddyfileAutosavePath = autosavePath })
}

// answeringSocket is a Docker socket that answers pings (and nothing else).
func answeringSocket(t *testing.T) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("Api-Version", "1.47")
			_, _ = w.Write([]byte("OK"))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return "tcp://" + server.Listener.Addr().String()
}

// stopUpdates waits for Start's first update to finish generating, then, when the test ends,
// stops the timer and waits for any update under way (before the temporary directory goes).
func stopUpdates(t *testing.T, loader *DockerLoader) {
	generated := func() bool {
		loader.updateMutex.Lock()
		defer loader.updateMutex.Unlock()
		return loader.lastCaddyfile != nil
	}
	require.Eventually(t, generated, 10*time.Second, 10*time.Millisecond)
	t.Cleanup(func() {
		loader.timer.Stop()
		loader.updateMutex.Lock()
		defer loader.updateMutex.Unlock()
	})
}

func TestStart_SocketNotAnswering_Fails(t *testing.T) {
	isolate(t)
	loader := CreateDockerLoader(&config.Options{
		DockerSockets:   []string{answeringSocket(t), refusedSocket},
		PollingInterval: time.Hour,
	})
	assert.Error(t, loader.Start())
}

func TestStart_AllSocketsAnswering_Starts(t *testing.T) {
	isolate(t)
	loader := CreateDockerLoader(&config.Options{
		DockerSockets:         []string{answeringSocket(t), answeringSocket(t)},
		PollingInterval:       time.Hour,
		EventThrottleInterval: time.Hour,
	})
	require.NoError(t, loader.Start())
	stopUpdates(t, loader)
	assert.True(t, loader.generator.Answering(0))
	assert.True(t, loader.generator.Answering(1))
}

func TestStart_StartWithUnreachableSockets_OneDown_StartsWithTheOther(t *testing.T) {
	isolate(t)
	loader := CreateDockerLoader(&config.Options{
		DockerSockets:               []string{refusedSocket, answeringSocket(t)},
		StartWithUnreachableSockets: true,
		PollingInterval:             time.Hour,
		EventThrottleInterval:       time.Hour,
	})
	require.NoError(t, loader.Start())
	stopUpdates(t, loader)

	// The first update finds the first down and skips it, and uses the second.
	assert.False(t, loader.generator.Reachable(0))
	assert.True(t, loader.generator.Answering(1))
}

func TestStart_StartWithUnreachableSockets_NoneAnswering_Starts(t *testing.T) {
	isolate(t)
	loader := CreateDockerLoader(&config.Options{
		DockerSockets:               []string{refusedSocket},
		StartWithUnreachableSockets: true,
		PollingInterval:             time.Hour,
		EventThrottleInterval:       100 * time.Millisecond,
	})
	require.NoError(t, loader.Start())
	stopUpdates(t, loader)

	// The first update (at once) finds it down and skips it.
	assert.False(t, loader.generator.Reachable(0))
}

func TestStart_MalformedSocket_Fails(t *testing.T) {
	isolate(t)
	loader := CreateDockerLoader(&config.Options{
		DockerSockets:   []string{"not a socket"},
		PollingInterval: time.Hour,
	})
	assert.Error(t, loader.Start())
}

func TestEvents_EachHostListenedToAtOnce(t *testing.T) {
	hosts := []*docker.ClientMock{{}, {}}
	clients := []docker.Client{}
	for _, host := range hosts {
		host.EventsChannel = make(chan events.Message)
		host.ErrorsChannel = make(chan error)
		clients = append(clients, host)
	}
	options := &config.Options{
		DockerSockets:         []string{"tcp://a:2375", "tcp://b:2375"},
		EventThrottleInterval: time.Millisecond,
		IngressNetworks:       []string{"caddy"}, // the mocks' network list, not this machine's container
	}
	updated := make(chan struct{}, 1)
	loader := &DockerLoader{
		options:       options,
		dockerClients: clients,
		skipEvents:    make([]atomic.Bool, len(clients)),
		generator:     generator.CreateGenerator(clients, docker.CreateUtils(), options),
		timer: time.AfterFunc(time.Hour, func() {
			select {
			case updated <- struct{}{}:
			default:
			}
		}),
	}
	defer loader.timer.Stop()

	// The listeners wait for the first check of each host.
	loader.generator.GenerateCaddyfile(zap.NewNop())
	loader.monitorEvents()

	// Host a's stream stays open and quiet; an event from host b still triggers an update.
	select {
	case hosts[1].EventsChannel <- events.Message{Type: "container", Action: "start"}:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing listens to host b's events while host a's stream is open")
	}
	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("host b's event did not trigger an update")
	}
	assert.True(t, loader.skipEvents[1].Load())
	assert.False(t, loader.skipEvents[0].Load())

	// Host a's stream ends (its daemon stopped): an update at once, not at the next poll.
	hosts[0].ErrorsChannel <- errors.New("unexpected EOF")
	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("the end of host a's stream did not trigger an update")
	}
}

func TestStart_NoSocketsGiven_NamesTheDefaultSocket(t *testing.T) {
	isolate(t)
	// This machine's Docker, if it runs: its events must not start an update after the test.
	options := &config.Options{PollingInterval: time.Hour, EventThrottleInterval: time.Hour, StartWithUnreachableSockets: true}
	loader := CreateDockerLoader(options)
	require.NoError(t, loader.Start())
	stopUpdates(t, loader)
	assert.Equal(t, []string{client.DefaultDockerHost}, options.DockerSockets)
}
