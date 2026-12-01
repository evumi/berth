package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/store"
)

// ConfigService is the project config manager (*config.Service). Nil: the config routes answer
// 503.
type ConfigService interface {
	Get(ctx context.Context, orgID, envID string) (*config.Doc, error)
	Put(ctx context.Context, orgID, envID string, raw []byte, base int64, by string) (*config.Doc, *config.Change, error)
	Rollback(ctx context.Context, orgID, envID string, version, base int64, by string) (*config.Doc, *config.Change, error)
	Versions(ctx context.Context, orgID, envID string, before int64, limit int) ([]store.ConfigVersion, error)
	Version(ctx context.Context, orgID, envID string, n int64) (*store.ConfigVersion, error)
	Tokens(ctx context.Context, orgID, projectID string) ([]store.ConfigToken, error)
	Rotate(ctx context.Context, orgID, projectID string, envIDs []string) ([]string, error)
}

func (s *server) configRoutes(r chi.Router) {
	base := "/projects/{project}/environments/{env}/config"
	r.Get(base, s.getConfig)
	r.With(s.requireNonViewer).Put(base, s.putConfig)
	r.Get(base+"/versions", s.listConfigVersions)
	r.Get(base+"/versions/{version}", s.getConfigVersion)
	r.With(s.requireNonViewer).Post(base+"/rollback", s.rollbackConfig)
	r.Get("/projects/{project}/config/tokens", s.listConfigTokens)
	r.With(s.requireArch).Post("/projects/{project}/config/rotate-token", s.rotateConfigToken)
}

// configDocBody bounds PUT: a pretty-printed document may be larger than its canonical form.
const configDocBody = 4 << 20

type configView struct {
	EnvironmentID  string              `json:"environment_id"`
	Version        int64               `json:"version"`
	Digest         string              `json:"digest"`
	Document       json.RawMessage     `json:"document"`
	Size           int                 `json:"size"`
	UpdatedAt      time.Time           `json:"updated_at"`
	UpdatedBy      string              `json:"updated_by"`
	UpdatedByEmail string              `json:"updated_by_email"`
	Warnings       []configdoc.Warning `json:"warnings"`
}

type configVersionView struct {
	store.ConfigVersion
	CreatedByEmail string          `json:"created_by_email"`
	Document       json.RawMessage `json:"document,omitempty"`
}

type configTokenView struct {
	EnvironmentID      string    `json:"environment_id"`
	EnvironmentName    string    `json:"environment_name"`
	CreatedAt          time.Time `json:"created_at"`
	PreviousValidUntil time.Time `json:"previous_valid_until"`
}

// configEnv checks the service is there and that {env} is an environment of {project} in this
// org (another org's or project's ids are 404).
func (s *server) configEnv(w http.ResponseWriter, r *http.Request) (*core.Environment, bool) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	e, err := os.Environment(r.Context(), chi.URLParam(r, "env"))
	if err == nil && (e.ProjectID != p.ID || e.Status == core.EnvDeleted) {
		err = notFound("environment")
	}
	if err == nil && s.d.Config == nil {
		err = unavailable("config")
	}
	if err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	return e, true
}

// emails maps the org's member ids to emails (removed members show no email).
func (s *server) emails(r *http.Request) map[string]string {
	out := map[string]string{}
	_, users, err := s.org(r).Members(r.Context())
	if err != nil {
		return out
	}
	for _, u := range users {
		out[u.ID] = u.Email
	}
	return out
}

func (s *server) configView(r *http.Request, d *config.Doc) configView {
	w := d.Warnings
	if w == nil {
		w = []configdoc.Warning{}
	}
	v := configView{EnvironmentID: d.EnvironmentID, Version: d.Version, Digest: d.Digest, Document: json.RawMessage(d.Document),
		Size: d.Size, UpdatedAt: d.UpdatedAt, UpdatedBy: d.UpdatedBy, Warnings: w}
	if d.UpdatedBy != "" {
		v.UpdatedByEmail = s.emails(r)[d.UpdatedBy]
	}
	return v
}

func (s *server) getConfig(w http.ResponseWriter, r *http.Request) {
	e, ok := s.configEnv(w, r)
	if !ok {
		return
	}
	d, err := s.d.Config.Get(r.Context(), e.OrgID, e.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.configView(r, d))
}

// configWriteError maps config write errors to the API's.
func configWriteError(err error) error {
	var fe *configdoc.FieldError
	switch {
	case errors.As(err, &fe):
		return invalid(fe.Field, fe.Msg)
	case errors.Is(err, core.ErrQuotaExceeded):
		return &Error{Status: http.StatusUnprocessableEntity, Code: codeQuota, Field: "document",
			Message: "the org's config documents would exceed " + strconv.Itoa(configdoc.MaxOrgBytes) + " bytes together"}
	case errors.Is(err, core.ErrConflict):
		return &Error{Status: http.StatusConflict, Code: codeConflict, Field: "base_version",
			Message: "the config was changed since it was loaded; reload it and apply your change again"}
	}
	return err
}

