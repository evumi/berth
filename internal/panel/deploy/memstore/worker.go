package memstore

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func cloneWorker(d *store.WorkerDocument) *store.WorkerDocument {
	b, _ := json.Marshal(d)
	var c store.WorkerDocument
	_ = json.Unmarshal(b, &c)
	c.Lockfile = d.Lockfile
	return &c
}
func (o *orgStore) WorkerDocument(ctx context.Context, p string) (*store.WorkerDocument, error) {
	defer o.lock()()
	d := o.s.workerDrafts[p]
	if d == nil || d.OrgID != o.org {
		return nil, core.ErrNotFound
	}
	return cloneWorker(d), nil
}
func (o *orgStore) WorkerRevision(ctx context.Context, p, r string) (*store.WorkerDocument, error) {
	defer o.lock()()
	d := o.s.workerVersions[p+"/"+r]
	if d == nil || d.OrgID != o.org {
		return nil, core.ErrNotFound
	}
	return cloneWorker(d), nil
}
func (o *orgStore) PutWorkerDocument(ctx context.Context, d *store.WorkerDocument, expected string) error {
	defer o.lock()()
	p := o.s.projects[d.ProjectID]
	svc := o.s.services[d.ServiceID]
	if p == nil || p.OrgID != o.org || p.Deleting || svc == nil || svc.OrgID != o.org || svc.ProjectID != p.ID || svc.Deleting {
		return core.ErrNotFound
	}
	cur := o.s.workerDrafts[p.ID]
	if (cur == nil && expected != "") || (cur != nil && (cur.Revision != expected || cur.ServiceID != d.ServiceID)) {
		return core.ErrConflict
	}
	if d.Revision == "" {
		return core.ErrInvalid
	}
	d.OrgID = o.org
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now().UTC()
	}
	if o.s.workerDrafts == nil {
		o.s.workerDrafts = map[string]*store.WorkerDocument{}
		o.s.workerVersions = map[string]*store.WorkerDocument{}
	}
	key := p.ID + "/" + d.Revision
	if o.s.workerVersions[key] == nil {
		copy := cloneWorker(d)
		copy.Lockfile = ""
		if store.KeepsLockfile(cur, d) {
			copy.Lockfile = cur.Lockfile
		}
		o.s.workerVersions[key] = copy
	}
	o.s.workerDrafts[p.ID] = o.s.workerVersions[key]
	return nil
}
func (o *orgStore) WorkerVersions(ctx context.Context, p string, limit int) ([]store.WorkerDocument, error) {
	defer o.lock()()
	pr := o.s.projects[p]
	if pr == nil || pr.OrgID != o.org {
		return nil, core.ErrNotFound
	}
	out := []store.WorkerDocument{}
	for _, d := range o.s.workerVersions {
		if d.OrgID == o.org && d.ProjectID == p {
			c := cloneWorker(d)
			c.Files = nil
			c.Lockfile = ""
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit <= 0 || limit > store.WorkerHistoryLimit {
		limit = store.WorkerHistoryLimit
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (o *orgStore) SetWorkerLockfile(ctx context.Context, p, r, lock string) error {
	defer o.lock()()
	d := o.s.workerVersions[p+"/"+r]
	if d == nil || d.OrgID != o.org {
		return core.ErrNotFound
	}
	if lock == "" || len(lock) > 1<<20 {
		return core.ErrInvalid
	}
	if d.Lockfile != "" && d.Lockfile != lock {
		return core.ErrConflict
	}
	d.Lockfile = lock
	return nil
}
