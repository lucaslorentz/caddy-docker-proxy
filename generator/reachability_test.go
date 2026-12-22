package generator

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/config"
	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func hostWithSite(site string, upstream string) *docker.ClientMock {
	dockerClient := createBasicDockerClientMock()
	dockerClient.ContainersData = []container.Summary{
		{
			NetworkSettings: &container.NetworkSettingsSummary{},
			Labels: map[string]string{
				fmtLabel("%s"):               site,
				fmtLabel("%s.reverse_proxy"): upstream,
			},
		},
	}
	return dockerClient
}

// generate runs one generation and returns the Caddyfile and what it logged.
func generate(g *CaddyfileGenerator) (string, string) {
	var logs bytes.Buffer
	encoderConfig := zap.NewDevelopmentEncoderConfig()
	encoderConfig.TimeKey = ""
	writer := bufio.NewWriter(&logs)
	logger := zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(encoderConfig), zapcore.AddSync(writer), zapcore.InfoLevel))
	caddyfile, _ := g.GenerateCaddyfile(logger)
	writer.Flush()
	return string(caddyfile), logs.String()
}

func TestReachability_HostDownIsSkippedAndTakenInWhenItAnswers(t *testing.T) {
	hostA := hostWithSite("a.example.com", "10.0.0.1:80")
	hostB := hostWithSite("b.example.com", "10.0.0.2:80")
	hostB.PingErr = errors.New("connection refused")

	options := &config.Options{
		LabelPrefix:   DefaultLabelPrefix,
		DockerSockets: []string{"tcp://a:2375", "tcp://b:2375"},
	}
	g := CreateGenerator([]docker.Client{hostA, hostB}, createDockerUtilsMock(), options)
	answers := make(chan struct{}, 1)
	g.OnHostAnswers(func() { answers <- struct{}{} })

	// b is down: a's site only, b's absence logged once, as a warning.
	caddyfile, logs := generate(g)
	assert.Equal(t, "a.example.com {\n\treverse_proxy 10.0.0.1:80\n}\n", caddyfile)
	assert.Equal(t, 1, strings.Count(logs, "WARN\tDocker host does not answer: skipping it until it does"))
	assert.Contains(t, logs, `"DockerSocket": "tcp://b:2375"`)
	assert.False(t, g.Reachable(1))
	assert.True(t, g.Reachable(0))

	// Still down: nothing logged again (no error per call, per update).
	caddyfile, logs = generate(g)
	assert.Equal(t, "a.example.com {\n\treverse_proxy 10.0.0.1:80\n}\n", caddyfile)
	assert.Empty(t, logs)

	// b answers a background ping, which asks for a generation: its site is back, logged once,
	// and its swarm state is checked at once.
	waitForProbe(t, g, 1)
	hostB.PingErr = nil
	generate(g)
	<-answers
	caddyfile, logs = generate(g)
	assert.Equal(t, "a.example.com {\n\treverse_proxy 10.0.0.1:80\n}\n"+
		"b.example.com {\n\treverse_proxy 10.0.0.2:80\n}\n", caddyfile)
	assert.Contains(t, logs, "INFO\tDocker host answers again\t{\"DockerSocket\": \"tcp://b:2375\"}")
	assert.Contains(t, logs, swarmIsAvailableLog)
	assert.True(t, g.Reachable(1))

	// b goes away again: logged once more.
	waitForProbe(t, g, 1)
	hostB.PingErr = errors.New("connection refused")
	_, logs = generate(g)
	assert.Equal(t, 1, strings.Count(logs, "Docker host does not answer"))
}

func TestReachability_AllHostsAnsweringLogsNothing(t *testing.T) {
	hostA := hostWithSite("a.example.com", "10.0.0.1:80")
	g := CreateGenerator([]docker.Client{hostA}, createDockerUtilsMock(), &config.Options{LabelPrefix: DefaultLabelPrefix})
	_, logs := generate(g)
	assert.Equal(t, commonLogs, logs)
	assert.True(t, g.Reachable(0))
}

func TestReachability_BeforeTheFirstCheck(t *testing.T) {
	g := CreateGenerator([]docker.Client{createBasicDockerClientMock()}, createDockerUtilsMock(), &config.Options{})
	assert.True(t, g.Reachable(0), "used until a check finds it down")
	assert.False(t, g.Answering(0), "not known to answer until checked")
	generate(g)
	assert.True(t, g.Answering(0))
}

// waitForProbe waits for the background ping of host i to end, if one is under way.
func waitForProbe(t *testing.T, g *CaddyfileGenerator, i int) {
	assert.Eventually(t, func() bool { return !g.probing[i].Load() }, 5*time.Second, time.Millisecond)
}

func TestReachability_HostDownIsNotWaitedFor(t *testing.T) {
	hostA := hostWithSite("a.example.com", "10.0.0.1:80")
	hostB := hostWithSite("b.example.com", "10.0.0.2:80")
	hostB.PingErr = errors.New("i/o timeout")

	options := &config.Options{
		LabelPrefix:   DefaultLabelPrefix,
		DockerSockets: []string{"tcp://a:2375", "tcp://b:2375"},
	}
	g := CreateGenerator([]docker.Client{hostA, hostB}, createDockerUtilsMock(), options)
	answers := make(chan struct{}, 1)
	g.OnHostAnswers(func() { answers <- struct{}{} })
	generate(g)
	waitForProbe(t, g, 1)

	// b is powered off now: its pings hang until released. Generations do not wait for them,
	// and start one at a time.
	release := make(chan error)
	started := make(chan struct{}, 3)
	hostB.PingFunc = func(ctx context.Context) error {
		started <- struct{}{}
		return <-release
	}
	for range 3 {
		start := time.Now()
		caddyfile, logs := generate(g)
		assert.Less(t, time.Since(start), time.Second)
		assert.Equal(t, "a.example.com {\n\treverse_proxy 10.0.0.1:80\n}\n", caddyfile)
		assert.Empty(t, logs)
	}
	<-started // the background ping runs on its own: wait for it to begin
	assert.Equal(t, int32(2), hostB.PingCalls.Load(), "the first check, then one background ping")

	// b answers: a generation is asked for, and takes it in.
	release <- nil
	<-answers
	hostB.PingFunc = nil
	hostB.PingErr = nil
	caddyfile, logs := generate(g)
	assert.Contains(t, caddyfile, "b.example.com")
	assert.Contains(t, logs, "Docker host answers again")
}

func TestReachability_CheckedAheadIsNotPingedAgain(t *testing.T) {
	host := hostWithSite("a.example.com", "10.0.0.1:80")
	options := &config.Options{LabelPrefix: DefaultLabelPrefix, DockerSockets: []string{"tcp://a:2375"}}
	g := CreateGenerator([]docker.Client{host}, createDockerUtilsMock(), options)

	errs := g.CheckReachability(zap.NewNop())
	assert.Equal(t, []error{nil}, errs)
	assert.Equal(t, int32(1), host.PingCalls.Load())

	// The first generation uses that check; the next one pings.
	caddyfile, _ := generate(g)
	assert.Contains(t, caddyfile, "a.example.com")
	assert.Equal(t, int32(1), host.PingCalls.Load())
	generate(g)
	assert.Equal(t, int32(2), host.PingCalls.Load())
}
