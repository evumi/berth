package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/client"
)

// webTrustFlag and websecureTrustFlag are the Traefik CLI flags that make the node's own
// Traefik believe the X-Forwarded-For / X-Real-IP it gets from a trusted peer (WAF.md "Visitor
// IP and Cloudflare"): forwardedHeaders.trustedIPs is static Traefik configuration and only
// takes effect on a restart, which is why changing it means recreating the container.
const (
	webTrustFlag       = "--entrypoints.web.forwardedHeaders.trustedIPs="
	websecureTrustFlag = "--entrypoints.websecure.forwardedHeaders.trustedIPs="
	// installConfigLabel marks the base single-node Traefik that scripts/install.sh starts
	// directly (never through ingressSetup/ConfigureIngress, so it never carries ingressOwner).
	installConfigLabel = "berth.install.config"
	// trustDebounceDefault coalesces a burst of route pushes (each one re-evaluates the
	// policy) into a single Traefik restart.
	trustDebounceDefault = 5 * time.Second
)

// traefikTrustArgs returns args with any previous trust flags removed and, when trusted is
// non-empty, the current ones appended. Pure: used both to build a fresh container's command
// line (ingress.go configureLocked) and to rewrite a running one's (recreateTraefikTrust).
func traefikTrustArgs(args []string, trusted []string) []string {
	out := make([]string, 0, len(args)+2)
	for _, a := range args {
		if strings.HasPrefix(a, webTrustFlag) || strings.HasPrefix(a, websecureTrustFlag) {
			continue
		}
		out = append(out, a)
	}
	if len(trusted) == 0 {
		return out
	}
	csv := strings.Join(trusted, ",")
	return append(out, webTrustFlag+csv, websecureTrustFlag+csv)
}

func (p *ingressSetup) logger() *slog.Logger {
	if p.cfg.Logger != nil {
		return p.cfg.Logger
	}
	return slog.Default()
}

// updateTrustedProxies re-evaluates the client-IP policy carried by a routes push (see
// deriveTrustedProxies/clientIPFromRoutes in trustedproxies.go) and keeps the persisted file and
// this node's Traefik in step with it. Called from dispatch.go's PanelMessage_Routes case with
// d.routeMu held, so it is never entered concurrently with itself; it is re-evaluated on every
// push, so one that undoes a change (or repeats the current one) is a correctly-detected no-op.
func (p *ingressSetup) updateTrustedProxies(trusted []string) {
	if p == nil {
		return
	}
	changed, err := writeTrustedProxiesFile(p.cfg.DataDir, trusted)
	if err != nil {
		p.logger().Warn("traefik trust: could not persist trusted proxies", "err", err)
		return
	}
	if !changed || p.cli == nil {
		return
	}
	p.scheduleTrustRestart(trusted)
}

// scheduleTrustRestart debounces: a burst of route pushes each reset the timer, so only the
// last one in the burst actually restarts Traefik.
func (p *ingressSetup) scheduleTrustRestart(trusted []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.trustPending = trusted
	if p.trustTimer != nil {
		p.trustTimer.Stop()
	}
	delay := p.trustDebounce
	if delay <= 0 {
		delay = trustDebounceDefault
	}
	p.trustTimer = time.AfterFunc(delay, p.fireTrustRestart)
}

// fireTrustRestart runs after the debounce delay. It holds mu for the whole Traefik mutation,
// the same lock configureLocked/reset/close take, so it can never race the promotion flow's own
// container create/remove. During an uncommitted promotion window (p.lease != nil: prepared but
// not yet committed, or a probe awaiting commit) it only updates the file and skips the restart:
// the promotion's own next container creation (configureLocked) reads the file fresh and bakes
// the flags in, so acting here too would just be a redundant restart racing that same window.
func (p *ingressSetup) fireTrustRestart() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.lease != nil {
		return
	}
	trusted := p.trustPending
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.recreateTraefikTrustLocked(ctx, trusted); err != nil {
		p.logger().Warn("traefik trust: could not restart Traefik with the updated trusted proxies", "err", err)
	}
}

