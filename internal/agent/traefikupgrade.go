package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	traefikUpgradeTimeout = 5 * time.Minute
	// traefikUpgradeHold bounds how long after agent start a route confirmation waits for the
	// swap (see awaitTraefikUpgrade): below the panel's 30 s budget for one confirmation.
	traefikUpgradeHold = 20 * time.Second
	// traefikUpgradeRetryMax caps the backoff between attempts that failed before the swap.
	traefikUpgradeRetryMax = time.Hour
)

// Variables so tests can shorten them.
var (
	traefikUpgradeSwapTimeout = 30 * time.Second       // for the swap, and again for a rollback
	traefikUpgradeRetry       = time.Minute            // first retry delay, doubled each time
	traefikHealthWait         = 15 * time.Second       // longest wait for the new Traefik's API
	traefikHealthSettle       = 3 * time.Second        // how long it must stay up when the API cannot tell
	traefikHealthPoll         = 250 * time.Millisecond // between two looks
)

// traefikUpgrade is the state of the attempt made at agent start.
type traefikUpgrade struct {
	done     chan struct{} // closed when the first attempt is over
	deadline time.Time     // route confirmations stop waiting for it
	swapped  bool          // the container was replaced (or rolled back); set before done closes
}

func traefikImageRef(kind engine.Kind) string {
	if kind == engine.Podman && !strings.Contains(core.TraefikImage, "/") {
		return "docker.io/library/" + core.TraefikImage
	}
	return core.TraefikImage
}

// isPreviousTraefikImage reports whether img is one of Berth's earlier digest-pinned Traefik
// images (exact repository and digest). Unpinned tags and foreign images return false.
func isPreviousTraefikImage(img string) bool {
	for _, prev := range core.PreviousTraefikImages {
		if sameImage(img, prev) {
			return true
		}
	}
	return false
}

// isBerthTraefikImage reports whether img is the pinned Traefik image or an earlier one.
func isBerthTraefikImage(img string) bool {
	return sameImage(img, core.TraefikImage) || isPreviousTraefikImage(img)
}

// isUpgradableTraefikContainer reports whether c is a running Berth-managed berth-traefik
// container on an older Berth-pinned image that can be replaced in place.
func isUpgradableTraefikContainer(c container.InspectResponse, nodeID string) bool {
	if c.State == nil || !c.State.Running || c.Config == nil {
		return false
	}
	if sameImage(c.Config.Image, core.TraefikImage) || !isPreviousTraefikImage(c.Config.Image) {
		return false
	}
	labels := c.Config.Labels
	if labels[ingressOwner+".mode"] == "probe" {
		return false
	}
	if labels[installConfigLabel] != "" {
		return true
	}
	if owner := labels[ingressOwner]; owner != "" {
		return owner == nodeID
	}
	// Multi-node ingress installs (internal/panel/install/install.sh.tmpl) set berth.system=traefik
	// without berth.install.config or berth.ingress-upgrade; requiring an exact previous Berth
	// digest above ensures foreign containers are never adopted.
	return labels["berth.system"] == "traefik"
}

// ensureTraefikImage ensures the pinned Traefik image is present locally before any running
// Traefik container is removed.
func (p *ingressSetup) ensureTraefikImage(ctx context.Context) error {
	ref := traefikImageRef(p.cfg.Engine.EngineKind())
	if _, err := p.cli.ImageInspect(ctx, ref); err == nil {
		return nil
	}
	pull, err := p.cli.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		return errors.New("cannot download pinned Traefik image")
	}
	defer pull.Close()
	if err := pull.Wait(ctx); err != nil {
		return errors.New("Traefik image download failed")
	}
	return nil
}

// startTraefikUpgrade runs reconcileTraefikImage in the background and retries, with backoff,
// an attempt that failed before it touched the container. It is called once, before the agent
// takes commands.
func (p *ingressSetup) startTraefikUpgrade(ctx context.Context) {
	if p == nil || p.cli == nil {
		return
	}
	u := &traefikUpgrade{done: make(chan struct{}), deadline: time.Now().Add(traefikUpgradeHold)}
	p.upgrade = u
	delay := traefikUpgradeRetry
	go func() {
		// Only a running container is upgraded; startRecovery retries a start that fails here.
		p.startStoppedTraefik(ctx)
		swapped, retry := p.reconcileTraefikImage(ctx)
		u.swapped = swapped
		close(u.done)
		for ; retry; delay = min(delay*2, traefikUpgradeRetryMax) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			_, retry = p.reconcileTraefikImage(ctx)
		}
	}()
}

