// Package quota enforces per-org limits in one place: number of services, the configured
// CPU and memory footprint (memory reservations; CPU reservations for inherited capacity and
// limits for explicit CPU quotas; all per instance, multiplied by replicas), and
// the number of preview environments. Every path that adds or grows services (service
// create/update, compose and template import, database create, deployment creation) calls it.
//
// An org field of 0 inherits Defaults, then the online worker capacity for resources.
// Counts default to 50 container services, 100 static sites and 10 non-deleted previews.
//
// A memory reservation defaults to the whole limit, which few services use, and placement does
// not admit by memory, so a memory budget inherited from worker hardware only advises: going over it saves and deploys
// with a warning (see WithWarnings) that also reports the workers' measured free memory. An
// explicit org or panel memory quota still refuses.
package quota

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Builtin are the platform defaults used when neither the org nor the panel sets a limit.
var Builtin = core.Org{
	MaxServices:         50,
	MaxMemoryMB:         32768,
	MaxCPUMilli:         32000,
	MaxPreviews:         10,
	MaxStaticSites:      core.DefaultMaxStaticSites,
	MaxStaticMB:         core.DefaultMaxStaticMB,
	MaxPublicPorts:      5,
	MaxSandboxes:        core.DefaultMaxSandboxes,
	MaxSandboxCPUMilli:  core.DefaultMaxSandboxCPUMilli,
	MaxSandboxMemoryMB:  core.DefaultMaxSandboxMemoryMB,
	MaxPausedSandboxes:  core.DefaultMaxPausedSandboxes,
	MaxSandboxStorageGB: core.DefaultMaxSandboxStorageGB,
}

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
	// Free reports the measured free memory of the workers behind the inherited budget (ok
	// false when unknown). It only enriches warnings.
	Free func(context.Context) (mb int, ok bool)
}

type warningsKey struct{}

// Warnings collects advisories raised by checks running under a context from WithWarnings.
type Warnings struct {
	mu   sync.Mutex
	list []string
}

// WithWarnings returns a context whose checks record advisories in the returned collector.
// Without one, advisories are dropped: background callers proceed exactly as API callers do.
func WithWarnings(ctx context.Context) (context.Context, *Warnings) {
	w := &Warnings{}
	return context.WithValue(ctx, warningsKey{}, w), w
}

// List returns the advisories recorded so far, without duplicates.
func (w *Warnings) List() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.list...)
}

func warn(ctx context.Context, msg string) {
	w, _ := ctx.Value(warningsKey{}).(*Warnings)
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if slices.Contains(w.list, msg) {
		return
	}
	w.list = append(w.list, msg)
}

