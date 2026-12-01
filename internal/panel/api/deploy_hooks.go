package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/machinetokens"
	"github.com/evumi/berth/internal/panel/releasepolicy"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	maxDeployHooksPerService  = 10
	deployHookBodyLimit       = 8 << 10
	deployHookPerHookPerMin   = 10
	deployHookIPFallbackLimit = 60
)

type deployHookView struct {
	ID               string     `json:"id"`
	OrgID            string     `json:"org_id"`
	ProjectID        string     `json:"project_id"`
	ServiceID        string     `json:"service_id"`
	EnvironmentID    string     `json:"environment_id"`
	Name             string     `json:"name"`
	Mode             string     `json:"mode"`
	AllowRefOverride bool       `json:"allow_ref_override"`
	TokenLast4       string     `json:"token_last4"`
	CreatedBy        string     `json:"created_by"`
	CreatedAt        time.Time  `json:"created_at"`
	LastTriggeredAt  *time.Time `json:"last_triggered_at"`
	TriggerCount     int64      `json:"trigger_count"`
}

func toDeployHookView(h *store.DeployHook) deployHookView {
	return deployHookView{
		ID:               h.ID,
		OrgID:            h.OrgID,
		ProjectID:        h.ProjectID,
		ServiceID:        h.ServiceID,
		EnvironmentID:    h.EnvironmentID,
		Name:             h.Name,
		Mode:             h.Mode,
		AllowRefOverride: h.AllowRefOverride,
		TokenLast4:       h.Last4,
		CreatedBy:        h.CreatedBy,
		CreatedAt:        h.CreatedAt,
		LastTriggeredAt:  optTime(h.LastTriggeredAt),
		TriggerCount:     h.TriggerCount,
	}
}

func (s *server) deployHookRoutes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	p := "/services/{service}/deploy-hooks"
	r.Get(p, s.listDeployHooks)
	r.With(member).Post(p, s.createDeployHook)
	r.With(member).Delete(p+"/{hook}", s.deleteDeployHook)
}

func (s *server) listDeployHooks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	hs, err := os.DeployHooks(ctx, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]deployHookView, 0, len(hs))
	for i := range hs {
		out = append(out, toDeployHookView(&hs[i]))
	}
	writeJSON(w, http.StatusOK, items(out))
}

type createDeployHookReq struct {
	Name             string `json:"name"`
	Mode             string `json:"mode"`
	AllowRefOverride bool   `json:"allow_ref_override"`
	EnvironmentID    string `json:"environment_id,omitempty"`
}

