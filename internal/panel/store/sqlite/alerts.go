package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// ---------- rules ----------

const alertRuleCols = `id, org_id, kind, project_id, service_id, environment_id, enabled, builtin, threshold, window_seconds,
	min_requests, repeat_seconds, created_at, updated_at`

func scanAlertRule(sc scanner) (*store.AlertRule, error) {
	var r store.AlertRule
	var enabled, builtin int
	var created, updated int64
	if err := sc.Scan(&r.ID, &r.OrgID, &r.Kind, &r.ProjectID, &r.ServiceID, &r.EnvironmentID, &enabled, &builtin, &r.Threshold,
		&r.WindowSeconds, &r.MinRequests, &r.RepeatSeconds, &created, &updated); err != nil {
		return nil, err
	}
	r.Enabled, r.Builtin = enabled != 0, builtin != 0
	r.CreatedAt, r.UpdatedAt = fromTS(created), fromTS(updated)
	return &r, nil
}

func (s *orgStore) AlertRules(ctx context.Context) ([]store.AlertRule, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+alertRuleCols+` FROM alert_rules WHERE org_id = ?
		ORDER BY kind, project_id <> '', service_id <> '', environment_id <> '', created_at, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.AlertRule
	for rows.Next() {
		r, err := scanAlertRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *orgStore) AlertRule(ctx context.Context, id string) (*store.AlertRule, error) {
	r, err := scanAlertRule(s.d.q.QueryRowContext(ctx, `SELECT `+alertRuleCols+` FROM alert_rules WHERE org_id = ? AND id = ?`, s.org, id))
	return r, mapErr(err, "alert rule")
}

// alertScope checks that a scope's project, service and environment are this org's and agree.
func (s *orgStore) alertScope(ctx context.Context, projectID, serviceID, envID string) error {
	if serviceID != "" {
		svc, err := s.Service(ctx, serviceID)
		if err != nil {
			return err
		}
		if projectID != "" && projectID != svc.ProjectID {
			return fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
		}
		projectID = svc.ProjectID
	}
	if projectID != "" {
		if _, err := s.Project(ctx, projectID); err != nil {
			return err
		}
	}
	if envID != "" {
		env, err := s.Environment(ctx, envID)
		if err != nil {
			return err
		}
		if projectID == "" || env.ProjectID != projectID {
			return fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
		}
	}
	return nil
}

func (s *orgStore) CreateAlertRule(ctx context.Context, r *store.AlertRule) error {
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.alertScope(ctx, r.ProjectID, r.ServiceID, r.EnvironmentID); err != nil {
			return err
		}
		return t.insertAlertRule(ctx, r, false)
	})
}

func (s *orgStore) insertAlertRule(ctx context.Context, r *store.AlertRule, ignore bool) error {
	if r.ID == "" {
		r.ID = ids.New("alr")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = now()
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = r.CreatedAt
	}
	r.OrgID = s.org
	verb := "INSERT"
	if ignore {
		verb = "INSERT OR IGNORE"
	}
	_, err := s.d.q.ExecContext(ctx, verb+` INTO alert_rules(`+alertRuleCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, s.org, r.Kind, r.ProjectID, r.ServiceID, r.EnvironmentID, b2i(r.Enabled), b2i(r.Builtin), r.Threshold, r.WindowSeconds,
		r.MinRequests, r.RepeatSeconds, ts(r.CreatedAt), ts(r.UpdatedAt))
	return mapErr(err, "alert rule")
}

func (s *orgStore) UpdateAlertRule(ctx context.Context, r *store.AlertRule) error {
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = now()
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE alert_rules SET enabled = ?, threshold = ?, window_seconds = ?, min_requests = ?,
		repeat_seconds = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
		b2i(r.Enabled), r.Threshold, r.WindowSeconds, r.MinRequests, r.RepeatSeconds, ts(r.UpdatedAt), s.org, r.ID)
	return affected(res, err, "alert rule")
}

func (s *orgStore) DeleteAlertRule(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM alert_rules WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "alert rule")
}

func (s *orgStore) EnsureAlertRules(ctx context.Context, rules []store.AlertRule) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Get(ctx); err != nil {
			return err
		}
		for i := range rules {
			r := rules[i]
			r.ID = ""
			if err := t.alertScope(ctx, r.ProjectID, r.ServiceID, r.EnvironmentID); err != nil {
				return err
			}
			if err := t.insertAlertRule(ctx, &r, true); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---------- incidents ----------

const alertIncidentCols = `id, org_id, rule_id, kind, target_key, target_name, project_id, service_id, environment_id, node_id,
	monitor_id, state, started_at, resolved_at, notified_at, value, threshold, silenced, detail, evidence_at, acknowledged_at,
	acknowledged_by, acknowledged_name, ack_evidence_at, reopened_at, reopens`

func (s *orgStore) queryIncidents(ctx context.Context, q string, args ...any) ([]store.AlertIncident, error) {
	rows, err := s.d.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.AlertIncident
	for rows.Next() {
		var i store.AlertIncident
		var started, resolved, notified, evidence, acked, ackEvidence, reopened int64
		var silenced int
		var detail string
		if err := rows.Scan(&i.ID, &i.OrgID, &i.RuleID, &i.Kind, &i.TargetKey, &i.TargetName, &i.ProjectID, &i.ServiceID,
			&i.EnvironmentID, &i.NodeID, &i.MonitorID, &i.State, &started, &resolved, &notified, &i.Value, &i.Threshold, &silenced, &detail,
			&evidence, &acked, &i.Ack.By, &i.Ack.Name, &ackEvidence, &reopened, &i.Ack.Reopens); err != nil {
			return nil, err
		}
		if detail != "" {
			if err := json.Unmarshal([]byte(detail), &i.Detail); err != nil {
				return nil, fmt.Errorf("alert incident %s detail: %w", i.ID, err)
			}
		}
		i.StartedAt, i.ResolvedAt, i.NotifiedAt = fromTS(started), fromTS(resolved), fromTS(notified)
		i.Silenced = silenced != 0
		i.EvidenceAt = fromTS(evidence)
		i.Ack.At, i.Ack.EvidenceAt, i.Ack.ReopenedAt = fromTS(acked), fromTS(ackEvidence), fromTS(reopened)
		out = append(out, i)
	}
	return out, rows.Err()
}

func (s *orgStore) OpenAlertIncidents(ctx context.Context) ([]store.AlertIncident, error) {
	return s.queryIncidents(ctx, `SELECT `+alertIncidentCols+` FROM alert_incidents WHERE org_id = ? AND state = 'firing'
		ORDER BY started_at, id`, s.org)
}

func (s *orgStore) AlertIncidents(ctx context.Context, f store.AlertIncidentFilter) ([]store.AlertIncident, error) {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	q := `SELECT ` + alertIncidentCols + ` FROM alert_incidents WHERE org_id = ?`
	args := []any{s.org}
	switch f.State {
	case "":
	case store.IncidentFiring:
		q += ` AND state = 'firing' AND (acknowledged_at = 0 OR reopened_at <> 0)`
	case store.IncidentAcknowledged:
		q += ` AND state = 'firing' AND acknowledged_at <> 0 AND reopened_at = 0`
	default:
		q += ` AND state = ?`
		args = append(args, f.State)
	}
	if !f.Before.IsZero() {
		if f.BeforeID != "" {
			q += ` AND (started_at < ? OR (started_at = ? AND id < ?))`
			args = append(args, ts(f.Before), ts(f.Before), f.BeforeID)
		} else {
			q += ` AND started_at < ?`
			args = append(args, ts(f.Before))
		}
	}
	q += ` ORDER BY started_at DESC, id DESC LIMIT ?`
	return s.queryIncidents(ctx, q, append(args, limit)...)
}

func (s *orgStore) AlertIncident(ctx context.Context, id string) (*store.AlertIncident, error) {
	l, err := s.queryIncidents(ctx, `SELECT `+alertIncidentCols+` FROM alert_incidents WHERE org_id = ? AND id = ?`, s.org, id)
	if err != nil {
		return nil, err
	}
	if len(l) == 0 {
		return nil, fmt.Errorf("alert incident %s: %w", id, core.ErrNotFound)
	}
	return &l[0], nil
}

func (s *orgStore) PutAlertIncident(ctx context.Context, i *store.AlertIncident) error {
	if i.ID == "" {
		i.ID = ids.New("inc")
	}
	if i.State != store.IncidentFiring && i.State != store.IncidentResolved {
		return fmt.Errorf("incident state %q: %w", i.State, core.ErrInvalid)
	}
	i.OrgID = s.org
	detail := ""
	if !i.Detail.Empty() {
		b, err := json.Marshal(i.Detail)
		if err != nil {
			return fmt.Errorf("alert incident detail: %w", err)
		}
		detail = string(b)
	}
	// An id that exists in another org matches the key but not the WHERE: nothing is written
	// and the caller gets core.ErrNotFound. acknowledged_at names the acknowledgement i was read
	// with: when another one was stored since, i's reopened_at and reopens are about the previous one.
	var acked, ackEvidence, reopened int64
	err := s.d.q.QueryRowContext(ctx, `INSERT INTO alert_incidents(`+alertIncidentCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET rule_id = excluded.rule_id, target_name = excluded.target_name, state = excluded.state,
		resolved_at = excluded.resolved_at, notified_at = excluded.notified_at, value = excluded.value, threshold = excluded.threshold,
		silenced = excluded.silenced, detail = excluded.detail, evidence_at = excluded.evidence_at,
		reopened_at = CASE WHEN alert_incidents.acknowledged_at = excluded.acknowledged_at THEN excluded.reopened_at ELSE alert_incidents.reopened_at END,
		reopens = CASE WHEN alert_incidents.acknowledged_at = excluded.acknowledged_at THEN excluded.reopens ELSE alert_incidents.reopens END
		WHERE alert_incidents.org_id = excluded.org_id
		RETURNING acknowledged_at, acknowledged_by, acknowledged_name, ack_evidence_at, reopened_at, reopens`,
		i.ID, s.org, i.RuleID, i.Kind, i.TargetKey, i.TargetName, i.ProjectID, i.ServiceID, i.EnvironmentID, i.NodeID, i.MonitorID,
		i.State, ts(i.StartedAt), ts(i.ResolvedAt), ts(i.NotifiedAt), i.Value, i.Threshold, b2i(i.Silenced), detail,
		ts(i.EvidenceAt), ts(i.Ack.At), i.Ack.By, i.Ack.Name, ts(i.Ack.EvidenceAt), ts(i.Ack.ReopenedAt), i.Ack.Reopens).
		Scan(&acked, &i.Ack.By, &i.Ack.Name, &ackEvidence, &reopened, &i.Ack.Reopens)
	if err != nil {
		return mapErr(err, "alert incident")
	}
	i.Ack.At, i.Ack.EvidenceAt, i.Ack.ReopenedAt = fromTS(acked), fromTS(ackEvidence), fromTS(reopened)
	return nil
}

func (s *orgStore) AcknowledgeAlertIncident(ctx context.Context, id string, ack store.AlertAck) (*store.AlertIncident, bool, error) {
	var out *store.AlertIncident
	changed := false
	err := s.tx(ctx, func(t *orgStore) error {
		i, err := t.AlertIncident(ctx, id)
		if err != nil {
			return err
		}
		out = i
		if i.Ack.InEffect() { // also of an incident that has ended since: a repeated request
			return nil
		}
		if i.State != store.IncidentFiring {
			return fmt.Errorf("alert incident %s has ended: %w", id, core.ErrConflict)
		}
		i.Ack = store.NextAck(i, ack)
		// The evaluator writes outside this transaction. An incident it closed meanwhile is not
		// acknowledged; evidence it stored meanwhile is newer than what was read above, so it
		// reopens the incident in the next round.
		res, err := t.d.q.ExecContext(ctx, `UPDATE alert_incidents SET acknowledged_at = ?, acknowledged_by = ?, acknowledged_name = ?,
			ack_evidence_at = ?, reopened_at = 0 WHERE org_id = ? AND id = ? AND state = 'firing'`,
			ts(i.Ack.At), i.Ack.By, i.Ack.Name, ts(i.Ack.EvidenceAt), t.org, id)
		if err != nil {
			return mapErr(err, "alert incident")
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return fmt.Errorf("alert incident %s has ended: %w", id, core.ErrConflict)
		}
		changed = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, changed, nil
}

// ---------- silences ----------

const alertSilenceCols = `id, org_id, rule_id, project_id, service_id, kind, reason, starts_at, ends_at, created_by, created_at`

func scanAlertSilence(sc scanner) (*store.AlertSilence, error) {
	var sl store.AlertSilence
	var starts, ends, created int64
	if err := sc.Scan(&sl.ID, &sl.OrgID, &sl.RuleID, &sl.ProjectID, &sl.ServiceID, &sl.Kind, &sl.Reason, &starts, &ends, &sl.CreatedBy, &created); err != nil {
		return nil, err
	}
	sl.StartsAt, sl.EndsAt, sl.CreatedAt = fromTS(starts), fromTS(ends), fromTS(created)
	return &sl, nil
}

func (s *orgStore) AlertSilences(ctx context.Context) ([]store.AlertSilence, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+alertSilenceCols+` FROM alert_silences WHERE org_id = ? ORDER BY ends_at DESC, created_at DESC, id`, s.org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.AlertSilence{}
	for rows.Next() {
		sl, err := scanAlertSilence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sl)
	}
	return out, rows.Err()
}

func (s *orgStore) AlertSilence(ctx context.Context, id string) (*store.AlertSilence, error) {
	sl, err := scanAlertSilence(s.d.q.QueryRowContext(ctx, `SELECT `+alertSilenceCols+` FROM alert_silences WHERE org_id = ? AND id = ?`, s.org, id))
	return sl, mapErr(err, "alert silence")
}

func (s *orgStore) CreateAlertSilence(ctx context.Context, sl *store.AlertSilence) error {
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Get(ctx); err != nil {
			return err
		}
		if sl.RuleID != "" {
			if _, err := t.AlertRule(ctx, sl.RuleID); err != nil {
				return err
			}
		}
		if err := t.alertScope(ctx, sl.ProjectID, sl.ServiceID, ""); err != nil {
			return err
		}
		if sl.ID == "" {
			sl.ID = ids.New("sil")
		}
		if sl.CreatedAt.IsZero() {
			sl.CreatedAt = now()
		}
		if sl.StartsAt.IsZero() {
			sl.StartsAt = sl.CreatedAt
		}
		sl.OrgID = t.org
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO alert_silences(`+alertSilenceCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			sl.ID, t.org, sl.RuleID, sl.ProjectID, sl.ServiceID, sl.Kind, sl.Reason, ts(sl.StartsAt), ts(sl.EndsAt), sl.CreatedBy, ts(sl.CreatedAt))
		return mapErr(err, "alert silence")
	})
}

func (s *orgStore) UpdateAlertSilence(ctx context.Context, sl *store.AlertSilence) error {
	res, err := s.d.q.ExecContext(ctx, `UPDATE alert_silences SET reason = ?, starts_at = ?, ends_at = ? WHERE org_id = ? AND id = ?`,
		sl.Reason, ts(sl.StartsAt), ts(sl.EndsAt), s.org, sl.ID)
	return affected(res, err, "alert silence")
}

func (s *orgStore) DeleteAlertSilence(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM alert_silences WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "alert silence")
}

// ---------- uptime monitors ----------

const uptimeCols = `id, org_id, name, url, method, interval_seconds, timeout_seconds, status_min, status_max, keyword,
	failures_before_alert, enabled, service_id, environment_id, status, consecutive_failures, last_checked_at, last_status_code,
	last_latency_ms, last_error, created_by, created_at, updated_at`

func queryMonitors(ctx context.Context, q querier, query string, args ...any) ([]store.UptimeMonitor, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.UptimeMonitor
	for rows.Next() {
		m, err := scanMonitor(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

func scanMonitor(sc scanner) (*store.UptimeMonitor, error) {
	var m store.UptimeMonitor
	var enabled int
	var checked, created, updated int64
	if err := sc.Scan(&m.ID, &m.OrgID, &m.Name, &m.URL, &m.Method, &m.IntervalSeconds, &m.TimeoutSeconds, &m.StatusMin, &m.StatusMax,
		&m.Keyword, &m.FailuresBeforeAlert, &enabled, &m.ServiceID, &m.EnvironmentID, &m.Status, &m.ConsecutiveFailures, &checked,
		&m.LastStatusCode, &m.LastLatencyMS, &m.LastError, &m.CreatedBy, &created, &updated); err != nil {
		return nil, err
	}
	m.Enabled = enabled != 0
	m.LastCheckedAt, m.CreatedAt, m.UpdatedAt = fromTS(checked), fromTS(created), fromTS(updated)
	return &m, nil
}

func (s *orgStore) UptimeMonitors(ctx context.Context) ([]store.UptimeMonitor, error) {
	return queryMonitors(ctx, s.d.q, `SELECT `+uptimeCols+` FROM uptime_monitors WHERE org_id = ? ORDER BY name, id`, s.org)
}

func (s *orgStore) UptimeMonitor(ctx context.Context, id string) (*store.UptimeMonitor, error) {
	m, err := scanMonitor(s.d.q.QueryRowContext(ctx, `SELECT `+uptimeCols+` FROM uptime_monitors WHERE org_id = ? AND id = ?`, s.org, id))
	return m, mapErr(err, "uptime monitor")
}

func (s *orgStore) monitorLink(ctx context.Context, serviceID, envID string) error {
	if serviceID == "" && envID == "" {
		return nil
	}
	if serviceID == "" || envID == "" {
		return fmt.Errorf("a monitor links a service and an environment together: %w", core.ErrInvalid)
	}
	return s.alertScope(ctx, "", serviceID, envID)
}

func (s *orgStore) CreateUptimeMonitor(ctx context.Context, m *store.UptimeMonitor) error {
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.monitorLink(ctx, m.ServiceID, m.EnvironmentID); err != nil {
			return err
		}
		if m.ID == "" {
			m.ID = ids.New("upm")
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = now()
		}
		if m.UpdatedAt.IsZero() {
			m.UpdatedAt = m.CreatedAt
		}
		m.OrgID = t.org
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO uptime_monitors(`+uptimeCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			m.ID, t.org, m.Name, m.URL, m.Method, m.IntervalSeconds, m.TimeoutSeconds, m.StatusMin, m.StatusMax, m.Keyword,
			m.FailuresBeforeAlert, b2i(m.Enabled), m.ServiceID, m.EnvironmentID, "", 0, 0, 0, 0, "", m.CreatedBy, ts(m.CreatedAt), ts(m.UpdatedAt))
		return mapErr(err, "uptime monitor")
	})
}

