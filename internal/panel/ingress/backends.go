package ingress

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/routing"
)

// Backend verification. "Ingress ready" (verifyIngress: the public TLS probe reaches this
// node's catch-all and the panel relay is healthy) says the node can take traffic. It says
// nothing about any application: an instance published on 127.0.0.1 of another node is not
// reachable from here, a mesh ACL or firewall may be missing, an app may be unhealthy. So every
// hostname View would offer is verified separately: for every routed instance of its service
// the candidate node's agent dials the instance's address over the mesh (CheckHealth) and
// answers ok or why not. The results are persisted on the node row and decide which hostnames
// View lists as switchable. Panel hostnames are covered by the relay check and skipped.

// Defaults; tests shorten them.
const (
	defaultBackendTimeout = 10 * time.Second
	defaultRecheckDelay   = 5 * time.Second
	defaultCheckBudget    = 2 * time.Minute
)

type hostEntry struct {
	host, kind, orgID, serviceID, envID string
	bucket                              bool // StorageBucket domain: served by the panel's proxy
}

// hostnames lists what View shows: panel hostnames, preview wildcards and every public
// hostname with a live deployment (storage domains included).
func (m *Manager) hostnames(ctx context.Context) ([]hostEntry, error) {
	byHost := map[string]hostEntry{}
	add := func(e hostEntry) {
		e.host = strings.ToLower(strings.TrimSuffix(e.host, "."))
		if validHost(strings.TrimPrefix(e.host, "*.")) && !strings.HasSuffix(e.host, ".sslip.io") {
			byHost[e.host] = e
		}
	}
	for _, h := range m.c.PanelHosts() {
		add(hostEntry{host: h, kind: "panel"})
	}
	if m.c.BaseDomain != "" {
		orgs, err := m.c.Store.System().ListOrgs(ctx)
		if err != nil {
			return nil, err
		}
		for _, org := range orgs {
			if org.Slug != "" {
				add(hostEntry{host: "*." + org.Slug + "." + m.c.BaseDomain, kind: "preview"})
			}
		}
	}
	domains, err := m.c.Store.System().AllDomains(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range domains {
		os := m.c.Store.Org(d.OrgID)
		svc, err := os.Service(ctx, d.ServiceID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		if !d.StorageEndpoint && d.StorageBucket == "" {
			if !svc.Public || svc.Port == 0 || svc.Source.Type == core.SourceDatabase {
				continue
			}
			if _, err = os.LiveDeployment(ctx, svc.ID, d.EnvironmentID); err != nil {
				if errors.Is(err, core.ErrNotFound) {
					continue
				}
				return nil, err
			}
		}
		add(hostEntry{host: d.Hostname, kind: "service", orgID: d.OrgID, serviceID: d.ServiceID, envID: d.EnvironmentID, bucket: d.StorageBucket != ""})
		if d.Generated && !strings.HasSuffix(d.Hostname, ".sslip.io") {
			if _, parent, ok := strings.Cut(d.Hostname, "."); ok {
				add(hostEntry{host: "*." + parent, kind: "preview"})
			}
		}
	}
	out := make([]hostEntry, 0, len(byHost))
	for _, e := range byHost {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].host < out[j].host })
	return out, nil
}

