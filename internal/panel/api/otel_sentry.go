package api

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/otelstore"
)

const (
	// Max JSON upload request size for batch Source Map uploads (12 MiB).
	sourceMapUploadBodyLimit = 12 << 20
	sentryIPRatePerMin       = 300
)

// ---- Authenticated Sentry DSN & Source Map management ----

func (s *server) getServiceSentryDSN(w http.ResponseWriter, r *http.Request) {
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
	includeSecret := core.CanEditArchitecture(s.effectiveRole(r, svc.ProjectID))
	// Read-only bearer tokens (services:read without services:write) receive only the masked DSN.
	if b := auth.BearerFrom(r.Context()); b != nil && !b.HasScope(oauth.ScopeServicesWrite) {
		includeSecret = false
	}
	view, err := s.d.OTel.GetSentryDSN(ctx, os.OrgID(), svc.ID, env.ID, includeSecret)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}

func (s *server) createServiceSentryDSN(w http.ResponseWriter, r *http.Request) {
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
	var req struct {
		EnvironmentID string `json:"environment_id"`
	}
	if err := decodeOptional(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	envParam := strings.TrimSpace(req.EnvironmentID)
	if envParam == "" {
		envParam = strings.TrimSpace(r.URL.Query().Get("environment_id"))
	}
	env, err := s.resolveOTelEnv(ctx, os, svc.ProjectID, envParam)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	view, err := s.d.OTel.CreateOrRotateSentryDSN(ctx, os.OrgID(), svc.ID, env.ID, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "otel.sentry_dsn.upsert", "service:"+svc.ID, map[string]any{
		"environment_id": env.ID,
		"project_num":    view.ProjectNum,
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}

func (s *server) deleteServiceSentryDSN(w http.ResponseWriter, r *http.Request) {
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
	if err := s.d.OTel.DeleteSentryDSN(ctx, os.OrgID(), svc.ID, env.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "otel.sentry_dsn.delete", "service:"+svc.ID, map[string]any{
		"environment_id": env.ID,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) listServiceSourceMaps(w http.ResponseWriter, r *http.Request) {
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
	items, err := s.d.OTel.ListSourceMaps(ctx, os.OrgID(), svc.ID, strings.TrimSpace(r.URL.Query().Get("release")))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if items == nil {
		items = []core.OTelSourceMapMeta{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *server) uploadServiceSourceMaps(w http.ResponseWriter, r *http.Request) {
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
	var release, deploymentID string
	var files []otel.SourceMapUploadFile
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		release, deploymentID, files, err = parseMultipartSourceMaps(w, r, "")
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	} else {
		var req struct {
			Release      string                     `json:"release"`
			DeploymentID string                     `json:"deployment_id"`
			Files        []otel.SourceMapUploadFile `json:"files"`
		}
		if err := decode(w, r, &req, sourceMapUploadBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
		release, deploymentID, files = req.Release, req.DeploymentID, req.Files
	}
	items, err := s.d.OTel.UploadSourceMaps(ctx, os.OrgID(), svc.ID, release, deploymentID, s.user(r).ID, files)
	if err != nil {
		if ie, ok := errors.AsType[*otel.InputError](err); ok {
			s.writeError(w, r, invalid(ie.Field, ie.Message))
			return
		}
		s.writeError(w, r, err)
		return
	}
	auditRelease := release
	if auditRelease == "" && len(items) > 0 {
		auditRelease = items[0].Release
	}
	s.audit(r, os, "otel.sourcemaps.upload", "service:"+svc.ID, map[string]any{
		"release":       auditRelease,
		"deployment_id": deploymentID,
		"count":         len(items),
	})
	writeJSON(w, http.StatusCreated, map[string]any{"items": items})
}

// uploadServiceSentryCompatReleaseFile implements a sentry-cli / @sentry/webpack-plugin
// compatible multipart release artifact upload at
// POST /orgs/{org}/services/{service}/sentry-compat/releases/{release}/files{/}.
func (s *server) uploadServiceSentryCompatReleaseFile(w http.ResponseWriter, r *http.Request) {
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
	relParam := strings.TrimSpace(chi.URLParam(r, "release"))
	release, deploymentID, files, err := parseMultipartSourceMaps(w, r, relParam)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	items, err := s.d.OTel.UploadSourceMaps(ctx, os.OrgID(), svc.ID, release, deploymentID, s.user(r).ID, files)
	if err != nil {
		if ie, ok := errors.AsType[*otel.InputError](err); ok {
			s.writeError(w, r, invalid(ie.Field, ie.Message))
			return
		}
		s.writeError(w, r, err)
		return
	}
	auditRelease := release
	if auditRelease == "" && len(items) > 0 {
		auditRelease = items[0].Release
	}
	s.audit(r, os, "otel.sourcemaps.upload", "service:"+svc.ID, map[string]any{
		"release":       auditRelease,
		"deployment_id": deploymentID,
		"count":         len(items),
		"compat":        "sentry-cli",
	})
	if len(items) == 1 && len(files) == 1 {
		sum := sha1.Sum([]byte(files[0].Map))
		writeJSON(w, http.StatusCreated, map[string]any{
			"id":          items[0].ID,
			"name":        items[0].FilePath,
			"sha1":        hex.EncodeToString(sum[:]),
			"size":        items[0].SizeBytes,
			"dateCreated": items[0].CreatedAt,
		})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"items": items})
}

func parseMultipartSourceMaps(w http.ResponseWriter, r *http.Request, defaultRelease string) (release, deploymentID string, files []otel.SourceMapUploadFile, err error) {
	r.Body = http.MaxBytesReader(w, r.Body, sourceMapUploadBodyLimit)
	if err := r.ParseMultipartForm(sourceMapUploadBodyLimit); err != nil {
		if _, tooBig := errors.AsType[*http.MaxBytesError](err); tooBig {
			return "", "", nil, err
		}
		return "", "", nil, invalid("body", "invalid multipart form data")
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	release = strings.TrimSpace(r.FormValue("release"))
	if release == "" {
		release = strings.TrimSpace(defaultRelease)
	}
	deploymentID = strings.TrimSpace(r.FormValue("deployment_id"))
	nameOverride := strings.TrimSpace(r.FormValue("name"))
	if nameOverride == "" {
		nameOverride = strings.TrimSpace(r.FormValue("file_path"))
	}
	if r.MultipartForm == nil || len(r.MultipartForm.File) == 0 {
		return "", "", nil, invalid("file", "multipart upload must include a file field")
	}
	keys := make([]string, 0, len(r.MultipartForm.File))
	totalParts := 0
	for k, fhs := range r.MultipartForm.File {
		keys = append(keys, k)
		totalParts += len(fhs)
	}
	if totalParts == 0 {
		return "", "", nil, invalid("file", "multipart upload must include a file field")
	}
	if totalParts > otel.MaxSourceMapUploadFiles {
		return "", "", nil, invalid("files", "at most "+strconv.Itoa(otel.MaxSourceMapUploadFiles)+" source map files may be uploaded per request")
	}
	if nameOverride != "" && totalParts > 1 {
		return "", "", nil, invalid("name", "name/file_path override cannot be used when uploading multiple files")
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, fh := range r.MultipartForm.File[k] {
			f, err := fh.Open()
			if err != nil {
				return "", "", nil, invalid("file", "failed to open uploaded file")
			}
			raw, readErr := io.ReadAll(io.LimitReader(f, otelstore.MaxSourceMapRawBytes+1))
			_ = f.Close()
			if readErr != nil {
				return "", "", nil, invalid("file", "failed to read uploaded file")
			}
			if len(raw) > otelstore.MaxSourceMapRawBytes {
				return "", "", nil, &http.MaxBytesError{Limit: otelstore.MaxSourceMapRawBytes}
			}
			fp := nameOverride
			if fp == "" {
				fp = strings.TrimSpace(fh.Filename)
				fp = strings.TrimSuffix(fp, ".map")
			}
			fp = strings.TrimPrefix(fp, "~")
			files = append(files, otel.SourceMapUploadFile{
				Path: fp,
				Map:  string(raw),
			})
		}
	}
	return release, deploymentID, files, nil
}

func (s *server) deleteServiceSourceMap(w http.ResponseWriter, r *http.Request) {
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
	id := chi.URLParam(r, "sourcemap")
	if err := s.d.OTel.DeleteSourceMap(ctx, os.OrgID(), svc.ID, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "otel.sourcemaps.delete", "service:"+svc.ID, map[string]any{"sourcemap_id": id})
	w.WriteHeader(http.StatusNoContent)
}

// ---- Public Sentry SDK Ingestion Endpoints (/api/v1/sentry/api/{project_num}/{envelope|store}) ----

func writeSentryCORSHeaders(w http.ResponseWriter, r *http.Request) {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
	} else {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Encoding, X-Sentry-Auth")
	w.Header().Set("Access-Control-Max-Age", "3600")
	w.Header().Set("Cache-Control", "no-store")
}

func (s *server) optionsSentryIngest(w http.ResponseWriter, r *http.Request) {
	writeSentryCORSHeaders(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) ingestSentryEnvelope(w http.ResponseWriter, r *http.Request) {
	s.handleSentryIngest(w, r, true)
}

func (s *server) ingestSentryStore(w http.ResponseWriter, r *http.Request) {
	s.handleSentryIngest(w, r, false)
}

func (s *server) handleSentryIngest(w http.ResponseWriter, r *http.Request, envelope bool) {
	writeSentryCORSHeaders(w, r)
	if s.d.OTel == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"detail": "OpenTelemetry unavailable"})
		return
	}
	projectNum, err := strconv.ParseInt(strings.TrimSpace(chi.URLParam(r, "project_num")), 10, 64)
	if err != nil || projectNum <= 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "invalid sentry project id"})
		return
	}

	// Rate limit per client IP pre-auth; per-project rate limiting runs AFTER authentication
	// inside IngestSentryPayload so unauthenticated callers cannot exhaust a project's budget.
	if s.sentryIngestIPs != nil {
		if !s.sentryIngestIPs.Allow("ip:" + s.limiter.Client(r)) {
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"detail": "rate limit exceeded"})
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, otel.MaxSentryBodyBytes+1024)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"detail": "payload too large"})
		return
	}
	authKey := otel.ParseSentryAuthKey(r.Header.Get("X-Sentry-Auth"), r.URL.Query().Get("sentry_key"))
	eventID, err := s.d.OTel.IngestSentryPayload(r.Context(), projectNum, authKey, body, r.Header.Get("Content-Encoding"), envelope)
	if err != nil {
		if errors.Is(err, otel.ErrSentryAuthFailed) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"detail": "invalid sentry credentials"})
			return
		}
		if errors.Is(err, otel.ErrSentryRateLimited) {
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"detail": "project rate limit exceeded"})
			return
		}
		if _, ok := errors.AsType[*otel.InputError](err); ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"detail": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "ingestion failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": eventID})
}
