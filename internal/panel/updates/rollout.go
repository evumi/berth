package updates

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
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
	m.mu.Lock()
	caps := make(map[string]nodeCap, len(m.caps))
	for k, v := range m.caps {
		caps[k] = v
	}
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
			if n.Version != target {
				pick = append(pick, n)
			}
		}
	} else {
		for _, n := range nodes {
			if n.Version != target && !rolling[n.ID] && m.d.Agents.Connected(n.ID) && caps[n.ID].selfUpdate {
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
		nodes, err := m.d.Nodes.ListNodes(ctx)
		if err != nil {
			m.cfg.Log.Warn("update: list nodes", "err", err)
		}
		m.mu.Lock()
		caps := make(map[string]nodeCap, len(m.caps))
		for k, v := range m.caps {
			caps[k] = v
		}
		m.mu.Unlock()
		var ready []string
		waiting := false
		for _, n := range nodes {
			cp, known := caps[n.ID]
			switch {
			case n.Version == target || tried[n.ID] || (known && !cp.selfUpdate):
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
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = m.updateNode(ctx, n, target, caps[n.ID].arch, sums[caps[n.ID].arch])
			}()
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

// updateNode sends UpdateAgent, waits until the node is back on the target version and, for an
// ingress node, until its Traefik confirms the routes again.
func (m *Manager) updateNode(ctx context.Context, n core.Node, target, arch, sum string) error {
	url := strings.TrimRight(m.cfg.PanelURL(), "/") + "/downloads/" + AgentBinary(arch)
	sctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	res, err := m.d.Agents.Send(sctx, n.ID, &agentpb.PanelMessage{
		RequestId: ids.New("req_"),
		Cmd:       &agentpb.PanelMessage_UpdateAgent{UpdateAgent: &agentpb.UpdateAgent{Version: target, Sha256: sum, Url: url}},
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
	if !n.Ingress || m.d.Routes == nil {
		return nil
	}
	var last error
	for i := 0; i < 4; i++ {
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
