package api

import (
	"errors"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

// productionStatus shows the last processed push separately from the deployed revision. The
// client passes pending_sha as ref when deploying, so a later push cannot change that choice.
func (s *server) productionStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	svc, err := os.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := struct {
		Mode       string          `json:"mode"`
		Branch     string          `json:"branch"`
		Head       *store.PushHead `json:"head,omitempty"`
		LiveSHA    string          `json:"live_sha"`
		PendingSHA string          `json:"pending_sha"`
	}{Mode: svc.ProductionDeploy, Branch: svc.Source.Branch}
	if out.Mode == "" {
		out.Mode = core.ProductionDeployAuto
	}
	if svc.Source.Type == core.SourceGit && !svc.Source.Repo().IsZero() {
		// A GitLab or Gitea service always has a branch (the default one is filled in on
		// connect); a GitHub App service may follow the repository's default branch.
		if out.Branch == "" && svc.Source.GitHubRepoID != 0 {
			if !s.githubReady() {
				s.writeError(w, r, unavailable("the GitHub App"))
				return
			}
			repo, err := s.d.GitHub.FindRepo(ctx, os, svc.Source.GitHubRepoID)
			if err != nil {
				s.writeError(w, r, githubErr(err))
				return
			}
			out.Branch = repo.DefaultBranch
		}
		if out.Branch != "" {
			out.Head, err = os.PushHead(ctx, svc.Source.Repo(), out.Branch)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				s.writeError(w, r, err)
				return
			}
		}
	}
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for _, env := range envs {
		if env.Kind != core.EnvProduction {
			continue
		}
		live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			s.writeError(w, r, err)
			return
		}
		if live != nil {
			out.LiveSHA = live.CommitSHA
		}
		break
	}
	if out.Head != nil && out.Head.SHA != out.LiveSHA {
		out.PendingSHA = out.Head.SHA
	}
	writeJSON(w, http.StatusOK, out)
}
