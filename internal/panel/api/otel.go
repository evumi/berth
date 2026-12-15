package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/store"
)

// OTelManager is the control-plane OpenTelemetry plugin, destination, and query manager
// (*otel.Manager). Nil: OTel routes answer 503 and /me reports otel_plugin_enabled=false.
type OTelManager interface {
	Settings(ctx context.Context) (core.OTelPlatform, error)
	PutSettings(ctx context.Context, v core.OTelPlatform) error
	View(ctx context.Context) (*otel.PlatformView, error)
	NotifyConfigChanged()
	List(ctx context.Context, os store.OrgStore) ([]otel.DestinationView, error)
	Get(ctx context.Context, os store.OrgStore, id string) (*otel.DestinationView, error)
	Create(ctx context.Context, os store.OrgStore, in otel.DestinationInput, userID string) (*otel.DestinationView, error)
	Update(ctx context.Context, os store.OrgStore, id string, in otel.DestinationInput) (*otel.DestinationView, error)
	Delete(ctx context.Context, os store.OrgStore, id string) error
	Test(ctx context.Context, os store.OrgStore, id string) (core.OTelDestinationTestResult, error)
	ProjectOverview(ctx context.Context, orgID, projectID, envID string) ([]core.OTelServiceOverview, error)
	ServiceRED(ctx context.Context, orgID, serviceID, envID string, from, to time.Time) (*core.OTelREDSummary, error)
	ServiceTraces(ctx context.Context, orgID, serviceID, envID string, f otel.TraceFilter) ([]core.OTelTraceSummary, error)
	ProjectTraces(ctx context.Context, orgID, projectID, envID string, f otel.TraceFilter) ([]core.OTelTraceSummary, error)
	TraceDetail(ctx context.Context, orgID, traceID string) (*core.OTelTraceDetail, error)
	ProjectErrors(ctx context.Context, orgID, projectID, envID string, f otel.ErrorFilter) (*core.OTelErrorIssueList, error)
	ServiceErrors(ctx context.Context, orgID, serviceID, envID string, f otel.ErrorFilter) (*core.OTelErrorIssueList, error)
	ErrorDetail(ctx context.Context, orgID, issueID string) (*core.OTelErrorIssueDetail, error)
	UpdateError(ctx context.Context, orgID, issueID string, in otel.ErrorUpdateInput) (*core.OTelErrorIssueDetail, error)
	DeleteError(ctx context.Context, orgID, issueID string) (string, error)
	ProjectServiceMap(ctx context.Context, orgID, projectID, envID string, from, to time.Time) ([]core.OTelServiceMapEdge, error)
	OrgStorageUsage(ctx context.Context, orgID string) (core.OTelOrgStorageUsage, error)
	EffectiveEnvPreview(ctx context.Context, orgID string, svc *core.Service, env *core.Environment) (*otel.EnvPreview, error)
	GetSentryDSN(ctx context.Context, orgID, serviceID, envID string, includeSecret bool) (*core.OTelSentryDSNView, error)
	CreateOrRotateSentryDSN(ctx context.Context, orgID, serviceID, envID, userID string) (*core.OTelSentryDSNView, error)
	DeleteSentryDSN(ctx context.Context, orgID, serviceID, envID string) error
	UploadSourceMaps(ctx context.Context, orgID, serviceID, release, deploymentID, userID string, files []otel.SourceMapUploadFile) ([]core.OTelSourceMapMeta, error)
	ListSourceMaps(ctx context.Context, orgID, serviceID, release string) ([]core.OTelSourceMapMeta, error)
	DeleteSourceMap(ctx context.Context, orgID, serviceID, id string) error
	IngestSentryPayload(ctx context.Context, projectNum int64, authKey string, body []byte, contentEncoding string, envelope bool) (string, error)
}

func (s *server) otelAvailable(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.OTel == nil {
		s.writeError(w, r, unavailable("OpenTelemetry"))
		return false
	}
	return true
}

func (s *server) otelPluginEnabled(ctx context.Context) bool {
	if s.d.OTel == nil {
		return false
	}
	st, err := s.d.OTel.Settings(ctx)
	return err == nil && st.Enabled
}

