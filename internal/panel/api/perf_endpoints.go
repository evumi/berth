package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

// ---------- Org-scoped SSE invalidation bus ----------

// orgEvent is a lightweight invalidation hint pushed over GET /orgs/{org}/events.
// It carries ONLY resource IDs and event kinds — never secrets, variables, or tenant payloads.
type orgEvent struct {
	Kind      string `json:"kind"` // deployment | service | environment | project | domain | approval | alert | node
	ProjectID string `json:"project_id,omitempty"`
	ServiceID string `json:"service_id,omitempty"`
}

type orgEventSub struct {
	ch     chan orgEvent
	resync chan struct{}
}

type orgEventHub struct {
	mu   sync.RWMutex
	subs map[string]map[*orgEventSub]struct{}
}

func (h *orgEventHub) subscribe(orgID string) (*orgEventSub, func()) {
	sub := &orgEventSub{
		ch:     make(chan orgEvent, 64),
		resync: make(chan struct{}, 1),
	}
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[string]map[*orgEventSub]struct{}{}
	}
	m := h.subs[orgID]
	if m == nil {
		m = map[*orgEventSub]struct{}{}
		h.subs[orgID] = m
	}
	m[sub] = struct{}{}
	h.mu.Unlock()
	return sub, func() {
		h.mu.Lock()
		if m := h.subs[orgID]; m != nil {
			delete(m, sub)
			if len(m) == 0 {
				delete(h.subs, orgID)
			}
		}
		h.mu.Unlock()
	}
}

func (h *orgEventHub) publish(orgID string, ev orgEvent) {
	if orgID == "" {
		return
	}
	h.mu.RLock()
	m := h.subs[orgID]
	if len(m) == 0 {
		h.mu.RUnlock()
		return
	}
	for sub := range m {
		select {
		case sub.ch <- ev:
		default:
			select {
			case sub.resync <- struct{}{}:
			default:
			}
		}
	}
	h.mu.RUnlock()
}

func (s *server) emitOrgEvent(orgID string, ev orgEvent) {
	s.orgEvents.publish(orgID, ev)
}

// streamOrgEvents streams lightweight invalidation notifications for one organization over SSE.
// Subscribers with selected_projects or project-scoped tokens receive events ONLY for projects
// they are authorized to access (AGENTS.md Rule 2).
func (s *server) streamOrgEvents(w http.ResponseWriter, r *http.Request) {
	orgID := auth.MembershipFrom(r.Context()).OrgID
	acc := accessFrom(r.Context())
	var tokenProject string
	if b := auth.BearerFrom(r.Context()); b != nil {
		tokenProject = b.ProjectID
	}
	canSeeNodes := s.isPlatformAdmin(r.Context(), s.user(r).ID) && bearerHasScope(r, oauth.ScopePlatformAdmin)
	canSeeProjects := bearerHasScope(r, oauth.ScopeProjectsRead)
	canSeeServices := bearerHasScope(r, oauth.ScopeServicesRead)

	es, err := startSSE(w)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	sub, unsub := s.orgEvents.subscribe(orgID)
	defer unsub()

	ctx := r.Context()
	if err := es.send("ready", map[string]any{"org_id": orgID}); err != nil {
		return
	}
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := es.comment("ping"); err != nil {
				return
			}
		case <-sub.resync:
			if err := es.send("resync", map[string]any{}); err != nil {
				return
			}
		case ev := <-sub.ch:
			switch ev.Kind {
			case "node":
				if !canSeeNodes {
					continue
				}
			case "project", "environment":
				if !canSeeProjects {
					continue
				}
			case "service", "deployment", "domain", "approval":
				if !canSeeServices {
					continue
				}
			}
			if tokenProject != "" {
				if ev.ProjectID == "" || ev.ProjectID != tokenProject {
					continue
				}
			}
			if acc.isRestricted() {
				if ev.ProjectID == "" || !acc.canSeeProject(ev.ProjectID) {
					continue
				}
			}
			if err := es.send("invalidate", ev); err != nil {
				return
			}
		}
	}
}

// ---------- Composite Summary Endpoints ----------

type projectSummary struct {
	ServiceCount int       `json:"service_count"`
	WorstStatus  string    `json:"worst_status"`
	Deploying    bool      `json:"deploying"`
	ProdURL      string    `json:"prod_url,omitempty"`
	PreviewCount int       `json:"preview_count"`
	LastDeployAt time.Time `json:"last_deploy_at,omitzero"`
}

type projectWithSummary struct {
	core.Project
	Summary projectSummary `json:"summary"`
}

