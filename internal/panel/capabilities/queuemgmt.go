package capabilities

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
)

// The management side of queues and alarms (docs/API.md "Queue management"): definitions in
// the store, messages through the Valkey's agent as the admin user, always inside the
// environment's prefix.

var (
	errQueueNotFound = &Error{Status: http.StatusNotFound, Code: "not_found", Message: "no such queue in this environment"}
	errMsgNotFound   = &Error{Status: http.StatusNotFound, Code: "not_found", Message: "no such message (delivered, purged or expired)"}
	errAlarmNotFound = &Error{Status: http.StatusNotFound, Code: "not_found", Message: "no such pending alarm"}
	errQueueFull     = &Error{Status: http.StatusInsufficientStorage, Code: "queue_full", Message: "the project's Valkey memory limit is reached"}
	errQueueQuota    = &Error{Status: http.StatusTooManyRequests, Code: "quota_exceeded", Message: "the environment's daily message limit is reached"}
)

func disabled(name string) *Error {
	return &Error{Status: http.StatusNotFound, Code: "capability_disabled", Message: name + " is not enabled for this project"}
}

func invalidField(field, msg string) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Message: msg, Field: field}
}

// QueueView is a queue as the API shows it.
type QueueView struct {
	BindingServiceIDs   []string `json:"binding_service_ids"`
	Name                string   `json:"name"`
	Mode                string   `json:"mode"`
	ConsumerServiceID   string   `json:"consumer_service_id"`
	ConsumerServiceName string   `json:"consumer_service_name"`
	Path                string   `json:"path"`
	MaxBatchSize        int      `json:"max_batch_size"`
	MaxBatchTimeout     int      `json:"max_batch_timeout"`
	Concurrency         int      `json:"concurrency"`
	MaxAttempts         int      `json:"max_attempts"`
	TimeoutSeconds      int      `json:"timeout_seconds"`
	RetentionSeconds    int      `json:"retention_seconds"`
	// RouteToConsumers: a send without region from a node whose own cell has no consumer of this
	// queue goes to the nearest cell that has one (regional projects; moves data across regions).
	RouteToConsumers bool            `json:"route_to_consumers"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	Stats            *queues.Stats   `json:"stats"`
	Series           []queues.Minute `json:"series,omitempty"`
	// Region is the cell Stats are of (?region=; the home cell by default). Empty while the KV
	// store is a single Valkey whose region is unknown. Cells lists every cell of a regional
	// project, each with its own stats, and Warnings what a push queue needs that a cell lacks.
	Region   string          `json:"region,omitempty"`
	Cells    []QueueCellView `json:"cells,omitempty"`
	Warnings []string        `json:"warnings,omitempty"`
}

// QueueCellView is one cell's share of a queue of a regional project: messages sent to a region
// wait in its cell, and only consumers running in that cell's region receive them.
type QueueCellView struct {
	Region string `json:"region"`
	Home   bool   `json:"home"`
	Status string `json:"status"` // the cell's: provisioning | ready | failed | deleting
	// Stats is nil while the cell is not ready or did not answer.
	Stats *queues.Stats `json:"stats"`
	// HasConsumer says whether an instance of the push queue's consumer runs on a node that uses
	// this cell (null for a pull queue, which has no consumer to place).
	HasConsumer *bool `json:"has_consumer"`
}

// QueueInput creates or changes a queue; nil fields keep their value (or the default).
type QueueInput struct {
	BindingServiceIDs *[]string `json:"binding_service_ids"`
	Name              string    `json:"name"`
	Mode              *string   `json:"mode"`
	ConsumerServiceID *string   `json:"consumer_service_id"`
	Path              *string   `json:"path"`
	MaxBatchSize      *int      `json:"max_batch_size"`
	MaxBatchTimeout   *int      `json:"max_batch_timeout"`
	Concurrency       *int      `json:"concurrency"`
	MaxAttempts       *int      `json:"max_attempts"`
	TimeoutSeconds    *int      `json:"timeout_seconds"`
	RetentionSeconds  *int      `json:"retention_seconds"`
	RouteToConsumers  *bool     `json:"route_to_consumers"`
}

// scope is an environment of the project with the capability on.
type scope struct {
	namespace string
	os        store.OrgStore
	env       *core.Environment
	caps      map[string]bool
}

func (m *Manager) scope(ctx context.Context, orgID, projectID, envID, capability string) (*scope, error) {
	os := m.Store.Org(orgID)
	env, err := capabilityscope.Resolve(ctx, os, projectID, envID)
	if err != nil {
		return nil, err
	}
	if env.ProjectID != projectID || env.Status.RemovesData() {
		return nil, fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}
	caps, err := capSet(ctx, os, projectID)
	if err != nil {
		return nil, err
	}
	if !caps[capability] {
		return nil, disabled(capability)
	}
	namespace := Prefix(env.ID)
	if u, err := os.ValkeyUser(ctx, env.ID); err == nil {
		namespace = UserPrefix(u)
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	return &scope{os: os, env: env, caps: caps, namespace: namespace}, nil
}

// valkey is the project's running Valkey, its home cell (ErrNotReady otherwise): queue
// management and the alarms live there until the queue semantics follow the regions.
func (m *Manager) valkey(ctx context.Context, sc *scope) (adminExec, error) {
	return m.valkeyIn(ctx, sc, "")
}

// valkeyIn is the running Valkey cell in region ("" or the home region: the home cell). The
// commands run as admin on that cell's primary, in the environment's namespace. A preview with
// its own user exists in the home cell only.
func (m *Manager) valkeyIn(ctx context.Context, sc *scope, region string) (adminExec, error) {
	pv, err := sc.os.ProjectValkey(ctx, sc.env.ProjectID)
	if errors.Is(err, core.ErrNotFound) {
		return adminExec{}, ErrNotReady
	}
	if err != nil {
		return adminExec{}, err
	}
	c, err := m.cellOf(ctx, sc.os, pv, region)
	if err != nil {
		return adminExec{}, err
	}
	if !c.Home && sc.env.Kind == core.EnvPreview {
		return adminExec{}, &Error{Status: http.StatusUnprocessableEntity, Code: "invalid", Field: "region",
			Message: "a preview environment uses the home region's KV store only"}
	}
	if c.Status != store.ValkeyReady {
		return adminExec{}, ErrNotReady
	}
	t, err := m.target(ctx, sc.os, c.ProjectValkey)
	if err != nil {
		return adminExec{}, err
	}
	u, _, err := m.ensureUser(ctx, sc.os, sc.env, pv)
	if err != nil {
		return adminExec{}, err
	}
	sc.namespace = UserPrefix(u)
	return adminExec{m, t}, nil
}

func engineErr(err error) error {
	switch {
	case errors.Is(err, queues.ErrDurabilityUnknown):
		return &Error{Status: http.StatusServiceUnavailable, Code: "durability_unknown", Message: queues.ErrDurabilityUnknown.Error()}
	case errors.Is(err, queues.ErrFull):
		return errQueueFull
	case errors.Is(err, queues.ErrQuota):
		return errQueueQuota
	case errors.Is(err, queues.ErrNotFound):
		return errMsgNotFound
	}
	return err
}

func (m *Manager) serviceNames(ctx context.Context, sc *scope) map[string]string {
	out := map[string]string{}
	svcs, err := sc.os.Services(ctx, sc.env.ProjectID)
	if err != nil {
		return out
	}
	for _, s := range svcs {
		out[s.ID] = s.Name
	}
	return out
}

func view(q *store.Queue, names map[string]string) *QueueView {
	return &QueueView{BindingServiceIDs: q.BindingServiceIDs, Name: q.Name, Mode: q.Mode, ConsumerServiceID: q.ConsumerServiceID, ConsumerServiceName: names[q.ConsumerServiceID],
		Path: q.Path, MaxBatchSize: q.MaxBatchSize, MaxBatchTimeout: q.MaxBatchTimeout, Concurrency: q.Concurrency,
		MaxAttempts: q.MaxAttempts, TimeoutSeconds: q.TimeoutSeconds, RetentionSeconds: q.RetentionSeconds, RouteToConsumers: q.RouteToConsumers,
		CreatedAt: q.CreatedAt, UpdatedAt: q.UpdatedAt}
}

// Queues lists the environment's queues with their stats (null while the Valkey is not ready).
func (m *Manager) Queues(ctx context.Context, orgID, projectID, envID string) ([]QueueView, error) {
	return m.QueuesIn(ctx, orgID, projectID, envID, "")
}

// QueuesIn is Queues with the stats of the cell in region ("" or the home region: the home
// cell); a regional project's queues also carry every cell's stats.
func (m *Manager) QueuesIn(ctx context.Context, orgID, projectID, envID, region string) ([]QueueView, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityQueues)
	if err != nil {
		return nil, err
	}
	defs, err := sc.os.Queues(ctx, sc.env.ID)
	if err != nil {
		return nil, err
	}
	names := m.serviceNames(ctx, sc)
	ex, vkErr := m.valkeyIn(ctx, sc, region)
	if vkErr != nil && region != "" && !errors.Is(vkErr, ErrNotReady) {
		return nil, vkErr // no such cell
	}
	cells := m.cellSet(ctx, sc)
	out := []QueueView{}
	now := m.now()
	for i := range defs {
		if isPlatformName(defs[i].Name) {
			continue
		}
		v := view(&defs[i], names)
		v.Region = cells.regionOf(region)
		if vkErr == nil {
			if st, _, err := queues.ReadStats(ctx, ex, sc.def(&defs[i]), now); err == nil {
				v.Stats = st
			}
		}
		v.Cells, v.Warnings = cells.views(ctx, m, sc, &defs[i], now)
		out = append(out, *v)
	}
	return out, nil
}

func (m *Manager) loadQueue(ctx context.Context, sc *scope, name string) (*store.Queue, error) {
	if !queues.ValidName(name) {
		return nil, errQueueNotFound
	}
	q, err := sc.os.Queue(ctx, sc.env.ID, name)
	if errors.Is(err, core.ErrNotFound) {
		return nil, errQueueNotFound
	}
	return q, err
}

// Queue returns one queue with its stats and the last hour per minute.
func (m *Manager) Queue(ctx context.Context, orgID, projectID, envID, name string) (*QueueView, error) {
	return m.QueueIn(ctx, orgID, projectID, envID, name, "")
}

// QueueIn is Queue for the cell in region ("" or the home region: the home cell).
func (m *Manager) QueueIn(ctx context.Context, orgID, projectID, envID, name, region string) (*QueueView, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityQueues)
	if err != nil {
		return nil, err
	}
	q, err := m.loadQueue(ctx, sc, name)
	if err != nil {
		return nil, err
	}
	v := view(q, m.serviceNames(ctx, sc))
	ex, err := m.valkeyIn(ctx, sc, region)
	if err != nil && region != "" && !errors.Is(err, ErrNotReady) {
		return nil, err
	}
	cells := m.cellSet(ctx, sc)
	v.Region = cells.regionOf(region)
	if err == nil {
		if st, series, err := queues.ReadStats(ctx, ex, sc.def(q), m.now()); err == nil {
			v.Stats, v.Series = st, series
		}
	}
	v.Cells, v.Warnings = cells.views(ctx, m, sc, q, m.now())
	return v, nil
}

// apply validates in onto q (a new queue has the defaults already).
func applyInput(q *store.Queue, in QueueInput) error {
	if in.BindingServiceIDs != nil {
		if len(*in.BindingServiceIDs) > 100 {
			return invalidField("binding_service_ids", "At most 100 services may be bound.")
		}
		q.BindingServiceIDs = slices.Clone(*in.BindingServiceIDs)
		slices.Sort(q.BindingServiceIDs)
		q.BindingServiceIDs = slices.Compact(q.BindingServiceIDs)
	}
	if in.Mode != nil {
		q.Mode = *in.Mode
	}
	if in.ConsumerServiceID != nil {
		q.ConsumerServiceID = *in.ConsumerServiceID
	}
	if in.Path != nil {
		q.Path = *in.Path
	}
	if in.RouteToConsumers != nil {
		q.RouteToConsumers = *in.RouteToConsumers
	}
	set := func(dst *int, v *int, field string, lo, hi int) error {
		if v == nil {
			return nil
		}
		if *v < lo || *v > hi {
			return invalidField(field, fmt.Sprintf("%s must be %d to %d", field, lo, hi))
		}
		*dst = *v
		return nil
	}
	for _, f := range []struct {
		dst    *int
		v      *int
		field  string
		lo, hi int
	}{
		{&q.MaxBatchSize, in.MaxBatchSize, "max_batch_size", 1, queues.MaxBatchSize},
		{&q.MaxBatchTimeout, in.MaxBatchTimeout, "max_batch_timeout", 0, int(queues.MaxBatchWait / time.Second)},
		{&q.Concurrency, in.Concurrency, "concurrency", 1, queues.MaxConcurrency},
		{&q.MaxAttempts, in.MaxAttempts, "max_attempts", 1, queues.MaxMaxAttempts},
		{&q.TimeoutSeconds, in.TimeoutSeconds, "timeout_seconds", 1, int(queues.MaxTimeout / time.Second)},
		{&q.RetentionSeconds, in.RetentionSeconds, "retention_seconds", int(queues.MinRetention / time.Second), int(queues.DefaultRetention / time.Second)},
	} {
		if err := set(f.dst, f.v, f.field, f.lo, f.hi); err != nil {
			return err
		}
	}
	switch q.Mode {
	case queues.ModePush:
		if q.ConsumerServiceID == "" {
			return invalidField("consumer_service_id", "a push queue needs a consumer service")
		}
		if !validPath(q.Path) {
			return invalidField("path", "path must start with / (at most 512 bytes, no spaces)")
		}
	case queues.ModePull:
		q.ConsumerServiceID, q.Path = "", ""
	default:
		return invalidField("mode", "mode must be push or pull")
	}
	return nil
}

func validPath(p string) bool {
	if !strings.HasPrefix(p, "/") || len(p) > 512 || strings.HasPrefix(p, "//") {
		return false
	}
	for _, r := range p {
		if r <= ' ' || r == 0x7f || r == '#' {
			return false
		}
	}
	return true
}

// consumerErr turns a missing consumer service into a field error.
func consumerErr(err error) error {
	if errors.Is(err, core.ErrNotFound) {
		return invalidField("consumer_service_id", "no such service in this project")
	}
	return err
}

// CreateQueue stores a new queue definition.
func (m *Manager) CreateQueue(ctx context.Context, orgID, projectID, envID string, in QueueInput, by string) (*QueueView, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityQueues)
	if err != nil {
		return nil, err
	}
	if !queues.ValidName(in.Name) {
		return nil, invalidField("name", "name must be 1 to 63 lowercase letters, digits, - or _, starting with a letter or digit")
	}
	q := &store.Queue{EnvironmentID: sc.env.ID, Name: in.Name, Mode: queues.ModePush, MaxBatchSize: queues.DefaultBatchSize,
		MaxBatchTimeout: int(queues.DefaultBatchWait / time.Second), Concurrency: queues.DefaultConcurrency,
		MaxAttempts: queues.DefaultMaxAttempts, TimeoutSeconds: int(queues.DefaultTimeout / time.Second),
		RetentionSeconds: int(queues.DefaultRetention / time.Second), CreatedBy: by, CreatedAt: m.now()}
	if in.Mode == nil && in.ConsumerServiceID == nil {
		q.Mode = queues.ModePull
	}
	if err := applyInput(q, in); err != nil {
		return nil, err
	}
	err = sc.os.CreateQueue(ctx, q, queues.MaxQueuesPerEnv)
	switch {
	case errors.Is(err, core.ErrConflict):
		return nil, &Error{Status: http.StatusConflict, Code: "conflict", Message: "a queue with this name exists", Field: "name"}
	case errors.Is(err, core.ErrQuotaExceeded):
		return nil, &Error{Status: http.StatusTooManyRequests, Code: "quota_exceeded", Message: fmt.Sprintf("at most %d queues per environment", queues.MaxQueuesPerEnv)}
	case err != nil:
		return nil, consumerErr(err)
	}
	m.envChanged(orgID, sc.env.ID)
	return m.Queue(ctx, orgID, projectID, envID, q.Name)
}

// UpdateQueue changes a queue; it returns the changed field names (audit).
func (m *Manager) UpdateQueue(ctx context.Context, orgID, projectID, envID, name string, in QueueInput) (*QueueView, []string, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityQueues)
	if err != nil {
		return nil, nil, err
	}
	cur, err := m.loadQueue(ctx, sc, name)
	if err != nil {
		return nil, nil, err
	}
	next := *cur
	if err := applyInput(&next, in); err != nil {
		return nil, nil, err
	}
	var changed []string
	if !slices.Equal(cur.BindingServiceIDs, next.BindingServiceIDs) {
		changed = append(changed, "binding_service_ids")
	}
	for _, f := range []struct {
		name string
		a, b any
	}{{"mode", cur.Mode, next.Mode}, {"consumer_service_id", cur.ConsumerServiceID, next.ConsumerServiceID}, {"path", cur.Path, next.Path},
		{"max_batch_size", cur.MaxBatchSize, next.MaxBatchSize}, {"max_batch_timeout", cur.MaxBatchTimeout, next.MaxBatchTimeout},
		{"concurrency", cur.Concurrency, next.Concurrency}, {"max_attempts", cur.MaxAttempts, next.MaxAttempts},
		{"timeout_seconds", cur.TimeoutSeconds, next.TimeoutSeconds}, {"retention_seconds", cur.RetentionSeconds, next.RetentionSeconds},
		{"route_to_consumers", cur.RouteToConsumers, next.RouteToConsumers}} {
		if f.a != f.b {
			changed = append(changed, f.name)
		}
	}
	if len(changed) > 0 {
		next.UpdatedAt = m.now()
		if err := sc.os.UpdateQueue(ctx, &next); err != nil {
			return nil, nil, consumerErr(err)
		}
		m.envChanged(orgID, sc.env.ID)
	}
	v, err := m.Queue(ctx, orgID, projectID, envID, name)
	return v, changed, err
}

// DeleteQueue removes the definition and, when the Valkey runs, every message of the queue
// (otherwise they expire with their retention).
func (m *Manager) DeleteQueue(ctx context.Context, orgID, projectID, envID, name string) error {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityQueues)
	if err != nil {
		return err
	}
	q, err := m.loadQueue(ctx, sc, name)
	if err != nil {
		return err
	}
	if err := sc.os.DeleteQueue(ctx, sc.env.ID, q.Name); err != nil {
		return err
	}
	m.envChanged(orgID, sc.env.ID)
	for _, region := range m.cellSet(ctx, sc).deleteRegions() {
		if ex, err := m.valkeyIn(ctx, sc, region); err == nil {
			if err := queues.DeleteData(ctx, ex, sc.def(q)); err != nil {
				m.log().Warn("delete queue data", "environment", sc.env.ID, "queue", q.Name, "region", region, "err", err)
			}
		}
	}
	return nil
}

// SendResult is a sent message.
type SendResult struct {
	ID           string `json:"id"`
	Deduplicated bool   `json:"deduplicated"`
	// Region is the cell the message went to (a regional project only).
	Region string `json:"region,omitempty"`
}

// SendMessage stores a message as an app would (a member's test message).
func (m *Manager) SendMessage(ctx context.Context, orgID, projectID, envID, name string, in queues.MessageInput) (*SendResult, error) {
	return m.SendMessageIn(ctx, orgID, projectID, envID, name, "", in)
}

// SendMessageIn sends the test message to the cell in region ("" or the home region: the home
// cell). Dedup, the daily limit and the memory limit are the cell's own.
func (m *Manager) SendMessageIn(ctx context.Context, orgID, projectID, envID, name, region string, in queues.MessageInput) (*SendResult, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityQueues)
	if err != nil {
		return nil, err
	}
	q, err := m.loadQueue(ctx, sc, name)
	if err != nil {
		return nil, err
	}
	msg, ierr := queues.ParseMessage(in, nil, "")
	if ierr != nil {
		if ierr.TooLarge {
			return nil, &Error{Status: http.StatusRequestEntityTooLarge, Code: "too_large", Message: ierr.Msg, Field: ierr.Field}
		}
		return nil, invalidField(ierr.Field, ierr.Msg)
	}
	ex, err := m.valkeyIn(ctx, sc, region)
	if err != nil {
		return nil, err
	}
	key, err := envsecrets.Key(ctx, m.Box, sc.os, sc.env.ID, store.SecretQueueKey)
	if err != nil {
		return nil, err
	}
	id := queues.NewID()
	sealed, err := queues.Seal(key, m.aad(sc, q.Name, id), msg.Payload)
	if err != nil {
		return nil, err
	}
	got, dup, err := queues.Publish(ctx, ex, sc.def(q), queues.New{ID: id, Sealed: sealed, Size: len(msg.Payload.Body), Delay: msg.Delay,
		DedupID: msg.DedupID}, m.now(), m.queueMessagesPerDay())
	if err != nil {
		return nil, engineErr(err)
	}
	return &SendResult{ID: got, Deduplicated: dup, Region: m.cellSet(ctx, sc).regionOf(region)}, nil
}

func (m *Manager) aad(sc *scope, queue, id string) queues.AAD {
	return queues.AAD{Org: sc.os.OrgID(), Project: sc.env.ProjectID, Env: sc.env.ID, Queue: queue, ID: id}
}

// MessageView is one stored message (members: with its body).
type MessageView struct {
	ID          string          `json:"id"`
	Key         string          `json:"key,omitempty"` // alarms
	Attempts    int             `json:"attempts"`
	PublishedAt time.Time       `json:"published_at"`
	State       string          `json:"state"`
	Body        json.RawMessage `json:"body"`
	ContentType string          `json:"content_type"`
	LastStatus  int             `json:"last_status"`
	LastError   string          `json:"last_error"`
	Reason      string          `json:"reason"`
	DeadAt      *time.Time      `json:"dead_at"`
	Size        int             `json:"size"`
}

func info(in *queues.Info) MessageView {
	v := MessageView{ID: in.ID, Key: in.AlarmKey, Attempts: in.Attempts, PublishedAt: in.Published, State: in.State,
		LastStatus: in.LastStatus, LastError: in.LastError, Reason: in.Reason, Size: in.Size}
	if !in.DeadAt.IsZero() {
		at := in.DeadAt
		v.DeadAt = &at
	}
	return v
}

// queueOf loads the queue (or the alarm queue) of a scope for the data routes.
func (m *Manager) queueOf(ctx context.Context, orgID, projectID, envID, name string) (*scope, *store.Queue, adminExec, error) {
	return m.queueOfIn(ctx, orgID, projectID, envID, name, "")
}

// queueOfIn is queueOf in the cell of region; the alarm queue is always the home cell's.
func (m *Manager) queueOfIn(ctx context.Context, orgID, projectID, envID, name, region string) (*scope, *store.Queue, adminExec, error) {
	capName := core.CapabilityQueues
	if name == queues.AlarmQueue {
		capName = core.CapabilityAlarms
	}
	sc, err := m.scope(ctx, orgID, projectID, envID, capName)
	if err != nil {
		return nil, nil, adminExec{}, err
	}
	var q *store.Queue
	if name == queues.AlarmQueue {
		q, err = m.alarmQueue(ctx, sc)
	} else {
		q, err = m.loadQueue(ctx, sc, name)
	}
	if err != nil {
		return nil, nil, adminExec{}, err
	}
	if name == queues.AlarmQueue {
		region = ""
	}
	ex, err := m.valkeyIn(ctx, sc, region)
	return sc, q, ex, err
}

// Message returns a stored message with its body.
func (m *Manager) Message(ctx context.Context, orgID, projectID, envID, name, id string) (*MessageView, error) {
	return m.MessageIn(ctx, orgID, projectID, envID, name, id, "")
}

// MessageIn is Message in the cell of region ("": home). The management routes below that take
// a region work on that cell only; the alarm queue ignores it (alarms live in the home cell).
func (m *Manager) MessageIn(ctx context.Context, orgID, projectID, envID, name, id, region string) (*MessageView, error) {
	sc, q, ex, err := m.queueOfIn(ctx, orgID, projectID, envID, name, region)
	if err != nil {
		return nil, err
	}
	if !queues.ValidID(id) {
		return nil, errMsgNotFound
	}
	in, err := queues.GetMessage(ctx, ex, sc.def(q), id)
	if err != nil {
		return nil, engineErr(err)
	}
	v := info(in)
	key, err := envsecrets.Key(ctx, m.Box, sc.os, sc.env.ID, store.SecretQueueKey)
	if err != nil {
		return nil, err
	}
	p, err := queues.Open(key, m.aad(sc, q.Name, id), in.Sealed)
	if err != nil {
		return nil, err
	}
	v.Body, v.ContentType = queues.Body(p), p.ContentType
	return &v, nil
}

// Deliveries returns the newest delivery records.
func (m *Manager) Deliveries(ctx context.Context, orgID, projectID, envID, name string, limit int) ([]queues.Delivery, error) {
	return m.DeliveriesIn(ctx, orgID, projectID, envID, name, "", limit)
}

// DeliveriesIn is Deliveries in the cell of region.
func (m *Manager) DeliveriesIn(ctx context.Context, orgID, projectID, envID, name, region string, limit int) ([]queues.Delivery, error) {
	sc, q, ex, err := m.queueOfIn(ctx, orgID, projectID, envID, name, region)
	if err != nil {
		return nil, err
	}
	return queues.Deliveries(ctx, ex, sc.def(q), limit)
}

// DeadView is a dead-lettered message (no body).
type DeadView = MessageView

// DeadLetters lists the DLQ newest first; cursor is the previous page's next.
func (m *Manager) DeadLetters(ctx context.Context, orgID, projectID, envID, name, cursor string, limit int) ([]DeadView, string, error) {
	return m.DeadLettersIn(ctx, orgID, projectID, envID, name, "", cursor, limit)
}

// DeadLettersIn is DeadLetters in the cell of region.
func (m *Manager) DeadLettersIn(ctx context.Context, orgID, projectID, envID, name, region, cursor string, limit int) ([]DeadView, string, error) {
	sc, q, ex, err := m.queueOfIn(ctx, orgID, projectID, envID, name, region)
	if err != nil {
		return nil, "", err
	}
	off, err := offset(cursor)
	if err != nil {
		return nil, "", err
	}
	ins, next, err := queues.DeadLetters(ctx, ex, sc.def(q), off, limit)
	if err != nil {
		return nil, "", err
	}
	out := make([]DeadView, 0, len(ins))
	for i := range ins {
		out = append(out, info(&ins[i]))
	}
	return out, nextCursor(next), nil
}

func offset(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 0 || n > 1_000_000 {
		return 0, invalidField("cursor", "cursor must be the next value of the previous page")
	}
	return n, nil
}

func nextCursor(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func checkIDs(ids []string, all bool) error {
	if all {
		return nil
	}
	if len(ids) == 0 || len(ids) > 1000 {
		return invalidField("ids", "give 1 to 1000 ids, or all: true")
	}
	for _, id := range ids {
		if !queues.ValidID(id) {
			return invalidField("ids", "not a message id: "+cut(id, 40))
		}
	}
	return nil
}

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Replay puts dead-lettered messages back with their attempts reset.
func (m *Manager) Replay(ctx context.Context, orgID, projectID, envID, name string, ids []string, all bool) (int, error) {
	return m.ReplayIn(ctx, orgID, projectID, envID, name, "", ids, all)
}

// ReplayIn is Replay in the cell of region.
func (m *Manager) ReplayIn(ctx context.Context, orgID, projectID, envID, name, region string, ids []string, all bool) (int, error) {
	if err := checkIDs(ids, all); err != nil {
		return 0, err
	}
	sc, q, ex, err := m.queueOfIn(ctx, orgID, projectID, envID, name, region)
	if err != nil {
		return 0, err
	}
	total := 0
	for range 100 { // all: 1000 per call
		n, err := queues.Replay(ctx, ex, sc.def(q), m.now(), all, ids...)
		total += n
		if err != nil {
			return total, engineErr(err)
		}
		if !all || n == 0 {
			break
		}
	}
	return total, nil
}

// Purge deletes dead-lettered messages.
func (m *Manager) Purge(ctx context.Context, orgID, projectID, envID, name string, ids []string, all bool) (int, error) {
	return m.PurgeIn(ctx, orgID, projectID, envID, name, "", ids, all)
}

// PurgeIn is Purge in the cell of region.
func (m *Manager) PurgeIn(ctx context.Context, orgID, projectID, envID, name, region string, ids []string, all bool) (int, error) {
	if err := checkIDs(ids, all); err != nil {
		return 0, err
	}
	sc, q, ex, err := m.queueOfIn(ctx, orgID, projectID, envID, name, region)
	if err != nil {
		return 0, err
	}
	total := 0
	for range 100 {
		n, err := queues.Purge(ctx, ex, sc.def(q), all, ids...)
		total += n
		if err != nil {
			return total, engineErr(err)
		}
		if !all || n == 0 {
			break
		}
	}
	return total, nil
}

// ---- alarms ----

// AlarmTarget is where an environment's alarms are delivered.
type AlarmTarget struct {
	ConsumerServiceID   string    `json:"consumer_service_id"`
	ConsumerServiceName string    `json:"consumer_service_name"`
	Path                string    `json:"path"`
	TimeoutSeconds      int       `json:"timeout_seconds"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// AlarmItem is a pending alarm.
type AlarmItem struct {
	Key           string    `json:"key"`
	ScheduledTime time.Time `json:"scheduled_time"`
	ID            string    `json:"id"`
}

// AlarmsView is GET .../alarms.
type AlarmsView struct {
	Target *AlarmTarget    `json:"target"`
	Stats  *queues.Stats   `json:"stats"`
	Items  []AlarmItem     `json:"items"`
	Next   string          `json:"next"`
	Series []queues.Minute `json:"series,omitempty"`
}

// AlarmTargetInput sets the alarm target.
type AlarmTargetInput struct {
	ConsumerServiceID string `json:"consumer_service_id"`
	Path              string `json:"path"`
	TimeoutSeconds    *int   `json:"timeout_seconds"`
}

// alarmQueue is the environment's alarm queue definition; without a target it is a pull
// queue that nobody pulls, so due alarms wait in it.
func (m *Manager) alarmQueue(ctx context.Context, sc *scope) (*store.Queue, error) {
	q, err := sc.os.Queue(ctx, sc.env.ID, queues.AlarmQueue)
	if errors.Is(err, core.ErrNotFound) {
		return &store.Queue{EnvironmentID: sc.env.ID, Name: queues.AlarmQueue, Mode: queues.ModePull,
			TimeoutSeconds: int(queues.DefaultTimeout / time.Second)}, nil
	}
	return q, err
}

// Alarms lists the environment's pending alarms with the target and the stats.
func (m *Manager) Alarms(ctx context.Context, orgID, projectID, envID, cursor string, limit int) (*AlarmsView, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityAlarms)
	if err != nil {
		return nil, err
	}
	off, err := offset(cursor)
	if err != nil {
		return nil, err
	}
	q, err := m.alarmQueue(ctx, sc)
	if err != nil {
		return nil, err
	}
	v := &AlarmsView{Items: []AlarmItem{}}
	if q.Mode == queues.ModePush {
		v.Target = &AlarmTarget{ConsumerServiceID: q.ConsumerServiceID, ConsumerServiceName: m.serviceNames(ctx, sc)[q.ConsumerServiceID],
			Path: q.Path, TimeoutSeconds: q.TimeoutSeconds, UpdatedAt: q.UpdatedAt}
	}
	ex, err := m.valkey(ctx, sc)
	if err != nil {
		return v, nil // definitions only while the Valkey is not ready
	}
	d := sc.def(q)
	if st, series, err := queues.ReadStats(ctx, ex, d, m.now()); err == nil {
		v.Stats, v.Series = st, series
	}
	items, next, err := queues.Alarms(ctx, ex, d, off, limit)
	if err != nil {
		return nil, err
	}
	for _, a := range items {
		v.Items = append(v.Items, AlarmItem{Key: a.Key, ScheduledTime: a.At, ID: a.ID})
	}
	v.Next = nextCursor(next)
	return v, nil
}

