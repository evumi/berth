package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

type variableRevealer interface {
	RevealVariable(context.Context, store.OrgStore, string, string) (string, error)
}

func (s *server) revealVariable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, os := r.Context(), s.org(r)
	env, err := os.Environment(ctx, chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvReveal(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "variable")
	revealer, ok := s.d.Secrets.(variableRevealer)
	if !ok {
		s.writeError(w, r, unavailable("revealing variables"))
		return
	}
	if ok, wait := s.reveals.allow(s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many reveals; try again in a few minutes"})
		return
	}
	value, err := revealer.RevealVariable(ctx, os, env.ID, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := audit.Record(ctx, os, s.user(r).ID, "variable.revealed", "variable:"+id, map[string]any{"environment_id": env.ID}); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "value": value})
}
