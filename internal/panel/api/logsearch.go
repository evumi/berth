package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/logdrains"
	"github.com/evumi/berth/internal/panel/runtimelogs"
	"github.com/evumi/berth/internal/panel/store"
)

// RuntimeLogHistory is the stored runtime log policy (*runtimelogs.Collector).
type RuntimeLogHistory interface {
	Persist() bool
	Retention() (days int, serviceMaxBytes, orgMaxBytes int64)
	ReceivedSince() time.Time
}

// LogDrains manages an org's OTLP log drains (*logdrains.Manager). Every call takes the
// caller's org-scoped store.
type LogDrains interface {
	List(ctx context.Context, os store.OrgStore) ([]logdrains.View, error)
	Get(ctx context.Context, os store.OrgStore, id string) (*logdrains.View, error)
	Create(ctx context.Context, os store.OrgStore, in logdrains.Input, userID string) (*logdrains.View, error)
	Update(ctx context.Context, os store.OrgStore, id string, in logdrains.Input) (*logdrains.View, error)
	Delete(ctx context.Context, os store.OrgStore, id string) error
	Test(ctx context.Context, os store.OrgStore, id string) (core.LogDrainTestResult, error)
}

const defaultLogSearchRange = time.Hour

// Log search, context and drain-test throttles: per user, 2 searches at a time and 60 a
// minute (search and context together); a drain test 10 times a minute per drain and per user.
const (
	logSearchConcurrent = 2
	logSearchPerMinute  = 60
	drainTestsPerMinute = 10
)

type logLimits struct {
	once     sync.Once
	searches revealLimiter
	tests    revealLimiter
	mu       sync.Mutex
	running  map[string]int
}

func (l *logLimits) init() {
	l.once.Do(func() {
		l.searches.limit, l.searches.window = logSearchPerMinute, time.Minute
		l.tests.limit, l.tests.window = drainTestsPerMinute, time.Minute
		l.running = map[string]int{}
	})
}

// beginSearch admits one search or context request of the caller, or writes the 429. The
// returned func ends it.
func (s *server) beginSearch(w http.ResponseWriter, r *http.Request) (func(), bool) {
	l := &s.logLimits
	l.init()
	user := s.user(r).ID
	if ok, wait := l.searches.allow(user, s.now()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many log searches; wait before retrying"))
		return nil, false
	}
	l.mu.Lock()
	if l.running[user] >= logSearchConcurrent {
		l.mu.Unlock()
		s.writeError(w, r, rateLimited(w, time.Second, "too many log searches at once; wait for one to finish"))
		return nil, false
	}
	l.running[user]++
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		if l.running[user]--; l.running[user] <= 0 {
			delete(l.running, user)
		}
		l.mu.Unlock()
	}, true
}

type logRetention struct {
	Enabled         bool  `json:"enabled"`
	Days            int   `json:"days"`
	ServiceMaxBytes int64 `json:"service_max_bytes"`
	OrgMaxBytes     int64 `json:"org_max_bytes"`
}

func (s *server) logRetention(w http.ResponseWriter, r *http.Request) {
	if _, _, err := s.serviceEnv(r.Context(), r, s.org(r)); err != nil {
		s.writeError(w, r, err)
		return
	}
	out := logRetention{}
	if h := s.d.RuntimeLogs; h != nil && h.Persist() {
		out.Enabled = true
		out.Days, out.ServiceMaxBytes, out.OrgMaxBytes = h.Retention()
	}
	writeJSON(w, http.StatusOK, out)
}

func queryTime(r *http.Request, name string) (time.Time, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, invalid(name, name+" must be an RFC 3339 time")
	}
	return t.UTC(), nil
}

type runtimeSearchPage struct {
	runtimelogs.Page
	RetentionDays int `json:"retention_days"`
}

type buildSearchPage struct {
	runtimelogs.BuildPage
	RetentionDays int `json:"retention_days"`
}

func (s *server) searchLogs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	h := s.d.RuntimeLogs
	// Build logs have their own retention policy and need no runtime collector.
	build := r.URL.Query().Get("source") == "build"
	if !build && (h == nil || !h.Persist()) {
		s.writeError(w, r, unavailable("log history"))
		return
	}
	end, ok := s.beginSearch(w, r)
	if !ok {
		return
	}
	defer end()
	qv := r.URL.Query()
	from, err := queryTime(r, "from")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	to, err := queryTime(r, "to")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if to.IsZero() {
		to = s.now().UTC()
	}
	if from.IsZero() {
		from = to.Add(-defaultLogSearchRange)
	}
	if !from.Before(to) {
		s.writeError(w, r, invalid("from", "from must be before to"))
		return
	}
	var oldest time.Time
	var days int
	if !build {
		oldest = h.ReceivedSince()
		days, _, _ = h.Retention()
		if from.Before(oldest) {
			from = oldest
		}
	}
	limit, err := queryInt(r, "limit", runtimelogs.DefaultLimit, 1, runtimelogs.MaxLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	q := runtimelogs.Query{ServiceID: svc.ID, EnvironmentID: env.ID, InstanceID: qv.Get("instance"), NodeID: qv.Get("node"),
		Stream: qv.Get("stream"), From: from, To: to, Text: qv.Get("q"), Regex: qv.Get("regex") == "1", Limit: limit,
		Cursor: qv.Get("cursor"), ReceivedSince: oldest}
	switch qv.Get("source") {
	case "", "runtime":
		p, err := runtimelogs.Search(ctx, os, q)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, runtimeSearchPage{Page: p, RetentionDays: days})
	case "build":
		p, err := runtimelogs.SearchBuild(ctx, os, q)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, buildSearchPage{BuildPage: p, RetentionDays: days})
	default:
		s.writeError(w, r, invalid("source", "source must be runtime or build"))
	}
}

