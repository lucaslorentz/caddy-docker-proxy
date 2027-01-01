package caddydockerproxy

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"time"

	"github.com/caddyserver/caddy/v2"
)

// pushLocal loads the config into the in-process Caddy via caddy.Load, the same
// function the admin /load handler calls. The loader runs in the same process
// as the local Caddy, so this avoids looping back through the admin API over
// HTTP - dropping the dependency on the local admin endpoint being reachable, or
// even enabled. forceReload is false so an unchanged config is a no-op, matching
// the admin /load default. The recover keeps parity with the HTTP path: the
// admin endpoint's net/http handler recovers panics during provisioning, so a
// poison config must fail the reload here instead of crashing the process.
func pushLocal(postBody []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic loading config locally: %v", r)
		}
	}()
	return caddy.Load(postBody, false)
}

// remoteAdminPort is the admin API port of controlled servers.
var remoteAdminPort = "2019"

func remoteAdminURL(server string, path string) string {
	return "http://" + net.JoinHostPort(server, remoteAdminPort) + path
}

var configCheckClient = &http.Client{Timeout: 10 * time.Second}

// configID names a config after its content, so it stays the same across
// controller restarts and replicas.
func configID(config []byte) string {
	sum := sha256.Sum256(config)
	return "docker-proxy-" + new(big.Int).SetBytes(sum[:]).Text(62)
}

// withConfigID tags a config, a non-empty JSON object, with Caddy's "@id".
func withConfigID(config []byte, id string) []byte {
	return append([]byte(`{"@id":"`+id+`",`), config[1:]...)
}

// hasRemoteConfig asks a server whether it still has the config with this id.
// It requests a small part of it, as the whole config is not needed.
func hasRemoteConfig(server string, id string) (bool, error) {
	resp, err := configCheckClient.Get(remoteAdminURL(server, "/id/"+id+"/admin/listen"))
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return false, err
	}
	return resp.StatusCode == http.StatusOK, nil
}

// pushRemoteAdmin POSTs the config to a controlled server's admin API.
func pushRemoteAdmin(server string, postBody []byte) error {
	url := remoteAdminURL(server, "/load")

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(postBody))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode != 200 {
		return fmt.Errorf("unexpected status %d: %s", resp.StatusCode, bodyBytes)
	}

	return nil
}