// freeNote describes measured free worker memory against the memory a change adds (0 for
// none), or "" when nothing was measured.
func (c Checker) freeNote(ctx context.Context, adds int) string {
	if c.Free == nil {
		return ""
	}
	free, ok := c.Free(ctx)
	if !ok {
		return ""
	}
	note := fmt.Sprintf("; workers have %d MB of memory free right now", free)
	if adds > free {
		note += fmt.Sprintf(", less than the %d MB this change adds, so containers may be OOM-killed under load", adds)
	}
	return note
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
		MaxServices:         pick(o.MaxServices, d.MaxServices, Builtin.MaxServices),
		MaxMemoryMB:         pick(o.MaxMemoryMB, d.MaxMemoryMB, Builtin.MaxMemoryMB),
		MaxCPUMilli:         pick(o.MaxCPUMilli, d.MaxCPUMilli, Builtin.MaxCPUMilli),
		MaxPreviews:         pick(o.MaxPreviews, d.MaxPreviews, Builtin.MaxPreviews),
		MaxStaticSites:      pick(o.MaxStaticSites, d.MaxStaticSites, Builtin.MaxStaticSites),
		MaxStaticMB:         pick(o.MaxStaticMB, d.MaxStaticMB, Builtin.MaxStaticMB),
		MaxPublicPorts:      pick(o.MaxPublicPorts, d.MaxPublicPorts, Builtin.MaxPublicPorts),
		MaxSandboxes:        pick(o.MaxSandboxes, d.MaxSandboxes, Builtin.MaxSandboxes),
		MaxSandboxCPUMilli:  pick(o.MaxSandboxCPUMilli, d.MaxSandboxCPUMilli, Builtin.MaxSandboxCPUMilli),
		MaxSandboxMemoryMB:  pick(o.MaxSandboxMemoryMB, d.MaxSandboxMemoryMB, Builtin.MaxSandboxMemoryMB),
		MaxPausedSandboxes:  pick(o.MaxPausedSandboxes, d.MaxPausedSandboxes, Builtin.MaxPausedSandboxes),
		MaxSandboxStorageGB: pick(o.MaxSandboxStorageGB, d.MaxSandboxStorageGB, Builtin.MaxSandboxStorageGB),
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
	Services         int   `json:"services"`
	MemoryMB         int   `json:"memory_mb"`         // limits
	MemoryRequestMB  int   `json:"memory_request_mb"` // reservations: what the memory quota counts
	CPUMilli         int   `json:"cpu_milli"`
	CPURequestMilli  int   `json:"cpu_request_milli"`
	Previews         int   `json:"previews"`
	StaticSites      int   `json:"static_sites"`
	StaticBytes      int64 `json:"static_bytes"`
	PublicPorts      int   `json:"public_ports"`
	Sandboxes        int   `json:"sandboxes"`
	SandboxCPUMilli  int   `json:"sandbox_cpu_milli"`
	SandboxMemoryMB  int   `json:"sandbox_memory_mb"`
	PausedSandboxes  int   `json:"paused_sandboxes"`
	SandboxStorageMB int64 `json:"sandbox_storage_mb"`
}

// ReadUsage is the configured org footprint shown by the API, using the enforcement rules.
func ReadUsage(ctx context.Context, os store.OrgStore) (Usage, error) {
	u, err := usage(ctx, os, nil)
	if err != nil {
		return Usage{}, err
	}
	u.Previews, err = previewCount(ctx, os)
	if err != nil {
		return Usage{}, err
	}
	u.StaticBytes, err = os.OrgStaticBytes(ctx)
	if err != nil {
		return Usage{}, err
	}
	u.PublicPorts, err = os.CountOrgPublicPorts(ctx, "")
	if err != nil {
		return Usage{}, err
	}
	u.Sandboxes, u.SandboxCPUMilli, u.SandboxMemoryMB, err = os.ActiveSandboxUsage(ctx)
	if err != nil {
		return u, err
	}
	u.PausedSandboxes, u.SandboxStorageMB, err = os.RetainedSandboxUsage(ctx)
	return u, err
}

func footprint(s *core.Service) (mem, memRequest, cpu, request int) {
	// Zero-container static sites do not consume node container CPU or RAM quotas.
	if s.Kind == core.ServiceKindStatic {
		return 0, 0, 0, 0
	}
	r := max(s.Replicas, 1)
	if s.Autoscale != nil {
		// An autoscaled service counts at its maximum, so a scale-up never fails on the quota.
		r = max(r, s.Autoscale.Max)
	}
	return r * s.Resources.MemoryMB, r * s.Resources.MemoryRequest(), r * s.Resources.CPUMilli, r * s.Resources.CPURequest()
}