func (s *server) auditConfig(r *http.Request, e *core.Environment, action string, d *config.Doc, ch *config.Change, extra map[string]any) {
	if d.Version == ch.BaseVersion {
		return // nothing written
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
	meta := map[string]any{"environment_id": e.ID, "version": d.Version, "base_version": ch.BaseVersion,
		"added": capped(ch.Added), "removed": capped(ch.Removed), "changed": capped(ch.Changed)}
	maps.Copy(meta, extra)
	s.audit(r, s.org(r), action, "environment:"+e.ID, meta)
}

func (s *server) putConfig(w http.ResponseWriter, r *http.Request) {
	e, ok := s.configEnv(w, r)
	if !ok {
		return
	}
	if err := s.checkEnvWrite(r, e); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Document    json.RawMessage `json:"document"`
		BaseVersion *int64          `json:"base_version"`
	}
	if err := decode(w, r, &req, configDocBody); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Document) == 0 {
		s.writeError(w, r, invalid("document", "document is required"))
		return
	}
	if req.BaseVersion == nil || *req.BaseVersion < 0 {
		s.writeError(w, r, invalid("base_version", "base_version is required: the version the change was made on (0 before the first write)"))
		return
	}
	d, ch, err := s.d.Config.Put(r.Context(), e.OrgID, e.ID, req.Document, *req.BaseVersion, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, configWriteError(err))
		return
	}
	s.auditConfig(r, e, "config.update", d, ch, nil)
	writeJSON(w, http.StatusOK, s.configView(r, d))
}

func (s *server) rollbackConfig(w http.ResponseWriter, r *http.Request) {
	e, ok := s.configEnv(w, r)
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
		s.writeError(w, r, invalid("base_version", "base_version is required: the current version"))
		return
	}
	d, ch, err := s.d.Config.Rollback(r.Context(), e.OrgID, e.ID, req.Version, *req.BaseVersion, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, configWriteError(err))
		return
	}
	s.auditConfig(r, e, "config.rollback", d, ch, map[string]any{"restored_version": req.Version})
	writeJSON(w, http.StatusOK, s.configView(r, d))
}

func (s *server) listConfigVersions(w http.ResponseWriter, r *http.Request) {
	e, ok := s.configEnv(w, r)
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
			s.writeError(w, r, invalid("before", "before must be a version number (the next cursor of the previous page)"))
			return
		}
	}
	vs, err := s.d.Config.Versions(r.Context(), e.OrgID, e.ID, before, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	emails := s.emails(r)
	out := list[configVersionView]{Items: make([]configVersionView, 0, len(vs))}
	for _, v := range vs {
		out.Items = append(out.Items, configVersionView{ConfigVersion: v, CreatedByEmail: emails[v.CreatedBy]})
	}
	if len(vs) == limit {
		out.Next = strconv.FormatInt(vs[len(vs)-1].Version, 10)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) getConfigVersion(w http.ResponseWriter, r *http.Request) {
	e, ok := s.configEnv(w, r)
	if !ok {
		return
	}
	n, err := strconv.ParseInt(chi.URLParam(r, "version"), 10, 64)
	if err != nil || n < 1 {
		s.writeError(w, r, notFound("config version"))
		return
	}
	v, err := s.d.Config.Version(r.Context(), e.OrgID, e.ID, n)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, configVersionView{ConfigVersion: *v, CreatedByEmail: s.emails(r)[v.CreatedBy], Document: json.RawMessage(v.Document)})
}

func (s *server) configTokenViews(ctx context.Context, os store.OrgStore, projectID string, ts []store.ConfigToken) ([]configTokenView, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, e := range envs {
		names[e.ID] = e.Name
	}
	out := make([]configTokenView, 0, len(ts))
	for _, t := range ts {
		v := configTokenView{EnvironmentID: t.EnvironmentID, EnvironmentName: names[t.EnvironmentID], CreatedAt: t.CreatedAt}
		if t.PrevValidUntil.After(s.now()) {
			v.PreviousValidUntil = t.PrevValidUntil
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *server) listConfigTokens(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err == nil && s.d.Config == nil {
		err = unavailable("config")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ts, err := s.d.Config.Tokens(r.Context(), os.OrgID(), p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	views, err := s.configTokenViews(r.Context(), os, p.ID, ts)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(views))
}

func (s *server) rotateConfigToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err == nil && s.d.Config == nil {
		err = unavailable("config")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		EnvironmentID string `json:"environment_id"`
	}
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	var envIDs []string
	if req.EnvironmentID != "" {
		e, err := os.Environment(ctx, req.EnvironmentID)
		if err == nil && e.ProjectID != p.ID {
			err = notFound("environment")
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		envIDs = []string{e.ID}
	} else {
		envs, err := os.Environments(ctx, p.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, e := range envs {
			if e.Status != core.EnvDeleted {
				envIDs = append(envIDs, e.ID)
			}
		}
	}
	done, err := s.d.Config.Rotate(ctx, os.OrgID(), p.ID, envIDs)
	if len(done) > 0 {
		s.audit(r, os, "config.rotate_token", "project:"+p.ID, map[string]any{"environments": done})
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ts, err := s.d.Config.Tokens(ctx, os.OrgID(), p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	views, err := s.configTokenViews(ctx, os, p.ID, ts)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(views))
}
