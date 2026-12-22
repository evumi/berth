package ghrunner

import (
	"context"
	"errors"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/store"
)

// originUnverified marks a queued job GitHub has not classified yet. It is the job's error
// text, so it survives a restart.
const originUnverified = "could not verify whether this run comes from a fork; asking GitHub again"

// runOrigin asks GitHub whether a run is a PR or comes from a fork.
func (m *Manager) runOrigin(ctx context.Context, installationID, repoID, runID int64) (github.WorkflowRunOrigin, error) {
	if c, ok := m.gh.(interface {
		WorkflowRunOrigin(ctx context.Context, installationID, repoID, runID int64) (github.WorkflowRunOrigin, error)
	}); ok {
		return c.WorkflowRunOrigin(ctx, installationID, repoID, runID)
	}
	forked, err := m.gh.IsWorkflowRunFromFork(ctx, installationID, repoID, runID)
	return github.WorkflowRunOrigin{IsFork: forked}, err
}

// rejection is why the profile refuses a run of this origin, or "" if it may run.
func rejection(profile *core.RunnerProfile, private, fork bool) string {
	switch {
	case !private && !profile.AllowPublicRepos:
		return "public repositories are disabled on this runner profile"
	case fork && !profile.AllowForkPRs:
		return "fork pull requests are disabled on this runner profile"
	}
	return ""
}

// verifyOrigin asks GitHub again about a held job, records the answer and reports whether
// the job may now be placed. Without force it asks at most once per reconcile pass.
func (m *Manager) verifyOrigin(ctx context.Context, profile *core.RunnerProfile, job *core.RunnerJob, force bool) bool {
	pass := m.pass.Load()
	if last, ok := m.asked.Swap(job.ID, pass); ok && last == pass && !force {
		return false
	}
	origin, err := m.runOrigin(ctx, job.GitHubInstallationID, job.GitHubRepoID, job.GitHubRunID)
	if err != nil {
		m.log.Warn("cannot verify the origin of a runner job", "job", job.ID, "err", err)
		return false
	}
	noError := ""
	upd := store.RunnerJobUpdate{Status: core.RunnerJobQueued, IsForkPR: &origin.IsFork, IsPR: &origin.IsPR, Error: &noError}
	reason := rejection(profile, job.IsPrivate, origin.IsFork)
	if reason != "" {
		now := m.now()
		upd.Status, upd.Error, upd.FinishedAt = core.RunnerJobRejected, &reason, &now
		m.log.Warn("github runner job rejected by security policy", "org", job.OrgID, "gh_job", job.GitHubJobID, "reason", reason)
	}
	ok, err := m.assign(ctx, job.OrgID, job.ID, upd)
	if err != nil {
		m.log.Warn("record runner job origin failed", "job", job.ID, "err", err)
	}
	if !ok {
		return false
	}
	m.asked.Delete(job.ID)
	job.IsForkPR, job.IsPR, job.Error = origin.IsFork, origin.IsPR, *upd.Error
	return reason == ""
}

// verifyBeforeFollow settles the origin of a held job that GitHub has started on one of
// our runners, so that it is not stopped for a lookup that failed earlier. For a job without a
// record, whose "queued" webhook was missed, it reports whether that webhook would have let it
// run.
func (m *Manager) verifyBeforeFollow(ctx context.Context, orgID string, ev github.WorkflowJobEvent) (unrecorded bool) {
	if _, ours := runnerLease(ev.RunnerName); !ours || m.gh == nil {
		return false
	}
	job, err := m.st.Org(orgID).RunnerJobByGitHubID(ctx, ev.JobID)
	if errors.Is(err, core.ErrNotFound) {
		return m.wouldRun(ctx, orgID, ev)
	}
	if err != nil || job.Error != originUnverified {
		return false
	}
	if profile, err := m.st.Org(orgID).RunnerProfile(ctx, job.ProfileID); err == nil {
		m.verifyOrigin(ctx, profile, job, true)
	}
	return false
}

// wouldRun applies the rules for a new job. One no profile asks for (GitHub only needs the
// runner to have the job's labels) must come from the repository itself.
func (m *Manager) wouldRun(ctx context.Context, orgID string, ev github.WorkflowJobEvent) bool {
	origin, err := m.runOrigin(ctx, ev.InstallationID, ev.RepoID, ev.RunID)
	if err != nil {
		return false
	}
	profiles, err := m.st.Org(orgID).ListRunnerProfiles(ctx)
	if err != nil {
		return false
	}
	profile := matchBestProfile(profiles, ev.Labels)
	if profile == nil {
		return ev.IsPrivate && !origin.IsFork && !origin.IsPR
	}
	return rejection(profile, ev.IsPrivate, origin.IsFork) == ""
}

// mayRun reports whether job is allowed on a runner. A job of unknown origin is allowed
// only if its profile would take any origin.
func mayRun(ctx context.Context, os store.OrgStore, job *core.RunnerJob) (bool, error) {
	if job.Status == core.RunnerJobRejected {
		return false, nil
	}
	if job.Error != originUnverified {
		return true, nil
	}
	profile, err := os.RunnerProfile(ctx, job.ProfileID)
	if err != nil {
		return false, err
	}
	return rejection(profile, job.IsPrivate, true) == "", nil
}