// CPUAccounting preserves explicit quota policy while allowing idle services to share
// physical CPU. Standalone callers without capacity keep the legacy limits policy.
func (c Checker) CPUAccounting(o *core.Org) string {
	if c.cpuInherited(o) {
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
	// One read for the whole org: this runs under the org's quota lock on every checked write.
	svcs, err := os.OrgServices(ctx)
	if err != nil {
		return u, err
	}
	for i := range svcs {
		// Platform services are in this read even through a store that hides them. Shared
		// Valkey is exempt; dedicated storage counts.
		if svcs[i].Platform == core.PlatformValkey || skip[svcs[i].ID] {
			continue
		}
		if svcs[i].Kind == core.ServiceKindStatic {
			u.StaticSites++
			continue
		}
		m, mr, c, request := footprint(&svcs[i])
		u.Services++
		u.MemoryMB += m
		u.MemoryRequestMB += mr
		u.CPUMilli += c
		u.CPURequestMilli += request
	}
	return u, nil
}

// CheckServices verifies that the org stays within its limits once every service in svcs
// exists. Services that already exist (matched by id) are replaced, not added; new services
// count towards the service limit.
//
// A resource dimension (memory reservations; CPU in the org's accounting: requests for inherited
// budgets, limits for explicit quotas) fails only when the resulting org total is over its
// limit AND at least one service in svcs grows in that dimension (a new service grows from
// zero). So an org already over a limit can save edits that keep or lower every service's
// footprint, step by step, while any increase is still refused. Dimensions are judged
// separately: lowering memory never pays for more CPU. Callers hold Lock(orgID) from this
// check until the write commits.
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
	requests := c.CPUAccounting(o) == "requests"
	added, addedStatic := 0, 0
	memGrows, cpuGrows := false, false
	memAdds := 0
	for _, s := range svcs {
		prev, exists := stored(ctx, os, s.ID)
		if s.Kind == core.ServiceKindStatic {
			u.StaticSites++
			if !exists || prev.Kind != core.ServiceKindStatic {
				addedStatic++
			}
			continue
		}
		m, mr, cp, request := footprint(s)
		u.Services++
		u.MemoryMB += m
		u.MemoryRequestMB += mr
		u.CPUMilli += cp
		u.CPURequestMilli += request
		var oldMem, oldCPU int
		if exists && prev.Kind != core.ServiceKindStatic {
			_, pm, pc, pr := footprint(prev)
			oldMem, oldCPU = pm, pc
			if requests {
				oldCPU = pr
			}
		} else {
			// Changing kind consumes a slot in the destination quota.
			added++
		}
		newCPU := cp
		if requests {
			newCPU = request
		}
		memGrows = memGrows || mr > oldMem
		memAdds += mr - oldMem
		cpuGrows = cpuGrows || newCPU > oldCPU
	}
	cpu, accounting := c.cpuUsage(o, u)
	if addedStatic > 0 && u.StaticSites > q.MaxStaticSites {
		return &Error{fmt.Sprintf("the org has reached its limit of %d static sites (it has %d; this would add %d)", q.MaxStaticSites, u.StaticSites-addedStatic, addedStatic)}
	}
	if added > 0 && u.Services > q.MaxServices {
		return &Error{fmt.Sprintf("the org has reached its limit of %d services (it has %d; this would add %d)", q.MaxServices, u.Services-added, added)}
	}
	if u.MemoryRequestMB > q.MaxMemoryMB && memGrows {
		what := fmt.Sprintf("the org's configured memory reservations would total %d MB (replicas x memory reservation, not memory in use)", u.MemoryRequestMB)
		if !c.memInherited(o) {
			return c.resourceError(false, what, q.MaxMemoryMB, "MB")
		}
		warn(ctx, fmt.Sprintf("%s, over the team memory budget of %d MB derived from worker hardware%s. Saved anyway: that budget only advises", what, q.MaxMemoryMB, c.freeNote(ctx, max(0, memAdds))))
	}
	switch {
	case cpu > q.MaxCPUMilli && cpuGrows:
		return c.resourceError(c.cpuInherited(o), fmt.Sprintf("the org's configured CPU would total %d millicores (replicas x CPU %s)", cpu, accounting), q.MaxCPUMilli, "millicores")
	}
	return nil
}

// resourceError explains a resource refusal. An inherited limit of zero means no worker with
// a known capacity is registered, which is a capacity problem, not a team using its budget.
func (c Checker) resourceError(inherited bool, what string, limit int, unit string) error {
	if limit == 0 && inherited {
		return &Error{what + "; no worker with a known capacity is registered, so the inherited team budget is 0. Connect a worker node and try again"}
	}
	return &Error{fmt.Sprintf("%s; the team limit is %d %s", what, limit, unit)}
}

// memInherited and cpuInherited report whether a limit comes from worker capacity.
func (c Checker) memInherited(o *core.Org) bool {
	return c.Capacity != nil && o.MaxMemoryMB <= 0 && c.Defaults.MaxMemoryMB <= 0
}

