package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const remoteBuildCols = `id, org_id, deployment_id, service_id, environment_id, trigger, repo_id, owner_id, installation_id, repo,
	workflow_path, dispatch_ref, source_sha, pr_number, head_sha, merge_sha, built_sha, fork, run_id, run_attempt, run_url,
	runner_env, image_repo, image_digest, status, error, deadline_at, created_at, updated_at`

func scanRemoteBuild(s scanner) (*core.RemoteBuild, error) {
	var b core.RemoteBuild
	var fork int
	var status string
	var deadline, created, updated int64
	if err := s.Scan(&b.ID, &b.OrgID, &b.DeploymentID, &b.ServiceID, &b.EnvironmentID, &b.Trigger, &b.RepoID, &b.OwnerID,
		&b.InstallationID, &b.Repo, &b.WorkflowPath, &b.DispatchRef, &b.SourceSHA, &b.PRNumber, &b.HeadSHA, &b.MergeSHA,
		&b.BuiltSHA, &fork, &b.RunID, &b.RunAttempt, &b.RunURL, &b.RunnerEnv, &b.ImageRepo, &b.ImageDigest, &status, &b.Error,
		&deadline, &created, &updated); err != nil {
		return nil, err
	}
	b.Fork = fork != 0
	b.Status = core.RemoteBuildStatus(status)
	b.DeadlineAt, b.CreatedAt, b.UpdatedAt = fromTS(deadline), fromTS(created), fromTS(updated)
	return &b, nil
}

