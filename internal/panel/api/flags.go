package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	ff "github.com/evumi/berth/internal/flags"
	panelflags "github.com/evumi/berth/internal/panel/flags"
	"github.com/evumi/berth/internal/panel/store"
)

// ProjectFlagsService is the project feature-flag manager (*panelflags.ProjectService).
type ProjectFlagsService interface {
	Get(ctx context.Context, orgID, envID string) (*panelflags.ProjectDoc, error)
	PutDocument(ctx context.Context, orgID, envID string, flagList []ff.Flag, baseVersion int64, actorID string) (*panelflags.ProjectDoc, *ff.Change, error)
	UpsertFlag(ctx context.Context, orgID, envID string, flag ff.Flag, baseVersion int64, actorID string) (*panelflags.ProjectDoc, *ff.Change, error)
	DeleteFlag(ctx context.Context, orgID, envID, key string, baseVersion int64, actorID string) (*panelflags.ProjectDoc, *ff.Change, error)
	RotateSalt(ctx context.Context, orgID, envID, key string, baseVersion int64, actorID string) (*panelflags.ProjectDoc, *ff.Change, error)
	Versions(ctx context.Context, orgID, envID string, before int64, limit int) ([]store.FlagVersion, error)
	Version(ctx context.Context, orgID, envID string, n int64) (*store.FlagVersion, error)
	Rollback(ctx context.Context, orgID, envID string, version, baseVersion int64, actorID string) (*panelflags.ProjectDoc, *ff.Change, error)
	Evaluate(ctx context.Context, orgID, envID string, evalCtx ff.EvalContext, keys []string) (int64, string, map[string]ff.Result, error)
}

// PlatformFlagsService is Berth's own platform feature-flag rollout manager (*panelflags.PlatformService).
type PlatformFlagsService interface {
	Summary(ctx context.Context) ([]panelflags.PlatformFlagView, error)
	Get(ctx context.Context, key string) (*panelflags.PlatformFlagView, []store.OrgFeatureFlagWithOrg, error)
	Create(ctx context.Context, in panelflags.PlatformFlagInput, actorID string) (*panelflags.PlatformFlagView, error)
	Update(ctx context.Context, key string, in panelflags.PlatformFlagInput, actorID string) (*panelflags.PlatformFlagView, error)
	SetInternalAccess(ctx context.Context, key string, enabled bool, actorID string) (*panelflags.PlatformFlagView, error)
	Delete(ctx context.Context, key string) error
	ListFlagOrgs(ctx context.Context, key string, limit, offset int) ([]store.OrgFeatureFlagWithOrg, error)
	GetOrgFlags(ctx context.Context, orgID string, isInternal bool) (*panelflags.OrgPlatformFlagsView, error)
	ReplaceOrgFlags(ctx context.Context, orgID string, assignments []panelflags.OrgFlagAssignment, actorID string) (*panelflags.OrgPlatformFlagsView, error)
	Effective(ctx context.Context, orgID string, isInternal bool) (map[string]ff.Result, []string, error)
	Evaluate(ctx context.Context, key, orgID string, isInternal bool, attrs map[string]string) (*ff.Result, error)
}

func (s *server) projectFlagRoutes(r chi.Router) {
	base := "/projects/{project}/environments/{env}/flags"
	r.Get(base, s.getProjectFlags)
	r.With(s.requireNonViewer).Put(base, s.putProjectFlags)
	r.With(s.requireNonViewer).Post(base, s.upsertProjectFlag)
	r.With(s.requireNonViewer).Put(base+"/{key}", s.upsertProjectFlag)
	r.With(s.requireNonViewer).Delete(base+"/{key}", s.deleteProjectFlag)
	r.With(s.requireNonViewer).Post(base+"/{key}/rotate-salt", s.rotateProjectFlagSalt)
	r.Post(base+"/evaluate", s.evaluateProjectFlags)
	r.Get(base+"/versions", s.listProjectFlagVersions)
	r.Get(base+"/versions/{version}", s.getProjectFlagVersion)
	r.With(s.requireNonViewer).Post(base+"/rollback", s.rollbackProjectFlags)
}