// recreateTraefikTrustLocked recreates the node's berth-traefik container with the same Image,
// Cmd (trust flags added/replaced/removed), Mounts, HostConfig and labels. mu must already be
// held (see fireTrustRestart). It is deliberately conservative: anything that does not look like
// a Traefik this agent (or scripts/install.sh) owns is left alone.
func (p *ingressSetup) recreateTraefikTrustLocked(ctx context.Context, trusted []string) error {
	if p.cli == nil {
		return nil
	}
	existing, err := p.cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			// Not an ingress node (or not promoted yet): the file is all that matters here.
			return nil
		}
		return fmt.Errorf("inspect %s: %w", ingressContainer, err)
	}
	c := existing.Container
	if c.Config == nil || !sameImage(c.Config.Image, core.TraefikImage) {
		p.logger().Warn("traefik trust: container is not the pinned Traefik image; leaving it alone", "name", ingressContainer)
		return nil
	}
	labels := c.Config.Labels
	_, installed := labels[installConfigLabel]
	if !installed && labels[ingressOwner] != p.node {
		p.logger().Warn("traefik trust: container is not labeled as ours; leaving it alone", "name", ingressContainer)
		return nil
	}
	newCmd := traefikTrustArgs(c.Config.Cmd, trusted)
	if slices.Equal(newCmd, c.Config.Cmd) {
		return nil // already applied (e.g. install.sh was re-run with the same file)
	}
	cfgCopy := *c.Config
	cfgCopy.Cmd = newCmd
	if _, err := p.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("remove %s: %w", ingressContainer, err)
	}
	created, err := p.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: ingressContainer, Config: &cfgCopy, HostConfig: c.HostConfig})
	if err != nil {
		return fmt.Errorf("recreate %s: %w", ingressContainer, err)
	}
	if _, err := p.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start recreated %s: %w", ingressContainer, err)
	}
	return nil
}

// sameImage reports whether a container's image reference is the pinned one. The engines
// spell it differently: Docker reports the name the container was created with, Podman the
// full one ("docker.io/library/traefik..." for "traefik..."), without the tag when the
// reference carries a digest. So the repository must match and, digest-pinned, the digest;
// a reference that only shares the tag is another image.
func sameImage(got, pinned string) bool {
	if got == pinned {
		return true
	}
	g, err := reference.ParseNormalizedNamed(got)
	if err != nil {
		return false
	}
	p, err := reference.ParseNormalizedNamed(pinned)
	if err != nil || g.Name() != p.Name() {
		return false
	}
	gd, gok := g.(reference.Digested)
	pd, pok := p.(reference.Digested)
	if gok && pok {
		return gd.Digest() == pd.Digest()
	}
	return g.String() == p.String()
}

// ---------- Optional debounced Traefik v3 OTLP edge tracing flags ----------

const (
	traefikTracingOTLPFlag     = "--tracing.otlp=true"
	traefikTracingHTTPFlag     = "--tracing.otlp.http=true"
	traefikTracingEndpointFlag = "--tracing.otlp.http.endpoint="
	traefikTracingRespHdrFlag  = "--tracing.capturedResponseHeaders=X-Berth-Id"
	tracingEndpointFile        = "traefik-otel-endpoint"
)

func normalizeTracingEndpoint(endpoint string) string {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		return ""
	}
	if !strings.HasSuffix(ep, "/v1/traces") {
		ep = strings.TrimRight(ep, "/") + "/v1/traces"
	}
	return ep
}

// writeTracingEndpointFile persists endpoint to <dataDir>/traefik-otel-endpoint atomically
// and only when content changes; an empty endpoint removes the file.
func writeTracingEndpointFile(dataDir, endpoint string) (changed bool, err error) {
	if dataDir == "" {
		return true, nil
	}
	path := filepath.Join(dataDir, tracingEndpointFile)
	ep := normalizeTracingEndpoint(endpoint)
	var want []byte
	if ep != "" {
		want = []byte(ep + "\n")
	}
	cur, readErr := os.ReadFile(path)
	switch {
	case readErr == nil:
		if bytes.Equal(cur, want) {
			return false, nil
		}
	case os.IsNotExist(readErr):
		if len(want) == 0 {
			return false, nil
		}
	default:
		return false, readErr
	}
	if len(want) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		return true, nil
	}
	if err := atomicfile.Write(path, want, 0644); err != nil {
		return false, err
	}
	return true, nil
}

