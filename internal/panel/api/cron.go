package api

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cron"
)

// Cron is the project Cron manager (*cron.Manager). Nil: those routes answer 503.
type Cron interface {
	Jobs(ctx context.Context, orgID, projectID, envID string) ([]cron.Job, error)
	CreateJob(ctx context.Context, orgID, projectID string, in cron.JobInput, by string) (*cron.Job, error)
	UpdateJob(ctx context.Context, orgID, projectID, jobID string, in cron.JobInput) (*cron.Job, []string, error)
	DeleteJob(ctx context.Context, orgID, projectID, jobID string) error
	RunNow(ctx context.Context, orgID, projectID, jobID, envID, by string) (*cron.Run, error)
	Runs(ctx context.Context, orgID, projectID, jobID, envID string, limit int) ([]cron.Run, error)
	GetRun(ctx context.Context, orgID, projectID, runID string) (*cron.Run, error)
	RunLog(ctx context.Context, orgID, projectID, runID string) ([]byte, error)
	CancelRun(ctx context.Context, orgID, projectID, runID string) (*cron.Run, error)
	NextTimes(expr string, count int) ([]time.Time, error)
}

func (s *server) cronRoutes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	base := "/projects/{project}/cron"
	r.Get(base+"/jobs", s.listCronJobs)
	r.With(member).Post(base+"/jobs", s.createCronJob)
	r.With(member).Patch(base+"/jobs/{job}", s.updateCronJob)
	r.With(member).Delete(base+"/jobs/{job}", s.deleteCronJob)
	r.With(member).Post(base+"/jobs/{job}/run", s.runCronJob)
	r.Get(base+"/jobs/{job}/runs", s.listCronRuns)
	r.Get(base+"/runs/{run}", s.getCronRun)
	r.Get(base+"/runs/{run}/log", s.cronRunLog)
	r.With(member).Post(base+"/runs/{run}/cancel", s.cancelCronRun)
	r.Get(base+"/schedule", s.cronSchedule)
}

// cronScope loads {project} of this org (another org's is 404) and checks the manager exists.
func (s *server) cronScope(w http.ResponseWriter, r *http.Request) bool {
	if s.d.Cron == nil {
		s.writeError(w, r, unavailable("cron"))
		return false
	}
	if _, err := s.org(r).Project(r.Context(), chi.URLParam(r, "project")); err != nil {
		s.writeError(w, r, err)
		return false
	}
	return true
}

func (s *server) listCronJobs(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	jobs, err := s.d.Cron.Jobs(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"), r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(jobs))
}

func (s *server) createCronJob(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	var in cron.JobInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	project := chi.URLParam(r, "project")
	j, err := s.d.Cron.CreateJob(r.Context(), os.OrgID(), project, in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "cron.job_create", "cron_job:"+j.ID, map[string]any{"project": project, "service": j.ServiceID, "name": j.Name, "schedule": j.Schedule, "kind": j.Target.Kind})
	writeJSON(w, http.StatusCreated, j)
}

func (s *server) updateCronJob(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	var in cron.JobInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if in.ServiceID != "" {
		s.writeError(w, r, invalid("service_id", "a job's service cannot change; create a new job"))
		return
	}
	os := s.org(r)
	j, changed, err := s.d.Cron.UpdateJob(r.Context(), os.OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "job"), in)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "cron.job_update", "cron_job:"+j.ID, map[string]any{"name": j.Name, "changed": changed})
	writeJSON(w, http.StatusOK, j)
}

func (s *server) deleteCronJob(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "job")
	if err := s.d.Cron.DeleteJob(r.Context(), os.OrgID(), chi.URLParam(r, "project"), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "cron.job_delete", "cron_job:"+id, nil)
	w.WriteHeader(http.StatusNoContent)
}

type runCronReq struct {
	EnvironmentID string `json:"environment_id"`
}

func (s *server) runCronJob(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	var req runCronReq
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	id := chi.URLParam(r, "job")
	run, err := s.d.Cron.RunNow(r.Context(), os.OrgID(), chi.URLParam(r, "project"), id, req.EnvironmentID, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "cron.run", "cron_job:"+id, map[string]any{"run": run.ID, "environment": run.EnvironmentID})
	writeJSON(w, http.StatusAccepted, run)
}

func (s *server) listCronRuns(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	limit, err := queryInt(r, "limit", cron.DefaultRunsListed, 1, 50)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	runs, err := s.d.Cron.Runs(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "job"), r.URL.Query().Get("environment"), limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(runs))
}

func (s *server) getCronRun(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	run, err := s.d.Cron.GetRun(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "run"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *server) cronRunLog(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	log, err := s.d.Cron.RunLog(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "run"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(log)
}

func (s *server) cancelCronRun(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	os := s.org(r)
	run, err := s.d.Cron.CancelRun(r.Context(), os.OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "run"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "cron.run_cancel", "cron_run:"+run.ID, map[string]any{"job": run.JobID})
	writeJSON(w, http.StatusOK, run)
}

func (s *server) cronSchedule(w http.ResponseWriter, r *http.Request) {
	if !s.cronScope(w, r) {
		return
	}
	count, err := queryInt(r, "count", 5, 1, 10)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	expr := r.URL.Query().Get("expr")
	next, err := s.d.Cron.NextTimes(expr, count)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"expr": expr, "next": next})
}
