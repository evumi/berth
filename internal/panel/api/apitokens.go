package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/apitokens"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

// Project API tokens (docs/API.md "API tokens"): bearer secrets for the panel's
// Cloudflare-compatible queue API (/client/v4), one environment and a set of permissions each.
// The secret is returned once, by the create call; only its hash is stored.

const (
	maxAPITokensPerProject = 50
	maxAPITokenDays        = 3650
)

type apiTokenView struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	EnvironmentID   string     `json:"environment_id"`
	EnvironmentName string     `json:"environment_name"`
	Permissions     []string   `json:"permissions"`
	Prefix          string     `json:"prefix"`
	CreatedBy       string     `json:"created_by"`
	CreatedByEmail  string     `json:"created_by_email"`
	CreatedAt       time.Time  `json:"created_at"`
	ExpiresAt       *time.Time `json:"expires_at"`
	LastUsedAt      *time.Time `json:"last_used_at"`
}

func optTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func tokenView(t *store.APIToken, envNames, emails map[string]string) apiTokenView {
	return apiTokenView{ID: t.ID, Name: t.Name, EnvironmentID: t.EnvironmentID, EnvironmentName: envNames[t.EnvironmentID],
		Permissions: slices.Clone(t.Permissions), Prefix: t.Prefix, CreatedBy: t.CreatedBy, CreatedByEmail: emails[t.CreatedBy],
		CreatedAt: t.CreatedAt, ExpiresAt: optTime(t.ExpiresAt), LastUsedAt: optTime(t.LastUsedAt)}
}

func (s *server) apiTokenRoutes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	p := "/projects/{project}/api-tokens"
	r.Get(p, s.listAPITokens)
	r.With(member).Post(p, s.createAPIToken)
	r.With(member).Delete(p+"/{token}", s.revokeAPIToken)
}

// tokenNames are the project's environment names and the org's member emails.
func (s *server) tokenNames(r *http.Request, os store.OrgStore, projectID string) (envs, emails map[string]string) {
	envs, emails = map[string]string{}, map[string]string{}
	if es, err := os.Environments(r.Context(), projectID); err == nil {
		for _, e := range es {
			envs[e.ID] = e.Name
		}
	}
	if _, us, err := os.Members(r.Context()); err == nil {
		for _, u := range us {
			emails[u.ID] = u.Email
		}
	}
	return envs, emails
}

func (s *server) listAPITokens(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ts, err := os.APITokens(r.Context(), p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	envs, emails := s.tokenNames(r, os, p.ID)
	out := make([]apiTokenView, 0, len(ts))
	for i := range ts {
		out = append(out, tokenView(&ts[i], envs, emails))
	}
	writeJSON(w, http.StatusOK, items(out))
}

type createAPITokenReq struct {
	Name          string   `json:"name"`
	EnvironmentID string   `json:"environment_id"`
	Permissions   []string `json:"permissions"`
	ExpiresInDays *int     `json:"expires_in_days"`
}

func (s *server) createAPIToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req createAPITokenReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 64 || strings.ContainsAny(req.Name, "\r\n\t") {
		s.writeError(w, r, invalid("name", "name must be 1 to 64 characters on one line"))
		return
	}
	env, err := os.Environment(ctx, req.EnvironmentID)
	if err != nil || env.ProjectID != p.ID || env.Status == core.EnvDeleted {
		s.writeError(w, r, invalid("environment_id", "no such environment in this project"))
		return
	}
	var perms []string
	for _, x := range req.Permissions {
		if !cfcompat.ValidPerm(x) {
			s.writeError(w, r, invalid("permissions", "permissions are queues:send and queues:consume"))
			return
		}
		if !slices.Contains(perms, x) {
			perms = append(perms, x)
		}
	}
	if len(perms) == 0 {
		s.writeError(w, r, invalid("permissions", "give at least one permission: queues:send, queues:consume"))
		return
	}
	slices.Sort(perms) // stable order: queues:consume, queues:send
	now := s.now()
	var expires time.Time
	if req.ExpiresInDays != nil {
		if *req.ExpiresInDays < 1 || *req.ExpiresInDays > maxAPITokenDays {
			s.writeError(w, r, invalid("expires_in_days", "expires_in_days must be 1 to 3650, or null for no expiry"))
			return
		}
		expires = now.Add(time.Duration(*req.ExpiresInDays) * 24 * time.Hour)
	}
	secret, hash, prefix := apitokens.New()
	u := s.user(r)
	t := &store.APIToken{ProjectID: p.ID, EnvironmentID: env.ID, Name: req.Name, Permissions: perms, Prefix: prefix, Hash: hash,
		CreatedBy: u.ID, CreatedAt: now, ExpiresAt: expires}
	if err := os.CreateAPIToken(ctx, t, maxAPITokensPerProject); err != nil {
		if errors.Is(err, core.ErrQuotaExceeded) {
			err = quota("at most 50 API tokens per project; revoke one first")
		}
		s.writeError(w, r, err)
		return
	}
	// "id", not "api_token": audit.Record drops meta keys that look like a secret's name.
	s.audit(r, os, "api_token.create", "project:"+p.ID, map[string]any{"id": t.ID, "name": t.Name,
		"environment_id": env.ID, "permissions": perms, "expires_at": optTime(expires)})
	v := tokenView(t, map[string]string{env.ID: env.Name}, map[string]string{u.ID: u.Email})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{"token": v, "secret": secret})
}

func (s *server) revokeAPIToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	t, err := os.APIToken(ctx, chi.URLParam(r, "token"))
	if err == nil && t.ProjectID != p.ID {
		err = notFound("api token")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !t.RevokedAt.IsZero() {
		noContent(w)
		return
	}
	if err := os.RevokeAPIToken(ctx, t.ID, s.now()); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "api_token.revoke", "project:"+p.ID, map[string]any{"id": t.ID, "name": t.Name, "environment_id": t.EnvironmentID})
	noContent(w)
}