func (s *server) createDeployHook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if svc.Deleting {
		s.writeError(w, r, conflict("service is being deleted"))
		return
	}
	if svc.Source.Type == core.SourceDatabase {
		s.writeError(w, r, invalid("service", "deploy hooks are not supported for database services"))
		return
	}
	// A deploy hook triggers production deploys; enforce the project's release deployer policy
	// at creation time so members cannot mint a hook to bypass Deployers=owner.
	if releasepolicy.Applies(svc) {
		pol, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if pol != nil && !releasepolicy.MayDeploy(pol, membership(r).Role) {
			s.writeError(w, r, forbidden("this project's release policy lets only owners create deploy hooks for production"))
			return
		}
	}
	var req createDeployHookReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 64 || strings.ContainsAny(req.Name, "\r\n\t") {
		s.writeError(w, r, invalid("name", "name must be 1 to 64 characters on one line"))
		return
	}

	// Strictly bind deploy hooks to the service's production environment (Hard Rule 7).
	var env *core.Environment
	if strings.TrimSpace(req.EnvironmentID) == "" {
		envs, err := os.Environments(ctx, svc.ProjectID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for i := range envs {
			if envs[i].Kind == core.EnvProduction && envs[i].Status != core.EnvDeleted {
				env = &envs[i]
				break
			}
		}
		if env == nil {
			s.writeError(w, r, notFound("production environment"))
			return
		}
	} else {
		env, err = s.envForService(ctx, os, svc, req.EnvironmentID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if env.Kind != core.EnvProduction {
			s.writeError(w, r, invalid("environment_id", "deploy hooks can only target the production environment"))
			return
		}
	}

	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		if svc.Source.Type == core.SourceImage {
			mode = "pull_image"
		} else {
			mode = "rebuild"
		}
	}
	switch mode {
	case "rebuild":
		if svc.Source.Type == core.SourceImage {
			s.writeError(w, r, invalid("mode", "image services use pull_image or redeploy"))
			return
		}
	case "pull_image":
		if svc.Source.Type != core.SourceImage {
			s.writeError(w, r, invalid("mode", "pull_image is only valid for image services"))
			return
		}
	case "redeploy":
	default:
		s.writeError(w, r, invalid("mode", "mode must be rebuild, redeploy or pull_image"))
		return
	}

	isGit := svc.Source.Type == core.SourceGit || svc.Source.WorkerApp()
	if req.AllowRefOverride && (!isGit || mode == "redeploy") {
		s.writeError(w, r, invalid("allow_ref_override", "ref override requires a Git service with rebuild mode"))
		return
	}

	token, hash, last4 := machinetokens.NewDeployHookSecret()
	h := &store.DeployHook{
		ProjectID:        svc.ProjectID,
		ServiceID:        svc.ID,
		EnvironmentID:    env.ID,
		Name:             req.Name,
		Mode:             mode,
		AllowRefOverride: req.AllowRefOverride,
		Hash:             hash,
		Last4:            last4,
		CreatedBy:        s.user(r).ID,
		CreatedAt:        s.now(),
	}
	if err := os.CreateDeployHook(ctx, h, maxDeployHooksPerService); err != nil {
		if errors.Is(err, core.ErrQuotaExceeded) {
			err = quota("at most 10 deploy hooks per service")
		}
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "deploy_hook.create", "service:"+svc.ID, map[string]any{
		"id":                 h.ID,
		"name":               h.Name,
		"mode":               h.Mode,
		"allow_ref_override": h.AllowRefOverride,
		"environment_id":     h.EnvironmentID,
	})
	url := s.panelOrigin() + apiPrefix + "/deploy-hooks/" + token
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"hook":  toDeployHookView(h),
		"token": token,
		"url":   url,
	})
}

func (s *server) deleteDeployHook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	h, err := os.DeployHook(ctx, chi.URLParam(r, "hook"))
	if err == nil && h.ServiceID != svc.ID {
		err = notFound("deploy hook")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.DeleteDeployHook(ctx, h.ID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "deploy_hook.delete", "service:"+svc.ID, map[string]any{
		"id":   h.ID,
		"name": h.Name,
	})
	noContent(w)
}