func (c Checker) cpuInherited(o *core.Org) bool {
	return c.Capacity != nil && o.MaxCPUMilli <= 0 && c.Defaults.MaxCPUMilli <= 0
}

// stored loads the saved version of a service through the org-scoped store; an id from
// another org is simply not found.
func stored(ctx context.Context, os store.OrgStore, id string) (*core.Service, bool) {
	if id == "" {
		return nil, false
	}
	prev, err := os.Service(ctx, id)
	if err != nil {
		return nil, false
	}
	return prev, true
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
	if svc.Kind == core.ServiceKindStatic {
		if u.StaticSites > q.MaxStaticSites {
			return &Error{fmt.Sprintf("cannot deploy %s: the org has %d static sites; the limit is %d", svc.Name, u.StaticSites, q.MaxStaticSites)}
		}
		return c.CheckStaticStorage(ctx, os, 0)
	}
	cpu, accounting := c.cpuUsage(o, u)
	if u.MemoryRequestMB > q.MaxMemoryMB {
		if !c.memInherited(o) {
			return c.resourceError(false, fmt.Sprintf("cannot deploy %s: the org's configured memory reservations total %d MB (replicas x memory reservation, not memory in use). Reduce replicas or memory reservations", svc.Name, u.MemoryRequestMB), q.MaxMemoryMB, "MB")
		}
		warn(ctx, fmt.Sprintf("deploying %s: the org's configured memory reservations total %d MB (replicas x memory reservation, not memory in use), over the team memory budget of %d MB derived from worker hardware%s", svc.Name, u.MemoryRequestMB, q.MaxMemoryMB, c.freeNote(ctx, 0)))
	}
	switch {
	case cpu > q.MaxCPUMilli:
		return c.resourceError(c.cpuInherited(o), fmt.Sprintf("cannot deploy %s: the org's configured CPU totals %d millicores (replicas x CPU %s). Reduce replicas or CPU %ss", svc.Name, cpu, accounting, accounting), q.MaxCPUMilli, "millicores")
	case u.Services > q.MaxServices:
		return &Error{fmt.Sprintf("cannot deploy %s: the org has %d services; the limit is %d", svc.Name, u.Services, q.MaxServices)}
	}
	return nil
}

