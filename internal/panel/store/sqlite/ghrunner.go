package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// ---------- Org-scoped GitHub Actions Runner Profiles & Jobs ----------

const runnerProfileCols = `id, org_id, name, match_labels_json, pool_ids_json, execution_mode, require_docker,
	image, arch, cpu_milli, memory_mb, timeout_minutes, allow_public_repos, allow_fork_prs, cache_enabled, enabled, created_at, updated_at`

func scanRunnerProfile(s scanner) (*core.RunnerProfile, error) {
	var p core.RunnerProfile
	var labelsJSON, poolIDsJSON, mode string
	var reqDocker, allowPub, allowFork, cacheOn, enabled int
	var createdAt, updatedAt int64
	if err := s.Scan(&p.ID, &p.OrgID, &p.Name, &labelsJSON, &poolIDsJSON, &mode, &reqDocker,
		&p.Image, &p.Arch, &p.CPUMilli, &p.MemoryMB, &p.TimeoutMinutes, &allowPub, &allowFork, &cacheOn, &enabled, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	p.MatchLabels = []string{}
	if labelsJSON != "" {
		_ = json.Unmarshal([]byte(labelsJSON), &p.MatchLabels)
	}
	p.PoolIDs = []string{}
	if poolIDsJSON != "" {
		_ = json.Unmarshal([]byte(poolIDsJSON), &p.PoolIDs)
	}
	p.ExecutionMode = core.RunnerExecutionMode(mode)
	p.RequireDocker = reqDocker == 1
	p.AllowPublicRepos = allowPub == 1
	p.AllowForkPRs = allowFork == 1
	p.CacheEnabled = cacheOn == 1
	p.Enabled = enabled == 1
	p.CreatedAt = fromTS(createdAt)
	p.UpdatedAt = fromTS(updatedAt)
	return &p, nil
}

func (o *orgStore) CreateRunnerProfile(ctx context.Context, p *core.RunnerProfile) error {
	if p.ID == "" {
		p.ID = ids.New(ids.RunnerProfile)
	}
	p.OrgID = o.OrgID()
	t := now()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = t
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = t
	}
	labels := p.MatchLabels
	if labels == nil {
		labels = []string{}
	}
	lj, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	pools := p.PoolIDs
	if pools == nil {
		pools = []string{}
	}
	pj, err := json.Marshal(pools)
	if err != nil {
		return err
	}
	if p.ExecutionMode == "" {
		p.ExecutionMode = core.RunnerModeAuto
	}
	_, err = o.d.q.ExecContext(ctx, `INSERT INTO runner_profiles(`+runnerProfileCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, o.OrgID(), p.Name, string(lj), string(pj), string(p.ExecutionMode), b2i(p.RequireDocker),
		p.Image, p.Arch, p.CPUMilli, p.MemoryMB, p.TimeoutMinutes, b2i(p.AllowPublicRepos), b2i(p.AllowForkPRs),
		b2i(p.CacheEnabled), b2i(p.Enabled), ts(p.CreatedAt), ts(p.UpdatedAt))
	return mapErr(err, "runner profile")
}

func (o *orgStore) UpdateRunnerProfile(ctx context.Context, p *core.RunnerProfile) error {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now()
	}
	labels := p.MatchLabels
	if labels == nil {
		labels = []string{}
	}
	lj, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	pools := p.PoolIDs
	if pools == nil {
		pools = []string{}
	}
	pj, err := json.Marshal(pools)
	if err != nil {
		return err
	}
	res, err := o.d.q.ExecContext(ctx, `UPDATE runner_profiles SET name = ?, match_labels_json = ?, pool_ids_json = ?,
		execution_mode = ?, require_docker = ?, image = ?, arch = ?, cpu_milli = ?, memory_mb = ?, timeout_minutes = ?,
		allow_public_repos = ?, allow_fork_prs = ?, cache_enabled = ?, enabled = ?, updated_at = ?
		WHERE org_id = ? AND id = ?`,
		p.Name, string(lj), string(pj), string(p.ExecutionMode), b2i(p.RequireDocker),
		p.Image, p.Arch, p.CPUMilli, p.MemoryMB, p.TimeoutMinutes,
		b2i(p.AllowPublicRepos), b2i(p.AllowForkPRs), b2i(p.CacheEnabled), b2i(p.Enabled), ts(p.UpdatedAt),
		o.OrgID(), p.ID)
	return affected(res, err, "runner profile")
}

func (o *orgStore) RunnerProfile(ctx context.Context, id string) (*core.RunnerProfile, error) {
	p, err := scanRunnerProfile(o.d.q.QueryRowContext(ctx, `SELECT `+runnerProfileCols+` FROM runner_profiles WHERE org_id = ? AND id = ?`, o.OrgID(), id))
	return p, mapErr(err, "runner profile")
}