func extractDeployHookToken(r *http.Request) string {
	if t := chi.URLParam(r, "token"); t != "" {
		return t
	}
	hdr := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(hdr, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(tok)
}

// decodeDeployHookBody parses an optional <=8 KiB JSON body containing only {"ref": "..."}.
// Unknown fields (such as repo, image, environment_id) are explicitly rejected.
func decodeDeployHookBody(w http.ResponseWriter, r *http.Request) (string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, deployHookBodyLimit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if ct := r.Header.Get("Content-Type"); ct != "" {
			if err := requireJSON(r); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	if err := requireJSON(r); err != nil {
		return "", err
	}
	var req struct {
		Ref string `json:"ref"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return "", invalid("", "body may contain only optional {\"ref\": \"<commit sha>\"}")
	}
	if dec.More() {
		return "", invalid("", "unexpected data after JSON body")
	}
	return strings.TrimSpace(req.Ref), nil
}

// triggerDeployHook handles POST /api/v1/deploy-hooks/{token} and
// POST /api/v1/deploy-hooks with Authorization: Bearer bdh_...
func (s *server) triggerDeployHook(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	now := s.now()

	// IP fallback rate limit protects against token guessing before hash lookup.
	ipKey := s.limiter.Client(r)
	if !s.deployHookIPs.Allow("ip:" + ipKey) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many deploy hook requests; try again later"})
		return
	}

	tok := extractDeployHookToken(r)
	if !machinetokens.ValidFormat(machinetokens.DeployHookPrefix, tok) {
		s.writeError(w, r, notFound("deploy hook"))
		return
	}

	ctx := r.Context()
	hook, err := s.d.Store.System().DeployHookByHash(ctx, machinetokens.Hash(tok))
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			s.writeError(w, r, notFound("deploy hook"))
			return
		}
		s.writeError(w, r, err)
		return
	}

	// Per-hook rate limit (10/min).
	if ok, wait := s.deployHooks.allow(hook.OrgID+":"+hook.ID, now); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "deploy hook rate limit exceeded; try again later"})
		return
	}

	ref, err := decodeDeployHookBody(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	os := s.d.Store.Org(hook.OrgID)
	svc, err := os.Service(ctx, hook.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := os.Environment(ctx, hook.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Defense in depth: only production of the bound project (Hard Rule 7).
	if env.Kind != core.EnvProduction || svc.ProjectID != hook.ProjectID || env.ProjectID != hook.ProjectID {
		s.writeError(w, r, conflict("deploy hook target is no longer valid"))
		return
	}
	if svc.Deleting {
		s.writeError(w, r, conflict("service is being deleted"))
		return
	}
	if svc.Source.Type == core.SourceDatabase {
		s.writeError(w, r, conflict("deploy hooks are not supported for database services"))
		return
	}
	if svc.Paused {
		s.writeError(w, r, errServicePaused)
		return
	}
	if err := deployableEnv(env); err != nil {
		s.writeError(w, r, err)
		return
	}
	// If the effective release policy requires owner-only production deploys (including policies
	// tightened after the hook was created), require that the hook creator is still an org owner.
	if releasepolicy.Applies(svc) {
		pol, err := releasepolicy.Effective(ctx, os, svc.ProjectID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if pol != nil && !releasepolicy.MayDeploy(pol, core.RoleMember) {
			ms, _, err := os.Members(ctx)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			creatorIsOwner := false
			for _, m := range ms {
				if m.UserID == hook.CreatedBy && m.Role == core.RoleOwner {
					creatorIsOwner = true
					break
				}
			}
			if !creatorIsOwner {
				s.writeError(w, r, forbidden("this project's release policy lets only owners deploy to production"))
				return
			}
		}
	}
	if s.d.Deploys == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}

	d := &core.Deployment{
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		Trigger:       "deploy_hook",
		CreatedBy:     "hook:" + hook.ID,
	}

	switch hook.Mode {
	case "redeploy":
		if ref != "" {
			s.writeError(w, r, invalid("ref", "redeploy hooks reuse the live image and do not accept ref"))
			return
		}
		live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if live.Image == "" {
			s.writeError(w, r, conflict("the live deployment has no image to reuse"))
			return
		}
		d.Image, d.CommitSHA, d.CommitMessage = live.Image, live.CommitSHA, live.CommitMessage
	case "pull_image":
		if ref != "" {
			s.writeError(w, r, invalid("ref", "pull_image hooks do not accept ref"))
			return
		}
		if svc.Source.Type != core.SourceImage {
			s.writeError(w, r, conflict("service is no longer an image service"))
			return
		}
	case "rebuild":
		if svc.Source.Type == core.SourceImage {
			s.writeError(w, r, conflict("image services use pull_image or redeploy"))
			return
		}
		if svc.Source.Type == core.SourceWorker && !svc.Source.WorkerApp() {
			doc, err := os.WorkerDocument(ctx, svc.ProjectID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			d.CommitSHA = doc.Revision
		}
	default:
		s.writeError(w, r, conflict("invalid deploy hook mode"))
		return
	}

	if ref != "" {
		isGit := svc.Source.Type == core.SourceGit || svc.Source.WorkerApp()
		if !hook.AllowRefOverride || !isGit {
			s.writeError(w, r, invalid("ref", "this deploy hook does not allow ref overrides"))
			return
		}
		if !shaRe.MatchString(ref) {
			s.writeError(w, r, invalid("ref", "ref must be a commit SHA (7 to 40 lowercase hex characters)"))
			return
		}
		d.CommitSHA = ref
	}

	created, err := s.ensureGeneratedDomain(ctx, os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.enqueue(r, os, d); err != nil {
		s.writeError(w, r, err)
		return
	}
	if created {
		s.routesChanged(ctx)
	}
	_ = os.RecordDeployHookTrigger(ctx, hook.ID, now)
	_ = audit.Record(ctx, os, "hook:"+hook.ID, "deploy_hook.trigger", "deployment:"+d.ID, map[string]any{
		"hook_id":        hook.ID,
		"service_id":     svc.ID,
		"environment_id": env.ID,
		"mode":           hook.Mode,
	})
	writeJSON(w, http.StatusAccepted, map[string]any{
		"deployment_id": d.ID,
		"status":        d.Status,
	})
}
