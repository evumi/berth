package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const otelDestCols = `id, org_id, name, target_type, protocol, endpoint, target_service_id, target_port, header_meta, signals, project_ids, include_previews, trace_url_template, enabled, created_by, created_at, updated_at, last_success_at, last_error_at, last_error_class`

func scanOTelDestination(sc scanner) (*core.OTelDestination, error) {
	var d core.OTelDestination
	var headerMeta, signalsJSON, projectsJSON string
	var includePreviews, enabled int
	var created, updated, lastOK, lastErr int64
	if err := sc.Scan(
		&d.ID, &d.OrgID, &d.Name, &d.TargetType, &d.Protocol, &d.Endpoint, &d.TargetServiceID, &d.TargetPort,
		&headerMeta, &signalsJSON, &projectsJSON, &includePreviews, &d.TraceURLTemplate, &enabled,
		&d.CreatedBy, &created, &updated, &lastOK, &lastErr, &d.LastErrorClass,
	); err != nil {
		return nil, err
	}
	d.IncludePreviews = includePreviews != 0
	d.Enabled = enabled != 0
	d.CreatedAt, d.UpdatedAt = fromTS(created), fromTS(updated)
	if lastOK != 0 {
		d.LastSuccessAt = fromTS(lastOK)
	}
	if lastErr != 0 {
		d.LastErrorAt = fromTS(lastErr)
	}
	d.Headers = []core.OTelDestinationHeader{}
	if headerMeta != "" {
		if err := json.Unmarshal([]byte(headerMeta), &d.Headers); err != nil {
			return nil, fmt.Errorf("otel destination %s headers: %w", d.ID, err)
		}
	}
	d.Signals = []string{}
	if signalsJSON != "" {
		if err := json.Unmarshal([]byte(signalsJSON), &d.Signals); err != nil {
			return nil, fmt.Errorf("otel destination %s signals: %w", d.ID, err)
		}
	}
	d.ProjectIDs = []string{}
	if projectsJSON != "" {
		if err := json.Unmarshal([]byte(projectsJSON), &d.ProjectIDs); err != nil {
			return nil, fmt.Errorf("otel destination %s projects: %w", d.ID, err)
		}
	}
	return &d, nil
}