// SetAlarmTarget sets where the environment's alarms are delivered.
func (m *Manager) SetAlarmTarget(ctx context.Context, orgID, projectID, envID string, in AlarmTargetInput, by string) (*AlarmsView, error) {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityAlarms)
	if err != nil {
		return nil, err
	}
	q := &store.Queue{EnvironmentID: sc.env.ID, Name: queues.AlarmQueue, Mode: queues.ModePush, ConsumerServiceID: in.ConsumerServiceID,
		Path: in.Path, MaxBatchSize: 1, Concurrency: queues.DefaultConcurrency, MaxAttempts: queues.AlarmAttempts,
		TimeoutSeconds: int(queues.DefaultTimeout / time.Second), RetentionSeconds: int(queues.DefaultRetention / time.Second),
		CreatedBy: by, CreatedAt: m.now(), UpdatedAt: m.now()}
	if in.TimeoutSeconds != nil {
		if *in.TimeoutSeconds < 1 || *in.TimeoutSeconds > int(queues.MaxTimeout/time.Second) {
			return nil, invalidField("timeout_seconds", "timeout_seconds must be 1 to 900")
		}
		q.TimeoutSeconds = *in.TimeoutSeconds
	}
	if q.ConsumerServiceID == "" {
		return nil, invalidField("consumer_service_id", "the alarm target needs a service")
	}
	if !validPath(q.Path) {
		return nil, invalidField("path", "path must start with / (at most 512 bytes, no spaces)")
	}
	if _, err := sc.os.Queue(ctx, sc.env.ID, queues.AlarmQueue); err == nil {
		err = sc.os.UpdateQueue(ctx, q)
		if err != nil {
			return nil, consumerErr(err)
		}
	} else if errors.Is(err, core.ErrNotFound) {
		if err := sc.os.CreateQueue(ctx, q, 0); err != nil {
			return nil, consumerErr(err)
		}
	} else {
		return nil, err
	}
	m.envChanged(orgID, sc.env.ID)
	return m.Alarms(ctx, orgID, projectID, envID, "", 50)
}