// ---- Platform plugin routes (/api/v1/plugins/otel) ----

func (s *server) getPlatformOTel(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	v, err := s.d.OTel.View(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	nodes := v.Nodes
	if nodes == nil {
		nodes = []otel.NodeStatus{}
	}
	storage := v.Storage
	if storage == nil {
		storage = []core.OTelOrgStorageUsage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":    v.Settings,
		"nodes":       nodes,
		"org_storage": storage,
	})
}

func (s *server) putPlatformOTel(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	var req core.OTelPlatform
	if err := decode(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.OTel.PutSettings(r.Context(), req); err != nil {
		if errors.Is(err, core.ErrInvalid) {
			msg := strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error())
			s.writeError(w, r, invalid("", msg))
			return
		}
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.otel.update", map[string]any{
		"enabled":                req.Enabled,
		"cpu_limit":              req.CPU,
		"memory_limit_mb":        req.MemoryMB,
		"retention_days":         req.RetentionDays,
		"warm_retention_days":    req.WarmRetentionDays,
		"max_storage_mb_per_org": req.MaxStorageMBPerOrg,
	})
	s.getPlatformOTel(w, r)
}

// ---- Environment & time query helpers ----

func (s *server) resolveOTelEnv(ctx context.Context, os store.OrgStore, projectID, envParam string) (*core.Environment, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if envParam != "" {
		for i := range envs {
			if envs[i].ID == envParam && envs[i].Status != core.EnvDeleted {
				return &envs[i], nil
			}
		}
		return nil, notFound("environment")
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction && !envs[i].CapabilityScope && envs[i].Status != core.EnvDeleted {
			return &envs[i], nil
		}
	}
	for i := range envs {
		if envs[i].Status != core.EnvDeleted {
			return &envs[i], nil
		}
	}
	return nil, notFound("environment")
}

func parseOTelTimeRange(r *http.Request, defWindow time.Duration) (from, to time.Time, err error) {
	q := r.URL.Query()
	to = time.Now().UTC()
	if raw := strings.TrimSpace(q.Get("to")); raw != "" {
		t, perr := time.Parse(time.RFC3339Nano, raw)
		if perr != nil {
			return time.Time{}, time.Time{}, invalid("to", "to must be an RFC3339 timestamp")
		}
		to = t.UTC()
	}
	from = to.Add(-defWindow)
	if raw := strings.TrimSpace(q.Get("from")); raw != "" {
		t, perr := time.Parse(time.RFC3339Nano, raw)
		if perr != nil {
			return time.Time{}, time.Time{}, invalid("from", "from must be an RFC3339 timestamp")
		}
		from = t.UTC()
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, invalid("from", "from must be before to")
	}
	maxDays := time.Duration(core.TelemetryMaxRetentionDays) * 24 * time.Hour
	if to.Sub(from) > maxDays+24*time.Hour {
		from = to.Add(-maxDays)
	}
	return from, to, nil
}

func parseOTelTraceFilter(r *http.Request) (otel.TraceFilter, error) {
	from, to, err := parseOTelTimeRange(r, 24*time.Hour)
	if err != nil {
		return otel.TraceFilter{}, err
	}
	q := r.URL.Query()
	f := otel.TraceFilter{
		ServiceID:    strings.TrimSpace(q.Get("service_id")),
		Status:       strings.TrimSpace(strings.ToLower(q.Get("status"))),
		Operation:    strings.TrimSpace(q.Get("operation")),
		DeploymentID: strings.TrimSpace(q.Get("deployment_id")),
		TraceID:      strings.TrimSpace(q.Get("trace_id")),
		RequestID:    strings.TrimSpace(q.Get("request_id")),
		From:         from,
		To:           to,
		Limit:        50,
	}
	if f.Status != "" && f.Status != "ok" && f.Status != "error" && f.Status != "unset" {
		return f, invalid("status", "status must be ok, error or unset")
	}
	if raw := strings.TrimSpace(q.Get("http_status")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 100 || n > 599 {
			return f, invalid("http_status", "http_status must be 100 to 599")
		}
		f.HTTPStatus = n
	}
	if raw := strings.TrimSpace(q.Get("min_duration_ms")); raw != "" {
		v, perr := strconv.ParseFloat(raw, 64)
		if perr != nil || v < 0 {
			return f, invalid("min_duration_ms", "min_duration_ms must be non-negative")
		}
		f.MinDurationMS = v
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 1 || n > 200 {
			return f, invalid("limit", "limit must be 1 to 200")
		}
		f.Limit = n
	}
	if raw := strings.TrimSpace(q.Get("before_id")); raw != "" {
		n, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || n < 0 {
			return f, invalid("before_id", "before_id must be a positive integer")
		}
		f.BeforeID = n
	}
	return f, nil
}

