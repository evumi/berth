package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/moe"
	"github.com/go-chi/chi/v5"
)

type MoeManager interface {
	View(context.Context) (*moe.View, error)
	Settings(context.Context) (moe.Settings, error)
	Put(context.Context, moe.Settings) error
	Execute(context.Context, string, string, json.RawMessage) (json.RawMessage, error)
}

func (s *server) moeAvailable(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if id := chi.URLParam(r, "project"); id != "" {
		if _, err := s.org(r).Project(r.Context(), id); err != nil {
			s.writeError(w, r, err)
			return false
		}
	}
	if s.d.Moe == nil {
		s.writeError(w, r, unavailable("JavaScript extensions"))
		return false
	}
	return true
}
func (s *server) getPlatformMoe(w http.ResponseWriter, r *http.Request) {
	if !s.moeAvailable(w, r) {
		return
	}
	v, err := s.d.Moe.View(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, v)
}
func (s *server) putPlatformMoe(w http.ResponseWriter, r *http.Request) {
	if !s.moeAvailable(w, r) {
		return
	}
	var v moe.Settings
	if err := decode(w, r, &v, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.d.Moe.Put(r.Context(), v); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.moe.update", map[string]any{"enabled": v.Enabled})
	s.getPlatformMoe(w, r)
}
func (s *server) getScripts(w http.ResponseWriter, r *http.Request) {
	if !s.moeAvailable(w, r) {
		return
	}
	os := s.org(r)
	project := chi.URLParam(r, "project")
	versions, err := os.ScriptVersions(r.Context(), project)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	bindings, err := os.ScriptBindings(r.Context(), project)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"versions": versions, "bindings": bindings})
}
func isProjectScriptKind(kind string) bool {
	switch kind {
	case "request", "deploy", "webhook", "otel_sampling", "otel_alert", "otel_error_group":
		return true
	}
	return false
}

func (s *server) createScript(w http.ResponseWriter, r *http.Request) {
	if !s.moeAvailable(w, r) {
		return
	}
	var req struct {
		Name   string `json:"name"`
		Kind   string `json:"kind"`
		Source string `json:"source"`
	}
	if err := decode(w, r, &req, 128<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	project := chi.URLParam(r, "project")
	if project == "" {
		if req.Kind != "notification" {
			s.writeError(w, r, core.ErrInvalid)
			return
		}
	} else if !isProjectScriptKind(req.Kind) {
		s.writeError(w, r, core.ErrInvalid)
		return
	}
	sum := sha256.Sum256([]byte(req.Source))
	v := core.ScriptVersion{ID: ids.New("jsv_"), ProjectID: project, Name: req.Name, Kind: req.Kind, Source: req.Source, SHA256: hex.EncodeToString(sum[:]), CreatedBy: s.user(r).ID, CreatedAt: time.Now().UTC()}
	if err := s.org(r).CreateScriptVersion(r.Context(), &v); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "script.create", "script:"+v.ID, map[string]any{"kind": v.Kind, "sha256": v.SHA256})
	writeJSON(w, 201, v)
}
func (s *server) bindScript(w http.ResponseWriter, r *http.Request) {
	if !s.moeAvailable(w, r) {
		return
	}
	var v core.ScriptBinding
	if err := decode(w, r, &v, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	v.ProjectID = chi.URLParam(r, "project")
	v.Kind = chi.URLParam(r, "kind")
	if v.ProjectID == "" {
		v.Kind = "notification"
	}
	if err := s.org(r).PutScriptBinding(r.Context(), v); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "script.bind", "project:"+v.ProjectID, map[string]any{"kind": v.Kind, "version_id": v.VersionID})
	s.routesChanged(r.Context())
	s.getScripts(w, r)
}
func (s *server) testScript(w http.ResponseWriter, r *http.Request) {
	if ok, _ := s.scriptTests.allow(s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, 429, map[string]string{"error": "test rate limit"})
		return
	}
	if !s.moeAvailable(w, r) {
		return
	}
	var req struct {
		Kind   string          `json:"kind"`
		Source string          `json:"source"`
		Input  json.RawMessage `json:"input"`
	}
	if err := decode(w, r, &req, 256<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(req.Source) > 64<<10 || len(req.Input) > 128<<10 {
		s.writeError(w, r, core.ErrInvalid)
		return
	}
	if (req.Kind == "notification") != (chi.URLParam(r, "project") == "") {
		s.writeError(w, r, core.ErrInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	runner := moehooks.Runner{Execute: s.d.Moe.Execute}
	var out any
	var err error
	switch req.Kind {
	case "request":
		var in moehooks.RequestInput
		if json.Unmarshal(req.Input, &in) != nil {
			err = core.ErrInvalid
		} else {
			out, err = runner.Request(ctx, req.Source, in)
		}
	case "deploy":
		var in moehooks.DeployInput
		if json.Unmarshal(req.Input, &in) != nil {
			err = core.ErrInvalid
		} else {
			out, err = runner.Deploy(ctx, req.Source, in)
		}
	case "webhook":
		var in moehooks.ConvertInput
		if json.Unmarshal(req.Input, &in) != nil {
			err = core.ErrInvalid
		} else {
			out, err = runner.Convert(ctx, req.Source, in)
		}
	case "notification":
		var in moehooks.NotificationInput
		if json.Unmarshal(req.Input, &in) != nil {
			err = core.ErrInvalid
		} else {
			out, err = runner.Notify(ctx, req.Source, in)
		}
	case "otel_sampling":
		var in moehooks.OTelSamplingInput
		if json.Unmarshal(req.Input, &in) != nil {
			err = core.ErrInvalid
		} else {
			out, err = runner.OTelSampling(ctx, req.Source, in)
		}
	case "otel_alert":
		var in moehooks.OTelAlertInput
		if json.Unmarshal(req.Input, &in) != nil {
			err = core.ErrInvalid
		} else {
			out, err = runner.OTelAlert(ctx, req.Source, in)
		}
	case "otel_error_group":
		var in moehooks.OTelErrorGroupInput
		if json.Unmarshal(req.Input, &in) != nil {
			err = core.ErrInvalid
		} else {
			out, err = runner.OTelErrorGroup(ctx, req.Source, in)
		}
	default:
		err = core.ErrInvalid
	}
	s.audit(r, s.org(r), "script.test", "project:"+chi.URLParam(r, "project"), map[string]any{"kind": req.Kind, "ok": err == nil})
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "script validation or execution failed"})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "output": out})
}
