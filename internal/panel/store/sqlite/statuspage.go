package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *orgStore) UptimeDailyRollups(ctx context.Context, monitorID, sinceDayUTC string) ([]store.UptimeDailyRollup, error) {
	if _, err := s.UptimeMonitor(ctx, monitorID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, monitor_id, day_utc, total, ok, degraded, avg_latency_ms
		FROM uptime_daily_rollups WHERE org_id = ? AND monitor_id = ? AND day_utc >= ? ORDER BY day_utc ASC`,
		s.org, monitorID, sinceDayUTC)
	if err != nil {
		return nil, mapErr(err, "uptime daily rollups")
	}
	defer rows.Close()
	out := []store.UptimeDailyRollup{}
	for rows.Next() {
		var r store.UptimeDailyRollup
		if err := rows.Scan(&r.OrgID, &r.MonitorID, &r.DayUTC, &r.Total, &r.OK, &r.Degraded, &r.AvgLatencyMS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- status pages ----------

const statusPageCols = `id, org_id, slug, title, description, custom_domain, enabled, show_uptime_pct, show_latency, created_at, updated_at`

func scanStatusPage(s scanner) (*store.StatusPage, error) {
	var p store.StatusPage
	var enabled, showPct, showLat int
	var created, updated int64
	if err := s.Scan(&p.ID, &p.OrgID, &p.Slug, &p.Title, &p.Description, &p.CustomDomain,
		&enabled, &showPct, &showLat, &created, &updated); err != nil {
		return nil, err
	}
	p.Enabled, p.ShowUptimePct, p.ShowLatency = enabled != 0, showPct != 0, showLat != 0
	p.CreatedAt, p.UpdatedAt = fromTS(created), fromTS(updated)
	return &p, nil
}

func (s *orgStore) StatusPages(ctx context.Context) ([]store.StatusPage, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+statusPageCols+` FROM status_pages WHERE org_id = ? ORDER BY created_at DESC, id DESC`, s.org)
	if err != nil {
		return nil, mapErr(err, "status pages")
	}
	defer rows.Close()
	out := []store.StatusPage{}
	for rows.Next() {
		p, err := scanStatusPage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (s *orgStore) StatusPage(ctx context.Context, id string) (*store.StatusPage, error) {
	p, err := scanStatusPage(s.d.q.QueryRowContext(ctx, `SELECT `+statusPageCols+` FROM status_pages WHERE org_id = ? AND id = ?`, s.org, id))
	return p, mapErr(err, "status page")
}

func (s *orgStore) CreateStatusPage(ctx context.Context, p *store.StatusPage, max int) error {
	if p.Slug == "" || p.Title == "" {
		return fmt.Errorf("status page: %w", core.ErrInvalid)
	}
	if p.ID == "" {
		p.ID = ids.New("stp")
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now()
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = p.CreatedAt
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.Get(ctx); err != nil {
			return err
		}
		if max > 0 {
			var n int
			if err := x.d.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM status_pages WHERE org_id = ?`, x.org).Scan(&n); err != nil {
				return mapErr(err, "status pages")
			}
			if n >= max {
				return fmt.Errorf("at most %d status pages per organization: %w", max, core.ErrQuotaExceeded)
			}
		}
		p.OrgID = x.org
		p.Slug = strings.ToLower(strings.TrimSpace(p.Slug))
		p.CustomDomain = strings.ToLower(strings.TrimSpace(p.CustomDomain))
		_, err := x.d.q.ExecContext(ctx, `INSERT INTO status_pages(`+statusPageCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			p.ID, x.org, p.Slug, p.Title, p.Description, p.CustomDomain, b2i(p.Enabled), b2i(p.ShowUptimePct), b2i(p.ShowLatency),
			ts(p.CreatedAt), ts(p.UpdatedAt))
		return mapErr(err, "status page")
	})
}

