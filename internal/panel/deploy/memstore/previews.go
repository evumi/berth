package memstore

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type p1Tables struct {
	copyKeys   map[string][]string // project id
	links      map[string]*store.PreviewLink
	deliveries map[string]delivery
	pushHeads  map[pushKey]*store.PushHead
}

type delivery struct {
	at   time.Time
	body string
	done bool
}

type pushKey struct {
	org    string
	repo   core.RepoRef
	branch string
}

func (t *p1Tables) init() {
	if t.copyKeys == nil {
		t.copyKeys, t.links, t.deliveries = map[string][]string{}, map[string]*store.PreviewLink{}, map[string]delivery{}
		t.pushHeads = map[pushKey]*store.PushHead{}
	}
}

func (o *orgStore) DeleteInstallation(ctx context.Context, installationID int64) error {
	defer o.lock()()
	for id, i := range o.s.installs {
		if i.OrgID == o.org && i.InstallationID == installationID {
			delete(o.s.installs, id)
			return nil
		}
	}
	return notFound("installation", fmt.Sprint(installationID))
}

func (o *orgStore) PreviewCopyKeys(ctx context.Context, projectID string) ([]string, error) {
	defer o.lock()()
	if p, ok := o.s.projects[projectID]; !ok || p.OrgID != o.org {
		return nil, notFound("project", projectID)
	}
	o.s.p1.init()
	return append([]string(nil), o.s.p1.copyKeys[projectID]...), nil
}

func (o *orgStore) SetPreviewCopyKeys(ctx context.Context, projectID string, keys []string) error {
	defer o.lock()()
	if p, ok := o.s.projects[projectID]; !ok || p.OrgID != o.org {
		return notFound("project", projectID)
	}
	o.s.p1.init()
	o.s.p1.copyKeys[projectID] = append([]string(nil), keys...)
	return nil
}

func (o *orgStore) PreviewLink(ctx context.Context, envID string) (*store.PreviewLink, error) {
	defer o.lock()()
	o.s.p1.init()
	if l, ok := o.s.p1.links[envID]; ok && l.OrgID == o.org {
		return cp(l), nil
	}
	return nil, notFound("preview link", envID)
}

func (o *orgStore) SetPreviewLink(ctx context.Context, l *store.PreviewLink) error {
	defer o.lock()()
	e, ok := o.s.envs[l.EnvironmentID]
	if !ok || e.OrgID != o.org {
		return notFound("environment", l.EnvironmentID)
	}
	if e.Kind != core.EnvPreview {
		return core.ErrInvalid
	}
	o.s.p1.init()
	l.OrgID = o.org
	o.s.p1.links[l.EnvironmentID] = cp(l)
	return nil
}

func (y *system) ClaimWebhookDelivery(ctx context.Context, id, body string, now, staleBefore time.Time) (bool, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.p1.init()
	for k, d := range s.p1.deliveries {
		if d.at.Before(now.Add(-24 * time.Hour)) {
			delete(s.p1.deliveries, k)
		}
	}
	var stale []string
	blocked, inProgress := false, false
	for k, d := range s.p1.deliveries {
		if k != id && (body == "" || d.body != body) {
			continue
		}
		if !d.done {
			if d.at.Before(staleBefore) {
				stale = append(stale, k)
				continue
			}
			inProgress = true
		}
		blocked = true
	}
	if inProgress {
		return false, store.ErrDeliveryInProgress
	}
	if blocked {
		return false, nil
	}
	for _, k := range stale {
		delete(s.p1.deliveries, k)
	}
	s.p1.deliveries[id] = delivery{at: now, body: body}
	return true, nil
}

func (y *system) FinishWebhookDelivery(ctx context.Context, id string, ok bool, now time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.p1.init()
	d, found := s.p1.deliveries[id]
	if !found {
		return nil
	}
	if !ok {
		if !d.done {
			delete(s.p1.deliveries, id)
		}
		return nil
	}
	d.done, d.at = true, now
	s.p1.deliveries[id] = d
	return nil
}

func (o *orgStore) PushHead(ctx context.Context, repo core.RepoRef, branch string) (*store.PushHead, error) {
	defer o.lock()()
	o.s.p1.init()
	if h, ok := o.s.p1.pushHeads[pushKey{o.org, repo, branch}]; ok {
		return cp(h), nil
	}
	return nil, notFound("push head", branch)
}

func (o *orgStore) SetPushHead(ctx context.Context, h *store.PushHead) error {
	defer o.lock()()
	o.s.p1.init()
	h.OrgID = o.org
	k := pushKey{o.org, core.RepoRef{Connection: h.ConnectionID, ID: h.RepoID}, h.Branch}
	if cur, ok := o.s.p1.pushHeads[k]; ok && h.PushedAt.Before(cur.PushedAt) {
		return nil
	}
	o.s.p1.pushHeads[k] = cp(h)
	return nil
}

func (y *system) PreviewEnvironments(ctx context.Context) ([]core.Environment, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Environment
	for _, e := range s.envs {
		if e.Kind == core.EnvPreview && !e.CapabilityScope && e.Status != core.EnvDeleted {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}
