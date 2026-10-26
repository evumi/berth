package notify

import (
	"context"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Crash-loop detection: more than crashLimit exits of one instance within crashWindow.
const (
	crashWindow  = 5 * time.Minute
	crashLimit   = 3
	crashQuiet   = 30 * time.Minute // at most one notice per instance in this period
	certWarnDays = 14
)

// DeploymentFinished matches deploy.Hooks.Finished.
func (n *Notifier) DeploymentFinished(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus, msg string) {
	kind := DeploymentLive
	detail := ""
	if status == core.DeployFailed {
		kind, detail = DeploymentFailed, msg
	} else if status != core.DeployLive {
		return
	}
	project := ""
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if p, err := n.store.Org(orgID).Project(ctx, svc.ProjectID); err == nil {
		project = p.Name
	}
	n.Notify(Event{Kind: kind, OrgID: orgID, Project: project, Service: svc.Name, ServiceID: svc.ID, Environment: env.Name,
		DeploymentID: d.ID, Detail: detail})
}

// ContainerEvent is wired next to the orchestrator's agentsrv OnEvent hook.
func (n *Notifier) ContainerEvent(nodeID string, ev *agentpb.ContainerEvent) {
	if ev.GetAction() != "die" && ev.GetAction() != "oom" {
		return
	}
	id := ev.GetInstanceId()
	if id == "" {
		return
	}
	now := n.cfg.Now()
	n.mu.Lock()
	recent := n.deaths[id][:0]
	for _, t := range n.deaths[id] {
		if now.Sub(t) < crashWindow {
			recent = append(recent, t)
		}
	}
	recent = append(recent, now)
	n.deaths[id] = recent
	count := len(recent)
	fire := count > crashLimit && now.Sub(n.crashSent[id]) > crashQuiet
	if fire {
		n.crashSent[id] = now
	}
	// Forget instances that have been quiet for a while so the maps stay small.
	for k, ts := range n.deaths {
		if len(ts) > 0 && now.Sub(ts[len(ts)-1]) > crashQuiet {
			delete(n.deaths, k)
		}
	}
	n.mu.Unlock()
	if !fire {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	live, err := n.store.System().AllLiveInstances(ctx)
	if err != nil {
		return
	}
	for _, i := range live {
		if i.ID != id {
			continue
		}
		os := n.store.Org(i.OrgID)
		e := Event{Kind: ContainerCrashLoop, OrgID: i.OrgID, ServiceID: i.ServiceID, Count: count}
		if svc, err := os.Service(ctx, i.ServiceID); err == nil {
			e.Service = svc.Name
			if p, err := os.Project(ctx, svc.ProjectID); err == nil {
				e.Project = p.Name
			}
		}
		if env, err := os.Environment(ctx, i.EnvironmentID); err == nil {
			e.Environment = env.Name
		}
		n.Notify(e)
		return
	}
}

// Run watches nodes and certificates until ctx ends.
func (n *Notifier) Run(ctx context.Context, nodeEvery, certEvery time.Duration) {
	if nodeEvery <= 0 {
		nodeEvery = 30 * time.Second
	}
	if certEvery <= 0 {
		certEvery = time.Hour
	}
	nt, ct := time.NewTicker(nodeEvery), time.NewTicker(certEvery)
	defer nt.Stop()
	defer ct.Stop()
	n.CheckNodes(ctx)
	n.CheckCertificates(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-nt.C:
			n.CheckNodes(ctx)
		case <-ct.C:
			n.CheckCertificates(ctx)
		}
	}
}

// CheckNodes notifies when a node goes from online to offline: the platform admins' org, and
// every org with live instances on it.
func (n *Notifier) CheckNodes(ctx context.Context) {
	sys := n.store.System()
	nodes, err := sys.ListNodes(ctx)
	if err != nil {
		return
	}
	var down []core.Node
	n.mu.Lock()
	for _, nd := range nodes {
		prev, known := n.nodeState[nd.ID]
		n.nodeState[nd.ID] = nd.Status
		if known && prev == core.NodeOnline && nd.Status == core.NodeOffline {
			down = append(down, nd)
		}
	}
	n.mu.Unlock()
	if len(down) == 0 {
		return
	}
	live, _ := sys.AllLiveInstances(ctx)
	first, _ := sys.FirstOrgID(ctx)
	for _, nd := range down {
		orgs := map[string]bool{}
		if first != "" {
			orgs[first] = true
		}
		for _, i := range live {
			if i.NodeID == nd.ID {
				orgs[i.OrgID] = true
			}
		}
		name := nd.Name
		if name == "" {
			name = nd.ID
		}
		for org := range orgs {
			n.Notify(Event{Kind: NodeOffline, OrgID: org, Node: name})
		}
	}
}

// CheckCertificates notifies orgs about certificates of their domains that expire within 14
// days, and about domains whose certificate could not be issued. Each condition is reported
// once per process (per expiry date, per error).
func (n *Notifier) CheckCertificates(ctx context.Context) {
	sys := n.store.System()
	domains, err := sys.AllDomains(ctx)
	if err != nil {
		return
	}
	certs, _ := sys.Certificates(ctx)
	now := n.cfg.Now()
	for _, d := range domains {
		if d.CertStatus == "failed" {
			k := "dom|" + d.ID + "|" + d.CertError
			if n.once(k) {
				n.Notify(Event{Kind: CertFailed, OrgID: d.OrgID, Hostname: d.Hostname, ServiceID: d.ServiceID})
			}
		}
	}
	for _, c := range certs {
		left := c.NotAfter.Sub(now)
		if c.NotAfter.IsZero() || left > certWarnDays*24*time.Hour {
			continue
		}
		days := int(left.Hours() / 24)
		if days < 0 {
			days = 0
		}
		for _, d := range domains {
			if !covers(c.Domains, d.Hostname) {
				continue
			}
			k := "crt|" + c.ID + "|" + c.NotAfter.UTC().Format(time.RFC3339) + "|" + d.OrgID + "|" + d.Hostname
			if n.once(k) {
				n.Notify(Event{Kind: CertExpiring, OrgID: d.OrgID, Hostname: d.Hostname, ServiceID: d.ServiceID, Days: days})
			}
		}
	}
}

func (n *Notifier) once(key string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.certSent[key] {
		return false
	}
	n.certSent[key] = true
	return true
}

func covers(names []string, host string) bool {
	host = strings.ToLower(host)
	for _, n := range names {
		n = strings.ToLower(n)
		if n == host {
			return true
		}
		if strings.HasPrefix(n, "*.") {
			if i := strings.IndexByte(host, '.'); i > 0 && host[i+1:] == n[2:] {
				return true
			}
		}
	}
	return false
}