func queryOTelDestinations(ctx context.Context, q querier, query string, args ...any) ([]core.OTelDestination, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapErr(err, "otel destinations")
	}
	defer rows.Close()
	out := []core.OTelDestination{}
	for rows.Next() {
		d, err := scanOTelDestination(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func validOTelDestination(d *core.OTelDestination) error {
	if d.ID == "" || d.Name == "" || (d.Protocol != core.OTelProtocolHTTP && d.Protocol != core.OTelProtocolGRPC) {
		return fmt.Errorf("otel destination: %w", core.ErrInvalid)
	}
	switch d.TargetType {
	case "", core.OTelTargetExternal:
		d.TargetType = core.OTelTargetExternal
		if d.Endpoint == "" {
			return fmt.Errorf("otel destination endpoint: %w", core.ErrInvalid)
		}
	case core.OTelTargetService:
		if d.TargetServiceID == "" || d.TargetPort < 1 || d.TargetPort > 65535 {
			return fmt.Errorf("otel destination target service: %w", core.ErrInvalid)
		}
	default:
		return fmt.Errorf("otel destination target_type: %w", core.ErrInvalid)
	}
	if len(d.Signals) == 0 {
		return fmt.Errorf("otel destination signals: %w", core.ErrInvalid)
	}
	return nil
}

func otelDestJSON(d *core.OTelDestination) (meta, signals, projects string, err error) {
	h, s, p := d.Headers, d.Signals, d.ProjectIDs
	if h == nil {
		h = []core.OTelDestinationHeader{}
	}
	if s == nil {
		s = []string{}
	}
	if p == nil {
		p = []string{}
	}
	mb, err := json.Marshal(h)
	if err != nil {
		return "", "", "", err
	}
	sb, err := json.Marshal(s)
	if err != nil {
		return "", "", "", err
	}
	pb, err := json.Marshal(p)
	return string(mb), string(sb), string(pb), err
}

func (s *orgStore) checkOTelTargetService(ctx context.Context, targetType, serviceID string) error {
	if targetType != core.OTelTargetService {
		return nil
	}
	var n int
	if err := s.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM services WHERE org_id = ? AND id = ? AND deleting_at = 0`, s.org, serviceID).Scan(&n); err != nil {
		return mapErr(err, "service")
	}
	if n == 0 {
		return fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	return nil
}

func (s *orgStore) OTelDestinations(ctx context.Context) ([]core.OTelDestination, error) {
	return queryOTelDestinations(ctx, s.d.q, `SELECT `+otelDestCols+` FROM otel_destinations WHERE org_id = ? ORDER BY name`, s.org)
}

func (s *orgStore) OTelDestination(ctx context.Context, id string) (*core.OTelDestination, error) {
	d, err := scanOTelDestination(s.d.q.QueryRowContext(ctx, `SELECT `+otelDestCols+` FROM otel_destinations WHERE org_id = ? AND id = ?`, s.org, id))
	return d, mapErr(err, "otel destination")
}

func (s *orgStore) OTelDestinationHeaders(ctx context.Context, id string) (store.SealedSecret, error) {
	var sec store.SealedSecret
	err := s.d.q.QueryRowContext(ctx, `SELECT headers, headers_nonce FROM otel_destinations WHERE org_id = ? AND id = ?`, s.org, id).
		Scan(&sec.Cipher, &sec.Nonce)
	return sec, mapErr(err, "otel destination")
}

func (s *orgStore) CreateOTelDestination(ctx context.Context, d *core.OTelDestination, headers store.SealedSecret) error {
	if err := validOTelDestination(d); err != nil {
		return err
	}
	meta, sigs, projects, err := otelDestJSON(d)
	if err != nil {
		return err
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = now()
	}
	d.UpdatedAt, d.OrgID = d.CreatedAt, s.org
	return s.tx(ctx, func(x *orgStore) error {
		if err := x.checkDrainProjects(ctx, d.ProjectIDs); err != nil {
			return err
		}
		if err := x.checkOTelTargetService(ctx, d.TargetType, d.TargetServiceID); err != nil {
			return err
		}
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO otel_destinations(
			id, org_id, name, target_type, protocol, endpoint, target_service_id, target_port,
			header_meta, headers, headers_nonce, signals, project_ids, include_previews,
			trace_url_template, enabled, created_by, created_at, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.ID, s.org, d.Name, d.TargetType, d.Protocol, d.Endpoint, d.TargetServiceID, d.TargetPort,
			meta, headers.Cipher, headers.Nonce, sigs, projects, b2i(d.IncludePreviews),
			d.TraceURLTemplate, b2i(d.Enabled), d.CreatedBy, ts(d.CreatedAt), ts(d.UpdatedAt))
		return mapErr(err, "otel destination")
	})
}

func (s *orgStore) UpdateOTelDestination(ctx context.Context, d *core.OTelDestination, headers *store.SealedSecret) error {
	if err := validOTelDestination(d); err != nil {
		return err
	}
	meta, sigs, projects, err := otelDestJSON(d)
	if err != nil {
		return err
	}
	d.UpdatedAt = now()
	return s.tx(ctx, func(x *orgStore) error {
		if err := x.checkDrainProjects(ctx, d.ProjectIDs); err != nil {
			return err
		}
		if err := x.checkOTelTargetService(ctx, d.TargetType, d.TargetServiceID); err != nil {
			return err
		}
		var res sql.Result
		if headers != nil {
			res, err = x.d.q.ExecContext(ctx, `UPDATE otel_destinations SET
				name = ?, target_type = ?, protocol = ?, endpoint = ?, target_service_id = ?, target_port = ?,
				header_meta = ?, headers = ?, headers_nonce = ?, signals = ?, project_ids = ?,
				include_previews = ?, trace_url_template = ?, enabled = ?, updated_at = ?
				WHERE org_id = ? AND id = ?`,
				d.Name, d.TargetType, d.Protocol, d.Endpoint, d.TargetServiceID, d.TargetPort,
				meta, headers.Cipher, headers.Nonce, sigs, projects,
				b2i(d.IncludePreviews), d.TraceURLTemplate, b2i(d.Enabled), ts(d.UpdatedAt),
				s.org, d.ID)
		} else {
			res, err = x.d.q.ExecContext(ctx, `UPDATE otel_destinations SET
				name = ?, target_type = ?, protocol = ?, endpoint = ?, target_service_id = ?, target_port = ?,
				signals = ?, project_ids = ?, include_previews = ?, trace_url_template = ?, enabled = ?, updated_at = ?
				WHERE org_id = ? AND id = ?`,
				d.Name, d.TargetType, d.Protocol, d.Endpoint, d.TargetServiceID, d.TargetPort,
				sigs, projects, b2i(d.IncludePreviews), d.TraceURLTemplate, b2i(d.Enabled), ts(d.UpdatedAt),
				s.org, d.ID)
		}
		return affected(res, err, "otel destination")
	})
}

func (s *orgStore) DeleteOTelDestination(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM otel_destinations WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "otel destination")
}

func (s *orgStore) PutOTelDestinationDelivery(ctx context.Context, id string, lastSuccess, lastError time.Time, class string) error {
	succ, fail := ts(lastSuccess), ts(lastError)
	// The casts are for PostgreSQL, which reads a parameter compared with 0 as a 32-bit integer.
	_, err := s.d.q.ExecContext(ctx, `UPDATE otel_destinations
		SET last_success_at = CASE WHEN CAST(? AS BIGINT) > 0 THEN ? ELSE last_success_at END,
		    last_error_at = CASE WHEN CAST(? AS BIGINT) > 0 THEN ? ELSE last_error_at END,
		    last_error_class = ?
		WHERE org_id = ? AND id = ?`, succ, succ, fail, fail, class, s.org, id)
	return mapErr(err, "otel destination")
}

func extraPortsCol(ps []int) string {
	if len(ps) == 0 {
		return ""
	}
	b, _ := json.Marshal(ps)
	return string(b)
}

func (s *systemStore) AllOTelDestinations(ctx context.Context) ([]core.OTelDestination, error) {
	return queryOTelDestinations(ctx, s.d.q, `SELECT `+otelDestCols+` FROM otel_destinations ORDER BY org_id, name`)
}

func otelCol(o *core.ServiceOTel) string {
	if o == nil {
		return ""
	}
	b, _ := json.Marshal(o)
	return string(b)
}

const sentryKeyCols = `project_num, org_id, project_id, service_id, environment_id, public_key, created_by, created_at`

func scanSentryKey(sc scanner) (*core.OTelSentryKey, error) {
	var k core.OTelSentryKey
	var created int64
	if err := sc.Scan(&k.ProjectNum, &k.OrgID, &k.ProjectID, &k.ServiceID, &k.EnvironmentID, &k.PublicKey, &k.CreatedBy, &created); err != nil {
		return nil, err
	}
	k.CreatedAt = fromTS(created)
	return &k, nil
}

func randomSentryProjectNum() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	// 100_000 .. 999_999_999: fits comfortably in 32-bit int and JS safe integer.
	return 100_000 + int64(binary.BigEndian.Uint64(b[:])%999_899_999)
}

func (s *orgStore) OTelSentryKey(ctx context.Context, serviceID, envID string) (*core.OTelSentryKey, error) {
	k, err := scanSentryKey(s.d.q.QueryRowContext(ctx,
		`SELECT `+sentryKeyCols+` FROM otel_sentry_keys WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
		s.org, serviceID, envID))
	return k, mapErr(err, "sentry key")
}

