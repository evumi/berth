package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (s *systemStore) PruneBrowserCheckCounts(ctx context.Context, before time.Time) error {
	return s.pruneInChunks(ctx, `DELETE FROM browser_check_hourly WHERE (org_id, environment_id, hour_unix, kind) IN
		(SELECT org_id, environment_id, hour_unix, kind FROM browser_check_hourly WHERE hour_unix < ? LIMIT ?)`,
		before.UTC().Unix())
}

func (s *orgStore) AddBrowserCheckCounts(ctx context.Context, counts []core.BrowserCheckCount) error {
	for _, c := range counts {
		if c.EnvironmentID == "" || c.Hour.IsZero() || c.Count <= 0 || !slices.Contains(core.CheckKinds(), c.Kind) {
			return fmt.Errorf("browser check count: %w", core.ErrInvalid)
		}
	}
	if len(counts) == 0 {
		return nil
	}
	return s.tx(ctx, func(t *orgStore) error {
		// Selecting from the org's environments is what keeps a count out of another org's.
		stmt, err := t.d.q.PrepareContext(ctx, `INSERT INTO browser_check_hourly(org_id, environment_id, hour_unix, kind, count)
			SELECT e.org_id, e.id, ?, ?, ? FROM environments e WHERE e.org_id = ? AND e.id = ?
			ON CONFLICT(org_id, environment_id, hour_unix, kind) DO UPDATE SET count = browser_check_hourly.count + excluded.count`)
		if err != nil {
			return mapErr(err, "browser check count")
		}
		defer stmt.Close()
		for _, c := range counts {
			res, err := stmt.ExecContext(ctx, c.Hour.UTC().Truncate(time.Hour).Unix(), c.Kind, c.Count, t.org, c.EnvironmentID)
			if err := affected(res, err, "environment"); err != nil {
				return err
			}
		}
		return nil
	})
}

// browserCheckScope selects the rows of a project's production environment, or of its others.
func browserCheckScope(kind core.EnvKind) string {
	op := "<>"
	if kind == core.EnvProduction {
		op = "="
	}
	return ` FROM browser_check_hourly b JOIN environments e ON e.id = b.environment_id AND e.org_id = b.org_id
		WHERE b.org_id = ? AND e.project_id = ? AND e.kind ` + op + ` ?`
}

func (s *orgStore) BrowserCheckCounts(ctx context.Context, projectID string, kind core.EnvKind, from, to time.Time) ([]core.BrowserCheckCount, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT b.hour_unix, b.kind, CAST(SUM(b.count) AS BIGINT)`+browserCheckScope(kind)+`
		AND b.hour_unix >= ? AND b.hour_unix < ? GROUP BY b.hour_unix, b.kind ORDER BY b.hour_unix, b.kind`,
		s.org, projectID, string(core.EnvProduction), from.UTC().Unix(), to.UTC().Unix())
	if err != nil {
		return nil, mapErr(err, "browser check counts")
	}
	defer rows.Close()
	var out []core.BrowserCheckCount
	for rows.Next() {
		c := core.BrowserCheckCount{OrgID: s.org}
		var hour int64
		if err := rows.Scan(&hour, &c.Kind, &c.Count); err != nil {
			return nil, mapErr(err, "browser check counts")
		}
		c.Hour = time.Unix(hour, 0).UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *orgStore) BrowserCheckSince(ctx context.Context, projectID string, kind core.EnvKind) (time.Time, error) {
	if _, err := s.Project(ctx, projectID); err != nil {
		return time.Time{}, err
	}
	var hour sql.NullInt64
	if err := s.d.q.QueryRowContext(ctx, `SELECT MIN(b.hour_unix)`+browserCheckScope(kind),
		s.org, projectID, string(core.EnvProduction)).Scan(&hour); err != nil {
		return time.Time{}, mapErr(err, "browser check counts")
	}
	if !hour.Valid {
		return time.Time{}, nil
	}
	return time.Unix(hour.Int64, 0).UTC(), nil
}
