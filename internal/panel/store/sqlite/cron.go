package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const cronJobCols = `id, org_id, project_id, service_id, COALESCE(environment_id, ''), source, name, schedule, kind, command, path, method,
	timeout_seconds, previews, vercel_auth, enabled, created_by, created_at, updated_at`

func scanCronJob(s scanner) (*store.CronJob, error) {
	var j store.CronJob
	var cmd string
	var previews, vercel, enabled int
	var created, updated int64
	if err := s.Scan(&j.ID, &j.OrgID, &j.ProjectID, &j.ServiceID, &j.EnvironmentID, &j.Source, &j.Name, &j.Schedule, &j.Kind,
		&cmd, &j.Path, &j.Method, &j.TimeoutSeconds, &previews, &vercel, &enabled, &j.CreatedBy, &created, &updated); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(cmd), &j.Command); err != nil {
		return nil, fmt.Errorf("cron job %s command: %w", j.ID, err)
	}
	if len(j.Command) == 0 {
		j.Command = nil
	}
	j.Previews, j.VercelAuth, j.Enabled = previews == 1, vercel == 1, enabled == 1
	j.CreatedAt, j.UpdatedAt = fromTS(created), fromTS(updated)
	return &j, nil
}

func (s *orgStore) queryCronJobs(ctx context.Context, q string, args ...any) ([]store.CronJob, error) {
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, mapErr(err, "cron jobs")
	}
	defer rows.Close()
	out := []store.CronJob{}
	for rows.Next() {
		j, err := scanCronJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

func (s *orgStore) CronJobs(ctx context.Context, projectID string) ([]store.CronJob, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	return s.queryCronJobs(ctx, `SELECT `+cronJobCols+` FROM cron_jobs WHERE org_id = ? AND project_id = ? ORDER BY service_id, name, COALESCE(environment_id, '')`, s.org, projectID)
}

func (s *orgStore) CronJob(ctx context.Context, id string) (*store.CronJob, error) {
	j, err := scanCronJob(s.d.q.QueryRowContext(ctx, `SELECT `+cronJobCols+` FROM cron_jobs WHERE org_id = ? AND id = ?`, s.org, id))
	return j, mapErr(err, "cron job")
}

func nullEnv(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func cronCommand(c []string) string {
	if len(c) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(c)
	return string(b)
}

func (s *orgStore) CreateCronJob(ctx context.Context, j *store.CronJob) error {
	if j.Name == "" || j.Schedule == "" || j.Kind == "" || j.Source == "" {
		return fmt.Errorf("cron job: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		svc, err := t.Service(ctx, j.ServiceID)
		if err != nil {
			return err
		}
		if svc.ProjectID != j.ProjectID || svc.Deleting {
			return fmt.Errorf("service %s: %w", j.ServiceID, core.ErrNotFound)
		}
		if j.EnvironmentID != "" {
			env, err := t.Environment(ctx, j.EnvironmentID)
			if err != nil {
				return err
			}
			if env.ProjectID != j.ProjectID {
				return fmt.Errorf("environment %s: %w", j.EnvironmentID, core.ErrNotFound)
			}
		}
		return t.insertCronJob(ctx, j)
	})
}

func (s *orgStore) insertCronJob(ctx context.Context, j *store.CronJob) error {
	if j.ID == "" {
		j.ID = ids.New("crj")
	}
	if j.CreatedAt.IsZero() {
		j.CreatedAt = now()
	}
	if j.UpdatedAt.IsZero() {
		j.UpdatedAt = j.CreatedAt
	}
	j.OrgID = s.org
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO cron_jobs(id, org_id, project_id, service_id, environment_id, source, name, schedule, kind,
		command, path, method, timeout_seconds, previews, vercel_auth, enabled, created_by, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.ID, s.org, j.ProjectID, j.ServiceID, nullEnv(j.EnvironmentID), j.Source, j.Name, j.Schedule, j.Kind, cronCommand(j.Command),
		j.Path, j.Method, j.TimeoutSeconds, b2i(j.Previews), b2i(j.VercelAuth), b2i(j.Enabled), j.CreatedBy, ts(j.CreatedAt), ts(j.UpdatedAt))
	return mapErr(err, "cron job")
}

func (s *orgStore) UpdateCronJob(ctx context.Context, j *store.CronJob) error {
	if j.UpdatedAt.IsZero() {
		j.UpdatedAt = now()
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE cron_jobs SET name = ?, schedule = ?, kind = ?, command = ?, path = ?, method = ?, timeout_seconds = ?,
		previews = ?, vercel_auth = ?, enabled = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
		j.Name, j.Schedule, j.Kind, cronCommand(j.Command), j.Path, j.Method, j.TimeoutSeconds, b2i(j.Previews), b2i(j.VercelAuth),
		b2i(j.Enabled), ts(j.UpdatedAt), s.org, j.ID)
	return affected(res, err, "cron job")
}

func (s *orgStore) DeleteCronJob(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM cron_jobs WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "cron job")
}

func (s *orgStore) SyncFileCronJobs(ctx context.Context, serviceID, environmentID, source string, crons []berthjson.Cron, at time.Time) ([]store.CronJob, error) {
	if environmentID == "" {
		return nil, fmt.Errorf("file cron jobs need an environment: %w", core.ErrInvalid)
	}
	if at.IsZero() {
		at = now()
	}
	var out []store.CronJob
	err := s.tx(ctx, func(t *orgStore) error {
		svc, err := t.Service(ctx, serviceID)
		if err != nil {
			return err
		}
		env, err := t.Environment(ctx, environmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != svc.ProjectID {
			return fmt.Errorf("environment %s: %w", environmentID, core.ErrNotFound)
		}
		cur, err := t.queryCronJobs(ctx, `SELECT `+cronJobCols+` FROM cron_jobs WHERE org_id = ? AND service_id = ? AND environment_id = ? AND source <> 'ui'`,
			t.org, serviceID, environmentID)
		if err != nil {
			return err
		}
		byName := map[string]store.CronJob{}
		for _, j := range cur {
			byName[j.Name] = j
		}
		keep := map[string]bool{}
		for _, c := range crons {
			keep[c.Name] = true
			if old, ok := byName[c.Name]; ok {
				same := old.Source == source && old.Cron.Schedule == c.Schedule
				old.Cron, old.Source, old.UpdatedAt = c, source, at
				res, err := t.d.q.ExecContext(ctx, `UPDATE cron_jobs SET source = ?, schedule = ?, kind = ?, command = ?, path = ?, method = ?,
					timeout_seconds = ?, previews = ?, vercel_auth = ?, enabled = 1, updated_at = ? WHERE org_id = ? AND id = ?`,
					source, c.Schedule, c.Kind, cronCommand(c.Command), c.Path, c.Method, c.TimeoutSeconds, b2i(c.Previews), b2i(c.VercelAuth),
					ts(at), t.org, old.ID)
				if err := affected(res, err, "cron job"); err != nil {
					return err
				}
				if !same {
					if _, err := t.d.q.ExecContext(ctx, `DELETE FROM cron_cursors WHERE org_id = ? AND job_id = ?`, t.org, old.ID); err != nil {
						return err
					}
				}
				continue
			}
			j := &store.CronJob{ProjectID: svc.ProjectID, ServiceID: serviceID, EnvironmentID: environmentID, Source: source,
				Cron: c, Enabled: true, CreatedAt: at, UpdatedAt: at}
			if err := t.insertCronJob(ctx, j); err != nil {
				return err
			}
		}
		for _, j := range cur {
			if !keep[j.Name] {
				if _, err := t.d.q.ExecContext(ctx, `DELETE FROM cron_jobs WHERE org_id = ? AND id = ?`, t.org, j.ID); err != nil {
					return err
				}
			}
		}
		out, err = t.queryCronJobs(ctx, `SELECT `+cronJobCols+` FROM cron_jobs WHERE org_id = ? AND service_id = ? AND environment_id = ? AND source <> 'ui' ORDER BY name`,
			t.org, serviceID, environmentID)
		return err
	})
	return out, err
}

func (s *orgStore) SetDeploymentJobConfig(ctx context.Context, deploymentID string, config []byte) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Deployment(ctx, deploymentID); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO deployment_job_configs(deployment_id, org_id, config) VALUES (?,?,?)
			ON CONFLICT(deployment_id) DO UPDATE SET config = excluded.config`, deploymentID, t.org, string(config))
		return mapErr(err, "deployment job config")
	})
}

func (s *orgStore) DeploymentJobConfig(ctx context.Context, deploymentID string) ([]byte, error) {
	var c string
	err := s.d.q.QueryRowContext(ctx, `SELECT config FROM deployment_job_configs WHERE org_id = ? AND deployment_id = ?`, s.org, deploymentID).Scan(&c)
	if err != nil {
		return nil, mapErr(err, "deployment job config")
	}
	return []byte(c), nil
}

const cronRunCols = `id, org_id, project_id, job_id, service_id, environment_id, job_name, trigger, status, scheduled_at, started_at, finished_at,
	exit_code, http_status, error, node_id, triggered_by, logs_pruned, created_at, execution_kind, deployment_id, timeout_seconds, cancel_requested`

func scanCronRun(s scanner) (*store.CronRun, error) {
	var r store.CronRun
	var sched, started, finished, created int64
	var exit, status sql.NullInt64
	var pruned, cancelRequested int
	if err := s.Scan(&r.ID, &r.OrgID, &r.ProjectID, &r.JobID, &r.ServiceID, &r.EnvironmentID, &r.JobName, &r.Trigger, &r.Status,
		&sched, &started, &finished, &exit, &status, &r.Error, &r.NodeID, &r.TriggeredBy, &pruned, &created, &r.ExecutionKind, &r.DeploymentID, &r.TimeoutSeconds, &cancelRequested); err != nil {
		return nil, err
	}
	if exit.Valid {
		v := int(exit.Int64)
		r.ExitCode = &v
	}
	if status.Valid {
		v := int(status.Int64)
		r.HTTPStatus = &v
	}
	r.ScheduledAt, r.StartedAt, r.FinishedAt, r.CreatedAt = fromTS(sched), fromTS(started), fromTS(finished), fromTS(created)
	r.LogsPruned, r.CancelRequested = pruned == 1, cancelRequested == 1
	return &r, nil
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func (s *orgStore) queryCronRuns(ctx context.Context, q string, args ...any) ([]store.CronRun, error) {
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, mapErr(err, "cron runs")
	}
	defer rows.Close()
	out := []store.CronRun{}
	for rows.Next() {
		r, err := scanCronRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *orgStore) CreateCronRun(ctx context.Context, r *store.CronRun, cursor time.Time) error {
	if r.JobID == "" || r.EnvironmentID == "" || r.Status == "" || r.Trigger == "" {
		return fmt.Errorf("cron run: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		j, err := t.CronJob(ctx, r.JobID)
		if err != nil {
			return err
		}
		env, err := t.Environment(ctx, r.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != j.ProjectID {
			return fmt.Errorf("environment %s: %w", r.EnvironmentID, core.ErrNotFound)
		}
		if r.ID == "" {
			r.ID = ids.New("run")
		}
		if r.CreatedAt.IsZero() {
			r.CreatedAt = now()
		}
		r.OrgID, r.ProjectID, r.ServiceID, r.JobName = t.org, j.ProjectID, j.ServiceID, j.Name
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO cron_runs(`+cronRunCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			r.ID, t.org, r.ProjectID, r.JobID, r.ServiceID, r.EnvironmentID, r.JobName, r.Trigger, r.Status, ts(r.ScheduledAt), ts(r.StartedAt),
			ts(r.FinishedAt), nullInt(r.ExitCode), nullInt(r.HTTPStatus), r.Error, r.NodeID, r.TriggeredBy, b2i(r.LogsPruned), ts(r.CreatedAt), r.ExecutionKind, r.DeploymentID, r.TimeoutSeconds, b2i(r.CancelRequested)); err != nil {
			return mapErr(err, "cron run")
		}
		if !cursor.IsZero() {
			if err := t.SetCronCursor(ctx, r.JobID, r.EnvironmentID, cursor); err != nil {
				return err
			}
		}
		return t.pruneCronRuns(ctx, r.JobID, r.EnvironmentID, r.CreatedAt)
	})
}

