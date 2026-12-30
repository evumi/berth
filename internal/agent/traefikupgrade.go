package agent

import (
	"context"
	"errors"
	"fmt"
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
	traefikUpgradeTimeout     = 5 * time.Minute
	traefikUpgradeSwapTimeout = 30 * time.Second
)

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

// reconcileTraefikImage upgrades a running Berth-managed berth-traefik container from a previous
// Berth-pinned image to core.TraefikImage. Pulling happens without holding p.mu so an offline or
// slow registry neither blocks agent startup nor disrupts the running ingress; the swap runs
// under p.mu and rolls back to the previous image if the new container fails to create or start.
func (p *ingressSetup) reconcileTraefikImage(ctx context.Context) {
	if p == nil || p.cli == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, traefikUpgradeTimeout)
	defer cancel()

	existing, err := p.cli.ContainerInspect(rctx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil {
		if !errdefs.IsNotFound(err) {
			p.logger().Warn("traefik upgrade: could not inspect container", "name", ingressContainer, "err", err)
		}
		return
	}
	if !isUpgradableTraefikContainer(existing.Container, p.node) {
		return
	}
	if err := p.ensureTraefikImage(rctx); err != nil {
		p.logger().Warn("traefik upgrade: could not pull pinned Traefik image; keeping running container",
			"name", ingressContainer, "current", existing.Container.Config.Image, "target", core.TraefikImage, "err", err)
		return
	}
	if err := p.swapTraefikImage(ctx); err != nil {
		p.logger().Warn("traefik upgrade: could not replace container", "name", ingressContainer, "err", err)
	}
}

func (p *ingressSetup) swapTraefikImage(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.lease != nil || ctx.Err() != nil {
		return nil
	}
	// Once the old container is removed, finish the swap (or roll back) even if the agent begins
	// shutting down: ingressSetup.close waits on p.mu before closing the container engine client.
	swapCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), traefikUpgradeSwapTimeout)
	defer cancel()

	existing, err := p.cli.ContainerInspect(swapCtx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("inspect %s: %w", ingressContainer, err)
	}
	c := existing.Container
	if !isUpgradableTraefikContainer(c, p.node) {
		return nil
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

	if _, err := p.cli.ContainerRemove(swapCtx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("remove %s: %w", ingressContainer, err)
	}

	restore := func(cause error) error {
		restored, rerr := p.cli.ContainerCreate(swapCtx, client.ContainerCreateOptions{Name: ingressContainer, Config: &origCfg, HostConfig: c.HostConfig})
		if rerr != nil {
			return fmt.Errorf("%w (rollback create failed: %v)", cause, rerr)
		}
		if _, serr := p.cli.ContainerStart(swapCtx, restored.ID, client.ContainerStartOptions{}); serr != nil {
			return fmt.Errorf("%w (rollback start failed: %v)", cause, serr)
		}
		return fmt.Errorf("%w (rolled back to %s)", cause, origCfg.Image)
	}

	created, err := p.cli.ContainerCreate(swapCtx, client.ContainerCreateOptions{Name: ingressContainer, Config: &newCfg, HostConfig: c.HostConfig})
	if err != nil {
		return restore(fmt.Errorf("create %s on %s: %w", ingressContainer, newCfg.Image, err))
	}
	if _, err := p.cli.ContainerStart(swapCtx, created.ID, client.ContainerStartOptions{}); err != nil {
		_, _ = p.cli.ContainerRemove(swapCtx, created.ID, client.ContainerRemoveOptions{Force: true})
		return restore(fmt.Errorf("start %s on %s: %w", ingressContainer, newCfg.Image, err))
	}
	if p.cfg.DataDir != "" && p.tracingSet {
		p.tracingApplied = appliedTracing
	}
	p.setHTTP3(slices.Contains(newCfg.Cmd, http3Flag))
	p.logger().Info("traefik upgrade: recreated container on pinned image",
		"name", ingressContainer, "from", origCfg.Image, "to", newCfg.Image)
	return nil
}
