package caddydockerproxy

import (
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A controlled server that restarts has no configuration and can keep its
// address, so the controller must send it again.
func TestUpdateServer_SendsConfigAgainToRestartedServer(t *testing.T) {
	port := freePort(t)
	listen := "tcp/127.0.0.1:" + strconv.Itoa(port)
	previousPort := remoteAdminPort
	remoteAdminPort = strconv.Itoa(port)
	t.Cleanup(func() { remoteAdminPort = previousPort })

	start := func() {
		require.NoError(t, caddy.Run(&caddy.Config{Admin: &caddy.AdminConfig{Listen: listen}}))
	}
	start()
	t.Cleanup(func() { _ = caddy.Stop() })

	configJSON, _, err := caddyconfig.GetAdapter("caddyfile").Adapt([]byte(":0 {\n\trespond ok\n}\n"), nil)
	require.NoError(t, err)

	pushes := 0
	newController := func() *DockerLoader {
		return &DockerLoader{
			options:         &config.Options{Mode: config.Controller, AdminListen: listen},
			lastJSONConfig:  configJSON,
			lastVersion:     1,
			serversVersions: utils.NewStringInt64CMap(),
			serversUpdating: utils.NewStringBoolCMap(),
			pushConfig: func(server string, postBody []byte) error {
				pushes++
				return pushRemoteAdmin(server, postBody)
			},
		}
	}
	update := func(loader *DockerLoader) {
		var wg sync.WaitGroup
		wg.Add(1)
		loader.updateServer(&wg, "127.0.0.1")
	}

	controller := newController()
	update(controller)
	require.Equal(t, 1, pushes)

	update(controller)
	assert.Equal(t, 1, pushes, "a server that has the config gets nothing")

	update(newController())
	assert.Equal(t, 1, pushes, "nor from a controller that restarted")

	require.NoError(t, caddy.Stop())
	start()
	update(controller)
	assert.Equal(t, 2, pushes, "a restarted server gets the config again")

	controller.lastJSONConfig, _, err = caddyconfig.GetAdapter("caddyfile").Adapt([]byte(":0 {\n\trespond changed\n}\n"), nil)
	require.NoError(t, err)
	controller.lastVersion++
	update(controller)
	assert.Equal(t, 3, pushes, "a changed config is sent")

	remoteAdminPort = strconv.Itoa(freePort(t)) // nothing listens there
	update(controller)
	assert.Equal(t, 3, pushes, "nothing is sent to a server that does not answer")
}

func TestUpdateServer_SendsNothingBeforeTheFirstValidConfig(t *testing.T) {
	loader := &DockerLoader{
		options:         &config.Options{},
		serversVersions: utils.NewStringInt64CMap(),
		serversUpdating: utils.NewStringBoolCMap(),
		pushConfig: func(string, []byte) error {
			t.Fatal("nothing to send")
			return nil
		},
	}
	var wg sync.WaitGroup
	wg.Add(1)
	loader.updateServer(&wg, net.IPv4(192, 0, 2, 1).String())
}