func (s *server) logContext(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, env, err := s.serviceEnv(ctx, r, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	h := s.d.RuntimeLogs
	if h == nil || !h.Persist() {
		s.writeError(w, r, unavailable("log history"))
		return
	}
	end, ok := s.beginSearch(w, r)
	if !ok {
		return
	}
	defer end()
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id <= 0 {
		s.writeError(w, r, invalid("id", "id must be the id of a stored log line"))
		return
	}
	before, err := queryInt(r, "before", 25, 0, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	after, err := queryInt(r, "after", 25, 0, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	hits, anchor, err := runtimelogs.Context(ctx, os, svc.ID, env.ID, id, before, after, h.ReceivedSince())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": hits, "anchor": anchor})
}

const logDrainBodyLimit = 128 << 10

func (s *server) logDrains(w http.ResponseWriter, r *http.Request) (LogDrains, bool) {
	if s.d.LogDrains == nil {
		s.writeError(w, r, unavailable("log drains"))
		return nil, false
	}
	return s.d.LogDrains, true
}

func (s *server) listLogDrains(w http.ResponseWriter, r *http.Request) {
	m, ok := s.logDrains(w, r)
	if !ok {
		return
	}
	l, err := m.List(r.Context(), s.org(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !isOwner(r) {
		for i := range l {
			l[i].Endpoint = endpointForAudit(l[i].Endpoint)
		}
	}
	writeJSON(w, http.StatusOK, items(l))
}

// drain resolves {drain} in the caller's org before anything else, so another org's id is
// 404 whether or not drains are configured.
func (s *server) drain(w http.ResponseWriter, r *http.Request) (LogDrains, *core.LogDrain, bool) {
	d, err := s.org(r).LogDrain(r.Context(), chi.URLParam(r, "drain"))
	if err != nil {
		s.writeError(w, r, err)
		return nil, nil, false
	}
	m, ok := s.logDrains(w, r)
	return m, d, ok
}

func (s *server) getLogDrain(w http.ResponseWriter, r *http.Request) {
	m, d, ok := s.drain(w, r)
	if !ok {
		return
	}
	v, err := m.Get(r.Context(), s.org(r), d.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !isOwner(r) {
		v.Endpoint = endpointForAudit(v.Endpoint)
	}
	writeJSON(w, http.StatusOK, v)
}

// isOwner reports whether the caller owns the route's org.
func isOwner(r *http.Request) bool {
	m := auth.MembershipFrom(r.Context())
	return m != nil && m.Role == core.RoleOwner
}

// endpointForAudit drops the query: some ingests take keys there, and the audit log and
// members (who see drains but cannot edit them) are a wider audience than the drain's owners.
func endpointForAudit(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery, u.ForceQuery = "", false
	return u.String()
}

func drainAuditMeta(v *logdrains.View) map[string]any {
	names := make([]string, 0, len(v.Headers))
	for _, h := range v.Headers {
		names = append(names, h.Name)
	}
	return map[string]any{"name": v.Name, "protocol": v.Protocol, "endpoint": endpointForAudit(v.Endpoint), "headers": names,
		"projects": v.ProjectIDs, "include_build_logs": v.IncludeBuildLogs, "enabled": v.Enabled}
}

func (s *server) createLogDrain(w http.ResponseWriter, r *http.Request) {
	m, ok := s.logDrains(w, r)
	if !ok {
		return
	}
	var in logdrains.Input
	if err := decode(w, r, &in, logDrainBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	v, err := m.Create(r.Context(), os, in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "log_drain.create", "log_drain:"+v.ID, drainAuditMeta(v))
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) updateLogDrain(w http.ResponseWriter, r *http.Request) {
	m, d, ok := s.drain(w, r)
	if !ok {
		return
	}
	var in logdrains.Input
	if err := decode(w, r, &in, logDrainBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	v, err := m.Update(r.Context(), os, d.ID, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "log_drain.update", "log_drain:"+v.ID, drainAuditMeta(v))
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deleteLogDrain(w http.ResponseWriter, r *http.Request) {
	m, d, ok := s.drain(w, r)
	if !ok {
		return
	}
	os := s.org(r)
	if err := m.Delete(r.Context(), os, d.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "log_drain.delete", "log_drain:"+d.ID, map[string]any{"name": d.Name, "endpoint": endpointForAudit(d.Endpoint)})
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) testLogDrain(w http.ResponseWriter, r *http.Request) {
	m, d, ok := s.drain(w, r)
	if !ok {
		return
	}
	// Each test is an outbound request the caller chooses the target of.
	l := &s.logLimits
	l.init()
	now := s.now()
	if ok, wait := l.tests.allow("drain:"+d.ID, now); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many test logs for this drain; wait before retrying"))
		return
	}
	if ok, wait := l.tests.allow("user:"+s.user(r).ID, now); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many test logs; wait before retrying"))
		return
	}
	res, err := m.Test(r.Context(), s.org(r), d.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