// readTracingEndpointFile reads back what writeTracingEndpointFile persisted ("" when absent).
func readTracingEndpointFile(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dataDir, tracingEndpointFile))
	if err != nil {
		return ""
	}
	return normalizeTracingEndpoint(string(b))
}

// traefikTracingArgs returns args with any previous Traefik v3 OTLP tracing flags removed
// and, when otlpEndpoint is non-empty, the current OTLP/HTTP tracing endpoint flags appended.
func traefikTracingArgs(args []string, otlpEndpoint string) []string {
	out := make([]string, 0, len(args)+3)
	for _, a := range args {
		if a == traefikTracingOTLPFlag || a == traefikTracingHTTPFlag || a == traefikTracingRespHdrFlag ||
			strings.HasPrefix(a, "--tracing.otlp=") ||
			strings.HasPrefix(a, "--tracing.otlp.http=") ||
			strings.HasPrefix(a, "--tracing.capturedResponseHeaders=") ||
			strings.HasPrefix(a, traefikTracingEndpointFlag) {
			continue
		}
		out = append(out, a)
	}
	ep := normalizeTracingEndpoint(otlpEndpoint)
	if ep == "" {
		return out
	}
	return append(out, traefikTracingOTLPFlag, traefikTracingHTTPFlag, traefikTracingEndpointFlag+ep, traefikTracingRespHdrFlag)
}

// updateTracingEndpoint persists and debounces Traefik v3 OTLP tracing flag updates on the
// node's ingress container whenever edge_routes transitions between empty and non-empty.
func (p *ingressSetup) updateTracingEndpoint(endpoint string) {
	if p == nil {
		return
	}
	ep := normalizeTracingEndpoint(endpoint)
	changed, err := writeTracingEndpointFile(p.cfg.DataDir, ep)
	if err != nil {
		p.logger().Warn("traefik tracing: could not persist OTLP endpoint", "err", err)
		return
	}
	if p.cli == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if !changed && p.tracingSet && p.tracingPending == ep && p.tracingApplied == ep {
		return
	}
	p.tracingSet = true
	p.tracingPending = ep
	if p.tracingTimer != nil {
		p.tracingTimer.Stop()
	}
	delay := p.trustDebounce
	if delay <= 0 {
		delay = trustDebounceDefault
	}
	p.tracingTimer = time.AfterFunc(delay, p.fireTracingRestart)
}

func (p *ingressSetup) fireTracingRestart() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.lease != nil {
		return
	}
	ep := p.tracingPending
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.recreateTraefikTracingLocked(ctx, ep); err != nil {
		p.logger().Warn("traefik tracing: could not restart Traefik with updated OTLP endpoint", "err", err)
		return
	}
	p.tracingApplied = ep
}

func (p *ingressSetup) recreateTraefikTracingLocked(ctx context.Context, otlpEndpoint string) error {
	if p.cli == nil {
		return nil
	}
	existing, err := p.cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("inspect %s: %w", ingressContainer, err)
	}
	c := existing.Container
	if c.Config == nil || !sameImage(c.Config.Image, core.TraefikImage) {
		return nil
	}
	labels := c.Config.Labels
	_, installed := labels[installConfigLabel]
	if !installed && labels[ingressOwner] != p.node {
		return nil
	}
	newCmd := traefikTracingArgs(c.Config.Cmd, otlpEndpoint)
	if slices.Equal(newCmd, c.Config.Cmd) {
		return nil
	}
	cfgCopy := *c.Config
	cfgCopy.Cmd = newCmd
	if _, err := p.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("remove %s: %w", ingressContainer, err)
	}
	created, err := p.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: ingressContainer, Config: &cfgCopy, HostConfig: c.HostConfig})
	if err != nil {
		return fmt.Errorf("recreate %s: %w", ingressContainer, err)
	}
	if _, err := p.cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start recreated %s: %w", ingressContainer, err)
	}
	return nil
}