func flagWriteError(err error) error {
	var fe *ff.FieldError
	var cfe *configdoc.FieldError
	switch {
	case errors.As(err, &fe):
		return invalid(fe.Field, fe.Message)
	case errors.As(err, &cfe):
		return invalid(cfe.Field, cfe.Msg)
	case errors.Is(err, core.ErrQuotaExceeded):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeQuota, Field: "flags",
			Message: "the org's feature flag documents would exceed " + strconv.Itoa(ff.MaxOrgBytes) + " bytes together"}
	case errors.Is(err, core.ErrConflict):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Field: "base_version",
			Message: "feature flags changed since they were loaded; reload and apply your change again"}
	}
	return err
}

// ---- Project feature flags ----

const projectFlagsBodyLimit = 2 << 20

type projectFlagsView struct {
	EnvironmentID  string              `json:"environment_id"`
	Version        int64               `json:"version"`
	Digest         string              `json:"digest"`
	Flags          []ff.Flag           `json:"flags"`
	Size           int                 `json:"size"`
	UpdatedAt      time.Time           `json:"updated_at"`
	UpdatedBy      string              `json:"updated_by"`
	UpdatedByEmail string              `json:"updated_by_email"`
	Warnings       []configdoc.Warning `json:"warnings"`
}

type projectFlagVersionView struct {
	store.FlagVersion
	CreatedByEmail string    `json:"created_by_email"`
	Flags          []ff.Flag `json:"flags,omitempty"`
}

func (s *server) flagEnv(w http.ResponseWriter, r *http.Request) (*core.Environment, bool) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	e, err := os.Environment(r.Context(), chi.URLParam(r, "env"))
	if err == nil && (e.ProjectID != p.ID || e.Status.RemovesData()) {
		err = notFound("environment")
	}
	if err == nil && s.d.ProjectFlags == nil {
		err = unavailable("feature flags")
	}
	if err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	return e, true
}

func (s *server) projectFlagsView(r *http.Request, d *panelflags.ProjectDoc) projectFlagsView {
	fl := d.Flags
	if fl == nil {
		fl = []ff.Flag{}
	}
	w := d.Warnings
	if w == nil {
		w = []configdoc.Warning{}
	}
	v := projectFlagsView{
		EnvironmentID: d.EnvironmentID,
		Version:       d.Version,
		Digest:        d.Digest,
		Flags:         fl,
		Size:          d.Size,
		UpdatedAt:     d.UpdatedAt,
		UpdatedBy:     d.UpdatedBy,
		Warnings:      w,
	}
	if d.UpdatedBy != "" {
		v.UpdatedByEmail = s.emails(r)[d.UpdatedBy]
	}
	return v
}

func (s *server) auditProjectFlags(r *http.Request, e *core.Environment, action string, d *panelflags.ProjectDoc, ch *ff.Change, extra map[string]any) {
	if ch == nil || (len(ch.Added) == 0 && len(ch.Removed) == 0 && len(ch.Changed) == 0) {
		return
	}
	capped := func(l []string) []string {
		if l == nil {
			return []string{}
		}
		if len(l) > 50 {
			return l[:50]
		}
		return l
	}
	meta := map[string]any{
		"environment_id": e.ID,
		"version":        d.Version,
		"added":          capped(ch.Added),
		"removed":        capped(ch.Removed),
		"changed":        capped(ch.Changed),
	}
	maps.Copy(meta, extra)
	s.audit(r, s.org(r), action, "environment:"+e.ID, meta)
}

func (s *server) getProjectFlags(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	d, err := s.d.ProjectFlags.Get(r.Context(), e.OrgID, e.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.projectFlagsView(r, d))
}

