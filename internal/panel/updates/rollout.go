package updates

import (
	"context"
	"errors"
	"fmt"
	maps0 "maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/maintenance"
	"github.com/evumi/berth/internal/selfupdate"
)

// routeRetryPause separates the route confirmations of an updated ingress node.
var routeRetryPause = 5 * time.Second

// After a panel upgrade the agents reconnect on their own backoff, often well after the new
// panel is healthy: keep looking for lagging agents this long, every agentSweep.
var (
	postUpgradeAgentWindow = 10 * time.Minute
	agentSweep             = 5 * time.Second
)

// plan orders an agent rollout: workers in batches of size, then every ingress node alone, so
// at most one ingress is restarting at any time and traffic keeps flowing through the others.
func plan(nodes []core.Node, size int) [][]core.Node {
	var workers, ingress []core.Node
	for _, n := range nodes {
		if n.Ingress {
			ingress = append(ingress, n)
		} else {
			workers = append(workers, n)
		}
	}
	byName := func(a, b core.Node) int { return strings.Compare(a.Name+a.ID, b.Name+b.ID) }
	slices.SortFunc(workers, byName)
	slices.SortFunc(ingress, byName)
	var out [][]core.Node
	for i := 0; i < len(workers); i += size {
		out = append(out, workers[i:min(i+size, len(workers))])
	}
	for _, n := range ingress {
		out = append(out, []core.Node{n})
	}
	return out
}

