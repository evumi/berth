package memstore

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

// scaleTables are the autoscale and release-control tables (sqlite/scale.go), created on first use.
type scaleTables struct {
	events    map[string][]core.ScaleEvent         // service id -> events in insertion order
	policies  map[string]*core.ReleasePolicy       // org|project ("" = org default)
	approvals map[string][]core.DeploymentApproval // deployment id -> decisions in insertion order
}

func (t *scaleTables) init() {
	if t.events == nil {
		t.events = map[string][]core.ScaleEvent{}
		t.policies = map[string]*core.ReleasePolicy{}
		t.approvals = map[string][]core.DeploymentApproval{}
	}
}

// dropService is the ON DELETE CASCADE of scale_events.
func (t *scaleTables) dropService(id string) { delete(t.events, id) }

func (o *orgStore) SetServiceReplicas(ctx context.Context, serviceID string, replicas int) error {
	defer o.lock()()
	sv, ok := o.s.services[serviceID]
	if !ok || sv.OrgID != o.org {
		return notFound("service", serviceID)
	}
	sv.Replicas = replicas
	return nil
}

func (o *orgStore) ReassignInstances(ctx context.Context, instanceIDs []string, deploymentID string) error {
	defer o.lock()()
	d, ok := o.s.deployments[deploymentID]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", deploymentID)
	}
	// Validate everything first so a failure changes nothing.
	for _, id := range instanceIDs {
		i, ok := o.s.instances[id]
		if !ok || i.OrgID != o.org {
			return notFound("instance", id)
		}
		if i.ServiceID != d.ServiceID || i.EnvironmentID != d.EnvironmentID {
			return fmt.Errorf("instance %s belongs to another service or environment: %w", id, core.ErrConflict)
		}
	}
	for _, id := range instanceIDs {
		o.s.instances[id].DeploymentID = deploymentID
	}
	return nil
}

