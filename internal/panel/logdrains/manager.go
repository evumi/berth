// Package logdrains exports runtime and build logs to organizations' OTLP endpoints (log
// drains): OTLP/HTTP protobuf or OTLP/gRPC, with batching, a bounded queue per drain, retries
// with exponential backoff and jitter, and drop-and-count when a queue is full.
//
// Export runs on the panel. Lines reach it already redacted by the agents (AGENTS.md rule 5)
// through the runtime log collector, and build output through the orchestrator, which redacts
// it again before storing it; the drain's header values never leave the panel.
package logdrains

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// HeaderPurpose is the secrets.Box purpose of a drain's sealed headers (AAD org|purpose|id).
const HeaderPurpose = "log-drain-headers"

// Box seals and opens org secrets (secrets.Box).
type Box interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// InputError is a drain field the caller must fix (HTTP 422 with Field).
type InputError struct {
	Field   string
	Message string
}

func (e *InputError) Error() string { return e.Field + ": " + e.Message }

// Config tunes the Manager; zero values take the defaults.
type Config struct {
	Store   store.Store
	Box     Box
	Log     *slog.Logger
	Now     func() time.Time
	Version string
	// QueueSize bounds each drain's queue in records (default 10000) and QueueBytes in bytes
	// (default 16 MiB); IntakeBytes bounds the shared intake (default 32 MiB). BatchSize
	// (default 512) and FlushInterval (default 2 s) shape batches.
	QueueSize     int
	QueueBytes    int64
	IntakeBytes   int64
	BatchSize     int
	FlushInterval time.Duration
	// Retries: MaxAttempts per batch (default 6), backoff from BackoffBase (500 ms) doubling to
	// BackoffMax (30 s), with full jitter. Timeout bounds one export (default 15 s).
	MaxAttempts int
	BackoffBase time.Duration
	BackoffMax  time.Duration
	Timeout     time.Duration
	// AllowPrivate turns the address guard off. Only for tests that serve from loopback.
	AllowPrivate bool
	// RootCAs replaces the system roots (tests). LookupIP and LocalAddrs replace DNS and the
	// host's addresses for the save-time check (tests).
	RootCAs    *x509.CertPool
	LookupIP   func(ctx context.Context, host string) ([]netip.Addr, error)
	LocalAddrs func() []netip.Addr
}

// Manager owns the drains' workers and the CRUD rules of the API.
type Manager struct {
	cfg Config
	// intake holds pointers: a slot costs 8 bytes, not an item's ~180, so the 4*QueueSize
	// slots of an empty intake do not occupy megabytes of heap on a panel without drains.
	intake chan *item
	ctx    context.Context
	// intakeBytes is the size of what waits in intake.
	intakeBytes atomic.Int64
	// reloads serializes reconciles; mu is held only to swap the maps, so publishing never
	// waits for a reconcile's I/O.
	reloads sync.Mutex

	mu      sync.RWMutex
	workers map[string]*worker   // by drain id
	byOrg   map[string][]*worker // enabled and disabled
	status  map[string]*counters // survive worker replacement
	meta    map[string]metaEntry
}

type item struct {
	org   string
	line  core.RuntimeLogLine
	build *buildChunk
}

func (it item) size() int64 {
	if it.build != nil {
		return int64(len(it.build.data)) + 256
	}
	return int64(len(it.line.Line)) + 256
}

type buildChunk struct {
	deployment string
	data       []byte
	at         time.Time
}

type metaEntry struct {
	res     resource
	expires time.Time
	missing bool
}

// counters is a drain's delivery state.
type counters struct {
	sent, dropped, failed atomic.Int64
	mu                    sync.Mutex
	lastSuccess           time.Time
	lastError             time.Time
	lastClass             string
	persisted             time.Time
	persistedClass        string
}

// New returns a Manager; Start runs it.
func New(cfg Config) *Manager {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 10000
	}
	if cfg.QueueBytes <= 0 {
		cfg.QueueBytes = 16 << 20
	}
	if cfg.IntakeBytes <= 0 {
		cfg.IntakeBytes = 32 << 20
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 512
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 2 * time.Second
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 6
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = 500 * time.Millisecond
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = 30 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	return &Manager{cfg: cfg, intake: make(chan *item, 4*cfg.QueueSize), workers: map[string]*worker{},
		byOrg: map[string][]*worker{}, status: map[string]*counters{}, meta: map[string]metaEntry{}}
}