// upgradePending reports whether the attempt of agent start is still running and may still hold
// route confirmations.
func (p *ingressSetup) upgradePending() bool {
	if p == nil || p.upgrade == nil || !time.Now().Before(p.upgrade.deadline) {
		return false
	}
	select {
	case <-p.upgrade.done:
		return false
	default:
		return true
	}
}

// awaitTraefikUpgrade waits for an attempt that was pending before a route confirmation and
// reports whether the container was replaced, so the routes must be confirmed again.
// The panel updates the next ingress node once this one confirms its routes: without the wait
// the old Traefik would confirm them and several nodes could replace theirs at once. A slow
// registry stops holding confirmations at the deadline.
func (p *ingressSetup) awaitTraefikUpgrade(ctx context.Context) bool {
	u := p.upgrade
	t := time.NewTimer(time.Until(u.deadline))
	defer t.Stop()
	select {
	case <-u.done:
		return u.swapped
	case <-t.C:
	case <-ctx.Done():
	}
	return false
}

// reconcileTraefikImage upgrades a running Berth-managed berth-traefik container from a previous
// Berth-pinned image to core.TraefikImage. Pulling happens without holding p.mu so an offline or
// slow registry neither blocks agent startup nor disrupts the running ingress; the swap runs
// under p.mu and rolls back to the previous image if the new container does not come up.
// swapped: the container was replaced or rolled back. retry: nothing was touched and a later
// attempt can succeed; a rollback is not retried, each attempt interrupts the ingress.
func (p *ingressSetup) reconcileTraefikImage(ctx context.Context) (swapped, retry bool) {
	if p == nil || p.cli == nil {
		return false, false
	}
	rctx, cancel := context.WithTimeout(ctx, traefikUpgradeTimeout)
	defer cancel()

	existing, err := p.cli.ContainerInspect(rctx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil {
		if !errdefs.IsNotFound(err) {
			p.logger().Warn("traefik upgrade: could not inspect container", "name", ingressContainer, "err", err)
			return false, true
		}
		return false, false
	}
	if !isUpgradableTraefikContainer(existing.Container, p.node) {
		return false, false
	}
	if err := p.ensureTraefikImage(rctx); err != nil {
		p.logger().Warn("traefik upgrade: could not pull pinned Traefik image; keeping running container",
			"name", ingressContainer, "current", existing.Container.Config.Image, "target", core.TraefikImage, "err", err)
		return false, true
	}
	swapped, err = p.swapTraefikImage(ctx)
	if err != nil {
		p.logger().Error("traefik upgrade: could not replace container", "name", ingressContainer, "err", err)
	}
	return swapped, err != nil && !swapped
}

// swapTraefikImage replaces the container. swapped is true once the old one was removed,
// whatever came after.
func (p *ingressSetup) swapTraefikImage(ctx context.Context) (swapped bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.lease != nil || ctx.Err() != nil {
		return false, nil
	}
	// Once the old container is removed, finish the swap (or roll back) even if the agent begins
	// shutting down: ingressSetup.close waits on p.mu before closing the container engine client.
	swapCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), traefikUpgradeSwapTimeout)
	defer cancel()

	existing, err := p.cli.ContainerInspect(swapCtx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect %s: %w", ingressContainer, err)
	}
	c := existing.Container
	if !isUpgradableTraefikContainer(c, p.node) {
		return false, nil
	}

	origCfg := *c.Config
	newCfg := *c.Config
	newCfg.Image = traefikImageRef(p.cfg.Engine.EngineKind())
	// Drop OCI metadata inherited from the old image so the recreated container takes the new
	// image's labels (e.g. org.opencontainers.image.version) and default entrypoint.
	if len(c.Config.Labels) > 0 {
		labels := make(map[string]string, len(c.Config.Labels))
		for k, v := range c.Config.Labels {
			if strings.HasPrefix(k, "org.opencontainers.image.") {
				continue
			}
			labels[k] = v
		}
		newCfg.Labels = labels
	}
	if slices.Equal(newCfg.Entrypoint, []string{"/entrypoint.sh"}) {
		newCfg.Entrypoint = nil
	}
	// Apply persisted trusted-proxies and OTLP tracing files that could not be applied while the
	// container was still on the previous image.
	var appliedTracing string
	if p.cfg.DataDir != "" {
		newCfg.Cmd = traefikTrustArgs(newCfg.Cmd, readTrustedProxiesFile(p.cfg.DataDir))
		appliedTracing = readTracingEndpointFile(p.cfg.DataDir)
		newCfg.Cmd = traefikTracingArgs(newCfg.Cmd, appliedTracing)
	}

	// Only a Traefik API that answers now can later prove the new one up.
	apiUp := p.traefikAPIUp(swapCtx)
	if _, err := p.cli.ContainerRemove(swapCtx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return false, fmt.Errorf("remove %s: %w", ingressContainer, err)
	}

	restore := func(cause error) error {
		// Its own budget: the failure may be swapCtx running out.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), traefikUpgradeSwapTimeout)
		defer cancel()
		// By name: a create whose answer was lost still holds it.
		if _, rerr := p.cli.ContainerRemove(rctx, ingressContainer, client.ContainerRemoveOptions{Force: true}); rerr != nil && !errdefs.IsNotFound(rerr) {
			return fmt.Errorf("%w (rollback remove failed: %v)", cause, rerr)
		}
		restored, rerr := p.cli.ContainerCreate(rctx, client.ContainerCreateOptions{Name: ingressContainer, Config: &origCfg, HostConfig: c.HostConfig})
		if rerr != nil {
			return fmt.Errorf("%w (rollback create failed: %v)", cause, rerr)
		}
		if _, serr := p.cli.ContainerStart(rctx, restored.ID, client.ContainerStartOptions{}); serr != nil {
			return fmt.Errorf("%w (rollback start failed: %v)", cause, serr)
		}
		return fmt.Errorf("%w (rolled back to %s)", cause, origCfg.Image)
	}

	created, err := p.cli.ContainerCreate(swapCtx, client.ContainerCreateOptions{Name: ingressContainer, Config: &newCfg, HostConfig: c.HostConfig})
	if err != nil {
		return true, restore(fmt.Errorf("create %s on %s: %w", ingressContainer, newCfg.Image, err))
	}
	if _, err := p.cli.ContainerStart(swapCtx, created.ID, client.ContainerStartOptions{}); err != nil {
		return true, restore(fmt.Errorf("start %s on %s: %w", ingressContainer, newCfg.Image, err))
	}
	if err := p.traefikStaysUp(swapCtx, created.ID, apiUp); err != nil {
		return true, restore(fmt.Errorf("%s on %s did not come up: %w", ingressContainer, newCfg.Image, err))
	}
	if p.cfg.DataDir != "" && p.tracingSet {
		p.tracingApplied = appliedTracing
	}
	p.setHTTP3(slices.Contains(newCfg.Cmd, http3Flag))
	p.logger().Info("traefik upgrade: recreated container on pinned image",
		"name", ingressContainer, "from", origCfg.Image, "to", newCfg.Image)
	return true, nil
}

