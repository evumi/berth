package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/stops"
)

// Ingress recovery. The engine's restart policy does not always bring Traefik back: a Docker
// daemon that died uncleanly (SIGKILL, OOM) stops the containers it finds still running when it
// comes back, and records that as a manual stop, which "unless-stopped" honours. Every site of
// the node then stays down, so the agent starts its own Traefik again when it starts and each
// time it is connected to the engine again.
//
// A Traefik that an operator stopped stays down until something starts it or replaces it: the
// agent watches its events, tells such a stop from the engine's (package stops) and records it
// on disk. A stop the agent did not see cannot be told apart and is undone, because an ingress
// that stays down by mistake is worse. What Berth takes away on purpose is not there to be
// started: an upgrade replaces the container under p.mu, undoing a promotion removes it (reset),
// and draining a node does not touch it.

// ingressStopsFile records an operator's stop of Traefik, in the agent's data directory.
const ingressStopsFile = "ingress-stopped.json"

// Variables so tests can shorten them.
var (
	ingressStartTimeout  = 30 * time.Second
	ingressStartRetry    = time.Second // first retry delay, doubled each time
	ingressStartRetryMax = time.Minute
	ingressWatchRetry    = time.Second // first delay before connecting to the engine again
	ingressWatchRetryMax = 5 * time.Second
)

// startRecovery looks after the node's Traefik until ctx ends. It is called once, before the
// agent takes commands.
func (p *ingressSetup) startRecovery(ctx context.Context) {
	if p == nil || p.cli == nil {
		return
	}
	first, most := ingressWatchRetry, ingressWatchRetryMax
	go func() {
		for delay := first; ; delay = min(delay*2, most) {
			began := time.Now()
			err := p.watchTraefik(ctx)
			if ctx.Err() != nil {
				return
			}
			if time.Since(began) > time.Minute {
				delay = first
			}
			p.logger().Debug("ingress recovery: container engine lost", "err", err, "retry_in", delay)
			if !sleepCtx(ctx, delay) {
				return
			}
		}
	}()
}

// watchTraefik starts a stopped Traefik and follows its events until the engine goes away.
func (p *ingressSetup) watchTraefik(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	started := make(chan struct{})
	defer func() { cancel(); <-started }()
	// Without p.mu: an engine that starts or hangs can take any time to answer, and route pushes
	// need the lock.
	res, opened := stops.Subscribe(ctx, p.cli, p.cfg.Engine.EngineKind(), client.Filters{}.Add("container", ingressContainer))
	p.mu.Lock()
	p.watched = opened
	p.mu.Unlock()
	first, most := ingressStartRetry, ingressStartRetryMax
	go func() {
		defer close(started)
		// A start can fail for a while (a port still in use) and the ingress is down meanwhile,
		// so this does not give up.
		for delay := first; p.startStoppedTraefik(ctx); delay = min(delay*2, most) {
			if !sleepCtx(ctx, delay) {
				return
			}
		}
	}()
	probe := p.engineProbe
	if probe == nil {
		probe = stops.EngineProbe(p.cfg.Engine)
	}
	return stops.Forward(ctx, res, probe, func(m events.Message) {
		if m.Actor.Attributes["name"] != ingressContainer {
			return // the filter also matches prefixes
		}
		switch m.Action {
		case events.ActionStart:
			p.stops.Started(m.Actor.ID)
		case events.ActionStop: // the agent itself only ever removes Traefik
			p.stops.Stopped(m.Actor.ID, stops.EventTime(m))
			p.logger().Info("Traefik was stopped by hand; it stays down until it is started again", "name", ingressContainer)
		}
	})
}

// startStoppedTraefik starts the node's Traefik container if it exists, should run and does
// not. retry: the engine did not answer or the start failed, so a later attempt can succeed.
func (p *ingressSetup) startStoppedTraefik(ctx context.Context) (retry bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// During a probe the lease puts the private container back (expire).
	if p.closed || p.lease != nil || ctx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, ingressStartTimeout)
	defer cancel()
	in, err := p.cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		p.stops.Keep(func(string) bool { return false })
		return false
	}
	if err != nil {
		p.logger().Debug("ingress recovery: could not inspect container", "name", ingressContainer, "err", err)
		return true
	}
	c := in.Container
	p.stops.Keep(func(id string) bool { return id == c.ID })
	if c.State != nil && p.stops.Marked(c.ID) && !p.stops.Held(c.ID, stops.ParseTime(c.State.StartedAt)) {
		p.stops.Started(c.ID) // started while the agent was away
	}
	if !p.shouldRun(c) || !stoppedState(c.State) {
		return false
	}
	if stops.OnStream(p.watched, stops.ParseTime(c.State.FinishedAt)) {
		return false // it stopped while watched: watchTraefik finds out who did it
	}
	held, err := p.stoppedByOperator(ctx, c)
	if err != nil {
		p.logger().Debug("ingress recovery: could not read who stopped Traefik", "name", ingressContainer, "err", err)
		return true
	}
	if held {
		p.logger().Info("ingress recovery: Traefik was stopped by hand; leaving it down", "name", ingressContainer)
		return false
	}
	if _, err := p.cli.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
		p.logger().Warn("ingress recovery: could not start the stopped Traefik", "name", ingressContainer, "err", err)
		return true
	}
	p.logger().Warn("ingress recovery: started Traefik, which the container engine had left stopped",
		"name", ingressContainer, "exit_code", c.State.ExitCode, "finished_at", c.State.FinishedAt)
	return false
}

// stoppedByOperator reports whether the stopped Traefik c is to stay down.
func (p *ingressSetup) stoppedByOperator(ctx context.Context, c container.InspectResponse) (bool, error) {
	if !stoppedState(c.State) {
		return false, nil
	}
	if p.stops.Held(c.ID, stops.ParseTime(c.State.StartedAt)) {
		return true, nil
	}
	if p.cfg.Engine.EngineKind() != engine.Podman {
		return false, nil
	}
	lp := engine.NewLibpod(p.cfg.Engine.Host())
	if lp == nil {
		return false, nil
	}
	lc, err := lp.Inspect(ctx, c.ID)
	return lc.State.StoppedByUser, err
}

// startReplacement starts the container id made to replace old with other arguments. An
// operator's stop of old carries over: the replacement is left ready but not started.
func (p *ingressSetup) startReplacement(ctx context.Context, held bool, id string) error {
	if held {
		p.stops.Hold(id, time.Now())
		return nil
	}
	if _, err := p.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start recreated %s: %w", ingressContainer, err)
	}
	return nil
}

// shouldRun reports whether c is this node's own Traefik and meant to run all the time.
func (p *ingressSetup) shouldRun(c container.InspectResponse) bool {
	if c.Config == nil || c.HostConfig == nil {
		return false
	}
	switch c.HostConfig.RestartPolicy.Name {
	case container.RestartPolicyUnlessStopped, container.RestartPolicyAlways:
	default:
		return false // a probe, which ends by itself, or an operator's choice
	}
	labels := c.Config.Labels
	if owner := labels[ingressOwner]; owner != "" {
		return owner == p.node && ingressPrepared(p.cfg.DataDir)
	}
	// Made by an installer, which labels it without the node: the node's role decides.
	return p.ingressNode && (labels[installConfigLabel] != "" || labels["berth.system"] == "traefik")
}

// stoppedState reports a container that a start brings up: exited, or created and never started.
func stoppedState(s *container.State) bool {
	return s != nil && !s.Running && !s.Paused && !s.Restarting && !s.Dead && s.Status != container.StateRemoving
}