func (s *orgStore) CreateRemoteBuild(ctx context.Context, b *core.RemoteBuild) error {
	if b.DeploymentID == "" || b.RepoID == 0 || b.WorkflowPath == "" || b.SourceSHA == "" || b.ImageRepo == "" ||
		b.Status == "" || b.DeadlineAt.IsZero() {
		return fmt.Errorf("remote build: %w", core.ErrInvalid)
	}
	if b.ID == "" {
		b.ID = ids.New("rb")
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = now()
	}
	b.UpdatedAt = b.CreatedAt
	return s.tx(ctx, func(x *orgStore) error {
		d, err := x.Deployment(ctx, b.DeploymentID)
		if err != nil {
			return err
		}
		// The binding comes from the deployment, never from the caller.
		b.ServiceID, b.EnvironmentID, b.OrgID = d.ServiceID, d.EnvironmentID, x.org
		_, err = x.d.q.ExecContext(ctx, `INSERT INTO remote_builds(`+remoteBuildCols+`)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			b.ID, x.org, b.DeploymentID, b.ServiceID, b.EnvironmentID, b.Trigger, b.RepoID, b.OwnerID, b.InstallationID, b.Repo,
			b.WorkflowPath, b.DispatchRef, b.SourceSHA, b.PRNumber, b.HeadSHA, b.MergeSHA, b.BuiltSHA, b2i(b.Fork), b.RunID,
			b.RunAttempt, b.RunURL, b.RunnerEnv, b.ImageRepo, b.ImageDigest, string(b.Status), b.Error, ts(b.DeadlineAt),
			ts(b.CreatedAt), ts(b.UpdatedAt))
		return mapErr(err, "remote build")
	})
}

func (s *orgStore) RemoteBuild(ctx context.Context, id string) (*core.RemoteBuild, error) {
	b, err := scanRemoteBuild(s.d.q.QueryRowContext(ctx, `SELECT `+remoteBuildCols+` FROM remote_builds WHERE org_id = ? AND id = ?`,
		s.org, id))
	return b, mapErr(err, "remote build")
}

func (s *orgStore) RemoteBuildForDeployment(ctx context.Context, deploymentID string) (*core.RemoteBuild, error) {
	b, err := scanRemoteBuild(s.d.q.QueryRowContext(ctx, `SELECT `+remoteBuildCols+` FROM remote_builds
		WHERE org_id = ? AND deployment_id = ?`, s.org, deploymentID))
	return b, mapErr(err, "remote build")
}

func (s *orgStore) RemoteBuildByRun(ctx context.Context, repoID, runID int64) (*core.RemoteBuild, error) {
	if runID == 0 {
		return nil, fmt.Errorf("remote build: %w", core.ErrNotFound)
	}
	b, err := scanRemoteBuild(s.d.q.QueryRowContext(ctx, `SELECT `+remoteBuildCols+` FROM remote_builds
		WHERE org_id = ? AND repo_id = ? AND run_id = ? ORDER BY created_at DESC LIMIT 1`, s.org, repoID, runID))
	return b, mapErr(err, "remote build")
}

func (s *orgStore) UpdateRemoteBuild(ctx context.Context, b *core.RemoteBuild, from core.RemoteBuildStatus) error {
	if b.Status == "" {
		return fmt.Errorf("remote build: %w", core.ErrInvalid)
	}
	b.UpdatedAt = now()
	res, err := s.d.q.ExecContext(ctx, `UPDATE remote_builds SET repo = ?, dispatch_ref = ?, built_sha = ?, run_id = ?,
		run_attempt = ?, run_url = ?, runner_env = ?, image_digest = ?, status = ?, error = ?, deadline_at = ?, updated_at = ?
		WHERE org_id = ? AND id = ? AND status = ?`,
		b.Repo, b.DispatchRef, b.BuiltSHA, b.RunID, b.RunAttempt, b.RunURL, b.RunnerEnv, b.ImageDigest, string(b.Status), b.Error,
		ts(b.DeadlineAt), ts(b.UpdatedAt), s.org, b.ID, string(from))
	if err := affected(res, err, "remote build"); err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if _, gerr := s.RemoteBuild(ctx, b.ID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("remote build %s is no longer %s: %w", b.ID, from, core.ErrConflict)
	}
	return nil
}

func (s *systemStore) RemoteBuildOrg(ctx context.Context, id string) (string, error) {
	var org string
	err := s.d.q.QueryRowContext(ctx, `SELECT org_id FROM remote_builds WHERE id = ?`, id).Scan(&org)
	return org, mapErr(err, "remote build")
}

func (s *systemStore) OpenRemoteBuilds(ctx context.Context) ([][2]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, id FROM remote_builds
		WHERE status IN ('dispatching','queued','in_progress','artifact_ready') ORDER BY created_at, id`)
	if err != nil {
		return nil, mapErr(err, "remote builds")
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

func (s *systemStore) UseBuildToken(ctx context.Context, jti string, expires, at time.Time) error {
	if jti == "" {
		return fmt.Errorf("build token: %w", core.ErrInvalid)
	}
	if _, err := s.d.q.ExecContext(ctx, `DELETE FROM remote_build_tokens WHERE expires_at < ?`, ts(at)); err != nil {
		return mapErr(err, "build tokens")
	}
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO remote_build_tokens(jti, expires_at) VALUES (?, ?)`, jti, ts(expires))
	return mapErr(err, "build token")
}

const registryCredCols = `id, org_id, name, server, username, last4, created_by, created_at, updated_at`

func scanRegistryCred(s scanner) (*core.RegistryCredential, error) {
	var c core.RegistryCredential
	var created, updated int64
	if err := s.Scan(&c.ID, &c.OrgID, &c.Name, &c.Server, &c.Username, &c.Last4, &c.CreatedBy, &created, &updated); err != nil {
		return nil, err
	}
	c.CreatedAt, c.UpdatedAt = fromTS(created), fromTS(updated)
	return &c, nil
}

func validRegistryCred(c *core.RegistryCredential) error {
	if c.ID == "" || c.Name == "" || c.Server == "" || c.Username == "" {
		return fmt.Errorf("registry credential: %w", core.ErrInvalid)
	}
	return nil
}

func (s *orgStore) CreateRegistryCredential(ctx context.Context, c *core.RegistryCredential, sealed store.SealedSecret) error {
	if err := validRegistryCred(c); err != nil {
		return err
	}
	if len(sealed.Cipher) == 0 || len(sealed.Nonce) == 0 {
		return fmt.Errorf("registry credential password: %w", core.ErrInvalid)
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = now()
	}
	c.UpdatedAt, c.OrgID = c.CreatedAt, s.org
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO registry_credentials(`+registryCredCols+`, password, nonce)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, c.ID, s.org, c.Name, c.Server, c.Username, c.Last4, c.CreatedBy, ts(c.CreatedAt),
		ts(c.UpdatedAt), sealed.Cipher, sealed.Nonce)
	return mapErr(err, "registry credential")
}

func (s *orgStore) RegistryCredentials(ctx context.Context) ([]core.RegistryCredential, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+registryCredCols+` FROM registry_credentials WHERE org_id = ? ORDER BY name`, s.org)
	if err != nil {
		return nil, mapErr(err, "registry credentials")
	}
	defer rows.Close()
	out := []core.RegistryCredential{}
	for rows.Next() {
		c, err := scanRegistryCred(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func (s *orgStore) RegistryCredential(ctx context.Context, id string) (*core.RegistryCredential, error) {
	c, err := scanRegistryCred(s.d.q.QueryRowContext(ctx, `SELECT `+registryCredCols+` FROM registry_credentials
		WHERE org_id = ? AND id = ?`, s.org, id))
	return c, mapErr(err, "registry credential")
}

func (s *orgStore) RegistryCredentialSecret(ctx context.Context, id string) (store.SealedSecret, error) {
	var sec store.SealedSecret
	err := s.d.q.QueryRowContext(ctx, `SELECT password, nonce FROM registry_credentials WHERE org_id = ? AND id = ?`, s.org, id).
		Scan(&sec.Cipher, &sec.Nonce)
	return sec, mapErr(err, "registry credential")
}

func (s *orgStore) UpdateRegistryCredential(ctx context.Context, c *core.RegistryCredential, sealed *store.SealedSecret) error {
	if err := validRegistryCred(c); err != nil {
		return err
	}
	c.UpdatedAt = now()
	var res sql.Result
	var err error
	if sealed != nil {
		if len(sealed.Cipher) == 0 || len(sealed.Nonce) == 0 {
			return fmt.Errorf("registry credential password: %w", core.ErrInvalid)
		}
		res, err = s.d.q.ExecContext(ctx, `UPDATE registry_credentials SET name = ?, server = ?, username = ?, last4 = ?,
			password = ?, nonce = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
			c.Name, c.Server, c.Username, c.Last4, sealed.Cipher, sealed.Nonce, ts(c.UpdatedAt), s.org, c.ID)
	} else {
		res, err = s.d.q.ExecContext(ctx, `UPDATE registry_credentials SET name = ?, server = ?, username = ?, updated_at = ?
			WHERE org_id = ? AND id = ?`, c.Name, c.Server, c.Username, ts(c.UpdatedAt), s.org, c.ID)
	}
	return affected(res, err, "registry credential")
}

func (s *orgStore) DeleteRegistryCredential(ctx context.Context, id string) error {
	return s.tx(ctx, func(x *orgStore) error {
		var n int
		if err := x.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM services WHERE org_id = ? AND
			(json_extract(source, '$.registry_credential_id') = ? OR
			CASE WHEN build <> '' THEN json_extract(build, '$.actions.registry_credential_id') END = ?)`, x.org, id, id).Scan(&n); err != nil {
			return mapErr(err, "services")
		}
		if n > 0 {
			return fmt.Errorf("registry credential is used by %d services: %w", n, core.ErrConflict)
		}
		res, err := x.d.q.ExecContext(ctx, `DELETE FROM registry_credentials WHERE org_id = ? AND id = ?`, x.org, id)
		return affected(res, err, "registry credential")
	})
}