func (s *orgStore) UpsertOTelSentryKey(ctx context.Context, k *core.OTelSentryKey) error {
	if k == nil || k.ServiceID == "" || k.EnvironmentID == "" || len(k.PublicKey) < 16 {
		return fmt.Errorf("sentry key: %w", core.ErrInvalid)
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = now()
	}
	return s.tx(ctx, func(t *orgStore) error {
		svc, err := t.Service(ctx, k.ServiceID)
		if err != nil {
			return err
		}
		if svc.Deleting {
			return core.ErrNotFound
		}
		env, err := t.Environment(ctx, k.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != svc.ProjectID || env.Status == core.EnvDeleted {
			return core.ErrNotFound
		}
		k.OrgID = s.org
		k.ProjectID = svc.ProjectID

		existing, err := t.OTelSentryKey(ctx, k.ServiceID, k.EnvironmentID)
		if err == nil {
			k.ProjectNum = existing.ProjectNum
			res, uerr := t.d.q.ExecContext(ctx,
				`UPDATE otel_sentry_keys SET public_key = ?, created_by = ?, created_at = ? WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
				k.PublicKey, k.CreatedBy, ts(k.CreatedAt), s.org, k.ServiceID, k.EnvironmentID)
			return affected(res, uerr, "sentry key")
		}
		if !errors.Is(err, core.ErrNotFound) {
			return err
		}

		for range 8 {
			if k.ProjectNum <= 0 {
				k.ProjectNum = randomSentryProjectNum()
			}
			var insErr error
			err := t.d.savepoint(ctx, func() error {
				_, insErr = t.d.q.ExecContext(ctx,
					`INSERT INTO otel_sentry_keys(`+sentryKeyCols+`) VALUES (?,?,?,?,?,?,?,?)`,
					k.ProjectNum, k.OrgID, k.ProjectID, k.ServiceID, k.EnvironmentID, k.PublicKey, k.CreatedBy, ts(k.CreatedAt))
				return insErr
			})
			if err == nil {
				return nil
			}
			mapped := mapErr(err, "sentry key")
			if !errors.Is(mapped, core.ErrConflict) {
				return mapped
			}
			k.ProjectNum = 0
		}
		return core.ErrConflict
	})
}

func (s *orgStore) DeleteOTelSentryKey(ctx context.Context, serviceID, envID string) error {
	res, err := s.d.q.ExecContext(ctx,
		`DELETE FROM otel_sentry_keys WHERE org_id = ? AND service_id = ? AND environment_id = ?`,
		s.org, serviceID, envID)
	return affected(res, err, "sentry key")
}

func (s *systemStore) OTelSentryKeyByProjectNum(ctx context.Context, projectNum int64) (*core.OTelSentryKey, error) {
	if projectNum <= 0 {
		return nil, core.ErrNotFound
	}
	k, err := scanSentryKey(s.d.q.QueryRowContext(ctx,
		`SELECT `+sentryKeyCols+` FROM otel_sentry_keys WHERE project_num = ?`, projectNum))
	return k, mapErr(err, "sentry key")
}