// ---- Project OTel routes ----

func (s *server) getProjectOTelOverview(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, p.ID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	caps, err := os.ProjectCapabilities(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items, err := s.d.OTel.ProjectOverview(ctx, os.OrgID(), p.ID, env.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []core.OTelServiceOverview{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"plugin_enabled":     s.otelPluginEnabled(ctx),
		"capability_enabled": slices.Contains(caps, core.CapabilityOTel),
		"items":              items,
	})
}

func (s *server) getProjectOTelServiceMap(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, p.ID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	from, to, err := parseOTelTimeRange(r, time.Hour)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	edges, err := s.d.OTel.ProjectServiceMap(ctx, os.OrgID(), p.ID, env.ID, from, to)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if edges == nil {
		edges = []core.OTelServiceMapEdge{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"edges": edges})
}

func (s *server) getProjectOTelTraces(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, p.ID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	f, err := parseOTelTraceFilter(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items, err := s.d.OTel.ProjectTraces(ctx, os.OrgID(), p.ID, env.ID, f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []core.OTelTraceSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// ---- Service OTel routes ----

func (s *server) getServiceOTelEnvPreview(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, svc.ProjectID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	prev, err := s.d.OTel.EffectiveEnvPreview(ctx, os.OrgID(), svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	type previewVar struct {
		Key    string `json:"key"`
		Value  string `json:"value"`
		Masked bool   `json:"masked,omitempty"`
	}
	keys := make([]string, 0, len(prev.Variables))
	for k := range prev.Variables {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	vars := make([]previewVar, 0, len(keys))
	for _, k := range keys {
		vars = append(vars, previewVar{
			Key:    k,
			Value:  prev.Variables[k],
			Masked: k == "OTEL_EXPORTER_OTLP_HEADERS",
		})
	}
	dataStatus := "disabled"
	var lastReceived *time.Time
	if prev.Active {
		dataStatus = "never_received"
	}
	if overview, oerr := s.d.OTel.ProjectOverview(ctx, os.OrgID(), svc.ProjectID, env.ID); oerr == nil {
		for _, item := range overview {
			if item.ServiceID == svc.ID {
				dataStatus = item.DataStatus
				lastReceived = item.LastReceivedAt
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"active":           prev.Active,
		"reason":           prev.Reason,
		"data_status":      dataStatus,
		"last_received_at": lastReceived,
		"variables":        vars,
	})
}

func (s *server) getServiceOTelRED(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, svc.ProjectID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	from, to, err := parseOTelTimeRange(r, time.Hour)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.OTel.ServiceRED(ctx, os.OrgID(), svc.ID, env.ID, from, to)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) getServiceOTelTraces(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, svc.ProjectID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	f, err := parseOTelTraceFilter(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items, err := s.d.OTel.ServiceTraces(ctx, os.OrgID(), svc.ID, env.ID, f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []core.OTelTraceSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) getOrgOTelTrace(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	detail, err := s.d.OTel.TraceDetail(ctx, os.OrgID(), chi.URLParam(r, "trace"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.isProjectScoped(r) {
		allowedSvc := map[string]bool{}
		filtered := make([]core.OTelSpan, 0, len(detail.Spans))
		svcSet := map[string]struct{}{}
		errCount := 0
		for _, sp := range detail.Spans {
			if sp.ServiceID == "" {
				continue
			}
			ok, checked := allowedSvc[sp.ServiceID]
			if !checked {
				_, serr := os.Service(ctx, sp.ServiceID)
				ok = serr == nil
				allowedSvc[sp.ServiceID] = ok
			}
			if !ok {
				continue
			}
			filtered = append(filtered, sp)
			if sp.ServiceName != "" {
				svcSet[sp.ServiceName] = struct{}{}
			}
			if sp.Status == "error" {
				errCount++
			}
		}
		if len(filtered) == 0 {
			s.writeError(w, r, notFound("trace"))
			return
		}
		svcs := make([]string, 0, len(svcSet))
		for name := range svcSet {
			svcs = append(svcs, name)
		}
		slices.Sort(svcs)
		cp := *detail
		cp.Spans = filtered
		cp.SpanCount = len(filtered)
		cp.ErrorCount = errCount
		cp.Services = svcs
		detail = &cp
	}
	writeJSON(w, http.StatusOK, detail)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// ---- Error Tracking routes ----

func parseOTelErrorFilter(r *http.Request, now time.Time) (otel.ErrorFilter, error) {
	q := r.URL.Query()
	status := strings.ToLower(strings.TrimSpace(q.Get("status")))
	if status == "" {
		status = "unresolved"
	}
	switch status {
	case "open", "regressed", "resolved", "ignored", "unresolved", "all":
	default:
		return otel.ErrorFilter{}, invalid("status", "status must be open, regressed, resolved, ignored, unresolved, or all")
	}

	sortMode := strings.ToLower(strings.TrimSpace(q.Get("sort")))
	if sortMode == "" {
		sortMode = "last_seen"
	}
	switch sortMode {
	case "last_seen", "first_seen", "count":
	default:
		return otel.ErrorFilter{}, invalid("sort", "sort must be last_seen, first_seen, or count")
	}

	rangeVal := strings.ToLower(strings.TrimSpace(q.Get("range")))
	if rangeVal == "" {
		rangeVal = "14d"
	}
	var from time.Time
	switch rangeVal {
	case "24h":
		from = now.Add(-24 * time.Hour)
	case "7d":
		from = now.Add(-7 * 24 * time.Hour)
	case "14d":
		from = now.Add(-14 * 24 * time.Hour)
	case "30d":
		from = now.Add(-30 * 24 * time.Hour)
	case "all":
	default:
		return otel.ErrorFilter{}, invalid("range", "range must be 24h, 7d, 14d, 30d, or all")
	}

	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			return otel.ErrorFilter{}, invalid("limit", "limit must be 1 to 200")
		}
		limit = n
	}

	search := truncateUTF8Bytes(strings.TrimSpace(q.Get("q")), 200)

	return otel.ErrorFilter{
		ServiceID: strings.TrimSpace(q.Get("service_id")),
		Status:    status,
		Query:     search,
		From:      from,
		Sort:      sortMode,
		Limit:     limit,
		Cursor:    strings.TrimSpace(q.Get("cursor")),
	}, nil
}

func (s *server) getProjectErrors(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, p.ID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	f, err := parseOTelErrorFilter(r, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.OTel.ProjectErrors(ctx, os.OrgID(), p.ID, env.ID, f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) getServiceErrors(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.resolveOTelEnv(ctx, os, svc.ProjectID, strings.TrimSpace(r.URL.Query().Get("environment_id")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	f, err := parseOTelErrorFilter(r, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.OTel.ServiceErrors(ctx, os.OrgID(), svc.ID, env.ID, f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// loadScopedErrorIssue fetches issueID for the caller's org and verifies its owning service
// and project are visible through the caller's scoped OrgStore (404 invisibility for
// unauthorized selected_projects members and project-scoped machine tokens).
func (s *server) loadScopedErrorIssue(r *http.Request, issueID string) (*core.OTelErrorIssueDetail, error) {
	ctx := r.Context()
	os := s.org(r)
	detail, err := s.d.OTel.ErrorDetail(ctx, os.OrgID(), issueID)
	if err != nil {
		return nil, err
	}
	if detail.ServiceID == "" {
		return nil, notFound("error issue")
	}
	svc, err := os.Service(ctx, detail.ServiceID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, notFound("error issue")
		}
		return nil, err
	}
	projectID := detail.ProjectID
	if projectID == "" {
		projectID = svc.ProjectID
	}
	if _, err := os.Project(ctx, projectID); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, notFound("error issue")
		}
		return nil, err
	}
	detail.ProjectID = projectID
	return detail, nil
}

func (s *server) getOrgError(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	detail, err := s.loadScopedErrorIssue(r, chi.URLParam(r, "issue"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *server) patchOrgError(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	os := s.org(r)
	issueID := chi.URLParam(r, "issue")
	detail, err := s.loadScopedErrorIssue(r, issueID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !core.CanTriageErrors(s.effectiveRole(r, detail.ProjectID)) {
		s.writeError(w, r, forbidden("viewers cannot triage error issues"))
		return
	}
	var in otel.ErrorUpdateInput
	if err := decode(w, r, &in, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	updated, err := s.d.OTel.UpdateError(r.Context(), os.OrgID(), issueID, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "error_issue.update", "error_issue:"+updated.ID, map[string]any{
		"service_id":  updated.ServiceID,
		"status":      updated.Status,
		"assigned_to": updated.AssignedTo,
	})
	writeJSON(w, http.StatusOK, updated)
}

func (s *server) deleteOrgError(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	os := s.org(r)
	issueID := chi.URLParam(r, "issue")
	detail, err := s.loadScopedErrorIssue(r, issueID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !core.CanEditArchitecture(s.effectiveRole(r, detail.ProjectID)) {
		s.writeError(w, r, forbidden("requires engineer, project admin, or owner role"))
		return
	}
	svcID, err := s.d.OTel.DeleteError(r.Context(), os.OrgID(), issueID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "error_issue.delete", "error_issue:"+issueID, map[string]any{
		"service_id": svcID,
	})
	w.WriteHeader(http.StatusNoContent)
}

// ---- Org OTel export destinations (/api/v1/orgs/{org}/otel-destinations) ----

func (s *server) listOTelDestinations(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	ctx := r.Context()
	os := s.org(r)
	items, err := s.d.OTel.List(ctx, os)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []otel.DestinationView{}
	}
	storage, err := s.d.OTel.OrgStorageUsage(ctx, os.OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":   items,
		"storage": storage,
	})
}

func (s *server) createOTelDestination(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	var in otel.DestinationInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	v, err := s.d.OTel.Create(r.Context(), os, in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "otel_destination.create", "otel_destination:"+v.ID, map[string]any{
		"name":        v.Name,
		"target_type": v.TargetType,
		"protocol":    v.Protocol,
		"signals":     v.Signals,
	})
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) updateOTelDestination(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	var in otel.DestinationInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "destination")
	v, err := s.d.OTel.Update(r.Context(), os, id, in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "otel_destination.update", "otel_destination:"+v.ID, map[string]any{
		"name":        v.Name,
		"target_type": v.TargetType,
		"protocol":    v.Protocol,
		"signals":     v.Signals,
		"enabled":     v.Enabled,
	})
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deleteOTelDestination(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "destination")
	if err := s.d.OTel.Delete(r.Context(), os, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "otel_destination.delete", "otel_destination:"+id, nil)
	w.WriteHeader(http.StatusNoContent)
}

const otelTestsPerMinute = 10

func (s *server) testOTelDestination(w http.ResponseWriter, r *http.Request) {
	if !s.otelAvailable(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "destination")
	if _, err := s.d.OTel.Get(r.Context(), os, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	// Each test is an outbound request the caller chooses the target of.
	now := s.now()
	if ok, wait := s.otelTestLimiter.allow("dest:"+id, now); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many test probes for this OpenTelemetry destination; wait before retrying"))
		return
	}
	if ok, wait := s.otelTestLimiter.allow("user:"+s.user(r).ID, now); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many OpenTelemetry destination test probes; wait before retrying"))
		return
	}
	res, err := s.d.OTel.Test(r.Context(), os, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