// pruneCronRuns keeps the newest CronRunsKept runs of the job in the environment (unfinished
// and result_unknown ones always) and the logs of the newest CronRunLogsKept within CronRunLogMaxAge.
func (s *orgStore) pruneCronRuns(ctx context.Context, jobID, envID string, at time.Time) error {
	if _, err := s.d.q.ExecContext(ctx, `DELETE FROM cron_runs WHERE org_id = ? AND job_id = ? AND environment_id = ? AND status NOT IN ('queued', 'running', 'recovering', 'result_unknown')
		AND id NOT IN (SELECT id FROM cron_runs WHERE org_id = ? AND job_id = ? AND environment_id = ? ORDER BY created_at DESC, rowid DESC LIMIT ?)`,
		s.org, jobID, envID, s.org, jobID, envID, store.CronRunsKept); err != nil {
		return mapErr(err, "cron runs")
	}
	_, err := s.pruneCronLogs(ctx, `job_id = ? AND environment_id = ?`, []any{jobID, envID}, at)
	return err
}

// pruneCronLogs deletes the logs of finished runs (in the scope where) that are not among the
// newest CronRunLogsKept of their job and environment, or finished before the age limit.
func (s *orgStore) pruneCronLogs(ctx context.Context, where string, args []any, at time.Time) (int, error) {
	q := `SELECT id FROM (SELECT id, status, finished_at, created_at, ROW_NUMBER() OVER (PARTITION BY job_id, environment_id ORDER BY created_at DESC, rowid DESC) AS n
		FROM cron_runs WHERE org_id = ? AND logs_pruned = 0 AND ` + where + `)
		WHERE status NOT IN ('queued', 'running', 'recovering') AND (n > ? OR (finished_at > 0 AND finished_at < ?))`
	rows, err := s.d.q.QueryContext(ctx, q, append(append([]any{s.org}, args...), store.CronRunLogsKept, ts(at.Add(-store.CronRunLogMaxAge)))...)
	if err != nil {
		return 0, mapErr(err, "cron runs")
	}
	var idsToPrune []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		idsToPrune = append(idsToPrune, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range idsToPrune {
		if _, err := s.d.q.ExecContext(ctx, `DELETE FROM cron_run_logs WHERE org_id = ? AND run_id = ?`, s.org, id); err != nil {
			return 0, err
		}
		if _, err := s.d.q.ExecContext(ctx, `UPDATE cron_runs SET logs_pruned = 1 WHERE org_id = ? AND id = ?`, s.org, id); err != nil {
			return 0, err
		}
	}
	return len(idsToPrune), nil
}

func (s *orgStore) PruneCronRunLogs(ctx context.Context, projectID string, at time.Time) (int, error) {
	if at.IsZero() {
		at = now()
	}
	var n int
	err := s.tx(ctx, func(t *orgStore) error {
		var err error
		n, err = t.pruneCronLogs(ctx, `project_id = ?`, []any{projectID}, at)
		return err
	})
	return n, err
}

func (s *orgStore) CronRun(ctx context.Context, id string) (*store.CronRun, error) {
	r, err := scanCronRun(s.d.q.QueryRowContext(ctx, `SELECT `+cronRunCols+` FROM cron_runs WHERE org_id = ? AND id = ?`, s.org, id))
	return r, mapErr(err, "cron run")
}

func (s *orgStore) CronRuns(ctx context.Context, jobID, environmentID string, limit int) ([]store.CronRun, error) {
	if limit <= 0 || limit > store.CronRunsKept {
		limit = store.CronRunsKept
	}
	return s.queryCronRuns(ctx, `SELECT `+cronRunCols+` FROM cron_runs WHERE org_id = ? AND job_id = ? AND (? = '' OR environment_id = ?)
		ORDER BY created_at DESC, rowid DESC LIMIT ?`, s.org, jobID, environmentID, environmentID, limit)
}

func (s *orgStore) CronRunsForCleanup(ctx context.Context, environmentID string) ([]store.CronRun, error) {
	if _, err := s.Environment(ctx, environmentID); err != nil {
		return nil, err
	}
	return s.queryCronRuns(ctx, `SELECT `+cronRunCols+` FROM cron_runs WHERE org_id = ? AND environment_id = ? ORDER BY created_at, id`, s.org, environmentID)
}

func (s *orgStore) UnfinishedCronRun(ctx context.Context, jobID, environmentID string) (*store.CronRun, error) {
	r, err := scanCronRun(s.d.q.QueryRowContext(ctx, `SELECT `+cronRunCols+` FROM cron_runs WHERE org_id = ? AND job_id = ? AND (? = '' OR environment_id = ?)
		AND status IN ('queued', 'running', 'recovering') ORDER BY created_at DESC LIMIT 1`, s.org, jobID, environmentID, environmentID))
	return r, mapErr(err, "cron run")
}

func (s *orgStore) UpdateCronRun(ctx context.Context, r *store.CronRun, from ...string) error {
	q := `UPDATE cron_runs SET status = ?, started_at = ?, finished_at = ?, exit_code = ?, http_status = ?, error = ?, node_id = ?, execution_kind = ?, deployment_id = ?, timeout_seconds = ?, cancel_requested = max(cancel_requested, ?)
		WHERE org_id = ? AND id = ?`
	args := []any{r.Status, ts(r.StartedAt), ts(r.FinishedAt), nullInt(r.ExitCode), nullInt(r.HTTPStatus), r.Error, r.NodeID, r.ExecutionKind, r.DeploymentID, r.TimeoutSeconds, b2i(r.CancelRequested), s.org, r.ID}
	if len(from) > 0 {
		q += ` AND status IN (` + placeholders(len(from)) + `)`
		for _, f := range from {
			args = append(args, f)
		}
	}
	return s.tx(ctx, func(t *orgStore) error {
		current, err := t.CronRun(ctx, r.ID)
		if err != nil {
			return err
		}
		if !current.SameExecution(r) {
			return fmt.Errorf("cron execution identity is immutable: %w", core.ErrConflict)
		}
		r.CancelRequested = r.CancelRequested || current.CancelRequested
		res, err := t.d.q.ExecContext(ctx, q, args...)
		if err != nil {
			return mapErr(err, "cron run")
		}
		if n, _ := res.RowsAffected(); n == 0 {
			cur, err := t.CronRun(ctx, r.ID)
			if err != nil {
				return err
			}
			return fmt.Errorf("cron run is %s: %w", cur.Status, core.ErrConflict)
		}
		return nil
	})
}

func (s *orgStore) AppendCronRunLog(ctx context.Context, runID string, chunk []byte) error {
	if len(chunk) == 0 {
		return nil
	}
	return s.tx(ctx, func(t *orgStore) error {
		r, err := t.CronRun(ctx, runID)
		if err != nil {
			return err
		}
		if r.LogsPruned {
			return nil
		}
		var cur []byte
		err = t.d.q.QueryRowContext(ctx, `SELECT log FROM cron_run_logs WHERE org_id = ? AND run_id = ?`, t.org, runID).Scan(&cur)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		next := append(cur, chunk...)
		if over := len(next) - store.CronRunLogMax; over > 0 {
			next = next[over:]
			// start at a line boundary, so the kept tail does not begin mid-line
			if i := strings.IndexByte(string(next[:min(len(next), 4096)]), '\n'); i >= 0 {
				next = next[i+1:]
			}
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO cron_run_logs(run_id, org_id, log) VALUES (?,?,?)
			ON CONFLICT(run_id) DO UPDATE SET log = excluded.log`, runID, t.org, next)
		return mapErr(err, "cron run log")
	})
}

func (s *orgStore) CronRunLog(ctx context.Context, runID string) ([]byte, error) {
	if _, err := s.CronRun(ctx, runID); err != nil {
		return nil, err
	}
	var b []byte
	err := s.d.q.QueryRowContext(ctx, `SELECT log FROM cron_run_logs WHERE org_id = ? AND run_id = ?`, s.org, runID).Scan(&b)
	if err == sql.ErrNoRows {
		return []byte{}, nil
	}
	return b, err
}

func (s *orgStore) CronCursor(ctx context.Context, jobID, environmentID string) (time.Time, error) {
	var n int64
	err := s.d.q.QueryRowContext(ctx, `SELECT last_slot FROM cron_cursors WHERE org_id = ? AND job_id = ? AND environment_id = ?`,
		s.org, jobID, environmentID).Scan(&n)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return fromTS(n), nil
}

func (s *orgStore) SetCronCursor(ctx context.Context, jobID, environmentID string, slot time.Time) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.CronJob(ctx, jobID); err != nil {
			return err
		}
		if _, err := t.Environment(ctx, environmentID); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO cron_cursors(job_id, environment_id, org_id, last_slot) VALUES (?,?,?,?)
			ON CONFLICT(job_id, environment_id) DO UPDATE SET last_slot = excluded.last_slot`, jobID, environmentID, t.org, ts(slot))
		return mapErr(err, "cron cursor")
	})
}

func (s *orgStore) DeleteCronCursors(ctx context.Context, jobID string) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM cron_cursors WHERE org_id = ? AND job_id = ?`, s.org, jobID)
	return err
}

const platformSecretCols = `org_id, project_id, environment_id, name, secret_cipher, secret_nonce, created_at`

func scanPlatformSecret(s scanner) (*store.PlatformSecret, error) {
	var p store.PlatformSecret
	var created int64
	if err := s.Scan(&p.OrgID, &p.ProjectID, &p.EnvironmentID, &p.Name, &p.Cipher, &p.Nonce, &created); err != nil {
		return nil, err
	}
	p.CreatedAt = fromTS(created)
	return &p, nil
}

func (s *orgStore) PlatformSecret(ctx context.Context, environmentID, name string) (*store.PlatformSecret, error) {
	p, err := scanPlatformSecret(s.d.q.QueryRowContext(ctx, `SELECT `+platformSecretCols+` FROM env_platform_secrets WHERE org_id = ? AND environment_id = ? AND name = ?`,
		s.org, environmentID, name))
	return p, mapErr(err, "platform secret")
}

func (s *orgStore) CreatePlatformSecret(ctx context.Context, p *store.PlatformSecret) (*store.PlatformSecret, error) {
	if p.Name == "" || len(p.Cipher) == 0 {
		return nil, fmt.Errorf("platform secret: %w", core.ErrInvalid)
	}
	var out *store.PlatformSecret
	err := s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, p.EnvironmentID)
		if err != nil {
			return err
		}
		created := p.CreatedAt
		if created.IsZero() {
			created = now()
		}
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO env_platform_secrets(`+platformSecretCols+`) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(environment_id, name) DO NOTHING`, t.org, env.ProjectID, env.ID, p.Name, p.Cipher, p.Nonce, ts(created)); err != nil {
			return mapErr(err, "platform secret")
		}
		out, err = t.PlatformSecret(ctx, env.ID, p.Name)
		return err
	})
	return out, err
}

func (s *systemStore) CronProjects(ctx context.Context) ([][2]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT DISTINCT org_id, project_id FROM cron_jobs ORDER BY org_id, project_id`)
	if err != nil {
		return nil, mapErr(err, "cron projects")
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *systemStore) UnfinishedCronRuns(ctx context.Context) ([]store.CronRun, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+cronRunCols+` FROM cron_runs WHERE status IN ('queued', 'running', 'recovering') ORDER BY created_at, rowid`)
	if err != nil {
		return nil, mapErr(err, "cron runs")
	}
	defer rows.Close()
	var out []store.CronRun
	for rows.Next() {
		r, err := scanCronRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}