func (s *orgStore) UpdateStatusPage(ctx context.Context, p *store.StatusPage) error {
	if p.Slug == "" || p.Title == "" {
		return fmt.Errorf("status page: %w", core.ErrInvalid)
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now()
	}
	p.Slug = strings.ToLower(strings.TrimSpace(p.Slug))
	p.CustomDomain = strings.ToLower(strings.TrimSpace(p.CustomDomain))
	res, err := s.d.q.ExecContext(ctx, `UPDATE status_pages SET slug = ?, title = ?, description = ?, custom_domain = ?,
		enabled = ?, show_uptime_pct = ?, show_latency = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
		p.Slug, p.Title, p.Description, p.CustomDomain, b2i(p.Enabled), b2i(p.ShowUptimePct), b2i(p.ShowLatency),
		ts(p.UpdatedAt), s.org, p.ID)
	return affected(res, err, "status page")
}

func (s *orgStore) DeleteStatusPage(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM status_pages WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "status page")
}

// ---------- items ----------

const statusItemCols = `id, org_id, page_id, group_name, display_name, monitor_id, sort_order`

func (s *orgStore) StatusPageItems(ctx context.Context, pageID string) ([]store.StatusPageItem, error) {
	if _, err := s.StatusPage(ctx, pageID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+statusItemCols+` FROM status_page_items WHERE org_id = ? AND page_id = ? ORDER BY sort_order ASC, id ASC`, s.org, pageID)
	if err != nil {
		return nil, mapErr(err, "status page items")
	}
	defer rows.Close()
	out := []store.StatusPageItem{}
	for rows.Next() {
		var it store.StatusPageItem
		if err := rows.Scan(&it.ID, &it.OrgID, &it.PageID, &it.GroupName, &it.DisplayName, &it.MonitorID, &it.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *orgStore) ReplaceStatusPageItems(ctx context.Context, pageID string, items []store.StatusPageItem) error {
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.StatusPage(ctx, pageID); err != nil {
			return err
		}
		for i := range items {
			if _, err := x.UptimeMonitor(ctx, items[i].MonitorID); err != nil {
				return err
			}
			if items[i].DisplayName == "" {
				return fmt.Errorf("status page item display_name: %w", core.ErrInvalid)
			}
		}
		existing := map[string]bool{}
		rows, err := x.d.q.QueryContext(ctx, `SELECT id FROM status_page_items WHERE org_id = ? AND page_id = ?`, x.org, pageID)
		if err != nil {
			return mapErr(err, "status page items")
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			existing[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if _, err := x.d.q.ExecContext(ctx, `DELETE FROM status_page_items WHERE org_id = ? AND page_id = ?`, x.org, pageID); err != nil {
			return mapErr(err, "status page items")
		}
		used := map[string]bool{}
		for i := range items {
			it := &items[i]
			if it.ID == "" || !existing[it.ID] || used[it.ID] {
				it.ID = ids.New("spi")
			}
			used[it.ID] = true
			it.OrgID = x.org
			it.PageID = pageID
			if _, err := x.d.q.ExecContext(ctx, `INSERT INTO status_page_items(`+statusItemCols+`) VALUES (?,?,?,?,?,?,?)`,
				it.ID, x.org, pageID, it.GroupName, it.DisplayName, it.MonitorID, it.SortOrder); err != nil {
				return mapErr(err, "status page item")
			}
		}
		return nil
	})
}

// ---------- incidents ----------

const statusIncidentCols = `id, org_id, page_id, title, status, impact, affected_item_ids_json, created_by, created_at, updated_at, resolved_at`

func scanStatusIncident(s scanner) (*store.StatusIncident, error) {
	var inc store.StatusIncident
	var affJSON string
	var created, updated, resolved int64
	if err := s.Scan(&inc.ID, &inc.OrgID, &inc.PageID, &inc.Title, &inc.Status, &inc.Impact, &affJSON,
		&inc.CreatedBy, &created, &updated, &resolved); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(affJSON), &inc.AffectedItemIDs); err != nil {
		return nil, err
	}
	if inc.AffectedItemIDs == nil {
		inc.AffectedItemIDs = []string{}
	}
	inc.CreatedAt, inc.UpdatedAt, inc.ResolvedAt = fromTS(created), fromTS(updated), fromTS(resolved)
	return &inc, nil
}

func (s *orgStore) StatusIncidents(ctx context.Context, pageID string, limit int) ([]store.StatusIncident, error) {
	if _, err := s.StatusPage(ctx, pageID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+statusIncidentCols+` FROM status_incidents WHERE org_id = ? AND page_id = ?
		ORDER BY CASE WHEN status != 'resolved' THEN 0 ELSE 1 END, created_at DESC, id DESC LIMIT ?`, s.org, pageID, limit)
	if err != nil {
		return nil, mapErr(err, "status incidents")
	}
	defer rows.Close()
	out := []store.StatusIncident{}
	for rows.Next() {
		inc, err := scanStatusIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *inc)
	}
	return out, rows.Err()
}

func (s *orgStore) StatusIncident(ctx context.Context, id string) (*store.StatusIncident, error) {
	inc, err := scanStatusIncident(s.d.q.QueryRowContext(ctx, `SELECT `+statusIncidentCols+` FROM status_incidents WHERE org_id = ? AND id = ?`, s.org, id))
	return inc, mapErr(err, "status incident")
}

func (s *orgStore) CreateStatusIncident(ctx context.Context, inc *store.StatusIncident, initial *store.StatusIncidentUpdate) error {
	if inc.Title == "" {
		return fmt.Errorf("status incident: %w", core.ErrInvalid)
	}
	if inc.ID == "" {
		inc.ID = ids.New("sti")
	}
	if inc.CreatedAt.IsZero() {
		inc.CreatedAt = now()
	}
	if inc.UpdatedAt.IsZero() {
		inc.UpdatedAt = inc.CreatedAt
	}
	aff := inc.AffectedItemIDs
	if aff == nil {
		aff = []string{}
	}
	affJSON, err := json.Marshal(aff)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.StatusPage(ctx, inc.PageID); err != nil {
			return err
		}
		inc.OrgID = x.org
		if _, err := x.d.q.ExecContext(ctx, `INSERT INTO status_incidents(`+statusIncidentCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			inc.ID, x.org, inc.PageID, inc.Title, inc.Status, inc.Impact, string(affJSON), inc.CreatedBy,
			ts(inc.CreatedAt), ts(inc.UpdatedAt), ts(inc.ResolvedAt)); err != nil {
			return mapErr(err, "status incident")
		}
		if initial != nil {
			if initial.ID == "" {
				initial.ID = ids.New("siu")
			}
			if initial.CreatedAt.IsZero() {
				initial.CreatedAt = inc.CreatedAt
			}
			initial.OrgID = x.org
			initial.IncidentID = inc.ID
			if _, err := x.d.q.ExecContext(ctx, `INSERT INTO status_incident_updates(id, org_id, incident_id, status, message, created_by, created_at)
				VALUES (?,?,?,?,?,?,?)`,
				initial.ID, x.org, inc.ID, initial.Status, initial.Message, initial.CreatedBy, ts(initial.CreatedAt)); err != nil {
				return mapErr(err, "status incident update")
			}
		}
		return nil
	})
}

func (s *orgStore) UpdateStatusIncident(ctx context.Context, inc *store.StatusIncident) error {
	if inc.Title == "" {
		return fmt.Errorf("status incident: %w", core.ErrInvalid)
	}
	if inc.UpdatedAt.IsZero() {
		inc.UpdatedAt = now()
	}
	aff := inc.AffectedItemIDs
	if aff == nil {
		aff = []string{}
	}
	affJSON, err := json.Marshal(aff)
	if err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `UPDATE status_incidents SET title = ?, status = ?, impact = ?, affected_item_ids_json = ?,
		updated_at = ?, resolved_at = ? WHERE org_id = ? AND id = ?`,
		inc.Title, inc.Status, inc.Impact, string(affJSON), ts(inc.UpdatedAt), ts(inc.ResolvedAt), s.org, inc.ID)
	return affected(res, err, "status incident")
}

func (s *orgStore) DeleteStatusIncident(ctx context.Context, id string) error {
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM status_incidents WHERE org_id = ? AND id = ?`, s.org, id)
	return affected(res, err, "status incident")
}

func (s *orgStore) StatusIncidentUpdates(ctx context.Context, incidentID string) ([]store.StatusIncidentUpdate, error) {
	if _, err := s.StatusIncident(ctx, incidentID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT id, org_id, incident_id, status, message, created_by, created_at
		FROM status_incident_updates WHERE org_id = ? AND incident_id = ? ORDER BY created_at ASC, id ASC`, s.org, incidentID)
	if err != nil {
		return nil, mapErr(err, "status incident updates")
	}
	defer rows.Close()
	out := []store.StatusIncidentUpdate{}
	for rows.Next() {
		var u store.StatusIncidentUpdate
		var created int64
		if err := rows.Scan(&u.ID, &u.OrgID, &u.IncidentID, &u.Status, &u.Message, &u.CreatedBy, &created); err != nil {
			return nil, err
		}
		u.CreatedAt = fromTS(created)
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *orgStore) AddStatusIncidentUpdate(ctx context.Context, u *store.StatusIncidentUpdate, newStatus string, resolvedAt time.Time) error {
	if u.Message == "" || newStatus == "" {
		return fmt.Errorf("status incident update: %w", core.ErrInvalid)
	}
	if u.ID == "" {
		u.ID = ids.New("siu")
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now()
	}
	return s.tx(ctx, func(x *orgStore) error {
		if _, err := x.StatusIncident(ctx, u.IncidentID); err != nil {
			return err
		}
		u.OrgID = x.org
		u.Status = newStatus
		if _, err := x.d.q.ExecContext(ctx, `INSERT INTO status_incident_updates(id, org_id, incident_id, status, message, created_by, created_at)
			VALUES (?,?,?,?,?,?,?)`,
			u.ID, x.org, u.IncidentID, u.Status, u.Message, u.CreatedBy, ts(u.CreatedAt)); err != nil {
			return mapErr(err, "status incident update")
		}
		res, err := x.d.q.ExecContext(ctx, `UPDATE status_incidents SET status = ?, updated_at = ?, resolved_at = ? WHERE org_id = ? AND id = ?`,
			newStatus, ts(u.CreatedAt), ts(resolvedAt), x.org, u.IncidentID)
		return affected(res, err, "status incident")
	})
}

// ---------- system ----------

func (s *systemStore) StatusPageBySlug(ctx context.Context, slug string) (*store.StatusPage, error) {
	p, err := scanStatusPage(s.d.q.QueryRowContext(ctx, `SELECT `+statusPageCols+` FROM status_pages WHERE slug = ?`, strings.ToLower(strings.TrimSpace(slug))))
	return p, mapErr(err, "status page")
}

func (s *systemStore) StatusPageByCustomDomain(ctx context.Context, domain string) (*store.StatusPage, error) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if d == "" {
		return nil, fmt.Errorf("status page: %w", core.ErrNotFound)
	}
	p, err := scanStatusPage(s.d.q.QueryRowContext(ctx, `SELECT `+statusPageCols+` FROM status_pages WHERE custom_domain = ? AND enabled = 1`, d))
	return p, mapErr(err, "status page")
}

func (s *systemStore) StatusPageCustomDomainExists(ctx context.Context, domain string) (bool, error) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if d == "" {
		return false, nil
	}
	var one int
	err := s.d.q.QueryRowContext(ctx, `SELECT 1 FROM status_pages WHERE custom_domain = ? LIMIT 1`, d).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, mapErr(err, "status page custom domain")
	}
	return true, nil
}

func (s *systemStore) StatusPageCustomDomains(ctx context.Context) ([]string, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT custom_domain FROM status_pages WHERE enabled = 1 AND custom_domain <> '' ORDER BY custom_domain ASC`)
	if err != nil {
		return nil, mapErr(err, "status page custom domains")
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *systemStore) StatusPageCustomDomainOwners(ctx context.Context) ([]store.StatusPageDomainOwner, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT org_id, custom_domain FROM status_pages WHERE enabled = 1 AND custom_domain <> '' ORDER BY custom_domain ASC`)
	if err != nil {
		return nil, mapErr(err, "status page custom domain owners")
	}
	defer rows.Close()
	out := []store.StatusPageDomainOwner{}
	for rows.Next() {
		var o store.StatusPageDomainOwner
		if err := rows.Scan(&o.OrgID, &o.CustomDomain); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
