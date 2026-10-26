package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const queueCols = `org_id, project_id, environment_id, name, mode, consumer_service_id, path, max_batch_size, max_batch_timeout, concurrency, max_attempts,
	timeout_seconds, retention_seconds, created_by, created_at, updated_at`

func scanQueue(s scanner) (*store.Queue, error) {
	var q store.Queue
	var consumer sql.NullString
	var created, updated int64
	if err := s.Scan(&q.OrgID, &q.ProjectID, &q.EnvironmentID, &q.Name, &q.Mode, &consumer, &q.Path, &q.MaxBatchSize, &q.MaxBatchTimeout, &q.Concurrency, &q.MaxAttempts,
		&q.TimeoutSeconds, &q.RetentionSeconds, &q.CreatedBy, &created, &updated); err != nil {
		return nil, err
	}
	q.ConsumerServiceID = consumer.String
	q.CreatedAt, q.UpdatedAt = fromTS(created), fromTS(updated)
	return &q, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *orgStore) queues(ctx context.Context, where string, args ...any) ([]store.Queue, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+queueCols+` FROM queues WHERE org_id = ? AND `+where+` ORDER BY environment_id, name`,
		append([]any{s.org}, args...)...)
	if err != nil {
		return nil, mapErr(err, "queues")
	}
	defer rows.Close()
	out := []store.Queue{}
	for rows.Next() {
		q, err := scanQueue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *q)
	}
	return out, rows.Err()
}

func (s *orgStore) Queues(ctx context.Context, environmentID string) ([]store.Queue, error) {
	if _, err := s.Environment(ctx, environmentID); err != nil {
		return nil, err
	}
	return s.queues(ctx, `environment_id = ?`, environmentID)
}

func (s *orgStore) ProjectQueues(ctx context.Context, projectID string) ([]store.Queue, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	return s.queues(ctx, `project_id = ?`, projectID)
}

func (s *orgStore) Queue(ctx context.Context, environmentID, name string) (*store.Queue, error) {
	q, err := scanQueue(s.d.q.QueryRowContext(ctx, `SELECT `+queueCols+` FROM queues WHERE org_id = ? AND environment_id = ? AND name = ?`,
		s.org, environmentID, name))
	return q, mapErr(err, "queue")
}

// checkConsumer requires a consumer service of the environment's project (rule 2).
func (s *orgStore) checkConsumer(ctx context.Context, projectID, serviceID string) error {
	if serviceID == "" {
		return nil
	}
	svc, err := s.Service(ctx, serviceID)
	if err != nil {
		return err
	}
	if svc.ProjectID != projectID || svc.Platform != "" {
		return fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	return nil
}

func (s *orgStore) CreateQueue(ctx context.Context, q *store.Queue, max int) error {
	if q.Name == "" || q.Mode == "" {
		return fmt.Errorf("queue: %w", core.ErrInvalid)
	}
	return s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, q.EnvironmentID)
		if err != nil {
			return err
		}
		if env.Status == core.EnvDeleted {
			return fmt.Errorf("environment %s: %w", env.ID, core.ErrNotFound)
		}
		if err := t.checkConsumer(ctx, env.ProjectID, q.ConsumerServiceID); err != nil {
			return err
		}
		var n int
		// The alarm target ("_alarms") is not a queue of the quota.
		if err := t.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM queues WHERE org_id = ? AND environment_id = ? AND substr(name, 1, 1) <> '_'`,
			t.org, env.ID).Scan(&n); err != nil {
			return mapErr(err, "queues")
		}
		if max > 0 && n >= max && q.Name[0] != '_' {
			if _, err := t.Queue(ctx, env.ID, q.Name); err == nil {
				return fmt.Errorf("queue %s already exists: %w", q.Name, core.ErrConflict)
			}
			return fmt.Errorf("at most %d queues per environment: %w", max, core.ErrQuotaExceeded)
		}
		at := q.CreatedAt
		if at.IsZero() {
			at = now()
		}
		_, err = t.d.q.ExecContext(ctx, `INSERT INTO queues(`+queueCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			t.org, env.ProjectID, env.ID, q.Name, q.Mode, nullable(q.ConsumerServiceID), q.Path, q.MaxBatchSize, q.MaxBatchTimeout, q.Concurrency, q.MaxAttempts,
			q.TimeoutSeconds, q.RetentionSeconds, q.CreatedBy, ts(at), ts(at))
		if err != nil {
			return mapErr(err, "queue "+q.Name)
		}
		q.OrgID, q.ProjectID, q.CreatedAt, q.UpdatedAt = t.org, env.ProjectID, at, at
		return nil
	})
}

func (s *orgStore) UpdateQueue(ctx context.Context, q *store.Queue) error {
	return s.tx(ctx, func(t *orgStore) error {
		cur, err := t.Queue(ctx, q.EnvironmentID, q.Name)
		if err != nil {
			return err
		}
		if err := t.checkConsumer(ctx, cur.ProjectID, q.ConsumerServiceID); err != nil {
			return err
		}
		at := q.UpdatedAt
		if at.IsZero() {
			at = now()
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE queues SET mode = ?, consumer_service_id = ?, path = ?, max_batch_size = ?, max_batch_timeout = ?, concurrency = ?, max_attempts = ?,
			timeout_seconds = ?, retention_seconds = ?, updated_at = ? WHERE org_id = ? AND environment_id = ? AND name = ?`,
			q.Mode, nullable(q.ConsumerServiceID), q.Path, q.MaxBatchSize, q.MaxBatchTimeout, q.Concurrency, q.MaxAttempts, q.TimeoutSeconds, q.RetentionSeconds, ts(at),
			t.org, q.EnvironmentID, q.Name)
		if err := affected(res, err, "queue"); err != nil {
			return err
		}
		q.OrgID, q.ProjectID, q.CreatedAt, q.CreatedBy, q.UpdatedAt = t.org, cur.ProjectID, cur.CreatedAt, cur.CreatedBy, at
		return nil
	})
}