func (s *orgStore) UpdateUptimeMonitor(ctx context.Context, m *store.UptimeMonitor) error {
	return s.tx(ctx, func(t *orgStore) error {
		if err := t.monitorLink(ctx, m.ServiceID, m.EnvironmentID); err != nil {
			return err
		}
		if m.UpdatedAt.IsZero() {
			m.UpdatedAt = now()
		}
		res, err := t.d.q.ExecContext(ctx, `UPDATE uptime_monitors SET name = ?, url = ?, method = ?, interval_seconds = ?,
			timeout_seconds = ?, status_min = ?, status_max = ?, keyword = ?, failures_before_alert = ?, enabled = ?, service_id = ?,
			environment_id = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
			m.Name, m.URL, m.Method, m.IntervalSeconds, m.TimeoutSeconds, m.StatusMin, m.StatusMax, m.Keyword, m.FailuresBeforeAlert,
			b2i(m.Enabled), m.ServiceID, m.EnvironmentID, ts(m.UpdatedAt), t.org, m.ID)
		return affected(res, err, "uptime monitor")
	})
}

func (s *orgStore) DeleteUptimeMonitor(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM uptime_monitors WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "uptime monitor")
}

func (s *orgStore) RecordUptimeCheck(ctx context.Context, monitorID string, c store.UptimeCheck) error {
	return s.tx(ctx, func(t *orgStore) error {
		m, err := t.UptimeMonitor(ctx, monitorID)
		if err != nil {
			return err
		}
		failures, status := 0, "up"
		if !c.OK {
			failures, status = m.ConsecutiveFailures+1, "degraded"
			if failures >= max(m.FailuresBeforeAlert, 1) {
				status = "down"
			}
		}
		res, err := t.d.q.ExecContext(ctx, `INSERT INTO uptime_checks(org_id, monitor_id, at, ok, status_code, latency_ms, error_class)
			VALUES (?,?,?,?,?,?,?) ON CONFLICT(monitor_id, at) DO NOTHING`,
			t.org, monitorID, ts(c.At), b2i(c.OK), c.StatusCode, c.LatencyMS, c.ErrorClass)
		if err != nil {
			return mapErr(err, "uptime check")
		}
		if n, _ := res.RowsAffected(); n > 0 {
			dayUTC := c.At.UTC().Format("2006-01-02")
			okInc, degInc, lat := 0, 0, 0
			if c.OK {
				okInc = 1
				lat = max(c.LatencyMS, 0)
			} else if status == "degraded" {
				degInc = 1
			}
			if _, err := t.d.q.ExecContext(ctx, `INSERT INTO uptime_daily_rollups(org_id, monitor_id, day_utc, total, ok, degraded, avg_latency_ms)
				VALUES (?,?,?,1,?,?,?)
				ON CONFLICT(org_id, monitor_id, day_utc) DO UPDATE SET
					total = uptime_daily_rollups.total + 1,
					ok = uptime_daily_rollups.ok + excluded.ok,
					degraded = uptime_daily_rollups.degraded + excluded.degraded,
					avg_latency_ms = CASE
						WHEN excluded.ok = 1 THEN ((uptime_daily_rollups.avg_latency_ms * uptime_daily_rollups.ok) + excluded.avg_latency_ms) / (uptime_daily_rollups.ok + 1)
						ELSE uptime_daily_rollups.avg_latency_ms
					END`,
				t.org, monitorID, dayUTC, okInc, degInc, lat); err != nil {
				return mapErr(err, "uptime daily rollup")
			}
			cutoff := c.At.UTC().AddDate(0, 0, -store.UptimeDailyRollupRetentionDays).Format("2006-01-02")
			if _, err := t.d.q.ExecContext(ctx, `DELETE FROM uptime_daily_rollups WHERE org_id = ? AND monitor_id = ? AND day_utc < ?`,
				t.org, monitorID, cutoff); err != nil {
				return mapErr(err, "uptime daily rollup prune")
			}
		}
		_, err = t.d.q.ExecContext(ctx, `UPDATE uptime_monitors SET status = ?, consecutive_failures = ?, last_checked_at = ?,
			last_status_code = ?, last_latency_ms = ?, last_error = ? WHERE org_id = ? AND id = ?`,
			status, failures, ts(c.At), c.StatusCode, c.LatencyMS, c.ErrorClass, t.org, monitorID)
		return err
	})
}

func (s *orgStore) UptimeBuckets(ctx context.Context, monitorID string, since time.Time, bucket time.Duration) ([]store.UptimeBucket, error) {
	if bucket < time.Minute {
		return nil, fmt.Errorf("uptime bucket %s: %w", bucket, core.ErrInvalid)
	}
	if _, err := s.UptimeMonitor(ctx, monitorID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT at / ? * ? AS b, COUNT(*), SUM(ok), COALESCE(AVG(CASE WHEN ok = 1 THEN latency_ms END), 0)
		FROM uptime_checks WHERE org_id = ? AND monitor_id = ? AND at >= ? GROUP BY b ORDER BY b`,
		int64(bucket), int64(bucket), s.org, monitorID, ts(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.UptimeBucket
	for rows.Next() {
		var at int64
		var b store.UptimeBucket
		var avg float64
		if err := rows.Scan(&at, &b.Total, &b.OK, &avg); err != nil {
			return nil, err
		}
		b.At, b.AvgLatencyMS = fromTS(at), int(avg+0.5)
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *orgStore) UptimeChecks(ctx context.Context, monitorID string, limit int) ([]store.UptimeCheck, error) {
	if _, err := s.UptimeMonitor(ctx, monitorID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT at, ok, status_code, latency_ms, error_class FROM uptime_checks
		WHERE org_id = ? AND monitor_id = ? ORDER BY at DESC LIMIT ?`, s.org, monitorID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.UptimeCheck
	for rows.Next() {
		var c store.UptimeCheck
		var at int64
		var ok int
		if err := rows.Scan(&at, &ok, &c.StatusCode, &c.LatencyMS, &c.ErrorClass); err != nil {
			return nil, err
		}
		c.At, c.OK = fromTS(at), ok != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- system ----------

func (s *systemStore) EnabledUptimeMonitors(ctx context.Context) ([]store.UptimeMonitor, error) {
	return queryMonitors(ctx, s.d.q, `SELECT `+uptimeCols+` FROM uptime_monitors WHERE enabled = 1 ORDER BY org_id, id`)
}

func (s *systemStore) PruneAlertData(ctx context.Context, checksBefore, incidentsBefore time.Time) error {
	if err := pruneChunks(ctx, s.d.q,
		`DELETE FROM uptime_checks WHERE (monitor_id, at) IN (SELECT monitor_id, at FROM uptime_checks WHERE at < ? LIMIT ?)`,
		ts(checksBefore), pruneChunk); err != nil {
		return err
	}
	rollupCutoff := checksBefore.Add(store.UptimeCheckRetention).UTC().AddDate(0, 0, -store.UptimeDailyRollupRetentionDays).Format("2006-01-02")
	if err := pruneChunks(ctx, s.d.q,
		`DELETE FROM uptime_daily_rollups WHERE (org_id, monitor_id, day_utc) IN (SELECT org_id, monitor_id, day_utc FROM uptime_daily_rollups WHERE day_utc < ? LIMIT ?)`,
		rollupCutoff, pruneChunk); err != nil {
		return err
	}
	return pruneChunks(ctx, s.d.q,
		`DELETE FROM alert_incidents WHERE id IN (SELECT id FROM alert_incidents WHERE state = 'resolved' AND resolved_at < ? LIMIT ?)`,
		ts(incidentsBefore), pruneChunk)
}