func summaryStatusRank(st string) int {
	switch st {
	case "failed":
		return 4
	case "deploying":
		return 3
	case "live":
		return 2
	case "stopped":
		return 1
	default:
		return 0
	}
}

func mapDeployToSummaryStatus(st core.DeployStatus) (string, bool) {
	switch st {
	case core.DeployFailed:
		return "failed", false
	case core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner, core.DeployArtifactReady,
		core.DeployBuilding, core.DeployStaging, core.DeployStarting, core.DeployHealthy, core.DeploySwitching:
		return "deploying", true
	case core.DeployLive:
		return "live", false
	case core.DeployCancelled, core.DeployRolledBack, core.DeploySuperseded:
		return "stopped", false
	default:
		return "", false
	}
}

func (s *server) listProjectsWithSummary(ctx context.Context, os store.OrgStore, ps []core.Project) ([]projectWithSummary, error) {
	allowed := make(map[string]int, len(ps))
	out := make([]projectWithSummary, len(ps))
	for i, p := range ps {
		allowed[p.ID] = i
		out[i] = projectWithSummary{Project: p}
	}
	if len(ps) == 0 {
		return out, nil
	}
	allSvcs, err := os.OrgServices(ctx)
	if err != nil {
		return nil, err
	}
	svcProj := make(map[string]string, len(allSvcs))
	for _, svc := range allSvcs {
		if svc.Deleting || (svc.Platform != "" && svc.Platform != core.PlatformD2) {
			continue
		}
		idx, ok := allowed[svc.ProjectID]
		if !ok {
			continue
		}
		svcProj[svc.ID] = svc.ProjectID
		out[idx].Summary.ServiceCount++
	}
	allEnvs, err := os.OrgEnvironments(ctx)
	if err != nil {
		return nil, err
	}
	prodEnvs := make(map[string]string, len(ps))
	for _, e := range allEnvs {
		if e.Status == core.EnvDeleted || e.CapabilityScope {
			continue
		}
		idx, ok := allowed[e.ProjectID]
		if !ok {
			continue
		}
		if e.Kind == core.EnvProduction {
			prodEnvs[e.ID] = e.ProjectID
		} else if e.Kind == core.EnvPreview {
			out[idx].Summary.PreviewCount++
		}
	}
	latest, err := os.OrgLatestDeployments(ctx)
	if err != nil {
		return nil, err
	}
	live, err := os.OrgLiveDeployments(ctx)
	if err != nil {
		return nil, err
	}
	liveByPair := make(map[svcEnv]*core.Deployment, len(live))
	for i := range live {
		liveByPair[svcEnv{live[i].ServiceID, live[i].EnvironmentID}] = &live[i]
	}
	applyDeploy := func(d *core.Deployment) {
		if d == nil {
			return
		}
		pid, ok := svcProj[d.ServiceID]
		if !ok {
			return
		}
		idx := allowed[pid]
		if d.CreatedAt.After(out[idx].Summary.LastDeployAt) {
			out[idx].Summary.LastDeployAt = d.CreatedAt
		}
		st, deploying := mapDeployToSummaryStatus(d.Status)
		if deploying {
			out[idx].Summary.Deploying = true
		}
		if _, isProd := prodEnvs[d.EnvironmentID]; isProd {
			if summaryStatusRank(st) > summaryStatusRank(out[idx].Summary.WorstStatus) {
				out[idx].Summary.WorstStatus = st
			}
		}
	}
	seenPairs := make(map[svcEnv]bool, len(latest))
	for i := range latest {
		k := svcEnv{latest[i].ServiceID, latest[i].EnvironmentID}
		seenPairs[k] = true
		applyDeploy(statusDeployment(&latest[i], liveByPair[k]))
	}
	for k, d := range liveByPair {
		if !seenPairs[k] {
			applyDeploy(d)
		}
	}
	doms, err := os.Domains(ctx, "", "")
	if err != nil {
		return nil, err
	}
	hasCustomProd := make([]bool, len(out))
	for _, d := range doms {
		if d.StorageEndpoint || d.StorageBucket != "" || d.Hostname == "" {
			continue
		}
		pid, ok := svcProj[d.ServiceID]
		if !ok {
			continue
		}
		if _, isProd := prodEnvs[d.EnvironmentID]; !isProd {
			continue
		}
		idx := allowed[pid]
		// Prefer the first non-generated custom domain over generated domains.
		if out[idx].Summary.ProdURL == "" || (!d.Generated && !hasCustomProd[idx]) {
			out[idx].Summary.ProdURL = "https://" + d.Hostname
			if !d.Generated {
				hasCustomProd[idx] = true
			}
		}
	}
	return out, nil
}