// Start loads every drain and runs the workers until ctx ends.
func (m *Manager) Start(ctx context.Context) error {
	m.ctx = ctx
	drains, err := m.cfg.Store.System().AllLogDrains(ctx)
	if err != nil {
		return fmt.Errorf("load log drains: %w", err)
	}
	byOrg := map[string][]core.LogDrain{}
	for _, d := range drains {
		byOrg[d.OrgID] = append(byOrg[d.OrgID], d)
	}
	for org, ds := range byOrg {
		if err := m.reconcile(ctx, org, ds); err != nil {
			m.cfg.Log.Warn("start log drains", "org", org, "err", err)
		}
	}
	go m.dispatch(ctx)
	return nil
}

// Reload re-reads one org's drains after a change. An error means a drain's new
// configuration could not be started (it is not running) or the drains could not be read.
func (m *Manager) Reload(ctx context.Context, orgID string) error {
	if m.ctx == nil {
		return nil
	}
	ds, err := m.cfg.Store.Org(orgID).LogDrains(ctx)
	if err != nil {
		m.cfg.Log.Warn("reload log drains", "org", orgID, "err", err)
		return fmt.Errorf("reload log drains: %w", err)
	}
	return m.reconcile(m.ctx, orgID, ds)
}

// stopDrain stops and forgets one drain's worker at once (a deleted drain), whatever a later
// reload finds.
func (m *Manager) stopDrain(org, id string) {
	m.reloads.Lock()
	defer m.reloads.Unlock()
	m.mu.Lock()
	w := m.workers[id]
	if w != nil && w.drain.OrgID != org {
		m.mu.Unlock()
		return
	}
	delete(m.workers, id)
	delete(m.status, id)
	list := slices.DeleteFunc(slices.Clone(m.byOrg[org]), func(x *worker) bool { return x.drain.ID == id })
	if len(list) == 0 {
		delete(m.byOrg, org)
	} else {
		m.byOrg[org] = list
	}
	m.mu.Unlock()
	if w != nil {
		w.stop()
	}
}

// reconcile starts workers for new or changed drains outside the lock (opening headers is
// I/O), swaps the maps under it, then stops replaced and removed workers after unlocking.
func (m *Manager) reconcile(ctx context.Context, org string, ds []core.LogDrain) error {
	m.reloads.Lock()
	defer m.reloads.Unlock()
	m.mu.RLock()
	current := map[string]*worker{}
	counts := map[string]*counters{}
	for _, d := range ds {
		current[d.ID] = m.workers[d.ID]
		counts[d.ID] = m.status[d.ID]
	}
	m.mu.RUnlock()

	var errs []error
	fresh := map[string]*worker{}
	failed := map[string]bool{}
	for _, d := range ds {
		if w := current[d.ID]; w != nil && w.drain.UpdatedAt.Equal(d.UpdatedAt) {
			continue
		}
		c := counts[d.ID]
		if c == nil {
			c = &counters{lastSuccess: d.LastSuccessAt, lastError: d.LastErrorAt, lastClass: d.LastErrorClass,
				persistedClass: d.LastErrorClass}
			counts[d.ID] = c
		}
		w, err := m.newWorker(ctx, d, c)
		if err != nil {
			m.cfg.Log.Warn("start log drain", "drain", d.ID, "err", err)
			errs = append(errs, fmt.Errorf("start log drain %s: %w", d.ID, err))
			failed[d.ID] = true
			continue
		}
		fresh[d.ID] = w
	}

	var stop []*worker
	m.mu.Lock()
	keep := map[string]bool{}
	var list []*worker
	for _, d := range ds {
		keep[d.ID] = true
		old := m.workers[d.ID]
		switch {
		case fresh[d.ID] != nil:
			if old != nil {
				stop = append(stop, old)
			}
			m.workers[d.ID] = fresh[d.ID]
			m.status[d.ID] = counts[d.ID]
			list = append(list, fresh[d.ID])
		case failed[d.ID]:
			// The saved configuration cannot run; the old one must not keep exporting.
			if old != nil {
				stop = append(stop, old)
			}
			delete(m.workers, d.ID)
			m.status[d.ID] = counts[d.ID]
		case old != nil:
			list = append(list, old)
		}
	}
	for _, w := range m.byOrg[org] {
		if !keep[w.drain.ID] {
			stop = append(stop, w)
			delete(m.workers, w.drain.ID)
			delete(m.status, w.drain.ID)
		}
	}
	if len(list) == 0 {
		delete(m.byOrg, org)
	} else {
		m.byOrg[org] = list
	}
	m.mu.Unlock()
	for _, w := range stop {
		w.stop()
	}
	return errors.Join(errs...)
}

