package caddydockerproxy

import (
	"net/netip"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/generator"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/utils"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const controlledServersLabel = "caddy_controlled_server"

// controllerWithServer returns a controller that finds one server, and the count of configurations
// sent to it.
func controllerWithServer(t *testing.T, dockerClient docker.Client) (*DockerLoader, *atomic.Int32) {
	previousAutosave := CaddyfileAutosavePath
	CaddyfileAutosavePath = filepath.Join(t.TempDir(), "Caddyfile.autosave")
	t.Cleanup(func() { CaddyfileAutosavePath = previousAutosave })

	options := &config.Options{
		Mode:                   config.Controller,
		LabelPrefix:            "caddy",
		ControlledServersLabel: controlledServersLabel,
		DockerSockets:          []string{"tcp://a:2375"},
		IngressNetworks:        []string{"web"},
		PollingInterval:        time.Hour,
		EventThrottleInterval:  time.Hour,
	}
	pushes := &atomic.Int32{}
	loader := &DockerLoader{
		options:         options,
		dockerClients:   []docker.Client{dockerClient},
		generator:       generator.CreateGenerator([]docker.Client{dockerClient}, docker.CreateUtils(), options),
		timer:           time.NewTimer(time.Hour),
		skipEvents:      make([]atomic.Bool, 1),
		serversVersions: utils.NewStringInt64CMap(),
		serversUpdating: utils.NewStringBoolCMap(),
		pushConfig: func(server string, postBody []byte) error {
			assert.Equal(t, "10.0.0.3", server)
			pushes.Add(1)
			return nil
		},
	}
	t.Cleanup(func() { loader.timer.Stop() })
	return loader, pushes
}

func controlledServer() container.Summary {
	return container.Summary{
		ID: "server",
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{
				"web": {IPAddress: netip.MustParseAddr("10.0.0.3"), NetworkID: "web-id"},
			},
		},
		Labels: map[string]string{controlledServersLabel: ""},
	}
}

func webNetwork() []network.Summary {
	return []network.Summary{{Network: network.Network{ID: "web-id", Name: "web"}}}
}

// A server that was gone in one update starts without a configuration, also if it comes back with
// the same IP address.
func TestUpdate_ServerThatWasGoneGetsConfigAgain(t *testing.T) {
	loader, pushes := controllerWithServer(t, &steppedClient{
		ClientMock: &docker.ClientMock{NetworksData: webNetwork()},
		onList: func(call int) []container.Summary {
			if call == 3 {
				return nil
			}
			return []container.Summary{controlledServer()}
		},
	})

	loader.update()
	loader.update()
	require.EqualValues(t, 1, pushes.Load(), "a server that is up to date gets nothing")

	loader.update()
	loader.update()
	assert.EqualValues(t, 2, pushes.Load())
}

// A restart can be over before the next update, which then finds the server as before.
func TestEvents_RestartedServerGetsConfigAgain(t *testing.T) {
	host := &docker.ClientMock{
		ContainersData: []container.Summary{controlledServer()},
		NetworksData:   webNetwork(),
		EventsChannel:  make(chan events.Message),
		ErrorsChannel:  make(chan error),
	}
	loader, pushes := controllerWithServer(t, host)
	loader.update()
	require.EqualValues(t, 1, pushes.Load())

	go loader.listenEvents(0)
	send := func(action events.Action, labels map[string]string) {
		event := events.Message{Type: "container", Action: action, Actor: events.Actor{Attributes: labels}}
		select {
		case host.EventsChannel <- event:
		case <-time.After(5 * time.Second):
			t.Fatal("nothing listens to the events")
		}
	}

	// The channel is unbuffered: once an event is received, those before it are handled.
	send("start", map[string]string{"caddy": "app.example.com"})
	send("exec_create", nil)
	loader.update()
	assert.EqualValues(t, 1, pushes.Load(), "the start of another container changes nothing")

	// The first event of the restart makes the listener skip the others until the next update.
	send("die", map[string]string{controlledServersLabel: ""})
	send("start", map[string]string{controlledServersLabel: ""})
	send("exec_create", nil)
	loader.update()
	assert.EqualValues(t, 2, pushes.Load())
}
