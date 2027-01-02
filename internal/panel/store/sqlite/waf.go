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
	if len(events) == 0 {
		return nil
	}
	return s.tx(ctx, func(t *orgStore) error {
		svcProj := make(map[string]string, 4)
		envProj := make(map[string]string, 4)
		encoded := make([][]byte, len(events))
		for i, e := range events {
			if e.OrgID != t.org {
				return core.ErrNotFound
			}
			sp, ok := svcProj[e.ServiceID]
			if !ok {
				if err := t.d.q.QueryRowContext(ctx, `SELECT project_id FROM services WHERE org_id = ? AND id = ?`, t.org, e.ServiceID).Scan(&sp); err != nil {
					return mapErr(err, "service")
				}
				svcProj[e.ServiceID] = sp
			}
			ep, ok := envProj[e.EnvironmentID]
			if !ok {
				if err := t.d.q.QueryRowContext(ctx, `SELECT project_id FROM environments WHERE org_id = ? AND id = ?`, t.org, e.EnvironmentID).Scan(&ep); err != nil {
					return mapErr(err, "environment")
				}
				envProj[e.EnvironmentID] = ep
			}
			if sp != e.ProjectID || ep != e.ProjectID {
				return core.ErrNotFound
			}
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if len(b) > 8192 {
				return core.ErrInvalid
			}
			encoded[i] = b
		}
		const batchSize = 50
		var fullStmt *sqlStmt
		if len(events) >= batchSize {
			var err error
			fullStmt, err = t.d.q.PrepareContext(ctx, wafInsertQuery(batchSize))
			if err != nil {
				return mapErr(err, "WAF event")
			}
			defer fullStmt.Close()
		}
		args := make([]any, 0, min(len(events), batchSize)*9)
		for off := 0; off < len(events); off += batchSize {
			end := min(off+batchSize, len(events))
			n := end - off
			args = args[:0]
			for i := off; i < end; i++ {
				e := events[i]
				args = append(args, e.ID, t.org, e.ProjectID, e.EnvironmentID, e.ServiceID, ts(e.At), e.Action, e.RequestID, encoded[i])
			}
			var err error
			if n == batchSize {
				_, err = fullStmt.ExecContext(ctx, args...)
			} else {
				_, err = t.d.q.ExecContext(ctx, wafInsertQuery(n), args...)
			}
			if err != nil {
				return mapErr(err, "WAF event")
			}
		}
		return nil
	})
}

func wafInsertQuery(n int) string {
	const tuple = "(?,?,?,?,?,?,?,?,?)"
	var b strings.Builder
	b.Grow(110 + n*(len(tuple)+1))
	b.WriteString(`INSERT OR IGNORE INTO waf_events(id,org_id,project_id,environment_id,service_id,at,action,request_id,event) VALUES`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(tuple)
	}
	return b.String()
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
	if err := pruneChunks(ctx, s.d.q,
		`DELETE FROM waf_events WHERE org_id = ? AND id IN (SELECT id FROM waf_events WHERE org_id = ? AND at < ? LIMIT ?)`,
		s.org, s.org, ts(before), pruneChunk); err != nil {
		return err
	}
	var cutoffID string
	err := s.d.q.QueryRowContext(ctx, `SELECT id FROM waf_events WHERE org_id = ? ORDER BY id DESC LIMIT 1 OFFSET 99999`, s.org).Scan(&cutoffID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return pruneChunks(ctx, s.d.q,
		`DELETE FROM waf_events WHERE org_id = ? AND id IN (SELECT id FROM waf_events WHERE org_id = ? AND id < ? LIMIT ?)`,
		s.org, s.org, cutoffID, pruneChunk)
}

// wafStatsQuery counts events and the requests they merged (one event stands for at least one).
func wafStatsQuery(pg bool) string {
	n := `max(coalesce(json_extract(CAST(event AS TEXT),'$.count'),1),1)`
	if pg {
		n = `greatest(coalesce((convert_from(event,'UTF8')::jsonb->>'count')::bigint,1),1)`
	}
	return `SELECT count(*),coalesce(sum(CASE WHEN action='block' THEN 1 ELSE 0 END),0),coalesce(sum(CASE WHEN action='log' THEN 1 ELSE 0 END),0),
		CAST(coalesce(sum(CASE WHEN action='block' THEN ` + n + ` ELSE 0 END),0) AS BIGINT),CAST(coalesce(sum(CASE WHEN action='log' THEN ` + n + ` ELSE 0 END),0) AS BIGINT)
		FROM waf_events WHERE org_id = ? AND project_id = ?`
}

func (s *orgStore) WAFStats(ctx context.Context, project string) (core.WAFStats, error) {
	var v core.WAFStats
	if _, err := s.Project(ctx, project); err != nil {
		return v, err
	}
	err := s.d.q.QueryRowContext(ctx, wafStatsQuery(s.d.pg), s.org, project).Scan(&v.Total, &v.Blocked, &v.Logged, &v.BlockedRequests, &v.LoggedRequests)
	return v, err
}