// StartAgents rolls the agents of nodeIDs (every lagging online node that can update itself
// when empty) to the panel's version in the background.
func (m *Manager) StartAgents(ctx context.Context, nodeIDs []string, actor string) error {
	target := m.cfg.Version
	if !selfupdate.IsRelease(target) {
		return conflict("a development build does not roll agents")
	}
	nodes, err := m.d.Nodes.ListNodes(ctx)
	if err != nil {
		return err
	}
	byID := map[string]core.Node{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	// Backfill berth-builder-linux-* if this panel self-updated from a pre-split release
	// (e.g. v0.3.0) whose extractor did not unpack builder binaries from the archive.
	if err := m.ensureBuilderBinaries(ctx); err != nil {
		m.cfg.Log.Warn("update: backfill berth-builder binaries before agent rollout", "err", err)
	}
	m.mu.Lock()
	caps := make(map[string]nodeCap, len(m.caps))
	maps0.Copy(caps, m.caps)
	rolling := make(map[string]bool, len(m.rolling))
	for k := range m.rolling {
		rolling[k] = true
	}
	m.mu.Unlock()
	// A node already in the running rollout is on its way (it may be offline mid-restart):
	// asking for it again is not an error.
	var pick []core.Node
	if len(nodeIDs) > 0 {
		for _, id := range nodeIDs {
			n, ok := byID[id]
			switch {
			case !ok:
				return invalid("node_ids", "unknown node "+id)
			case rolling[id]:
				continue
			case !m.d.Agents.Connected(id):
				return invalid("node_ids", "node "+n.Name+" is offline")
			case !caps[id].selfUpdate:
				return invalid("node_ids", "the agent on "+n.Name+" is too old to update itself; upgrade it by hand")
			}
			if n.Version != target || (m.builderSum(caps[id].arch) != "" && caps[id].builderVersion != target) {
				pick = append(pick, n)
			}
		}
	} else {
		for _, n := range nodes {
			needUpdate := n.Version != target || (m.builderSum(caps[n.ID].arch) != "" && caps[n.ID].builderVersion != target)
			if needUpdate && !rolling[n.ID] && m.d.Agents.Connected(n.ID) && caps[n.ID].selfUpdate {
				pick = append(pick, n)
			}
		}
	}
	sums := map[string]string{}
	for _, n := range pick {
		a := caps[n.ID].arch
		if _, done := sums[a]; done {
			continue
		}
		s, err := m.agentSum(a)
		if err != nil {
			return invalid("", err.Error())
		}
		sums[a] = s
	}
	m.mu.Lock()
	if len(pick) == 0 {
		m.mu.Unlock()
		return nil
	}
	if m.busy {
		m.mu.Unlock()
		return conflict("an upgrade or agent rollout is already running")
	}
	if m.release, err = m.d.Maintenance.Acquire(maintenance.Agents); err != nil {
		m.mu.Unlock()
		return conflict(err.Error())
	}
	m.busy = true
	m.up = UpgradeStatus{State: StepAgents, Target: target, StartedAt: m.now(), Agents: AgentsStatus{Total: len(pick)}}
	for _, n := range pick {
		delete(m.nodeState, n.ID)
		delete(m.nodeErr, n.ID)
		m.rolling[n.ID] = true
	}
	runCtx := m.ctx
	m.mu.Unlock()
	names := make([]string, len(pick))
	for i, n := range pick {
		names[i] = n.ID
	}
	m.d.Audit(ctx, actor, "update.agents_started", "agents", map[string]any{"version": target, "nodes": names, "automatic": actor == ""})
	go m.runRollout(runCtx, target, plan(pick, m.cfg.BatchSize), caps, sums)
	return nil
}

// catchUpAgents rolls every lagging agent that can update itself to the panel's version as it
// connects, until deadline or until none is left to wait for. Each node is tried once: one that
// fails keeps its failed state for the admin instead of being retried in a loop.
func (m *Manager) catchUpAgents(ctx context.Context, deadline time.Time) {
	target := m.cfg.Version
	if !selfupdate.IsRelease(target) {
		return
	}
	tried := map[string]bool{}
	for {
		if err := m.ensureBuilderBinaries(ctx); err != nil {
			m.cfg.Log.Warn("update: waiting to backfill berth-builder binaries before agent catch-up", "err", err)
			if time.Now().After(deadline) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(agentSweep):
			}
			continue
		}
		nodes, err := m.d.Nodes.ListNodes(ctx)
		if err != nil {
			m.cfg.Log.Warn("update: list nodes", "err", err)
		}
		m.mu.Lock()
		caps := make(map[string]nodeCap, len(m.caps))
		maps0.Copy(caps, m.caps)
		m.mu.Unlock()
		var ready []string
		waiting := false
		for _, n := range nodes {
			cp, known := caps[n.ID]
			needsBuilder := known && cp.builderVersion != target && m.builderSum(cp.arch) != ""
			switch {
			case (n.Version == target && !needsBuilder) || tried[n.ID] || (known && !cp.selfUpdate):
			case !known || !m.d.Agents.Connected(n.ID):
				waiting = true // not back yet
			default:
				ready = append(ready, n.ID)
			}
		}
		if len(ready) > 0 {
			switch err := m.StartAgents(ctx, ready, ""); {
			case err == nil:
				for _, id := range ready {
					tried[id] = true
				}
			case errors.Is(err, core.ErrConflict):
				waiting = true // a rollout is running; the next sweep picks up the rest
			default:
				m.cfg.Log.Warn("update: agent rollout after the panel upgrade", "nodes", ready, "err", err)
				for _, id := range ready {
					tried[id] = true // e.g. no agent binary: retrying cannot help
				}
			}
		}
		if !waiting || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(agentSweep):
		}
	}
}

func (m *Manager) agentSum(arch string) (string, error) {
	if arch != "amd64" && arch != "arm64" {
		return "", fmt.Errorf("unsupported agent architecture %q", arch)
	}
	if m.cfg.AgentBinDir == "" {
		return "", errors.New("the panel serves no agent binaries (--agent-binaries)")
	}
	p := filepath.Join(m.cfg.AgentBinDir, AgentBinary(arch))
	if _, err := os.Stat(p); err != nil {
		return "", fmt.Errorf("no agent binary for %s in %s", arch, m.cfg.AgentBinDir)
	}
	return selfupdate.FileSHA256(p)
}

