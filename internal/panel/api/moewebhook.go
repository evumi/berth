package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/go-chi/chi/v5"
)

type scriptBox interface {
	SealOrgSecret(context.Context, string, string, string, []byte) ([]byte, []byte, error)
	OpenOrgSecret(context.Context, string, string, string, []byte, []byte) ([]byte, error)
}

func (s *server) createScriptWebhook(w http.ResponseWriter, r *http.Request) {
	if !s.moeAvailable(w, r) {
		return
	}
	var req struct {
		ServiceID     string `json:"service_id"`
		EnvironmentID string `json:"environment_id"`
		Secret        string `json:"secret"`
	}
	if err := decode(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Secret) < 32 || len(req.Secret) > 256 {
		s.writeError(w, r, invalid("secret", "use a signing secret of 32 to 256 bytes"))
		return
	}
	box, ok := s.d.Secrets.(scriptBox)
	if !ok {
		s.writeError(w, r, unavailable("webhook encryption"))
		return
	}
	os := s.org(r)
	svc, err := os.Service(r.Context(), req.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := os.Environment(r.Context(), req.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	project := chi.URLParam(r, "project")
	if svc.ProjectID != project || env.ProjectID != project {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	// Generic providers cannot assert GitHub fork approval or a preview's pinned head.
	if env.Kind != core.EnvProduction || svc.Source.Type != core.SourceGit {
		s.writeError(w, r, invalid("environment_id", "webhooks require a production Git service"))
		return
	}
	v := core.ScriptWebhook{ID: ids.New("jwh_"), ProjectID: project, ServiceID: svc.ID, EnvironmentID: env.ID, CreatedAt: s.now().UTC()}
	v.SecretCipher, v.SecretNonce, err = box.SealOrgSecret(r.Context(), os.OrgID(), "script-webhook", v.ID, []byte(req.Secret))
	if err == nil {
		err = os.CreateScriptWebhook(r.Context(), &v)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "script.webhook.create", "webhook:"+v.ID, nil)
	writeJSON(w, 201, map[string]any{"webhook": v, "path": scriptWebhookPath(os.OrgID(), v.ID)})
}

func scriptWebhookPath(org, id string) string { return "/api/v1/script-webhooks/" + org + "/" + id }

func (s *server) listScriptWebhooks(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	hooks, err := os.ScriptWebhooks(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	type item struct {
		core.ScriptWebhook
		Path string `json:"path"`
	}
	out := make([]item, 0, len(hooks))
	for _, h := range hooks {
		out = append(out, item{h, scriptWebhookPath(os.OrgID(), h.ID)})
	}
	writeJSON(w, 200, map[string]any{"webhooks": out})
}

func (s *server) deleteScriptWebhook(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	hook, err := os.ScriptWebhook(r.Context(), chi.URLParam(r, "webhook"))
	if err == nil && hook.ProjectID != chi.URLParam(r, "project") {
		err = core.ErrNotFound
	}
	if err == nil {
		err = os.DeleteScriptWebhook(r.Context(), hook.ID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "script.webhook.delete", "webhook:"+hook.ID, nil)
	w.WriteHeader(http.StatusNoContent)
}

// scriptWebhook authenticates exact bytes before parsing or executing code.
func (s *server) scriptWebhook(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int) { writeJSON(w, status, map[string]string{"error": "webhook rejected"}) }
	if s.d.Moe == nil || s.d.Deploys == nil {
		fail(503)
		return
	}
	if s.scriptHookIPs != nil && !s.scriptHookIPs.Allow("ip:"+s.limiter.Client(r)) {
		fail(429)
		return
	}
	os := s.d.Store.Org(chi.URLParam(r, "org"))
	hook, err := os.ScriptWebhook(r.Context(), chi.URLParam(r, "webhook"))
	if err != nil {
		fail(404)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 96<<10))
	if err != nil {
		fail(413)
		return
	}
	timestamp := r.Header.Get("X-Berth-Timestamp")
	sec, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || time.Since(time.Unix(sec, 0)) > 5*time.Minute || time.Until(time.Unix(sec, 0)) > time.Minute {
		fail(401)
		return
	}
	box, ok := s.d.Secrets.(scriptBox)
	if !ok {
		fail(503)
		return
	}
	key, err := box.OpenOrgSecret(r.Context(), os.OrgID(), "script-webhook", hook.ID, hook.SecretCipher, hook.SecretNonce)
	if err != nil {
		fail(503)
		return
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(timestamp + "."))
	_, _ = mac.Write(body)
	clear(key)
	signature, err := hex.DecodeString(strings.TrimPrefix(r.Header.Get("X-Berth-Signature"), "sha256="))
	if err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		fail(401)
		return
	}
	// Deduct the per-hook quota only after HMAC verification so unauthenticated requests cannot
	// exhaust a valid hook's delivery budget.
	if ok, _ := s.scriptHooks.allow(os.OrgID()+":"+hook.ID, s.now()); !ok {
		fail(429)
		return
	}
	if !json.Valid(body) {
		fail(400)
		return
	}
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	claimedAt := s.now()
	fresh, err := os.ClaimScriptDelivery(r.Context(), hook.ID, digest, claimedAt)
	if err != nil {
		fail(503)
		return
	}
	if !fresh {
		writeJSON(w, 200, map[string]bool{"duplicate": true})
		return
	}
	success := false
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = os.FinishScriptDelivery(ctx, hook.ID, digest, claimedAt, success)
	}()
	svc, err := os.Service(r.Context(), hook.ServiceID)
	if err != nil {
		fail(404)
		return
	}
	env, err := os.Environment(r.Context(), hook.EnvironmentID)
	if err != nil || env.Kind != core.EnvProduction || svc.ProjectID != hook.ProjectID || env.ProjectID != hook.ProjectID || svc.Source.Type != core.SourceGit {
		fail(409)
		return
	}
	if deployableEnv(env) != nil {
		fail(409)
		return
	}
	bindings, err := os.ScriptBindings(r.Context(), hook.ProjectID)
	if err != nil {
		fail(503)
		return
	}
	var version *core.ScriptVersion
	for _, b := range bindings {
		if b.Kind == "webhook" && b.VersionID != "" {
			version, err = os.ScriptVersion(r.Context(), b.VersionID)
			break
		}
	}
	if err != nil || version == nil {
		fail(503)
		return
	}
	result, err := (moehooks.Runner{Execute: s.d.Moe.Execute}).Convert(r.Context(), version.Source, moehooks.ConvertInput{Payload: body})
	if err != nil {
		fail(503)
		return
	}
	if result.Event == "ignore" {
		success = true
		writeJSON(w, 200, map[string]bool{"ignored": true})
		return
	}
	// A branch name is accepted only when it matches the prebound service branch;
	// the normal builder resolves that configured branch. Explicit commits are pinned.
	if result.Ref != "" && result.Ref != svc.Source.Branch && result.Ref != "refs/heads/"+svc.Source.Branch {
		fail(400)
		return
	}
	idsum := sha256.Sum256([]byte(os.OrgID() + "\x00" + hook.ID + "\x00" + digest))
	id := "dep_" + hex.EncodeToString(idsum[:16])
	if _, err := os.Deployment(r.Context(), id); err == nil {
		success = true
		writeJSON(w, 200, map[string]string{"deployment_id": id})
		return
	} else if !errors.Is(err, core.ErrNotFound) {
		fail(503)
		return
	}
	d := &core.Deployment{ID: id, ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "webhook", CreatedBy: "webhook", CommitSHA: result.Commit}
	if err := s.enqueue(r, os, d); err != nil {
		if errors.Is(err, core.ErrServicePaused) {
			fail(409) // not a transient failure: the sender must not retry until it is resumed
			return
		}
		fail(503)
		return
	}
	success = true
	writeJSON(w, 202, map[string]string{"deployment_id": d.ID})
}
