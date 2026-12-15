package sqlite

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *orgStore) httpMetricScope(ctx context.Context, serviceID, envID string) error {
	var svcProj, envProj string
	if err := s.d.q.QueryRowContext(ctx, `SELECT project_id FROM services WHERE org_id = ? AND id = ?`, s.org, serviceID).Scan(&svcProj); err != nil {
		return mapErr(err, "service")
	}
	if err := s.d.q.QueryRowContext(ctx, `SELECT project_id FROM environments WHERE org_id = ? AND id = ?`, s.org, envID).Scan(&envProj); err != nil {
		return mapErr(err, "environment")
	}
	if svcProj != envProj {
		return core.ErrNotFound
	}
	return nil
}

func (s *orgStore) PutHTTPMetrics(ctx context.Context, points []store.HTTPMetric) error {
	if len(points) == 0 {
		return nil
	}
	return s.tx(ctx, func(os *orgStore) error {
		stmt, err := os.d.q.PrepareContext(ctx, `INSERT INTO http_metrics(org_id,service_id,environment_id,node_id,router,at,last_sample,seconds,statuses)
			VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT(org_id,service_id,environment_id,at,node_id,router)
			DO UPDATE SET last_sample=excluded.last_sample,seconds=excluded.seconds,statuses=excluded.statuses`)
		if err != nil {
			return mapErr(err, "HTTP metrics")
		}
		defer stmt.Close()
		checked := map[[2]string]bool{}
		for _, p := range points {
			key := [2]string{p.ServiceID, p.EnvironmentID}
			if !checked[key] {
				if err := os.httpMetricScope(ctx, key[0], key[1]); err != nil {
					return err
				}
				checked[key] = true
			}
			if p.Seconds <= 0 || p.Seconds > 120 || math.IsNaN(p.Seconds) || math.IsInf(p.Seconds, 0) || len(p.Statuses) > 500 {
				return core.ErrInvalid
			}
			for code, count := range p.Statuses {
				if code < 100 || code > 599 || count < 0 {
					return core.ErrInvalid
				}
			}
			b, err := json.Marshal(p.Statuses)
			if err != nil {
				return err
			}
			_, err = stmt.ExecContext(ctx, os.org, p.ServiceID, p.EnvironmentID, p.NodeID, p.Router, ts(p.At), ts(p.LastSample), p.Seconds, string(b))
			if err != nil {
				return mapErr(err, "HTTP metrics")
			}
		}
		return nil
	})
}

func (s *orgStore) HTTPMetrics(ctx context.Context, serviceID, envID string, since time.Time, resolution time.Duration) ([]store.HTTPMetric, error) {
	if err := s.httpMetricScope(ctx, serviceID, envID); err != nil {
		return nil, err
	}
	if resolution != time.Minute && resolution != 5*time.Minute && resolution != 15*time.Minute {
		return nil, core.ErrInvalid
	}
	// SQL groups before rows cross into Go. A seven-day response contains at most 673 buckets.
	rows, err := s.d.q.QueryContext(ctx, httpMetricsQuery(s.d.pg), int64(resolution), int64(resolution), s.org, serviceID, envID, ts(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.HTTPMetric
	for rows.Next() {
		var at, last, count int64
		var code int
		var qps float64
		if err := rows.Scan(&at, &last, &code, &count, &qps); err != nil {
			return nil, err
		}
		if len(out) == 0 || !out[len(out)-1].At.Equal(fromTS(at)) {
			out = append(out, store.HTTPMetric{At: fromTS(at), Statuses: map[int]int64{}})
		}
		p := &out[len(out)-1]
		p.Statuses[code] = count
		p.QPS += qps
		if fromTS(last).After(p.LastSample) {
			p.LastSample = fromTS(last)
		}
	}
	return out, rows.Err()
}