// checkBackends verifies every service hostname from node n and returns the results, sorted
// by host. Only concrete service hostnames are checked and persisted: a wildcard's state is
// derived from its members at view time, panel and bucket hostnames need no backend.
func (m *Manager) checkBackends(ctx context.Context, n core.Node) ([]core.IngressHostname, error) {
	entries, err := m.hostnames(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := m.c.Store.System().ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[string]core.Node{}
	for _, x := range nodes {
		byID[x.ID] = x
	}
	now := m.now().UTC().Truncate(time.Second)
	var out []core.IngressHostname
	type job struct {
		host int
		inst int
		svc  *core.Service
		i    core.Instance
	}
	var jobs []job
	for _, e := range entries {
		if e.kind != "service" || e.bucket {
			continue
		}
		os := m.c.Store.Org(e.orgID)
		svc, err := os.Service(ctx, e.serviceID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		insts, err := os.ServiceInstances(ctx, e.serviceID, e.envID)
		if err != nil {
			return nil, err
		}
		h := core.IngressHostname{Host: e.host, CheckedAt: now, Instances: []core.IngressBackend{}}
		for _, i := range insts {
			if !routing.Routable(i) {
				continue
			}
			node := byID[i.NodeID]
			h.Instances = append(h.Instances, core.IngressBackend{OrgID: e.orgID, ServiceID: svc.ID, Service: serviceName(svc), EnvironmentID: e.envID,
				InstanceID: i.ID, NodeID: i.NodeID, NodeName: nodeName(node), Addr: i.BackendAddr})
			jobs = append(jobs, job{host: len(out), inst: len(h.Instances) - 1, svc: svc, i: i})
		}
		out = append(out, h)
	}
	cctx, cancel := context.WithTimeout(ctx, m.checkBudget)
	defer cancel()
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			b := &out[j.host].Instances[j.inst]
			m.checkBackend(cctx, n, j.svc, j.i, byID, b)
		}(j)
	}
	wg.Wait()
	for i := range out {
		out[i].State = core.HostnameState(out[i].Instances)
	}
	return out, nil
}

// httpStatusRe tells a health check that connected and got an answer (the agent's probe
// reports "http status <code>") from everything else: a dial error, a connection the backend
// closed, a timeout. The agent prefixes a failed request with "http get:" as well, so the word
// "http" alone would call a refused connection unhealthy.
var httpStatusRe = regexp.MustCompile(`(?i)\bhttp status \d{3}$`)

// checkBackend fills b with one instance's result. A loopback address of another node is not
// dialled: no node can reach it, and the fix is known.
func (m *Manager) checkBackend(ctx context.Context, n core.Node, svc *core.Service, i core.Instance, nodes map[string]core.Node, b *core.IngressBackend) {
	if i.NodeID != n.ID && core.LoopbackBackend(i.BackendAddr) {
		b.Reason = core.IngressLoopbackOnNode
		b.Detail = "published on a loopback address of node " + b.NodeName
		node, known := nodes[i.NodeID]
		var np *core.Node
		if known {
			np = &node
		}
		if deploy.NeedsMigration(i, np) {
			b.Migrate = deploy.MigrateMode(svc)
			switch b.Migrate {
			case core.MigrateRestart:
				b.Hint = fmt.Sprintf("Migrate %s: its copy is recreated on node %s with the node's mesh address. The service stops once during the restart.", b.Service, b.NodeName)
			default:
				b.Hint = fmt.Sprintf("Migrate %s: this instance is recreated on node %s with the node's mesh address while the other instances keep serving.", b.Service, b.NodeName)
			}
		} else {
			b.Hint = fmt.Sprintf("Node %s itself publishes containers on loopback (no mesh backend address). Set its --backend-ip, then migrate %s.", b.NodeName, b.Service)
		}
		return
	}
	// The budget of the whole verification ran out before this instance's turn (or during its
	// check): say so, rather than blaming the agent.
	budgetOut := func() {
		b.Reason = core.IngressAgentUnavailable
		b.Detail = "not checked: the verification ran out of time before this instance"
		b.Hint = "Re-check the backends; fewer instances or a faster mesh path finish within the budget."
	}
	if ctx.Err() != nil {
		budgetOut()
		return
	}
	timeout := m.backendTimeout
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	secs := int32(max(1, int(timeout/time.Second)/2))
	req := &agentpb.CheckHealth{
		BackendAddr: i.BackendAddr, Path: svc.Health.Path, IntervalSeconds: 1, TimeoutSeconds: secs, HealthyThreshold: 1, StartTimeoutSeconds: secs,
	}
	if i.ServiceKind() == core.ServiceGRPC {
		// The probe the instance's runtime checks use: grpc.health.v1 over h2c for gRPC.
		deploy.HealthProbe(svc, &i, req)
	}
	// An app that validates Host answers the backend address with an error: probe with the
	// hostname the ingress routes on, as the deploy's own health check does.
	deploy.WithProbeHost(cctx, m.c.Store.Org(i.OrgID), svc, i.EnvironmentID, req)
	res, err := m.c.Agents.Send(cctx, n.ID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Health{Health: req}})
	switch {
	case err != nil && ctx.Err() != nil:
		budgetOut()
	case err != nil:
		b.Reason = core.IngressAgentUnavailable
		b.Detail = clip(err.Error())
		b.Hint = fmt.Sprintf("The agent on node %s did not answer the check. Check its connection, then re-check.", nodeName(n))
	case !res.GetOk():
		m.classify(n, b, res.GetError())
	case res.GetHealth() != nil && !res.GetHealth().GetHealthy():
		m.classify(n, b, res.GetHealth().GetDetail())
	default:
		b.OK = true
	}
}