// PublishRuntime queues a collected runtime line for the org's drains without blocking.
func (m *Manager) PublishRuntime(l core.RuntimeLogLine) {
	m.publish(item{org: l.OrgID, line: l})
}

// PublishBuild queues a chunk of a deployment's (already redacted) log for the org's drains
// that include build logs.
func (m *Manager) PublishBuild(orgID, deploymentID string, data []byte) {
	if len(data) == 0 {
		return
	}
	m.mu.RLock()
	any := false
	for _, w := range m.byOrg[orgID] {
		any = any || w.drain.Enabled && w.drain.IncludeBuildLogs
	}
	m.mu.RUnlock()
	if any {
		m.publish(item{org: orgID, build: &buildChunk{deployment: deploymentID, data: append([]byte(nil), data...), at: m.cfg.Now()}})
	}
}

func (m *Manager) publish(it item) {
	m.mu.RLock()
	ws := m.byOrg[it.org]
	m.mu.RUnlock()
	if len(ws) == 0 {
		return
	}
	size := it.size()
	if m.intakeBytes.Add(size) <= m.cfg.IntakeBytes {
		// A copy, so it itself never escapes: orgs without drains allocate nothing.
		queued := new(item)
		*queued = it
		select {
		case m.intake <- queued:
			return
		default:
		}
	}
	m.intakeBytes.Add(-size)
	for _, w := range ws {
		if w.drain.Enabled {
			w.c.dropped.Add(1)
		}
	}
}

func (m *Manager) dispatch(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case it := <-m.intake:
			m.intakeBytes.Add(-it.size())
			m.route(ctx, *it)
		}
	}
}

func (m *Manager) route(ctx context.Context, it item) {
	m.mu.RLock()
	ws := slices.Clone(m.byOrg[it.org])
	m.mu.RUnlock()
	if len(ws) == 0 {
		return
	}
	var recs []*record
	now := m.cfg.Now()
	if it.build != nil {
		dep, err := m.cfg.Store.Org(it.org).Deployment(ctx, it.build.deployment)
		if err != nil {
			return
		}
		res, ok := m.resource(ctx, it.org, dep.ServiceID, dep.EnvironmentID)
		if !ok {
			return
		}
		res.DeploymentID = dep.ID
		for _, line := range strings.Split(strings.TrimRight(string(it.build.data), "\n"), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line != "" {
				recs = append(recs, &record{res: res, at: it.build.at, observed: now, build: true, line: line})
			}
		}
	} else {
		l := it.line
		res, ok := m.resource(ctx, it.org, l.ServiceID, l.EnvironmentID)
		if !ok {
			return
		}
		res.DeploymentID, res.InstanceID, res.NodeID = l.DeploymentID, l.InstanceID, l.NodeID
		recs = append(recs, &record{res: res, at: l.At, observed: now, stderr: l.Stderr, system: l.System, line: l.Line})
	}
	for _, w := range ws {
		if !w.drain.Enabled || (it.build != nil && !w.drain.IncludeBuildLogs) {
			continue
		}
		if len(w.drain.ProjectIDs) > 0 && len(recs) > 0 && !slices.Contains(w.drain.ProjectIDs, recs[0].res.ProjectID) {
			continue
		}
		for _, r := range recs {
			w.enqueue(r)
		}
	}
}