func (o *orgStore) AddScaleEvent(ctx context.Context, e *core.ScaleEvent) error {
	defer o.lock()()
	if e.ID == "" {
		e.ID = ids.New("scl")
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	e.OrgID = o.org
	sv, ok := o.s.services[e.ServiceID]
	if !ok || sv.OrgID != o.org {
		return notFound("service", e.ServiceID)
	}
	if env, ok := o.s.envs[e.EnvironmentID]; !ok || env.OrgID != o.org || env.ProjectID != sv.ProjectID {
		return notFound("environment", e.EnvironmentID)
	}
	t := &o.s.scale
	t.init()
	for _, l := range t.events {
		for _, x := range l {
			if x.ID == e.ID {
				return fmt.Errorf("scale event %s: %w", e.ID, core.ErrConflict)
			}
		}
	}
	t.events[e.ServiceID] = append(t.events[e.ServiceID], *e)
	return nil
}

func (o *orgStore) ScaleEvents(ctx context.Context, serviceID string, limit int) ([]core.ScaleEvent, error) {
	defer o.lock()()
	if limit <= 0 {
		limit = 50
	}
	out := []core.ScaleEvent{}
	l := o.s.scale.events[serviceID]
	for i := len(l) - 1; i >= 0; i-- { // newest insertion first, so ties on At match rowid DESC
		if l[i].OrgID == o.org {
			out = append(out, l[i])
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].At.After(out[b].At) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (y *system) AutoscaledServices(ctx context.Context) ([]core.Service, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Service
	for _, sv := range s.services {
		if sv.Autoscale != nil && !sv.Deleting && !sv.Paused {
			out = append(out, *cpService(sv))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].OrgID != out[b].OrgID {
			return out[a].OrgID < out[b].OrgID
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

func (y *system) ScaleToZeroServices(ctx context.Context) ([]core.Service, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Service
	for _, sv := range s.services {
		if (sv.ScaleToZero != nil || sv.Sleeping) && !sv.Deleting && !sv.Paused {
			out = append(out, *cpService(sv))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].OrgID != out[b].OrgID {
			return out[a].OrgID < out[b].OrgID
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

func (y *system) PruneScaleEvents(ctx context.Context, before time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, l := range s.scale.events {
		kept := l[:0:0]
		for _, e := range l {
			if !e.At.Before(before) {
				kept = append(kept, e)
			}
		}
		s.scale.events[id] = kept
	}
	return nil
}

// ---------- release controls ----------

func (o *orgStore) ReleasePolicy(ctx context.Context, projectID string) (*core.ReleasePolicy, error) {
	defer o.lock()()
	p, ok := o.s.scale.policies[o.org+"|"+projectID]
	if !ok {
		return nil, notFound("release policy", projectID)
	}
	c := *p
	c.Freezes = append([]core.FreezeWindow(nil), p.Freezes...)
	c.DeployerRoles = append([]core.Role(nil), p.DeployerRoles...)
	c.ApproverRoles = append([]core.Role(nil), p.ApproverRoles...)
	c.OrgID, c.ProjectID = o.org, projectID
	c.Defaults()
	return &c, nil
}

func (o *orgStore) PutReleasePolicy(ctx context.Context, p *core.ReleasePolicy) error {
	defer o.lock()()
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now()
	}
	p.OrgID = o.org
	if x, ok := o.s.projects[p.ProjectID]; p.ProjectID != "" && (!ok || x.OrgID != o.org) {
		return notFound("project", p.ProjectID)
	}
	if _, ok := o.s.orgs[o.org]; p.ProjectID == "" && !ok {
		return notFound("org", o.org)
	}
	o.s.scale.init()
	c := *p
	c.Freezes = append([]core.FreezeWindow(nil), p.Freezes...)
	c.DeployerRoles = append([]core.Role(nil), p.DeployerRoles...)
	c.ApproverRoles = append([]core.Role(nil), p.ApproverRoles...)
	c.Defaults()
	o.s.scale.policies[o.org+"|"+p.ProjectID] = &c
	return nil
}

func (o *orgStore) DeleteReleasePolicy(ctx context.Context, projectID string) error {
	defer o.lock()()
	k := o.org + "|" + projectID
	if _, ok := o.s.scale.policies[k]; !ok {
		return notFound("release policy", projectID)
	}
	delete(o.s.scale.policies, k)
	return nil
}

func (o *orgStore) SetDeploymentAwaiting(ctx context.Context, id string, since time.Time) error {
	defer o.lock()()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", id)
	}
	if d.Status != core.DeployQueued {
		return fmt.Errorf("deployment %s is not queued: %w", id, core.ErrConflict)
	}
	if since.IsZero() && d.AwaitingSince.IsZero() {
		return fmt.Errorf("deployment %s is not awaiting approval: %w", id, core.ErrConflict)
	}
	d.AwaitingSince = since
	return nil
}

func (o *orgStore) RejectAwaitingDeployment(ctx context.Context, id, errMsg string, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	o.s.mu.Lock()
	d, ok := o.s.deployments[id]
	if !ok || d.OrgID != o.org {
		o.s.mu.Unlock()
		return notFound("deployment", id)
	}
	if d.Status != core.DeployQueued || d.AwaitingSince.IsZero() {
		o.s.mu.Unlock()
		return fmt.Errorf("deployment %s is not awaiting approval: %w", id, core.ErrConflict)
	}
	d.Status = core.DeployCancelled
	d.AwaitingSince = time.Time{}
	if errMsg != "" {
		d.Error = errMsg
	}
	d.FinishedAt = at
	hook := o.s.StatusHook
	o.s.mu.Unlock()
	if hook != nil {
		hook(id, core.DeployCancelled)
	}
	return nil
}

func (o *orgStore) AwaitingDeployments(ctx context.Context) ([]core.Deployment, error) {
	defer o.lock()()
	var ds []*core.Deployment
	for _, d := range o.s.deployments {
		if d.OrgID == o.org && !d.AwaitingSince.IsZero() && d.Status == core.DeployQueued {
			ds = append(ds, d)
		}
	}
	sort.Slice(ds, func(a, b int) bool {
		if !ds[a].CreatedAt.Equal(ds[b].CreatedAt) {
			return ds[a].CreatedAt.Before(ds[b].CreatedAt)
		}
		return ds[a].ID < ds[b].ID
	})
	out := make([]core.Deployment, 0, len(ds))
	for _, d := range ds {
		out = append(out, view(d))
	}
	return out, nil
}

func (y *system) AwaitingDeployments(ctx context.Context) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var ds []*core.Deployment
	for _, d := range s.deployments {
		if !d.AwaitingSince.IsZero() && d.Status == core.DeployQueued {
			ds = append(ds, d)
		}
	}
	sort.Slice(ds, func(a, b int) bool {
		if !ds[a].CreatedAt.Equal(ds[b].CreatedAt) {
			return ds[a].CreatedAt.Before(ds[b].CreatedAt)
		}
		return ds[a].ID < ds[b].ID
	})
	var out [][2]string
	for _, d := range ds {
		out = append(out, [2]string{d.OrgID, d.ID})
	}
	return out, nil
}

func (o *orgStore) AddDeploymentApproval(ctx context.Context, a *core.DeploymentApproval) error {
	defer o.lock()()
	if a.At.IsZero() {
		a.At = time.Now()
	}
	if d, ok := o.s.deployments[a.DeploymentID]; !ok || d.OrgID != o.org {
		return notFound("deployment", a.DeploymentID)
	}
	o.s.scale.init()
	for _, x := range o.s.scale.approvals[a.DeploymentID] {
		if x.UserID == a.UserID {
			return fmt.Errorf("deployment approval: %w", core.ErrConflict)
		}
	}
	o.s.scale.approvals[a.DeploymentID] = append(o.s.scale.approvals[a.DeploymentID], *a)
	return nil
}

func (o *orgStore) DeploymentApprovals(ctx context.Context, deploymentID string) ([]core.DeploymentApproval, error) {
	defer o.lock()()
	out := []core.DeploymentApproval{}
	if d, ok := o.s.deployments[deploymentID]; ok && d.OrgID == o.org {
		out = append(out, o.s.scale.approvals[deploymentID]...)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].At.Before(out[b].At) })
	return out, nil
}