func (s *orgStore) DeleteQueue(ctx context.Context, environmentID, name string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM queues WHERE org_id = ? AND environment_id = ? AND name = ?`, s.org, environmentID, name)
	return affected(res, err, "queue")
}

func (s *orgStore) CopyQueues(ctx context.Context, fromEnvID, toEnvID string, at time.Time) (int, error) {
	if at.IsZero() {
		at = now()
	}
	n := 0
	err := s.tx(ctx, func(t *orgStore) error {
		from, err := t.Environment(ctx, fromEnvID)
		if err != nil {
			return err
		}
		to, err := t.Environment(ctx, toEnvID)
		if err != nil {
			return err
		}
		if from.ProjectID != to.ProjectID {
			return fmt.Errorf("environments of different projects: %w", core.ErrInvalid)
		}
		var have int
		if err := t.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM queues WHERE org_id = ? AND environment_id = ?`, t.org, to.ID).Scan(&have); err != nil {
			return mapErr(err, "queues")
		}
		if have > 0 {
			return nil
		}
		res, err := t.d.q.ExecContext(ctx, `INSERT INTO queues(`+queueCols+`)
			SELECT org_id, project_id, ?, name, mode, consumer_service_id, path, max_batch_size, max_batch_timeout, concurrency, max_attempts, timeout_seconds,
				retention_seconds, created_by, ?, ? FROM queues WHERE org_id = ? AND environment_id = ?`,
			to.ID, ts(at), ts(at), t.org, from.ID)
		if err != nil {
			return mapErr(err, "queues")
		}
		c, err := res.RowsAffected()
		n = int(c)
		return err
	})
	return n, err
}

func (s *orgStore) DeleteEnvQueues(ctx context.Context, environmentID string) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Environment(ctx, environmentID); err != nil {
			return err
		}
		if _, err := t.d.q.ExecContext(ctx, `DELETE FROM queues WHERE org_id = ? AND environment_id = ?`, t.org, environmentID); err != nil {
			return mapErr(err, "queues")
		}
		_, err := t.d.q.ExecContext(ctx, `DELETE FROM env_platform_secrets WHERE org_id = ? AND environment_id = ?`, t.org, environmentID)
		return mapErr(err, "environment secrets")
	})
}

const envSecretCols = `org_id, project_id, environment_id, purpose, secret_cipher, secret_nonce, created_at`

func (s *orgStore) EnvSecret(ctx context.Context, environmentID, purpose string) (*store.EnvSecret, error) {
	var e store.EnvSecret
	var created int64
	err := s.d.q.QueryRowContext(ctx, `SELECT `+envSecretCols+` FROM env_platform_secrets WHERE org_id = ? AND environment_id = ? AND purpose = ?`,
		s.org, environmentID, purpose).Scan(&e.OrgID, &e.ProjectID, &e.EnvironmentID, &e.Purpose, &e.Cipher, &e.Nonce, &created)
	if err != nil {
		return nil, mapErr(err, "environment secret")
	}
	e.CreatedAt = fromTS(created)
	return &e, nil
}

func (s *orgStore) CreateEnvSecret(ctx context.Context, e *store.EnvSecret) (*store.EnvSecret, error) {
	if len(e.Cipher) == 0 || e.Purpose == "" {
		return nil, fmt.Errorf("environment secret: %w", core.ErrInvalid)
	}
	var out *store.EnvSecret
	err := s.tx(ctx, func(t *orgStore) error {
		env, err := t.Environment(ctx, e.EnvironmentID)
		if err != nil {
			return err
		}
		at := e.CreatedAt
		if at.IsZero() {
			at = now()
		}
		if _, err := t.d.q.ExecContext(ctx, `INSERT INTO env_platform_secrets(`+envSecretCols+`) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(environment_id, purpose) DO NOTHING`, t.org, env.ProjectID, env.ID, e.Purpose, e.Cipher, e.Nonce, ts(at)); err != nil {
			return mapErr(err, "environment secret")
		}
		out, err = t.EnvSecret(ctx, env.ID, e.Purpose)
		return err
	})
	return out, err
}