// traefikStaysUp watches a just started Traefik: the engine reports a start as soon as the
// process exists, and one that refuses its configuration or cannot bind a port exits right
// after. With wantAPI it must also answer on its API, else stay up for traefikHealthSettle.
func (p *ingressSetup) traefikStaysUp(ctx context.Context, id string, wantAPI bool) error {
	start := time.Now()
	for {
		in, err := p.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return fmt.Errorf("inspect: %w", err)
		}
		c := in.Container
		if c.State == nil || !c.State.Running || c.State.Restarting || c.RestartCount > 0 {
			code := 0
			if c.State != nil {
				code = c.State.ExitCode
			}
			return fmt.Errorf("it exited after start (exit code %d)", code)
		}
		up := time.Since(start)
		if wantAPI {
			if p.traefikAPIUp(ctx) {
				return nil
			}
			if up >= traefikHealthWait {
				return errors.New("its API does not answer")
			}
		} else if up >= traefikHealthSettle {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(traefikHealthPoll):
		}
	}
}

// traefikAPIUp reports whether Traefik answers on its loopback API.
func (p *ingressSetup) traefikAPIUp(ctx context.Context) bool {
	if p.cfg.TraefikAPI == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.cfg.TraefikAPI, "/")+"/api/version", nil)
	if err != nil {
		return false
	}
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return res.StatusCode == http.StatusOK
}
