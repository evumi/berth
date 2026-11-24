package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (s *orgStore) WAFSettings(ctx context.Context, project string) (*core.WAFSettings, error) {
	if _, err := s.Project(ctx, project); err != nil {
		return nil, err
	}
	out := core.DefaultWAFSettings()
	var b []byte
	err := s.d.q.QueryRowContext(ctx, `SELECT settings FROM project_waf WHERE org_id = ? AND project_id = ?`, s.org, project).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return &out, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &out)
	// Settings stored before custom rules have no rules and no next code.
	if out.Rules == nil {
		out.Rules = []core.WAFRule{}
	}
	if out.NextRuleCode == 0 {
		out.NextRuleCode = core.WAFRuleCodeMin
	}
	return &out, err
}

func (s *orgStore) UpdateWAFSettings(ctx context.Context, project string, fn func(*core.WAFSettings) error) (*core.WAFSettings, error) {
	var out *core.WAFSettings
	err := s.tx(ctx, func(t *orgStore) error {
		cur, err := t.WAFSettings(ctx, project)
		if err != nil {
			return err
		}
		if err = fn(cur); err != nil {
			return err
		}
		if err = t.PutWAFSettings(ctx, project, *cur); err != nil {
			return err
		}
		out = cur
		return nil
	})
	return out, err
}
func (s *orgStore) PutWAFSettings(ctx context.Context, project string, v core.WAFSettings) error {
	if err := v.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(t *orgStore) error {
		if _, err := t.Project(ctx, project); err != nil {
			return err
		}
		_, err := t.d.q.ExecContext(ctx, `INSERT INTO project_waf(project_id,org_id,settings) VALUES(?,?,?) ON CONFLICT(project_id) DO UPDATE SET settings=excluded.settings WHERE project_waf.org_id=excluded.org_id`, project, t.org, b)
		return mapErr(err, "WAF settings")
	})
}
func (s *orgStore) AddWAFEvents(ctx context.Context, events []core.WAFEvent) error {
	// Matches the agent's per-heartbeat drain batch (wafplugin.eventDrainBatch): ingestEvents
	// can hand a single org every event in one batch when that org owns all of them.
	if len(events) > 700 {
		return core.ErrInvalid
	}
	return s.tx(ctx, func(t *orgStore) error {
		for _, e := range events {
			if e.OrgID != t.org {
				return core.ErrNotFound
			}
			svc, err := t.Service(ctx, e.ServiceID)
			if err != nil {
				return err
			}
			env, err := t.Environment(ctx, e.EnvironmentID)
			if err != nil {
				return err
			}
			if svc.ProjectID != e.ProjectID || env.ProjectID != e.ProjectID {
				return core.ErrNotFound
			}
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if len(b) > 8192 {
				return core.ErrInvalid
			}
			_, err = t.d.q.ExecContext(ctx, `INSERT OR IGNORE INTO waf_events(id,org_id,project_id,environment_id,service_id,at,action,request_id,event) VALUES(?,?,?,?,?,?,?,?,?)`, e.ID, t.org, e.ProjectID, e.EnvironmentID, e.ServiceID, ts(e.At), e.Action, e.RequestID, b)
			if err != nil {
				return mapErr(err, "WAF event")
			}
		}
		return nil
	})
}
func (s *orgStore) WAFEvents(ctx context.Context, f core.WAFEventFilter) ([]core.WAFEvent, error) {
	if _, err := s.Project(ctx, f.ProjectID); err != nil {
		return nil, err
	}
	if f.EnvironmentID != "" {
		e, err := s.Environment(ctx, f.EnvironmentID)
		if err != nil {
			return nil, err
		}
		if e.ProjectID != f.ProjectID {
			return nil, core.ErrNotFound
		}
	}
	if f.ServiceID != "" {
		v, err := s.Service(ctx, f.ServiceID)
		if err != nil {
			return nil, err
		}
		if v.ProjectID != f.ProjectID {
			return nil, core.ErrNotFound
		}
	}
	var q strings.Builder
	q.WriteString(`SELECT event FROM waf_events WHERE org_id = ? AND project_id = ?`)
	args := []any{s.org, f.ProjectID}
	for _, v := range []struct{ column, value string }{{"environment_id", f.EnvironmentID}, {"service_id", f.ServiceID}, {"action", f.Action}, {"request_id", f.RequestID}} {
		if v.value != "" {
			q.WriteString(" AND " + v.column + " = ?")
			args = append(args, v.value)
		}
	}
	if f.Before != "" {
		q.WriteString(" AND id < ?")
		args = append(args, f.Before)
	}
	if f.RuleID > 0 {
		q.WriteString(wafRuleMatch(s.d.pg))
		args = append(args, f.RuleID)
	}
	q.WriteString(" ORDER BY id DESC LIMIT ?")
	args = append(args, min(max(f.Limit, 1), 200))
	rows, err := s.d.q.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.WAFEvent{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		var e core.WAFEvent
		if err := json.Unmarshal(b, &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
func (s *orgStore) PruneWAFEvents(ctx context.Context, before time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM waf_events WHERE org_id = ? AND (at < ? OR id IN (SELECT id FROM waf_events WHERE org_id = ? ORDER BY id DESC LIMIT -1 OFFSET 100000))`, s.org, ts(before), s.org)
	return err
}

func (s *orgStore) WAFStats(ctx context.Context, project string) (core.WAFStats, error) {
	var v core.WAFStats
	if _, err := s.Project(ctx, project); err != nil {
		return v, err
	}
	err := s.d.q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE WHEN action='block' THEN 1 ELSE 0 END),0),coalesce(sum(CASE WHEN action='log' THEN 1 ELSE 0 END),0) FROM waf_events WHERE org_id = ? AND project_id = ?`, s.org, project).Scan(&v.Total, &v.Blocked, &v.Logged)
	return v, err
}