func (m *Manager) runRollout(ctx context.Context, target string, batches [][]core.Node, caps map[string]nodeCap, sums map[string]string) {
	var failed error
	for _, batch := range batches {
		var wg sync.WaitGroup
		errs := make([]error, len(batch))
		for i, n := range batch {
			m.mu.Lock()
			m.nodeState[n.ID] = NodeUpdating
			m.up.Agents.Node = n.Name
			m.mu.Unlock()
			wg.Go(func() {
				errs[i] = m.updateNode(ctx, n, target, caps[n.ID].arch, sums[caps[n.ID].arch])
			})
		}
		wg.Wait()
		m.mu.Lock()
		for i, n := range batch {
			if errs[i] != nil {
				m.nodeState[n.ID], m.nodeErr[n.ID] = NodeFailed, errs[i].Error()
				m.up.Agents.Failed++
				if failed == nil {
					failed = fmt.Errorf("%s: %w", n.Name, errs[i])
				}
			} else {
				delete(m.nodeState, n.ID)
				m.up.Agents.Done++
			}
		}
		m.mu.Unlock()
		if failed != nil {
			break // stop at the first failure; the rest keep their version
		}
	}
	m.mu.Lock()
	m.busy = false
	m.release()
	clear(m.rolling)
	m.up.Agents.Node = ""
	m.up.FinishedAt = m.now()
	if failed != nil {
		m.up.State, m.up.Error = StepFailed, "agent rollout stopped: "+failed.Error()
	} else {
		m.up.State = StepDone
	}
	m.mu.Unlock()
	if failed != nil {
		m.cfg.Log.Error("update: agent rollout stopped", "err", failed)
		m.d.Audit(ctx, "", "update.agents_failed", "agents", map[string]any{"version": target, "error": failed.Error()})
	} else {
		m.cfg.Log.Info("update: agents updated", "version", target)
	}
}

func (m *Manager) builderSum(arch string) string {
	if (arch != "amd64" && arch != "arm64") || m.cfg.AgentBinDir == "" {
		return ""
	}
	p := filepath.Join(m.cfg.AgentBinDir, BuilderBinary(arch))
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	sum, err := selfupdate.FileSHA256(p)
	if err != nil {
		return ""
	}
	return sum
}

// ensureBuilderBinaries heals AgentBinDir when a panel self-updated from a pre-split release
// (such as v0.3.0) whose tarball extractor did not unpack agent-binaries/berth-builder-linux-*.
// It fetches only signed release assets verified against SHA256SUMS.minisig, and is a no-op
// once both architectures are present or when the current version's release does not ship them.
func (m *Manager) ensureBuilderBinaries(ctx context.Context) error {
	if !selfupdate.IsRelease(m.cfg.Version) || m.cfg.AgentBinDir == "" || m.client == nil {
		return nil
	}
	missing := func() []string {
		var out []string
		for _, a := range Archs {
			if _, err := os.Stat(filepath.Join(m.cfg.AgentBinDir, BuilderBinary(a))); err != nil {
				out = append(out, a)
			}
		}
		return out
	}
	if len(missing()) == 0 {
		return nil
	}

	m.builderSyncMu.Lock()
	defer m.builderSyncMu.Unlock()
	need := missing()
	if len(need) == 0 {
		return nil
	}

	rel, err := m.client.Release(ctx, m.cfg.Version)
	if err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	sumsAsset, hasSums := rel.Assets[SumsAsset]
	sigAsset, hasSig := rel.Assets[SigAsset]
	if !hasSums || !hasSig {
		return nil
	}
	var toFetch []string
	for _, a := range need {
		if _, ok := rel.Assets[BuilderBinary(a)]; ok {
			toFetch = append(toFetch, a)
		}
	}
	if len(toFetch) == 0 {
		return nil
	}

	var sumsBuf, sigBuf strings.Builder
	if err := m.client.Download(ctx, sumsAsset, &sumsBuf, maxSums); err != nil {
		return fmt.Errorf("download %s: %w", SumsAsset, err)
	}
	if err := m.client.Download(ctx, sigAsset, &sigBuf, maxSums); err != nil {
		return fmt.Errorf("download %s: %w", SigAsset, err)
	}
	if err := VerifyReleaseSignature(m.cfg.PublicKey, rel.Tag, []byte(sumsBuf.String()), []byte(sigBuf.String())); err != nil {
		return fmt.Errorf("verify %s signature: %w", rel.Tag, err)
	}
	list, err := ParseSums([]byte(sumsBuf.String()))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.cfg.AgentBinDir, 0o755); err != nil {
		return err
	}
	for _, a := range toFetch {
		name := BuilderBinary(a)
		wantSum := list[name]
		if wantSum == "" {
			return fmt.Errorf("SHA256SUMS has no entry for %s", name)
		}
		tmp, err := os.CreateTemp(m.cfg.AgentBinDir, "."+name+".tmp-*")
		if err != nil {
			return err
		}
		tmpPath := tmp.Name()
		dlErr := m.client.Download(ctx, rel.Assets[name], tmp, maxBinary)
		if cerr := tmp.Close(); dlErr == nil {
			dlErr = cerr
		}
		if dlErr != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("download %s: %w", name, dlErr)
		}
		gotSum, err := selfupdate.FileSHA256(tmpPath)
		if err != nil || !strings.EqualFold(gotSum, wantSum) {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("checksum mismatch for %s", name)
		}
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		if err := os.Rename(tmpPath, filepath.Join(m.cfg.AgentBinDir, name)); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		m.cfg.Log.Info("update: backfilled berth-builder binary from signed release", "version", m.cfg.Version, "arch", a)
	}
	return nil
}