// resource loads (and caches for a minute) the names of a service and environment, always
// through the org's own store scope.
func (m *Manager) resource(ctx context.Context, org, serviceID, envID string) (resource, bool) {
	key := org + "|" + serviceID + "|" + envID
	now := m.cfg.Now()
	m.mu.RLock()
	e, ok := m.meta[key]
	m.mu.RUnlock()
	if ok && now.Before(e.expires) {
		return e.res, !e.missing
	}
	os := m.cfg.Store.Org(org)
	res := resource{OrgID: org, ServiceID: serviceID, EnvironmentID: envID}
	missing := false
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		missing = true
	} else {
		res.ServiceName, res.ProjectID = svc.Name, svc.ProjectID
		if res.ServiceName == "" {
			res.ServiceName = svc.Slug
		}
		if p, err := os.Project(ctx, svc.ProjectID); err == nil {
			res.ProjectName = p.Name
		}
		if env, err := os.Environment(ctx, envID); err == nil && env.ProjectID == svc.ProjectID {
			res.EnvironmentName = env.Name
		} else {
			missing = true
		}
	}
	m.mu.Lock()
	if len(m.meta) > 10000 {
		clear(m.meta)
	}
	m.meta[key] = metaEntry{res: res, expires: now.Add(time.Minute), missing: missing}
	m.mu.Unlock()
	return res, !missing
}

// worker sends one drain's records.
type worker struct {
	m      *Manager
	drain  core.LogDrain
	c      *counters
	queue  chan *record
	qbytes atomic.Int64 // size of what waits in queue
	sender sender
	cancel context.CancelFunc
	done   chan struct{}
}

func (m *Manager) newWorker(parent context.Context, d core.LogDrain, c *counters) (*worker, error) {
	s, err := m.senderFor(parent, d)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	w := &worker{m: m, drain: d, c: c, queue: make(chan *record, m.cfg.QueueSize), sender: s, cancel: cancel, done: make(chan struct{})}
	if d.Enabled {
		go w.run(ctx)
	} else {
		close(w.done)
	}
	return w, nil
}

func (m *Manager) senderFor(ctx context.Context, d core.LogDrain) (sender, error) {
	e, err := parseEndpoint(d.Protocol, d.Endpoint)
	if err != nil {
		return nil, err
	}
	headers, err := m.openHeaders(ctx, d.OrgID, d.ID)
	if err != nil {
		return nil, err
	}
	if d.Protocol == core.LogDrainGRPC {
		return m.newGRPCSender(e, headers), nil
	}
	return m.newHTTPSender(e, headers), nil
}

func (m *Manager) openHeaders(ctx context.Context, org, id string) (map[string]string, error) {
	sealed, err := m.cfg.Store.Org(org).LogDrainHeaders(ctx, id)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if len(sealed.Cipher) == 0 {
		return out, nil
	}
	if m.cfg.Box == nil {
		return nil, errors.New("log drain headers: no secrets box")
	}
	raw, err := m.cfg.Box.OpenOrgSecret(ctx, org, HeaderPurpose, id, sealed.Cipher, sealed.Nonce)
	if err != nil {
		return nil, fmt.Errorf("open log drain headers: %w", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("log drain headers: %w", err)
	}
	return out, nil
}

func (w *worker) stop() {
	w.cancel()
	<-w.done
	// Records still queued for a replaced or deleted configuration are not sent.
	w.c.dropped.Add(int64(len(w.queue)))
	w.sender.close()
}

func (w *worker) enqueue(r *record) {
	size := r.size()
	if w.qbytes.Add(size) <= w.m.cfg.QueueBytes {
		select {
		case w.queue <- r:
			return
		default:
		}
	}
	w.qbytes.Add(-size)
	w.c.dropped.Add(1)
}

func (w *worker) run(ctx context.Context) {
	defer close(w.done)
	batch := make([]*record, 0, w.m.cfg.BatchSize)
	timer := time.NewTimer(w.m.cfg.FlushInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-w.queue:
			w.qbytes.Add(-r.size())
			batch = append(batch, r)
			if len(batch) < w.m.cfg.BatchSize {
				continue
			}
		case <-timer.C:
			timer.Reset(w.m.cfg.FlushInterval)
			if len(batch) == 0 {
				continue
			}
		}
		w.deliver(ctx, batch)
		batch = batch[:0]
	}
}