// DeleteAlarmTarget removes the target; due alarms wait until one is set again.
func (m *Manager) DeleteAlarmTarget(ctx context.Context, orgID, projectID, envID string) error {
	sc, err := m.scope(ctx, orgID, projectID, envID, core.CapabilityAlarms)
	if err != nil {
		return err
	}
	if err := sc.os.DeleteQueue(ctx, sc.env.ID, queues.AlarmQueue); err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	m.envChanged(orgID, sc.env.ID)
	return nil
}

// CancelAlarm deletes a pending alarm.
func (m *Manager) CancelAlarm(ctx context.Context, orgID, projectID, envID, key string) error {
	if !queues.ValidAlarmKey(key) {
		return errAlarmNotFound
	}
	sc, q, ex, err := m.queueOf(ctx, orgID, projectID, envID, queues.AlarmQueue)
	if err != nil {
		return err
	}
	if err := queues.CancelAlarm(ctx, ex, sc.def(q), key); err != nil {
		if errors.Is(err, queues.ErrNotFound) {
			return errAlarmNotFound
		}
		return err
	}
	return nil
}

// ResourceBindingsChanged refreshes all deployment networks sharing a resource scope.
func (m *Manager) ResourceBindingsChanged(org, env string) { m.envChanged(org, env) }