// CheckStaticStorage verifies that adding addBytes of static bundle data stays within the org's
// max_static_mb quota (default 1024 MiB). When addBytes is 0 (pre-deployment check), it checks
// that existing static storage has not already exceeded the limit.
func (c Checker) CheckStaticStorage(ctx context.Context, os store.OrgStore, addBytes int64) error {
	o, err := os.Get(ctx)
	if err != nil {
		return err
	}
	q := c.Limits(o)
	limitBytes := int64(q.MaxStaticMB) << 20
	used, err := os.OrgStaticBytes(ctx)
	if err != nil {
		return err
	}
	if addBytes < 0 {
		return fmt.Errorf("negative static bundle size: %w", core.ErrInvalid)
	}
	if addBytes > limitBytes-used {
		return &Error{fmt.Sprintf("static storage quota exceeded: org uses %d MiB and this deployment requires %d MiB (limit %d MiB)",
			(used+(1<<20)-1)>>20, (addBytes+(1<<20)-1)>>20, q.MaxStaticMB)}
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

// CheckPublicPorts verifies that setting serviceID to have newCount public ports keeps the org
// within its MaxPublicPorts limit (counting enabled database external ports + service public
// ports). Keeping or lowering the service's current count is always allowed.
func (c Checker) CheckPublicPorts(ctx context.Context, os store.OrgStore, serviceID string, newCount int) error {
	o, err := os.Get(ctx)
	if err != nil {
		return err
	}
	q := c.Limits(o)
	total, err := os.CountOrgPublicPorts(ctx, "")
	if err != nil {
		return err
	}
	other, err := os.CountOrgPublicPorts(ctx, serviceID)
	if err != nil {
		return err
	}
	curForService := total - other
	nextTotal := other + newCount
	if nextTotal > q.MaxPublicPorts && newCount > curForService {
		return &Error{fmt.Sprintf("the org has reached its limit of %d public ports (using %d; this would use %d)", q.MaxPublicPorts, total, nextTotal)}
	}
	return nil
}

// CheckSandbox verifies that adding one active sandbox with addCPUMilli and addMemoryMB
// keeps the org within its sandbox count, CPU, and memory quotas. Callers hold Lock(orgID)
// from this check until CreateSandbox commits.
func (c Checker) CheckSandbox(ctx context.Context, o *core.Org, os store.OrgStore, addCPUMilli, addMemoryMB int) error {
	if o == nil {
		var err error
		o, err = os.Get(ctx)
		if err != nil {
			return err
		}
	}
	q := c.Limits(o)
	count, cpuMilli, memoryMB, err := os.ActiveSandboxUsage(ctx)
	if err != nil {
		return err
	}
	if count+1 > q.MaxSandboxes {
		return &Error{fmt.Sprintf("the org has reached its limit of %d active sandboxes", q.MaxSandboxes)}
	}
	if cpuMilli+addCPUMilli > q.MaxSandboxCPUMilli {
		return &Error{fmt.Sprintf("active sandbox CPU would total %d millicores; the team limit is %d millicores", cpuMilli+addCPUMilli, q.MaxSandboxCPUMilli)}
	}
	if memoryMB+addMemoryMB > q.MaxSandboxMemoryMB {
		return &Error{fmt.Sprintf("active sandbox memory would total %d MB; the team limit is %d MB", memoryMB+addMemoryMB, q.MaxSandboxMemoryMB)}
	}
	return nil
}

// CheckSandboxStorage verifies that adding addStorageMB of retained sandbox storage (persistent
// volume or memory checkpoint) keeps the org within its MaxSandboxStorageGB quota.
func (c Checker) CheckSandboxStorage(ctx context.Context, o *core.Org, os store.OrgStore, addStorageMB int64) error {
	if addStorageMB <= 0 {
		return nil
	}
	if o == nil {
		var err error
		o, err = os.Get(ctx)
		if err != nil {
			return err
		}
	}
	q := c.Limits(o)
	_, usedMB, err := os.RetainedSandboxUsage(ctx)
	if err != nil {
		return err
	}
	limitMB := int64(q.MaxSandboxStorageGB) * 1024
	if usedMB+addStorageMB > limitMB {
		return &Error{fmt.Sprintf("sandbox retained storage would total %d MiB; the team limit is %d GiB", usedMB+addStorageMB, q.MaxSandboxStorageGB)}
	}
	return nil
}

// CheckSandboxPause verifies that pausing one more sandbox (with expected checkpoint size addStorageMB)
// stays within the org's MaxPausedSandboxes and MaxSandboxStorageGB quotas.
func (c Checker) CheckSandboxPause(ctx context.Context, o *core.Org, os store.OrgStore, addStorageMB int64) error {
	if o == nil {
		var err error
		o, err = os.Get(ctx)
		if err != nil {
			return err
		}
	}
	q := c.Limits(o)
	paused, usedMB, err := os.RetainedSandboxUsage(ctx)
	if err != nil {
		return err
	}
	if paused+1 > q.MaxPausedSandboxes {
		return &Error{fmt.Sprintf("the org has reached its limit of %d paused sandboxes", q.MaxPausedSandboxes)}
	}
	limitMB := int64(q.MaxSandboxStorageGB) * 1024
	if addStorageMB > 0 && usedMB+addStorageMB > limitMB {
		return &Error{fmt.Sprintf("sandbox retained storage would total %d MiB; the team limit is %d GiB", usedMB+addStorageMB, q.MaxSandboxStorageGB)}
	}
	return nil
}

func previewCount(ctx context.Context, os store.OrgStore) (int, error) {
	envs, err := os.OrgEnvironments(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range envs {
		if e.Kind == core.EnvPreview && !e.CapabilityScope && !e.Status.RemovesData() {
			n++
		}
	}
	return n, nil
}
