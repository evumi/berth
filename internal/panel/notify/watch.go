package notify

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Crash loops are an alert rule now (internal/panel/alerts), with recovery notices.
const certWarnDays = 14

// DeploymentFinished matches deploy.Hooks.Finished.
func (n *Notifier) DeploymentFinished(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus, msg string) {
	kind := DeploymentLive
	detail := ""
	if status == core.DeployFailed {
		kind, detail = DeploymentFailed, msg
	} else if status != core.DeployLive {
		return
	}
	n.notifyDeployment(kind, orgID, d, svc, env, detail)
}

// DeploymentProgress matches deploy.Hooks.Progress: it posts and settles the in-place
// Telegram card of a deployment (telegram.go). Other channels never see these events.
func (n *Notifier) DeploymentProgress(orgID string, d core.Deployment, svc core.Service, env core.Environment, status core.DeployStatus) {
	switch status {
	case core.DeployBuilding, core.DeployStarting:
		n.notifyDeployment(DeploymentRunning, orgID, d, svc, env, "")
	case core.DeployCancelled:
		n.notifyDeployment(DeploymentCancelled, orgID, d, svc, env, "")
	case core.DeployFailed: // restart recovery; a run's own failure comes through Finished
		n.notifyDeployment(DeploymentInterrupted, orgID, d, svc, env, "")
	}
}

func (n *Notifier) notifyDeployment(kind, orgID string, d core.Deployment, svc core.Service, env core.Environment, detail string) {
	project := ""
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if p, err := n.store.Org(orgID).Project(ctx, svc.ProjectID); err == nil {
		project = p.Name
	}
	n.Notify(Event{Kind: kind, OrgID: orgID, ProjectID: svc.ProjectID, Project: project, Service: svc.Name, ServiceID: svc.ID, Environment: env.Name,
		DeploymentID: d.ID, Detail: detail})
}

// ReleaseEvent sends a release-control or approval notification for d (api.ReleaseNotifier,
// and the orchestrator's Held hook through the wiring). detail is the override reason or actor
// summary, never anything secret.
func (n *Notifier) ReleaseEvent(orgID string, d core.Deployment, svc core.Service, env core.Environment, phase, detail string) {
	project := ""
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if p, err := n.store.Org(orgID).Project(ctx, svc.ProjectID); err == nil {
		project = p.Name
	}
	kind := ReleaseControl
	switch phase {
	case ReleaseAwaiting:
		kind = ApprovalRequested
	case ReleaseApproved:
		kind = ApprovalApproved
	case ReleaseRejected:
		kind = ApprovalRejected
	}
	link := ""
	if n.PanelURL != nil && d.ID != "" {
		if base := strings.TrimRight(strings.TrimSpace(n.PanelURL()), "/"); base != "" {
			link = base + "/o/" + orgID + "/approvals/" + d.ID
		}
	}
	n.Notify(Event{Kind: kind, OrgID: orgID, ProjectID: svc.ProjectID, Project: project, Service: svc.Name, ServiceID: svc.ID, Environment: env.Name,
		DeploymentID: d.ID, Phase: phase, Detail: detail, Link: link})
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
		days := max(int(left.Hours()/24), 0)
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

// GitTokenExpiring sends the reminder for a GitLab or Gitea connection's access token
// (gitconn.Notifier). stage is 14 or 3 (the reminder) or -1 once it has expired. The
// message names the connection and never carries the token.
func (n *Notifier) GitTokenExpiring(orgID, name, provider, host string, expiresAt time.Time, stage int) {
	// Whole days left, rounded up ("expires in 3 days" for 2.4 days), never 0 before expiry.
	days := max(int((expiresAt.Sub(n.cfg.Now())+24*time.Hour-1)/(24*time.Hour)), 1)
	e := Event{Kind: GitTokenExpiring, OrgID: orgID, Connection: name, Provider: provider, Hostname: host, Expires: expiresAt, Days: days}
	if stage < 0 {
		e.Phase, e.Days = PhaseExpired, 0
	}
	if n.PanelURL != nil {
		if base := strings.TrimRight(strings.TrimSpace(n.PanelURL()), "/"); strings.HasPrefix(base, "https://") || strings.HasPrefix(base, "http://") {
			e.Link = base + "/o/" + url.PathEscape(orgID) + "/settings/git"
		}
	}
	n.Notify(e)
}
