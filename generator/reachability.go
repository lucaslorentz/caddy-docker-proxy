package generator

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lucaslorentz/caddy-docker-proxy/v2/docker"
	"go.uber.org/zap"
)

// How long a Docker host has to answer the ping before each generation.
const pingTimeout = 5 * time.Second

// checkReachability pings every Docker host, all at once, before a generation. A host that does
// not answer is skipped by this generation (its labels leave the Caddyfile, as when its calls
// fail) instead of failing each call and logging each failure. Only a change is logged: a host
// that stops answering (or does not answer the first check), and one that answers again.
//
// A host already found down is not waited for: it is pinged in the background (one ping at a
// time), so no update waits up to pingTimeout for a host that is powered off. When it answers,
// the next generation checks it as usual and takes it in; OnHostAnswers asks for that one.
func (g *CaddyfileGenerator) checkReachability(logger *zap.Logger) []error {
	errs := make([]error, len(g.dockerClients))
	pinged := make([]bool, len(g.dockerClients))
	var wg sync.WaitGroup
	for i, dockerClient := range g.dockerClients {
		if g.down[i].Load() && !g.answered[i].Swap(false) {
			if g.probing[i].CompareAndSwap(false, true) {
				go g.probe(i, dockerClient)
			}
			continue
		}
		pinged[i] = true
		wg.Add(1)
		go func(i int, dockerClient docker.Client) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
			defer cancel()
			errs[i] = dockerClient.Ping(ctx)
		}(i, dockerClient)
	}
	wg.Wait()

	for i, err := range errs {
		if !pinged[i] {
			continue
		}
		up := err == nil
		wasUp := !g.down[i].Swap(!up)
		checked := g.reachabilityChecked[i].Swap(true)
		switch {
		case !up && (wasUp || !checked):
			logger.Warn("Docker host does not answer: skipping it until it does",
				zap.String("DockerSocket", g.socketName(i)), zap.Error(err))
		case up && !wasUp && checked:
			logger.Info("Docker host answers again", zap.String("DockerSocket", g.socketName(i)))
			// Its swarm state may have changed while it was away: check it now, not up to a
			// minute later.
			g.swarmRecheck = true
		}
	}
	return errs
}

// CheckReachability checks every Docker host now, as a generation does first, and returns the
// error of each one that does not answer (nil for one that answers, or that was not pinged
// because it was already found down). The next generation uses this check instead of pinging
// again.
func (g *CaddyfileGenerator) CheckReachability(logger *zap.Logger) []error {
	errs := g.checkReachability(logger)
	g.checkedAhead = true
	return errs
}

// probe pings Docker host i, found down, in the background: when it answers, the next generation
// checks it again (and onHostAnswers asks for one now).
func (g *CaddyfileGenerator) probe(i int, dockerClient docker.Client) {
	defer g.probing[i].Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	if dockerClient.Ping(ctx) != nil {
		return
	}
	g.answered[i].Store(true)
	if g.onHostAnswers != nil {
		g.onHostAnswers()
	}
}

// OnHostAnswers sets what to do when a Docker host found down answers a background ping: ask
// for a generation, which takes it in. Set it before the first generation.
func (g *CaddyfileGenerator) OnHostAnswers(f func()) {
	g.onHostAnswers = f
}

// Reachable reports whether Docker host i answered the last check (true before the first: it is
// used, as it always was, until a check finds it down).
func (g *CaddyfileGenerator) Reachable(i int) bool {
	return !g.down[i].Load()
}

// Answering reports whether Docker host i was checked and answered (false before the first
// check): for what should wait for a host to be known up, like listening to its events.
func (g *CaddyfileGenerator) Answering(i int) bool {
	return g.reachabilityChecked[i].Load() && !g.down[i].Load()
}

func (g *CaddyfileGenerator) socketName(i int) string {
	if i < len(g.options.DockerSockets) {
		return g.options.DockerSockets[i]
	}
	return fmt.Sprintf("#%d", i)
}