func (m *Manager) classify(n core.Node, b *core.IngressBackend, detail string) {
	b.Detail = clip(detail)
	if httpStatusRe.MatchString(detail) {
		b.Reason = core.IngressUnhealthy
		b.Hint = fmt.Sprintf("Node %s reached the instance, but its health check failed (%s). Check the service's health path and the instance's logs.", nodeName(n), b.Detail)
		return
	}
	b.Reason = core.IngressUnreachable
	b.Hint = fmt.Sprintf("Node %s could not connect to %s over the mesh. Check the mesh policy and the firewall on node %s.", nodeName(n), b.Addr, b.NodeName)
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func serviceName(svc *core.Service) string {
	if svc.Name != "" {
		return svc.Name
	}
	if svc.Slug != "" {
		return svc.Slug
	}
	return svc.ID
}

func nodeName(n core.Node) string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID
}

// recordBackends runs one verification from n and persists it. One at a time per node: a
// second caller gets core.ErrConflict.
func (m *Manager) recordBackends(ctx context.Context, n core.Node) ([]core.IngressHostname, error) {
	m.mu.Lock()
	if m.checking[n.ID] {
		m.mu.Unlock()
		return nil, core.ErrConflict
	}
	m.checking[n.ID] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.checking, n.ID)
		m.mu.Unlock()
	}()
	hosts, err := m.checkBackends(ctx, n)
	if err != nil {
		return nil, err
	}
	if err := m.c.Store.System().SetNodeIngressBackends(ctx, n.ID, hosts); err != nil {
		return nil, err
	}
	return hosts, nil
}

// Recheck verifies every hostname's backends from an active ingress node again (POST
// /nodes/{node}/ingress/recheck) and returns the updated view. core.ErrConflict while the node is
// not ready or a check is already running.
func (m *Manager) Recheck(ctx context.Context, id string) (*View, error) {
	n, err := m.c.Store.System().Node(ctx, id)
	if err != nil {
		return nil, err
	}
	if !n.Ingress || n.IngressPhase != "ready" {
		return nil, core.ErrConflict
	}
	if _, err := m.recordBackends(ctx, *n); err != nil {
		return nil, err
	}
	return m.View(ctx, id)
}

// RoutesPushed is called by the route refresher after a node confirmed a route push (a
// deployment changed instances, a domain was added): the node's backend verification is
// repeated shortly after, coalescing a burst of pushes into one check. Nodes that are not
// active ingress nodes are ignored at check time.
func (m *Manager) RoutesPushed(nodeID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	if t := m.recheckAt[nodeID]; t != nil {
		t.Reset(m.recheckDelay)
		return
	}
	m.recheckAt[nodeID] = time.AfterFunc(m.recheckDelay, func() {
		m.mu.Lock()
		delete(m.recheckAt, nodeID)
		closed := m.closed
		m.mu.Unlock()
		if closed {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), m.checkBudget+10*time.Second)
		defer cancel()
		n, err := m.c.Store.System().Node(ctx, nodeID)
		if err != nil || !n.Ingress || n.IngressPhase != "ready" {
			return
		}
		if _, err := m.recordBackends(ctx, *n); err != nil && !errors.Is(err, core.ErrConflict) {
			m.log.Warn("ingress backend re-check after a route push", "node", nodeID, "err", err)
		}
	})
}