// deliver sends a batch, retrying retryable failures with exponential backoff and full jitter.
func (w *worker) deliver(ctx context.Context, batch []*record) {
	req := buildRequest(batch, w.m.cfg.Version)
	n := int64(len(batch))
	filtered := false
	for attempt := 1; ; attempt++ {
		sctx, cancel := context.WithTimeout(ctx, w.m.cfg.Timeout)
		rejected, err := w.sender.send(sctx, req)
		cancel()
		var ee *sendError
		if err != nil && !filtered && errors.As(err, &ee) && ee.encode {
			// One record should not cost the batch: drop the ones that do not encode, count
			// them as failed, and send the rest.
			filtered = true
			var bad int64
			batch, bad = encodable(batch, w.m.cfg.Version)
			w.c.failed.Add(bad)
			if len(batch) == 0 {
				w.record(ctx, ClassRejected)
				return
			}
			req, n = buildRequest(batch, w.m.cfg.Version), int64(len(batch))
			attempt--
			continue
		}
		if err == nil {
			w.c.sent.Add(n - rejected)
			w.c.failed.Add(rejected)
			class := ""
			if rejected > 0 {
				class = ClassPartial
			}
			w.record(ctx, class)
			return
		}
		if ctx.Err() != nil {
			w.c.dropped.Add(n)
			return
		}
		var se *sendError
		if !errors.As(err, &se) {
			se = &sendError{class: ClassNetwork, retryable: true, err: err}
		}
		w.record(ctx, se.class)
		if !se.retryable || attempt >= w.m.cfg.MaxAttempts {
			w.c.failed.Add(n)
			return
		}
		wait := w.m.backoff(attempt)
		if se.retryAfter > wait {
			wait = se.retryAfter
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			w.c.dropped.Add(n)
			return
		case <-t.C:
		}
	}
}

// encodable returns the records that marshal on their own and how many did not.
func encodable(batch []*record, version string) ([]*record, int64) {
	out := batch[:0:0]
	var bad int64
	for _, r := range batch {
		if _, err := proto.Marshal(buildRequest([]*record{r}, version)); err != nil {
			bad++
			continue
		}
		out = append(out, r)
	}
	return out, bad
}

// backoff is full jitter: a random wait in [0, min(max, base*2^(attempt-1))].
func (m *Manager) backoff(attempt int) time.Duration {
	d := m.cfg.BackoffBase << min(attempt-1, 20)
	if d <= 0 || d > m.cfg.BackoffMax {
		d = m.cfg.BackoffMax
	}
	return time.Duration(rand.Int64N(int64(d) + 1))
}

// record keeps the delivery outcome (class "" is success) and persists it when the class
// changes, or at most every 30 seconds.
func (w *worker) record(ctx context.Context, class string) {
	now := w.m.cfg.Now()
	c := w.c
	c.mu.Lock()
	if class == "" {
		c.lastSuccess = now
	} else {
		c.lastError, c.lastClass = now, class
	}
	persist := c.lastClass != c.persistedClass || now.Sub(c.persisted) >= 30*time.Second
	success, failure, last := c.lastSuccess, c.lastError, c.lastClass
	if persist {
		c.persisted, c.persistedClass = now, last
	}
	c.mu.Unlock()
	if persist {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := w.m.cfg.Store.Org(w.drain.OrgID).PutLogDrainDelivery(pctx, w.drain.ID, success, failure, last); err != nil {
			w.m.cfg.Log.Warn("record log drain status", "drain", w.drain.ID, "err", err)
		}
	}
}

// Status is a drain's delivery state; d supplies the persisted part when no worker runs.
func (m *Manager) Status(d core.LogDrain) core.LogDrainStatus {
	st := core.LogDrainStatus{LastSuccessAt: d.LastSuccessAt, LastErrorAt: d.LastErrorAt, LastErrorClass: d.LastErrorClass}
	m.mu.RLock()
	c := m.status[d.ID]
	w := m.workers[d.ID]
	m.mu.RUnlock()
	if c == nil || d.OrgID == "" {
		return st
	}
	if w != nil && w.drain.OrgID != d.OrgID {
		return st
	}
	c.mu.Lock()
	st.LastSuccessAt, st.LastErrorAt, st.LastErrorClass = c.lastSuccess, c.lastError, c.lastClass
	c.mu.Unlock()
	st.Sent, st.Dropped, st.Failed = c.sent.Load(), c.dropped.Load(), c.failed.Load()
	if w != nil {
		st.Queued = len(w.queue)
	}
	return st
}