func (o *orgStore) ListRunnerProfiles(ctx context.Context) ([]core.RunnerProfile, error) {
	rows, err := o.d.q.QueryContext(ctx, `SELECT `+runnerProfileCols+` FROM runner_profiles WHERE org_id = ? ORDER BY name, id`, o.OrgID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.RunnerProfile{}
	for rows.Next() {
		p, err := scanRunnerProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (o *orgStore) DeleteRunnerProfile(ctx context.Context, id string) error {
	res, err := o.d.q.ExecContext(ctx, `DELETE FROM runner_profiles WHERE org_id = ? AND id = ?`, o.OrgID(), id)
	return affected(res, err, "runner profile")
}

// ---------- Runner Jobs ----------

const runnerJobCols = `id, org_id, profile_id, github_installation_id, github_repo_id, github_repo_full_name,
	github_run_id, github_job_id, head_sha, is_private, is_fork_pr, is_pr, labels_json, status, execution_mode,
	tier_used, node_id, machine_id, lease_id, container_id, error, queued_at, started_at, finished_at, billable_seconds`

func scanRunnerJob(s scanner) (*core.RunnerJob, error) {
	var j core.RunnerJob
	var isPriv, isFork, isPR int
	var labelsJSON, status, mode string
	var queuedAt, startedAt, finishedAt int64
	if err := s.Scan(&j.ID, &j.OrgID, &j.ProfileID, &j.GitHubInstallationID, &j.GitHubRepoID, &j.GitHubRepoFullName,
		&j.GitHubRunID, &j.GitHubJobID, &j.HeadSHA, &isPriv, &isFork, &isPR, &labelsJSON, &status, &mode,
		&j.TierUsed, &j.NodeID, &j.MachineID, &j.LeaseID, &j.ContainerID, &j.Error, &queuedAt, &startedAt, &finishedAt, &j.BillableSeconds); err != nil {
		return nil, err
	}
	j.IsPrivate = isPriv == 1
	j.IsForkPR = isFork == 1
	j.IsPR = isPR == 1
	j.Labels = []string{}
	if labelsJSON != "" {
		_ = json.Unmarshal([]byte(labelsJSON), &j.Labels)
	}
	j.Status = core.RunnerJobStatus(status)
	j.ExecutionMode = core.RunnerExecutionMode(mode)
	j.QueuedAt = fromTS(queuedAt)
	j.StartedAt = fromTS(startedAt)
	j.FinishedAt = fromTS(finishedAt)
	return &j, nil
}

func (o *orgStore) CreateRunnerJob(ctx context.Context, j *core.RunnerJob) error {
	if j.ID == "" {
		j.ID = ids.New(ids.RunnerJob)
	}
	j.OrgID = o.OrgID()
	if j.QueuedAt.IsZero() {
		j.QueuedAt = now()
	}
	labels := j.Labels
	if labels == nil {
		labels = []string{}
	}
	lj, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	_, err = o.d.q.ExecContext(ctx, `INSERT INTO runner_jobs(`+runnerJobCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.ID, o.OrgID(), j.ProfileID, j.GitHubInstallationID, j.GitHubRepoID, j.GitHubRepoFullName,
		j.GitHubRunID, j.GitHubJobID, j.HeadSHA, b2i(j.IsPrivate), b2i(j.IsForkPR), b2i(j.IsPR), string(lj),
		string(j.Status), string(j.ExecutionMode), j.TierUsed, j.NodeID, j.MachineID, j.LeaseID,
		j.ContainerID, j.Error, ts(j.QueuedAt), ts(j.StartedAt), ts(j.FinishedAt), j.BillableSeconds)
	return mapErr(err, "runner job")
}

func (o *orgStore) RunnerJob(ctx context.Context, id string) (*core.RunnerJob, error) {
	j, err := scanRunnerJob(o.d.q.QueryRowContext(ctx, `SELECT `+runnerJobCols+` FROM runner_jobs WHERE org_id = ? AND id = ?`, o.OrgID(), id))
	return j, mapErr(err, "runner job")
}

func (o *orgStore) RunnerJobByGitHubID(ctx context.Context, githubJobID int64) (*core.RunnerJob, error) {
	j, err := scanRunnerJob(o.d.q.QueryRowContext(ctx, `SELECT `+runnerJobCols+` FROM runner_jobs WHERE org_id = ? AND github_job_id = ?`, o.OrgID(), githubJobID))
	return j, mapErr(err, "runner job")
}

func (o *orgStore) RunnerJobByLease(ctx context.Context, leaseID string) (*core.RunnerJob, error) {
	if leaseID == "" {
		return nil, fmt.Errorf("runner job: %w", core.ErrNotFound)
	}
	j, err := scanRunnerJob(o.d.q.QueryRowContext(ctx, `SELECT `+runnerJobCols+` FROM runner_jobs
		WHERE org_id = ? AND lease_id = ? AND status IN ('queued', 'provisioning', 'running')
		ORDER BY queued_at ASC LIMIT 1`, o.OrgID(), leaseID))
	return j, mapErr(err, "runner job")
}

func (o *orgStore) ListRunnerJobs(ctx context.Context, status core.RunnerJobStatus, limit int) ([]core.RunnerJob, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rowsErr error
	q := `SELECT ` + runnerJobCols + ` FROM runner_jobs WHERE org_id = ?`
	args := []any{o.OrgID()}
	if status != "" {
		q += ` AND status = ?`
		args = append(args, string(status))
	}
	q += ` ORDER BY queued_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := o.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.RunnerJob{}
	for rows.Next() {
		j, err := scanRunnerJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	rowsErr = rows.Err()
	return out, rowsErr
}

func (o *orgStore) UpdateRunnerJobState(ctx context.Context, id string, upd store.RunnerJobUpdate) error {
	sets := []string{"status = ?"}
	args := []any{string(upd.Status)}
	if upd.ExecutionMode != nil {
		sets = append(sets, "execution_mode = ?")
		args = append(args, string(*upd.ExecutionMode))
	}
	if upd.TierUsed != nil {
		sets = append(sets, "tier_used = ?")
		args = append(args, *upd.TierUsed)
	}
	if upd.NodeID != nil {
		sets = append(sets, "node_id = ?")
		args = append(args, *upd.NodeID)
	}
	if upd.MachineID != nil {
		sets = append(sets, "machine_id = ?")
		args = append(args, *upd.MachineID)
	}
	if upd.LeaseID != nil {
		sets = append(sets, "lease_id = ?")
		args = append(args, *upd.LeaseID)
	}
	if upd.ContainerID != nil {
		sets = append(sets, "container_id = ?")
		args = append(args, *upd.ContainerID)
	}
	if upd.IsForkPR != nil {
		sets = append(sets, "is_fork_pr = ?")
		args = append(args, b2i(*upd.IsForkPR))
	}
	if upd.IsPR != nil {
		sets = append(sets, "is_pr = ?")
		args = append(args, b2i(*upd.IsPR))
	}
	if upd.Error != nil {
		sets = append(sets, "error = ?")
		args = append(args, *upd.Error)
	}
	if upd.StartedAt != nil {
		sets = append(sets, "started_at = ?")
		args = append(args, ts(*upd.StartedAt))
	}
	if upd.FinishedAt != nil {
		sets = append(sets, "finished_at = ?")
		args = append(args, ts(*upd.FinishedAt))
	}
	if upd.BillableSeconds != nil {
		sets = append(sets, "billable_seconds = ?")
		args = append(args, *upd.BillableSeconds)
	}
	args = append(args, o.OrgID(), id)
	// A finished job is history: only active rows change.
	res, err := o.d.q.ExecContext(ctx, `UPDATE runner_jobs SET `+strings.Join(sets, ", ")+
		` WHERE org_id = ? AND id = ? AND status IN ('queued', 'provisioning', 'running')`, args...)
	if err != nil {
		return mapErr(err, "runner job")
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	if _, err := o.RunnerJob(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("runner job %s is finished: %w", id, core.ErrConflict)
}

// ---------- Cross-org system lookups for webhooks, callbacks & reconciler ----------

func (s *systemStore) RunnerJobOrgByGitHubID(ctx context.Context, githubJobID int64) (string, string, error) {
	var orgID, jobID string
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id, id FROM runner_jobs WHERE github_job_id = ?`, githubJobID).Scan(&orgID, &jobID)
	return orgID, jobID, mapErr(err, "runner job")
}

func (s *systemStore) RunnerJobOrgByID(ctx context.Context, jobID string) (string, error) {
	var orgID string
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id FROM runner_jobs WHERE id = ?`, jobID).Scan(&orgID)
	return orgID, mapErr(err, "runner job")
}

func (s *systemStore) ActiveRunnerJobs(ctx context.Context, limit int) ([]core.RunnerJob, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+runnerJobCols+` FROM runner_jobs WHERE status IN ('queued', 'provisioning', 'running') ORDER BY queued_at ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.RunnerJob{}
	for rows.Next() {
		j, err := scanRunnerJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

func (s *systemStore) NextClaimableRunnerJob(ctx context.Context, orgID, machineID string) (*core.RunnerJob, error) {
	j, err := scanRunnerJob(s.d.q.QueryRowContext(ctx, `SELECT `+runnerJobCols+` FROM runner_jobs
		WHERE org_id = ? AND machine_id = ? AND status IN ('queued', 'provisioning')
		ORDER BY queued_at ASC LIMIT 1`, orgID, machineID))
	return j, mapErr(err, "runner job")
}

func (s *systemStore) RunnerJobByMachineID(ctx context.Context, machineID string) (*core.RunnerJob, error) {
	j, err := scanRunnerJob(s.d.q.QueryRowContext(ctx, `SELECT `+runnerJobCols+` FROM runner_jobs
		WHERE machine_id = ? AND status IN ('queued', 'provisioning', 'running')
		ORDER BY queued_at ASC LIMIT 1`, machineID))
	return j, mapErr(err, "runner job")
}
