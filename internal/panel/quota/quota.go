// Package quota enforces per-org limits in one place: number of services, the configured
// CPU and memory footprint (replicas x per-instance limits summed over every service), and
// the number of preview environments. Every path that adds or grows services (service
// create/update, compose and template import, database create, deployment creation) calls it.
//
// Defaults (an org field of 0 falls back to Config.Defaults, then to these):
// 50 services, 32 GiB memory, 32 CPUs (32000 millicores), 10 active previews.
package quota

import (
	"context"
	"fmt"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Builtin are the platform defaults used when neither the org nor the panel sets a limit.
var Builtin = core.Org{MaxServices: 50, MaxMemoryMB: 32768, MaxCPUMilli: 32000, MaxPreviews: 10}

// Error is a quota violation with a message that is safe to show. It wraps
// core.ErrQuotaExceeded.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return core.ErrQuotaExceeded }

// Checker evaluates quotas. The zero value uses Builtin.
type Checker struct {
	// Defaults override Builtin for org fields that are zero; zero fields here fall back to
	// Builtin.
	Defaults core.Org
}

// Limits returns the effective limits for an org.
func (c Checker) Limits(o *core.Org) core.Org {
	pick := func(org, dep, def int) int {
		if org > 0 {
			return org
		}
		if dep > 0 {
			return dep
		}
		return def
	}
	d := c.Defaults
	return core.Org{
		MaxServices: pick(o.MaxServices, d.MaxServices, Builtin.MaxServices),
		MaxMemoryMB: pick(o.MaxMemoryMB, d.MaxMemoryMB, Builtin.MaxMemoryMB),
		MaxCPUMilli: pick(o.MaxCPUMilli, d.MaxCPUMilli, Builtin.MaxCPUMilli),
		MaxPreviews: pick(o.MaxPreviews, d.MaxPreviews, Builtin.MaxPreviews),
	}
}

// Usage is an org's configured footprint.
type Usage struct {
	Services int
	MemoryMB int
	CPUMilli int
}

func footprint(s *core.Service) (mem, cpu int) {
	r := s.Replicas
	if r < 1 {
		r = 1
	}
	return r * s.Resources.MemoryMB, r * s.Resources.CPUMilli
}

// usage sums every service of the org except those whose id is in skip.
func usage(ctx context.Context, os store.OrgStore, skip map[string]bool) (Usage, error) {
	var u Usage
	projects, err := os.Projects(ctx)
	if err != nil {
		return u, err
	}
	for _, p := range projects {
		svcs, err := os.Services(ctx, p.ID)
		if err != nil {
			return u, err
		}
		for i := range svcs {
			if skip[svcs[i].ID] {
				continue
			}
			m, c := footprint(&svcs[i])
			u.Services++
			u.MemoryMB += m
			u.CPUMilli += c
		}
	}
	return u, nil
}

// CheckServices verifies that the org stays within its limits once every service in svcs
// exists. Services that already exist (matched by id) are replaced, not added; new services
// count towards the service limit.
func (c Checker) CheckServices(ctx context.Context, os store.OrgStore, svcs ...*core.Service) error {
	o, err := os.Get(ctx)
	if err != nil {
		return err
	}
	q := c.Limits(o)
	skip := map[string]bool{}
	for _, s := range svcs {
		if s.ID != "" {
			skip[s.ID] = true
		}
	}
	u, err := usage(ctx, os, skip)
	if err != nil {
		return err
	}
	existing := u.Services
	for _, s := range svcs {
		m, cp := footprint(s)
		u.Services++
		u.MemoryMB += m
		u.CPUMilli += cp
	}
	// Updates of existing services never fail on the count, only on resources.
	added := 0
	for _, s := range svcs {
		if s.ID == "" || !exists(ctx, os, s.ID) {
			added++
		}
	}
	switch {
	case added > 0 && existing+len(svcs) > q.MaxServices:
		return &Error{fmt.Sprintf("the org has reached its limit of %d services (it has %d; this would add %d)", q.MaxServices, existing+len(svcs)-added, added)}
	case u.MemoryMB > q.MaxMemoryMB:
		return &Error{fmt.Sprintf("the org's services would use %d MB of memory (replicas x memory limit); the limit is %d MB", u.MemoryMB, q.MaxMemoryMB)}
	case u.CPUMilli > q.MaxCPUMilli:
		return &Error{fmt.Sprintf("the org's services would use %d millicores (replicas x CPU limit); the limit is %d", u.CPUMilli, q.MaxCPUMilli)}
	}
	return nil
}

var (
	locksMu sync.Mutex
	locks   = map[string]*orgLock{}
)

type orgLock struct {
	mu   sync.Mutex
	refs int
}

// Lock serializes quota check + create for one org within this panel process, so concurrent
// creates cannot all pass a check made against the same count. Call the returned function to
// unlock; hold it from the check until the new rows are committed.
func Lock(orgID string) (unlock func()) {
	locksMu.Lock()
	l := locks[orgID]
	if l == nil {
		l = &orgLock{}
		locks[orgID] = l
	}
	l.refs++
	locksMu.Unlock()
	l.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Unlock()
			locksMu.Lock()
			if l.refs--; l.refs == 0 {
				delete(locks, orgID)
			}
			locksMu.Unlock()
		})
	}
}

func exists(ctx context.Context, os store.OrgStore, id string) bool {
	_, err := os.Service(ctx, id)
	return err == nil
}

// CheckDeployment re-checks the org's footprint before a deployment is queued, so lowering a
// quota stops new deployments of an org that is now over it.
func (c Checker) CheckDeployment(ctx context.Context, os store.OrgStore, svc *core.Service) error {
	o, err := os.Get(ctx)
	if err != nil {
		return err
	}
	q := c.Limits(o)
	u, err := usage(ctx, os, nil)
	if err != nil {
		return err
	}
	switch {
	case u.MemoryMB > q.MaxMemoryMB:
		return &Error{fmt.Sprintf("cannot deploy %s: the org's services use %d MB of memory; the limit is %d MB. Reduce replicas or memory limits", svc.Name, u.MemoryMB, q.MaxMemoryMB)}
	case u.CPUMilli > q.MaxCPUMilli:
		return &Error{fmt.Sprintf("cannot deploy %s: the org's services use %d millicores; the limit is %d. Reduce replicas or CPU limits", svc.Name, u.CPUMilli, q.MaxCPUMilli)}
	case u.Services > q.MaxServices:
		return &Error{fmt.Sprintf("cannot deploy %s: the org has %d services; the limit is %d", svc.Name, u.Services, q.MaxServices)}
	}
	return nil
}

// CheckPreview verifies that one more preview environment fits. Previews that are deleted do
// not count; sleeping and pending ones do.
func (c Checker) CheckPreview(ctx context.Context, os store.OrgStore) error {
	o, err := os.Get(ctx)
	if err != nil {
		return err
	}
	q := c.Limits(o)
	projects, err := os.Projects(ctx)
	if err != nil {
		return err
	}
	n := 0
	for _, p := range projects {
		envs, err := os.Environments(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, e := range envs {
			if e.Kind == core.EnvPreview && e.Status != core.EnvDeleted {
				n++
			}
		}
	}
	if n+1 > q.MaxPreviews {
		return &Error{fmt.Sprintf("the org has reached its limit of %d preview environments", q.MaxPreviews)}
	}
	return nil
}
