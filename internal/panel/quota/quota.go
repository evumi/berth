// Package quota enforces per-org limits in one place: number of services, the configured
// CPU and memory footprint (CPU reservations for inherited capacity; explicit CPU quotas
// and memory use per-instance limits, multiplied by replicas), and
// the number of preview environments. Every path that adds or grows services (service
// create/update, compose and template import, database create, deployment creation) calls it.
//
// An org field of 0 inherits Defaults, then the online worker capacity for resources.
// Counts default to 50 services and 10 non-deleted previews.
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

// Checker evaluates quotas. The zero value uses Builtin for standalone callers; the panel
// supplies Capacity so resource defaults follow its eligible workers.
type Checker struct {
	// Defaults override Builtin for org fields that are zero; zero fields here fall back to
	// Builtin.
	Defaults core.Org
	// Capacity returns the cluster's resource planning budget, including a legitimate zero
	// when no worker is available. Explicit org and panel values always take precedence.
	Capacity func(context.Context) (core.Org, error)
}

// Limits resolves explicit limits and static defaults. Dynamic callers use Resolve or
// LimitsFor with a capacity snapshot so display and enforcement share the same policy.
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

// LimitsFor resolves limits using one capacity observation. Zero capacity never falls back
// to Builtin: otherwise an offline cluster would appear to gain 32 CPUs and 32 GiB.
func (c Checker) LimitsFor(o *core.Org, capacity core.Org) core.Org {
	q := c.Limits(o)
	if o.MaxMemoryMB <= 0 && c.Defaults.MaxMemoryMB <= 0 {
		q.MaxMemoryMB = max(0, capacity.MaxMemoryMB)
	}
	if o.MaxCPUMilli <= 0 && c.Defaults.MaxCPUMilli <= 0 {
		q.MaxCPUMilli = max(0, capacity.MaxCPUMilli)
	}
	return q
}

// Resolve obtains the same effective limits enforced by service and deployment checks.
func (c Checker) Resolve(ctx context.Context, o *core.Org) (core.Org, error) {
	if c.Capacity == nil || ((o.MaxMemoryMB > 0 || c.Defaults.MaxMemoryMB > 0) && (o.MaxCPUMilli > 0 || c.Defaults.MaxCPUMilli > 0)) {
		return c.Limits(o), nil
	}
	capacity, err := c.Capacity(ctx)
	if err != nil {
		return core.Org{}, fmt.Errorf("resolve quota capacity: %w", err)
	}
	return c.LimitsFor(o, capacity), nil
}

// Usage is an org's configured footprint.
type Usage struct {
	Services        int `json:"services"`
	MemoryMB        int `json:"memory_mb"`
	CPUMilli        int `json:"cpu_milli"`
	CPURequestMilli int `json:"cpu_request_milli"`
	Previews        int `json:"previews"`
}

// ReadUsage is the configured org footprint shown by the API, using the enforcement rules.
func ReadUsage(ctx context.Context, os store.OrgStore) (Usage, error) {
	u, err := usage(ctx, os, nil)
	if err != nil {
		return Usage{}, err
	}
	u.Previews, err = previewCount(ctx, os)
	return u, err
}

func footprint(s *core.Service) (mem, cpu, request int) {
	r := s.Replicas
	if r < 1 {
		r = 1
	}
	return r * s.Resources.MemoryMB, r * s.Resources.CPUMilli, r * s.Resources.CPURequest()
}

// CPUAccounting preserves explicit quota policy while allowing idle services to share
// physical CPU. Standalone callers without capacity keep the legacy limits policy.
func (c Checker) CPUAccounting(o *core.Org) string {
	if c.Capacity != nil && o.MaxCPUMilli <= 0 && c.Defaults.MaxCPUMilli <= 0 {
		return "requests"
	}
	return "limits"
}

func (c Checker) cpuUsage(o *core.Org, u Usage) (int, string) {
	if c.CPUAccounting(o) == "requests" {
		return u.CPURequestMilli, "reservation"
	}
	return u.CPUMilli, "limit"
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
		if full, ok := os.(interface {
			QuotaServices(context.Context, string) ([]core.Service, error)
		}); ok {
			svcs, err = full.QuotaServices(ctx, p.ID)
		}
		if err != nil {
			return u, err
		}
		for i := range svcs {
			// Background preview checks use the raw store, whereas API callers use a
			// filtered store. Shared Valkey is exempt; dedicated storage counts in both.
			if svcs[i].Platform == core.PlatformValkey || skip[svcs[i].ID] {
				continue
			}
			m, c, request := footprint(&svcs[i])
			u.Services++
			u.MemoryMB += m
			u.CPUMilli += c
			u.CPURequestMilli += request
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
	q, err := c.Resolve(ctx, o)
	if err != nil {
		return err
	}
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
		m, cp, request := footprint(s)
		u.Services++
		u.MemoryMB += m
		u.CPUMilli += cp
		u.CPURequestMilli += request
	}
	// Updates of existing services never fail on the count, only on resources.
	added := 0
	for _, s := range svcs {
		if s.ID == "" || !exists(ctx, os, s.ID) {
			added++
		}
	}
	cpu, accounting := c.cpuUsage(o, u)
	switch {
	case added > 0 && existing+len(svcs) > q.MaxServices:
		return &Error{fmt.Sprintf("the org has reached its limit of %d services (it has %d; this would add %d)", q.MaxServices, existing+len(svcs)-added, added)}
	case u.MemoryMB > q.MaxMemoryMB:
		return &Error{fmt.Sprintf("the org's services would use %d MB of memory (replicas x memory limit); the limit is %d MB", u.MemoryMB, q.MaxMemoryMB)}
	case cpu > q.MaxCPUMilli:
		return &Error{fmt.Sprintf("the org's services would use %d millicores (replicas x CPU %s); the limit is %d", cpu, accounting, q.MaxCPUMilli)}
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
	q, err := c.Resolve(ctx, o)
	if err != nil {
		return err
	}
	u, err := usage(ctx, os, nil)
	if err != nil {
		return err
	}
	cpu, accounting := c.cpuUsage(o, u)
	switch {
	case u.MemoryMB > q.MaxMemoryMB:
		return &Error{fmt.Sprintf("cannot deploy %s: the org's services use %d MB of memory; the limit is %d MB. Reduce replicas or memory limits", svc.Name, u.MemoryMB, q.MaxMemoryMB)}
	case cpu > q.MaxCPUMilli:
		return &Error{fmt.Sprintf("cannot deploy %s: the org's services use %d millicores; the limit is %d. Reduce replicas or CPU %ss", svc.Name, cpu, q.MaxCPUMilli, accounting)}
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
	n, err := previewCount(ctx, os)
	if err != nil {
		return err
	}
	if n+1 > q.MaxPreviews {
		return &Error{fmt.Sprintf("the org has reached its limit of %d preview environments", q.MaxPreviews)}
	}
	return nil
}

func previewCount(ctx context.Context, os store.OrgStore) (int, error) {
	projects, err := os.Projects(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range projects {
		envs, err := os.Environments(ctx, p.ID)
		if err != nil {
			return 0, err
		}
		for _, e := range envs {
			if e.Kind == core.EnvPreview && !e.CapabilityScope && !e.Status.RemovesData() {
				n++
			}
		}
	}
	return n, nil
}