// navSummary returns lightweight sidebar badge counts in one round-trip, replacing 4 heavy global
// polls (nodes + metrics + 200 full alert incidents + approvals + updates).
func (s *server) navSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	resp := struct {
		PendingApprovals int  `json:"pending_approvals"`
		FiringAlerts     int  `json:"firing_alerts"`
		NodeWarnings     int  `json:"node_warnings"`
		UpdateAvailable  bool `json:"update_available"`
	}{}

	if bearerHasScope(r, oauth.ScopeServicesRead) {
		awaiting, err := os.AwaitingDeployments(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		resp.PendingApprovals = len(awaiting)
	}
	if s.d.Alerts != nil {
		incs, err := s.d.Alerts.Incidents(ctx, os.OrgID(), "firing", 200, time.Time{}, "")
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if !s.isRestricted(r) {
			resp.FiringAlerts = len(incs)
		} else {
			for _, inc := range incs {
				if inc.ProjectID != "" && s.canSeeProject(r, inc.ProjectID) {
					resp.FiringAlerts++
				}
			}
		}
	}
	if s.isPlatformAdmin(ctx, s.user(r).ID) && bearerHasScope(r, oauth.ScopePlatformAdmin) {
		nodes, err := s.d.Store.System().ListNodes(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, n := range nodes {
			if n.Status != core.NodeOnline || len(n.Warnings) > 0 {
				resp.NodeWarnings++
			}
		}
		if s.d.Updates != nil {
			st := s.d.Updates.Status(ctx)
			if st.Available {
				resp.UpdateAvailable = true
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// createBatchDeployments queues up to 50 deployments in one request, delegating every item to
// createOneDeployment so authorization, paused checks, static upload guards, Worker revision
// pinning, preview pinning, release policy, generated domains, and quotas match single-create.
func (s *server) createBatchDeployments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	var req struct {
		Items []struct {
			ServiceID      string `json:"service_id"`
			EnvironmentID  string `json:"environment_id"`
			Mode           string `json:"mode"`
			Ref            string `json:"ref"`
			OverrideReason string `json:"override_reason"`
		} `json:"items"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Items) == 0 || len(req.Items) > 50 {
		s.writeError(w, r, invalid("items", "items must contain between 1 and 50 entries"))
		return
	}
	if s.d.Deploys == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}
	type batchItemResult struct {
		ServiceID     string `json:"service_id"`
		EnvironmentID string `json:"environment_id"`
		DeploymentID  string `json:"deployment_id,omitempty"`
		Error         string `json:"error,omitempty"`
	}
	results := make([]batchItemResult, 0, len(req.Items))
	anyDomainCreated := false
	for _, it := range req.Items {
		res := batchItemResult{ServiceID: it.ServiceID, EnvironmentID: it.EnvironmentID}
		svc, err := os.Service(ctx, it.ServiceID)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				res.Error = "service not found"
			} else {
				res.Error = "failed to load service"
			}
			results = append(results, res)
			continue
		}
		d, created, err := s.createOneDeployment(r, os, svc, createDeploymentReq{
			Mode:           it.Mode,
			EnvironmentID:  it.EnvironmentID,
			Ref:            it.Ref,
			OverrideReason: it.OverrideReason,
		})
		if err != nil {
			var ae *Error
			switch {
			case errors.As(err, &ae):
				res.Error = ae.Message
			case errors.Is(err, core.ErrNotFound):
				res.Error = "not found"
			case errors.Is(err, core.ErrConflict):
				res.Error = "conflict"
			default:
				res.Error = "failed to create deployment"
			}
			results = append(results, res)
			continue
		}
		if created {
			anyDomainCreated = true
		}
		res.DeploymentID = d.ID
		s.audit(r, os, "deployment.create", "deployment:"+d.ID, map[string]any{"service_id": svc.ID, "environment_id": d.EnvironmentID, "batch": true})
		s.emitOrgEvent(os.OrgID(), orgEvent{Kind: "deployment", ProjectID: svc.ProjectID, ServiceID: svc.ID})
		results = append(results, res)
	}
	if anyDomainCreated {
		s.routesChanged(ctx)
	}
	writeJSON(w, http.StatusOK, items(results))
}

// ---------- Selective gzip compression middleware for /api/v1 ----------

var apiGzipPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

const apiGzipMinBytes = 1024

func acceptsGzip(r *http.Request) bool {
	ae := r.Header.Get("Accept-Encoding")
	if ae == "" || !strings.Contains(strings.ToLower(ae), "gzip") {
		return false
	}
	for part := range strings.SplitSeq(ae, ",") {
		name, params, _ := strings.Cut(part, ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			if strings.Contains(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=0") &&
				!strings.Contains(strings.ReplaceAll(strings.ToLower(params), " ", ""), "q=0.") {
				return false
			}
			return true
		}
	}
	return false
}

// apiCompress selectively gzip-compresses buffered API responses >= 1 KiB, transparently
// bypassing SSE streams, WebSocket upgrades, HEAD requests, and already-encoded payloads.
func apiCompress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || r.Header.Get("Upgrade") != "" ||
			strings.Contains(r.Header.Get("Accept"), "text/event-stream") || !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &lazyGzipWriter{ResponseWriter: w}
		defer gw.finish()
		next.ServeHTTP(gw, r)
	})
}

type lazyGzipWriter struct {
	http.ResponseWriter
	status  int
	decided bool
	bypass  bool
	buf     bytes.Buffer
	gz      *gzip.Writer
}

func (w *lazyGzipWriter) shouldBypass() bool {
	h := w.Header()
	if h.Get("Content-Encoding") != "" {
		return true
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	if strings.HasPrefix(ct, "text/event-stream") ||
		strings.HasPrefix(ct, "image/") ||
		strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/") ||
		strings.Contains(ct, "application/gzip") ||
		strings.Contains(ct, "application/zip") ||
		strings.Contains(ct, "application/octet-stream") {
		return true
	}
	if w.status == http.StatusNoContent || w.status == http.StatusNotModified || (w.status >= 100 && w.status < 200) {
		return true
	}
	return false
}

func (w *lazyGzipWriter) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	w.status = code
	if w.shouldBypass() {
		w.decided = true
		w.bypass = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *lazyGzipWriter) startGzip() {
	w.decided = true
	w.bypass = false
	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(w.status)
	gz := apiGzipPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
}

func (w *lazyGzipWriter) startPlain() {
	w.decided = true
	w.bypass = true
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(w.status)
}

func (w *lazyGzipWriter) Write(p []byte) (int, error) {
	if !w.decided {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		if w.shouldBypass() {
			w.startPlain()
			return w.ResponseWriter.Write(p)
		}
		if w.buf.Len()+len(p) < apiGzipMinBytes {
			return w.buf.Write(p)
		}
		w.startGzip()
		if w.buf.Len() > 0 {
			if _, err := w.gz.Write(w.buf.Bytes()); err != nil {
				return 0, err
			}
			w.buf.Reset()
		}
		return w.gz.Write(p)
	}
	if w.bypass {
		return w.ResponseWriter.Write(p)
	}
	return w.gz.Write(p)
}

func (w *lazyGzipWriter) Flush() {
	if !w.decided {
		w.startPlain()
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
			w.buf.Reset()
		}
	} else if w.gz != nil {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *lazyGzipWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijack unsupported")
	}
	w.decided = true
	w.bypass = true
	return h.Hijack()
}

func (w *lazyGzipWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *lazyGzipWriter) finish() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		apiGzipPool.Put(w.gz)
		w.gz = nil
		return
	}
	if !w.decided {
		if w.status != 0 || w.buf.Len() > 0 {
			w.startPlain()
			if w.buf.Len() > 0 {
				_, _ = w.ResponseWriter.Write(w.buf.Bytes())
				w.buf.Reset()
			}
		}
	}
}

// hasInclude reports whether the comma-separated `include` query param contains target.
func hasInclude(r *http.Request, target string) bool {
	inc := r.URL.Query().Get("include")
	if inc == "" {
		return false
	}
	for part := range strings.SplitSeq(inc, ",") {
		if strings.TrimSpace(part) == target {
			return true
		}
	}
	return false
}

// buildSafeJSONError extracts field-level type info from json.UnmarshalTypeError without ever
// echoing untrusted user input or secret values.
func buildSafeJSONError(err error) error {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && te.Field != "" && len(te.Field) <= 64 {
		want := "valid value"
		if te.Type != nil {
			want = te.Type.String()
		}
		return invalid(te.Field, "expected "+want)
	}
	return invalid("", "malformed JSON body")
}

// cachedFirstOrgID returns the immutable first org ID after /setup completes.
func (s *server) cachedFirstOrgID(ctx context.Context) (string, bool) {
	if p := s.firstOrgID.Load(); p != nil && *p != "" {
		return *p, true
	}
	f, ok := s.d.Store.System().(firstOrgFinder)
	if !ok {
		return "", false
	}
	id, err := f.FirstOrgID(ctx)
	if err != nil || id == "" {
		return "", false
	}
	s.firstOrgID.Store(&id)
	return id, true
}

// ensure slices is used if needed
var _ = slices.Contains[[]string]
