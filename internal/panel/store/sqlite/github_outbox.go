package sqlite

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *orgStore) EnqueueGitHubTask(ctx context.Context, t *store.GitHubTask) error {
	if t.Key == "" {
		return core.ErrInvalid
	}
	return s.tx(ctx, func(x *orgStore) error {
		switch t.Kind {
		case "deployment":
			if _, err := x.Deployment(ctx, t.TargetID); err != nil {
				return err
			}
		case "preview":
			if _, err := x.Environment(ctx, t.TargetID); err != nil {
				return err
			}
		case "refused":
			if _, err := x.Get(ctx); err != nil {
				return err
			}
		default:
			return core.ErrInvalid
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO github_outbox(org_id,key,kind,target_id,payload) VALUES(?,?,?,?,?) ON CONFLICT(org_id,key) DO UPDATE SET kind=excluded.kind,target_id=excluded.target_id,payload=excluded.payload,version=github_outbox.version+1,next_attempt=0`, x.org, t.Key, t.Kind, t.TargetID, t.Payload)
		return mapErr(err, "github task")
	})
}
func (s *orgStore) ClaimGitHubTask(ctx context.Context, key, claim string, at, until time.Time) (*store.GitHubTask, error) {
	if claim == "" || !until.After(at) {
		return nil, core.ErrInvalid
	}
	var t store.GitHubTask
	var lease, next int64
	err := s.d.q.QueryRowContext(ctx, `UPDATE github_outbox SET claim=?,lease_until=?,attempts=attempts+1 WHERE org_id=? AND key=? AND lease_until<=? AND next_attempt<=? RETURNING org_id,key,kind,target_id,payload,version,claim,lease_until,next_attempt,attempts`, claim, ts(until), s.org, key, ts(at), ts(at)).Scan(&t.OrgID, &t.Key, &t.Kind, &t.TargetID, &t.Payload, &t.Version, &t.Claim, &lease, &next, &t.Attempts)
	t.LeaseUntil, t.NextAttempt = fromTS(lease), fromTS(next)
	return &t, mapErr(err, "github task")
}
func (s *orgStore) FinishGitHubTask(ctx context.Context, key, claim string, version int64, retry time.Time) error {
	return s.tx(ctx, func(x *orgStore) error {
		if retry.IsZero() {
			if _, err := x.d.q.ExecContext(ctx, `DELETE FROM github_outbox WHERE org_id=? AND key=? AND claim=? AND version=?`, x.org, key, claim, version); err != nil {
				return err
			}
		}
		_, err := x.d.q.ExecContext(ctx, `UPDATE github_outbox SET claim='',lease_until=0,next_attempt=CASE WHEN version=? THEN CAST(? AS BIGINT) ELSE 0 END WHERE org_id=? AND key=? AND claim=?`, version, ts(retry), x.org, key, claim)
		return err
	})
}
func (s *orgStore) PostponeGitHubTask(ctx context.Context, key, claim string, version int64, until time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `UPDATE github_outbox SET claim='',lease_until=0,attempts=attempts-1,next_attempt=CASE WHEN version=? THEN CAST(? AS BIGINT) ELSE 0 END WHERE org_id=? AND key=? AND claim=?`, version, ts(until), s.org, key, claim)
	return mapErr(err, "github task")
}
func (s *systemStore) DueGitHubTasks(ctx context.Context, at time.Time, limit int) ([][2]string, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id,key FROM (
		SELECT org_id,key,next_attempt,ROW_NUMBER() OVER (PARTITION BY org_id ORDER BY next_attempt,key) AS n
		FROM github_outbox WHERE lease_until<=? AND next_attempt<=?) AS due
		WHERE n=1 ORDER BY next_attempt,org_id LIMIT ?`, ts(at), ts(at), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result [][2]string
	for rows.Next() {
		var r [2]string
		if err := rows.Scan(&r[0], &r[1]); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
func (s *orgStore) GitHubDeployment(ctx context.Context, id string) (*store.GitHubDeployment, error) {
	var d store.GitHubDeployment
	err := s.d.q.QueryRowContext(ctx, `SELECT deployment_id,installation_id,repo_id,repo,github_id FROM github_deployments WHERE org_id=? AND deployment_id=?`, s.org, id).Scan(&d.DeploymentID, &d.InstallationID, &d.RepoID, &d.Repo, &d.GitHubID)
	return &d, mapErr(err, "github deployment")
}
func (s *orgStore) PutGitHubDeployment(ctx context.Context, d *store.GitHubDeployment) error {
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Deployment(ctx, d.DeploymentID); err != nil {
			return err
		}
		if (d.GitHubID != -1 && d.GitHubID <= 0) || d.RepoID <= 0 || d.InstallationID <= 0 {
			return core.ErrInvalid
		}
		res, err := x.d.q.ExecContext(ctx, `INSERT INTO github_deployments(org_id,deployment_id,installation_id,repo_id,repo,github_id) VALUES(?,?,?,?,?,?) ON CONFLICT(org_id,deployment_id) DO UPDATE SET github_id=excluded.github_id WHERE github_deployments.github_id=-1 AND excluded.github_id>0`, x.org, d.DeploymentID, d.InstallationID, d.RepoID, d.Repo, d.GitHubID)
		if err != nil {
			return mapErr(err, "github deployment")
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 && d.GitHubID == -1 {
			return core.ErrConflict
		}
		return nil
	})
}
