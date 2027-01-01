package caddydockerproxy

import (
	"context"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/generator"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/utils"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// steppedClient returns the containers from onList for each ContainerList call,
// so a test can hold one call while another runs.
type steppedClient struct {
	*docker.ClientMock
	mu     sync.Mutex
	calls  int
	onList func(call int) []container.Summary
}

func (c *steppedClient) ContainerList(ctx context.Context, options client.ContainerListOptions) ([]container.Summary, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.mu.Unlock()
	return c.onList(call), nil
}

// A container replacement fires several Docker events, and each one resets the
// update timer. If an update that listed containers while the old one was
// stopped and the new one not yet started finishes after a later update, its
// older config must not be the last one pushed.
func TestUpdate_OverlappingUpdatesPushLatestState(t *testing.T) {
	previousAutosave := CaddyfileAutosavePath
	CaddyfileAutosavePath = filepath.Join(t.TempDir(), "Caddyfile.autosave")
	t.Cleanup(func() { CaddyfileAutosavePath = previousAutosave })

	app := container.Summary{
		ID: "app",
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{
				"web": {IPAddress: netip.MustParseAddr("10.0.0.2"), NetworkID: "web-id"},
			},
		},
		Labels: map[string]string{
			"caddy":               "app.example.com",
			"caddy.reverse_proxy": "{{upstreams 80}}",
		},
	}

	firstListEntered := make(chan struct{})
	releaseFirstList := make(chan struct{})
	dockerClient := &steppedClient{
		ClientMock: &docker.ClientMock{
			NetworksData: []network.Summary{{Network: network.Network{ID: "web-id", Name: "web"}}},
		},
		onList: func(call int) []container.Summary {
			if call == 1 {
				// The old container is gone and the new one is not running yet.
				close(firstListEntered)
				<-releaseFirstList
				return nil
			}
			return []container.Summary{app}
		},
	}

	options := &config.Options{
		Mode:            config.Server,
		LabelPrefix:     "caddy",
		IngressNetworks: []string{"web"},
		PollingInterval: time.Hour,
	}

	var pushMu sync.Mutex
	var pushes []string
	loader := &DockerLoader{
		options:         options,
		dockerClients:   []docker.Client{dockerClient},
		generator:       generator.CreateGenerator([]docker.Client{dockerClient}, docker.CreateUtils(), options),
		skipEvents:      make([]atomic.Bool, 1),
		serversUpdating: utils.NewStringBoolCMap(),
		pushConfig: func(server string, postBody []byte) error {
			pushMu.Lock()
			defer pushMu.Unlock()
			pushes = append(pushes, string(postBody))
			return nil
		},
	}
	// Like Start, so that an update the loader asks for runs.
	loader.timer = time.AfterFunc(time.Hour, func() { loader.update() })
	t.Cleanup(func() { loader.timer.Stop() })

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		loader.update()
	}()
	<-firstListEntered

	// A later event fires while the first update is still listing containers.
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		loader.update()
	}()
	// Without serialization the second update completes here. With it, the
	// second update waits for the first, so give up waiting after a moment.
	select {
	case <-secondDone:
	case <-time.After(200 * time.Millisecond):
	}

	close(releaseFirstList)
	<-firstDone
	<-secondDone

	assert.Eventually(t, func() bool {
		pushMu.Lock()
		defer pushMu.Unlock()
		return len(pushes) > 0 && strings.Contains(pushes[len(pushes)-1], "app.example.com")
	}, 5*time.Second, time.Millisecond, "last pushed config must include the running container's site")
}

// A server that takes long to accept a config must not hold up later updates:
// they skip it while its push is in flight, and it gets the latest version on
// the next update after that.
func TestUpdate_SlowPushDoesNotBlockLaterUpdates(t *testing.T) {
	previousAutosave := CaddyfileAutosavePath
	CaddyfileAutosavePath = filepath.Join(t.TempDir(), "Caddyfile.autosave")
	t.Cleanup(func() { CaddyfileAutosavePath = previousAutosave })

	site := func(host string) container.Summary {
		return container.Summary{
			ID: host,
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"web": {IPAddress: netip.MustParseAddr("10.0.0.2"), NetworkID: "web-id"},
				},
			},
			Labels: map[string]string{
				"caddy":               host,
				"caddy.reverse_proxy": "{{upstreams 80}}",
			},
		}
	}
	dockerClient := &steppedClient{
		ClientMock: &docker.ClientMock{
			NetworksData: []network.Summary{{Network: network.Network{ID: "web-id", Name: "web"}}},
		},
		onList: func(call int) []container.Summary {
			if call == 1 {
				return []container.Summary{site("one.example.com")}
			}
			return []container.Summary{site("two.example.com")}
		},
	}
	options := &config.Options{
		Mode:            config.Server,
		LabelPrefix:     "caddy",
		IngressNetworks: []string{"web"},
		PollingInterval: time.Hour,
	}

	firstPushEntered := make(chan struct{})
	releaseFirstPush := make(chan struct{})
	var pushMu sync.Mutex
	var pushes []string
	loader := &DockerLoader{
		options:         options,
		dockerClients:   []docker.Client{dockerClient},
		generator:       generator.CreateGenerator([]docker.Client{dockerClient}, docker.CreateUtils(), options),
		timer:           time.NewTimer(time.Hour),
		skipEvents:      make([]atomic.Bool, 1),
		serversUpdating: utils.NewStringBoolCMap(),
		pushConfig: func(server string, postBody []byte) error {
			pushMu.Lock()
			first := len(pushes) == 0
			pushes = append(pushes, string(postBody))
			pushMu.Unlock()
			if first {
				close(firstPushEntered)
				<-releaseFirstPush
			}
			return nil
		},
	}
	t.Cleanup(func() { loader.timer.Stop() })

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		loader.update()
	}()
	<-firstPushEntered

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		loader.update()
	}()
	select {
	case <-secondDone:
	case <-time.After(5 * time.Second):
		close(releaseFirstPush)
		t.Fatal("an update waited for another update's push")
	}

	close(releaseFirstPush)
	<-firstDone

	// The second update skipped the busy server; the next one catches it up.
	loader.update()

	pushMu.Lock()
	defer pushMu.Unlock()
	require.Len(t, pushes, 2)
	assert.Contains(t, pushes[0], "one.example.com")
	assert.Contains(t, pushes[1], "two.example.com")
}

// A config generated while a server is busy is not sent by that update, so the
// loader asks for another one instead of waiting for the next poll.
func TestUpdateServer_UpdatesAgainWhenConfigChangedWhileSending(t *testing.T) {
	updated := make(chan struct{}, 1)
	loader := &DockerLoader{
		options:         &config.Options{},
		lastJSONConfig:  []byte(`{}`),
		serversUpdating: utils.NewStringBoolCMap(),
		timer:           time.AfterFunc(time.Hour, func() { updated <- struct{}{} }),
	}
	t.Cleanup(func() { loader.timer.Stop() })
	loader.pushConfig = func(string, []byte) error {
		loader.updateMutex.Lock()
		defer loader.updateMutex.Unlock()
		loader.lastJSONConfig = []byte(`{"apps":{}}`)
		return nil
	}

	var wg sync.WaitGroup
	wg.Add(1)
	loader.updateServer(&wg, localServer)

	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("no update was scheduled for the newer config")
	}
}