func (m *Manager) nodeBuilderVersion(nodeID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.caps[nodeID].builderVersion
}

// updateNode sends UpdateAgent, waits until the node is back on the target version and, for an
// ingress node, until its Traefik confirms the routes again. When upgrading a pre-split agent
// that ignored builder_url, a second non-restarting UpdateAgent installs berth-builder right
// after reconnection.
func (m *Manager) updateNode(ctx context.Context, n core.Node, target, arch, sum string) error {
	base := strings.TrimRight(m.cfg.PanelURL(), "/") + "/downloads/"
	agentURL := base + AgentBinary(arch)
	bSum := m.builderSum(arch)
	var bURL string
	if bSum != "" {
		bURL = base + BuilderBinary(arch)
	}
	sendUpdate := func() error {
		sctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		res, err := m.d.Agents.Send(sctx, n.ID, &agentpb.PanelMessage{
			RequestId: ids.New("req_"),
			Cmd: &agentpb.PanelMessage_UpdateAgent{UpdateAgent: &agentpb.UpdateAgent{
				Version:       target,
				Sha256:        sum,
				Url:           agentURL,
				BuilderSha256: bSum,
				BuilderUrl:    bURL,
			}},
		})
		cancel()
		if err != nil {
			return err
		}
		if !res.GetOk() {
			if strings.Contains(res.GetError(), "unknown command") || strings.Contains(res.GetError(), "unsupported command") {
				return errors.New("the agent is too old to update itself; upgrade it by hand")
			}
			return errors.New(res.GetError())
		}
		return nil
	}

	// Builder-only sync on a node already running the target agent version: no restart occurs.
	if n.Version == target {
		if err := sendUpdate(); err != nil {
			return err
		}
		if bSum != "" {
			m.mu.Lock()
			c := m.caps[n.ID]
			c.builderVersion = target
			m.caps[n.ID] = c
			m.mu.Unlock()
		}
		return nil
	}

	if err := sendUpdate(); err != nil {
		return err
	}
	deadline := time.Now().Add(m.cfg.ReconnectTimeout)
	for {
		if v, ok := m.nodeVersion(ctx, n.ID); ok && v == target && m.d.Agents.Connected(n.ID) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("did not reconnect on %s within %s", target, m.cfg.ReconnectTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	// Pre-split agents ignore builder_url during the first swap; install berth-builder now
	// that the new split agent has reconnected (no second restart required).
	if bSum != "" && m.nodeBuilderVersion(n.ID) != target {
		if err := sendUpdate(); err != nil {
			return fmt.Errorf("install berth-builder after agent upgrade: %w", err)
		}
		m.mu.Lock()
		c := m.caps[n.ID]
		c.builderVersion = target
		m.caps[n.ID] = c
		m.mu.Unlock()
	}
	if !n.Ingress || m.d.Routes == nil {
		return nil
	}
	var last error
	for range 4 {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		last = m.d.Routes.RefreshNode(rctx, n.ID)
		cancel()
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(routeRetryPause):
		}
	}
	return fmt.Errorf("routes not confirmed after the update: %w", last)
}

func (m *Manager) nodeVersion(ctx context.Context, id string) (string, bool) {
	nodes, err := m.d.Nodes.ListNodes(ctx)
	if err != nil {
		return "", false
	}
	for _, n := range nodes {
		if n.ID == id {
			return n.Version, true
		}
	}
	return "", false
}