func (s *server) putProjectFlags(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	if err := s.checkEnvWrite(r, e); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Flags       []ff.Flag `json:"flags"`
		BaseVersion *int64    `json:"base_version"`
	}
	if err := decode(w, r, &req, projectFlagsBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.BaseVersion == nil || *req.BaseVersion < 0 {
		s.writeError(w, r, invalid("base_version", "base_version is required (0 before the first write)"))
		return
	}
	d, ch, err := s.d.ProjectFlags.PutDocument(r.Context(), e.OrgID, e.ID, req.Flags, *req.BaseVersion, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditProjectFlags(r, e, "flags.update", d, ch, nil)
	writeJSON(w, http.StatusOK, s.projectFlagsView(r, d))
}

func (s *server) upsertProjectFlag(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	if err := s.checkEnvWrite(r, e); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Flag        *ff.Flag `json:"flag"`
		BaseVersion *int64   `json:"base_version"`
		// Also accept a flat Flag payload directly at top-level for convenience.
		Key             string                     `json:"key"`
		Name            string                     `json:"name"`
		Description     string                     `json:"description"`
		Status          ff.Status                  `json:"status"`
		Percentage      float64                    `json:"percentage"`
		Variants        map[string]int             `json:"variants"`
		Payloads        map[string]json.RawMessage `json:"payloads"`
		Salt            string                     `json:"salt"`
		Overrides       map[string]string          `json:"overrides"`
		InternalVariant string                     `json:"internal_variant"`
		Rules           []ff.Rule                  `json:"rules"`
		HoldoutRequired bool                       `json:"holdout_required"`
		ClientExposed   bool                       `json:"client_exposed"`
	}
	if err := decode(w, r, &req, projectFlagsBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	var f ff.Flag
	if req.Flag != nil {
		f = *req.Flag
	} else {
		f = ff.Flag{
			Key:             req.Key,
			Name:            req.Name,
			Description:     req.Description,
			Status:          req.Status,
			Percentage:      req.Percentage,
			Variants:        req.Variants,
			Payloads:        req.Payloads,
			Salt:            req.Salt,
			Overrides:       req.Overrides,
			InternalVariant: req.InternalVariant,
			Rules:           req.Rules,
			HoldoutRequired: req.HoldoutRequired,
			ClientExposed:   req.ClientExposed,
		}
	}
	if pathKey := chi.URLParam(r, "key"); pathKey != "" {
		f.Key = pathKey
	}
	base := int64(-2)
	if req.BaseVersion != nil {
		base = *req.BaseVersion
	}
	d, ch, err := s.d.ProjectFlags.UpsertFlag(r.Context(), e.OrgID, e.ID, f, base, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditProjectFlags(r, e, "flags.update", d, ch, map[string]any{"key": f.Key})
	writeJSON(w, http.StatusOK, s.projectFlagsView(r, d))
}

func (s *server) deleteProjectFlag(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	if err := s.checkEnvWrite(r, e); err != nil {
		s.writeError(w, r, err)
		return
	}
	key := chi.URLParam(r, "key")
	base := int64(-2)
	if v := r.URL.Query().Get("base_version"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			s.writeError(w, r, invalid("base_version", "base_version must be a non-negative integer"))
			return
		}
		base = n
	}
	d, ch, err := s.d.ProjectFlags.DeleteFlag(r.Context(), e.OrgID, e.ID, key, base, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditProjectFlags(r, e, "flags.delete", d, ch, map[string]any{"key": key})
	writeJSON(w, http.StatusOK, s.projectFlagsView(r, d))
}

func (s *server) rotateProjectFlagSalt(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	if err := s.checkEnvWrite(r, e); err != nil {
		s.writeError(w, r, err)
		return
	}
	key := chi.URLParam(r, "key")
	var req struct {
		BaseVersion *int64 `json:"base_version"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	base := int64(-2)
	if req.BaseVersion != nil {
		base = *req.BaseVersion
	}
	d, ch, err := s.d.ProjectFlags.RotateSalt(r.Context(), e.OrgID, e.ID, key, base, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditProjectFlags(r, e, "flags.rotate_salt", d, ch, map[string]any{"key": key})
	writeJSON(w, http.StatusOK, s.projectFlagsView(r, d))
}

func (s *server) evaluateProjectFlags(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	if ok, wait := s.flagsEvalLimiter.allow("user:"+s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(wait.Seconds()))))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many feature flag evaluations"})
		return
	}
	var req struct {
		Subject    string            `json:"subject"`
		Subjects   []string          `json:"subjects"`
		Internal   bool              `json:"internal"`
		Attributes map[string]string `json:"attributes"`
		Keys       []string          `json:"keys"`
	}
	if err := decode(w, r, &req, ff.MaxEvalBodyBytes); err != nil {
		s.writeError(w, r, err)
		return
	}
	evalCtx := ff.EvalContext{
		Subject:    req.Subject,
		Subjects:   req.Subjects,
		Internal:   req.Internal,
		Attributes: req.Attributes,
	}
	if err := ff.ValidateEvalInput(evalCtx, req.Keys); err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	ver, dig, res, err := s.d.ProjectFlags.Evaluate(r.Context(), e.OrgID, e.ID, evalCtx, req.Keys)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": ver, "digest": dig, "flags": res})
}

func (s *server) listProjectFlagVersions(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	limit, err := queryInt(r, "limit", 20, 1, 50)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var before int64
	if v := r.URL.Query().Get("before"); v != "" {
		if before, err = strconv.ParseInt(v, 10, 64); err != nil || before < 1 {
			s.writeError(w, r, invalid("before", "before must be a version number"))
			return
		}
	}
	vs, err := s.d.ProjectFlags.Versions(r.Context(), e.OrgID, e.ID, before, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	emails := s.emails(r)
	out := list[projectFlagVersionView]{Items: make([]projectFlagVersionView, 0, len(vs))}
	for _, v := range vs {
		out.Items = append(out.Items, projectFlagVersionView{FlagVersion: v, CreatedByEmail: emails[v.CreatedBy]})
	}
	if len(vs) == limit {
		out.Next = strconv.FormatInt(vs[len(vs)-1].Version, 10)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) getProjectFlagVersion(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	n, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
	if err != nil || n < 1 {
		s.writeError(w, r, notFound("version"))
		return
	}
	v, err := s.d.ProjectFlags.Version(r.Context(), e.OrgID, e.ID, n)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	doc, err := ff.Parse(v.Document)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, projectFlagVersionView{
		FlagVersion:    *v,
		CreatedByEmail: s.emails(r)[v.CreatedBy],
		Flags:          doc.Flags,
	})
}

func (s *server) rollbackProjectFlags(w http.ResponseWriter, r *http.Request) {
	e, ok := s.flagEnv(w, r)
	if !ok {
		return
	}
	if err := s.checkEnvWrite(r, e); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Version     int64  `json:"version"`
		BaseVersion *int64 `json:"base_version"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Version < 1 {
		s.writeError(w, r, invalid("version", "version must be a stored version number"))
		return
	}
	if req.BaseVersion == nil || *req.BaseVersion < 0 {
		s.writeError(w, r, invalid("base_version", "base_version is required"))
		return
	}
	d, ch, err := s.d.ProjectFlags.Rollback(r.Context(), e.OrgID, e.ID, req.Version, *req.BaseVersion, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditProjectFlags(r, e, "flags.rollback", d, ch, map[string]any{"restored_version": req.Version})
	writeJSON(w, http.StatusOK, s.projectFlagsView(r, d))
}

// ---- Org effective platform flags (for authenticated org members) ----

// orgMemberFlagResult strips internal evaluation diagnostics (reason, rule_id) and disabled
// flags for non-platform-admin callers so unreleased/off platform flags are never enumerated.
type orgMemberFlagResult struct {
	Key     string          `json:"key"`
	Enabled bool            `json:"enabled"`
	Variant string          `json:"variant"`
	Value   json.RawMessage `json:"value,omitempty"`
}

func (s *server) getOrgEffectiveFeatureFlags(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	orgID := s.org(r).OrgID()
	isInternal := s.isPlatformAdmin(r.Context(), s.user(r).ID)
	res, enabled, err := s.d.PlatformFlags.Effective(r.Context(), orgID, isInternal)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if enabled == nil {
		enabled = []string{}
	}
	if isInternal {
		writeJSON(w, http.StatusOK, map[string]any{
			"org_id":        orgID,
			"feature_flags": enabled,
			"flags":         res,
		})
		return
	}
	filtered := make(map[string]orgMemberFlagResult, len(enabled))
	for _, k := range enabled {
		if r, ok := res[k]; ok && r.Enabled {
			filtered[k] = orgMemberFlagResult{
				Key:     r.Key,
				Enabled: true,
				Variant: r.Variant,
				Value:   r.Value,
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"org_id":        orgID,
		"feature_flags": enabled,
		"flags":         filtered,
	})
}

// ---- Platform Admin feature flags (/api/v1/platform/feature-flags) ----

func (s *server) decodePlatformFlagInput(w http.ResponseWriter, r *http.Request) (panelflags.PlatformFlagInput, error) {
	var raw map[string]json.RawMessage
	if err := decode(w, r, &raw, defaultBodyLimit); err != nil {
		return panelflags.PlatformFlagInput{}, err
	}
	b, _ := json.Marshal(raw)
	var in panelflags.PlatformFlagInput
	if err := json.Unmarshal(b, &in); err != nil {
		return panelflags.PlatformFlagInput{}, invalid("body", "invalid JSON payload")
	}
	_, in.HasVariants = raw["variants"]
	_, in.HasPayloads = raw["payloads"]
	_, in.HasRules = raw["rules"]
	return in, nil
}

func (s *server) listPlatformFeatureFlags(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	items, err := s.d.PlatformFlags.Summary(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list[panelflags.PlatformFlagView]{Items: items})
}

func (s *server) createPlatformFeatureFlag(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	in, err := s.decodePlatformFlagInput(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.PlatformFlags.Create(r.Context(), in, s.user(r).ID)
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			s.writeError(w, r, &Error{Status: http.StatusConflict, Code: codeConflict, Field: "key", Message: "a platform feature flag with this key already exists"})
			return
		}
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditPlatform(r, "platform.feature_flag.create", map[string]any{
		"key": v.Key, "status": v.Status, "percentage": v.Percentage, "holdout_required": v.HoldoutRequired,
	})
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) getPlatformFeatureFlag(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	v, orgs, err := s.d.PlatformFlags.Get(r.Context(), chi.URLParam(r, "key"))
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	if orgs == nil {
		orgs = []store.OrgFeatureFlagWithOrg{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"flag": v, "orgs": orgs})
}

func (s *server) updatePlatformFeatureFlag(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	in, err := s.decodePlatformFlagInput(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.PlatformFlags.Update(r.Context(), chi.URLParam(r, "key"), in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditPlatform(r, "platform.feature_flag.update", map[string]any{
		"key": v.Key, "status": v.Status, "percentage": v.Percentage,
		"internal_access": v.InternalAccess, "holdout_required": v.HoldoutRequired,
	})
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deletePlatformFeatureFlag(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	key := chi.URLParam(r, "key")
	if err := s.d.PlatformFlags.Delete(r.Context(), key); err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditPlatform(r, "platform.feature_flag.delete", map[string]any{"key": key})
	noContent(w)
}

func (s *server) setPlatformFeatureFlagInternalAccess(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	key := chi.URLParam(r, "key")
	v, err := s.d.PlatformFlags.SetInternalAccess(r.Context(), key, *req.Enabled, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	s.auditPlatform(r, "platform.feature_flag.internal_access", map[string]any{"key": key, "enabled": *req.Enabled})
	writeJSON(w, http.StatusOK, v)
}

func (s *server) listPlatformFeatureFlagOrgs(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	limit, err := queryInt(r, "limit", 100, 1, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	offset, err := queryInt(r, "offset", 0, 0, 10000)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	orgs, err := s.d.PlatformFlags.ListFlagOrgs(r.Context(), chi.URLParam(r, "key"), limit, offset)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	if orgs == nil {
		orgs = []store.OrgFeatureFlagWithOrg{}
	}
	writeJSON(w, http.StatusOK, list[store.OrgFeatureFlagWithOrg]{Items: orgs})
}

func (s *server) evaluatePlatformFeatureFlag(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	var req struct {
		OrgID      string            `json:"org_id"`
		Internal   bool              `json:"internal"`
		Attributes map[string]string `json:"attributes"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.PlatformFlags.Evaluate(r.Context(), chi.URLParam(r, "key"), req.OrgID, req.Internal, req.Attributes)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) getPlatformOrgFeatureFlags(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	v, err := s.d.PlatformFlags.GetOrgFlags(r.Context(), chi.URLParam(r, "org"), false)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putPlatformOrgFeatureFlags(w http.ResponseWriter, r *http.Request) {
	if s.d.PlatformFlags == nil {
		s.writeError(w, r, unavailable("platform feature flags"))
		return
	}
	var req struct {
		Flags        []panelflags.OrgFlagAssignment `json:"flags"`
		FeatureFlags []string                       `json:"feature_flags"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	assignments := req.Flags
	if assignments == nil && req.FeatureFlags != nil {
		assignments = make([]panelflags.OrgFlagAssignment, 0, len(req.FeatureFlags))
		for _, k := range req.FeatureFlags {
			if tk := strings.TrimSpace(k); tk != "" {
				assignments = append(assignments, panelflags.OrgFlagAssignment{Key: tk, Variant: "treatment"})
			}
		}
	}
	orgID := chi.URLParam(r, "org")
	v, err := s.d.PlatformFlags.ReplaceOrgFlags(r.Context(), orgID, assignments, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, flagWriteError(err))
		return
	}
	keys := make([]string, 0, len(v.ExplicitFlags))
	for _, f := range v.ExplicitFlags {
		keys = append(keys, f.Key)
	}
	s.auditPlatform(r, "platform.org_feature_flags.update", map[string]any{
		"org_id": orgID, "flags": keys,
	})
	writeJSON(w, http.StatusOK, v)
}
