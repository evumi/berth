package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
)

func (s *systemStore) PruneEdgeTraffic(ctx context.Context, before time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM edge_traffic_hourly WHERE hour_unix < ?`, before.UTC().Unix())
	return mapErr(err, "prune edge traffic")
}

func (s *orgStore) MergeEdgeTraffic(ctx context.Context, buckets []core.EdgeTrafficBucket) error {
	if len(buckets) == 0 {
		return nil
	}
	return s.tx(ctx, func(os *orgStore) error {
		t := os.d
		selStmt, err := t.q.PrepareContext(ctx, `SELECT `+edgeTrafficSelectCols+`
	FROM edge_traffic_hourly
	WHERE org_id=? AND service_id=? AND environment_id=? AND hour_unix=?`)
		if err != nil {
			return mapErr(err, "edge traffic")
		}
		defer selStmt.Close()
		upsertStmt, err := t.q.PrepareContext(ctx, `INSERT INTO edge_traffic_hourly(
				org_id,service_id,environment_id,hour_unix,
				requests,pages,errors,bytes,
				status_2xx,status_3xx,status_4xx,status_5xx,
				api_requests,bot_requests,monitor_requests,prefetch_requests,
				asset_requests,asset_bytes,probe_requests,
				visitor_hll,
				top_pages_json,top_pages_other,
				broken_links_json,broken_links_other,
				top_referrers_json,top_referrers_other,
				status_codes_json,status_codes_other,
				top_probes_json,top_probes_other,
				top_assets_json,top_assets_other_requests,top_assets_other_bytes,
				ingress_nodes_json
			) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(org_id,service_id,environment_id,hour_unix) DO UPDATE SET
				requests=excluded.requests,
				pages=excluded.pages,
				errors=excluded.errors,
				bytes=excluded.bytes,
				status_2xx=excluded.status_2xx,
				status_3xx=excluded.status_3xx,
				status_4xx=excluded.status_4xx,
				status_5xx=excluded.status_5xx,
				api_requests=excluded.api_requests,
				bot_requests=excluded.bot_requests,
				monitor_requests=excluded.monitor_requests,
				prefetch_requests=excluded.prefetch_requests,
				asset_requests=excluded.asset_requests,
				asset_bytes=excluded.asset_bytes,
				probe_requests=excluded.probe_requests,
				visitor_hll=excluded.visitor_hll,
				top_pages_json=excluded.top_pages_json,
				top_pages_other=excluded.top_pages_other,
				broken_links_json=excluded.broken_links_json,
				broken_links_other=excluded.broken_links_other,
				top_referrers_json=excluded.top_referrers_json,
				top_referrers_other=excluded.top_referrers_other,
				status_codes_json=excluded.status_codes_json,
				status_codes_other=excluded.status_codes_other,
				top_probes_json=excluded.top_probes_json,
				top_probes_other=excluded.top_probes_other,
				top_assets_json=excluded.top_assets_json,
				top_assets_other_requests=excluded.top_assets_other_requests,
				top_assets_other_bytes=excluded.top_assets_other_bytes,
				ingress_nodes_json=excluded.ingress_nodes_json`)
		if err != nil {
			return mapErr(err, "edge traffic")
		}
		defer upsertStmt.Close()
		checked := map[[2]string]bool{}
		for _, delta := range buckets {
			if delta.ServiceID == "" || delta.EnvironmentID == "" || delta.Hour.IsZero() {
				return core.ErrInvalid
			}
			key := [2]string{delta.ServiceID, delta.EnvironmentID}
			if !checked[key] {
				if err := os.httpMetricScope(ctx, key[0], key[1]); err != nil {
					return err
				}
				checked[key] = true
			}
			hourUnix := delta.Hour.UTC().Truncate(time.Hour).Unix()
			existing, found, err := loadEdgeTrafficRowStmt(ctx, selStmt, s.org, delta.ServiceID, delta.EnvironmentID, hourUnix)
			if err != nil {
				return err
			}
			delta.OrgID = s.org
			delta.Hour = time.Unix(hourUnix, 0).UTC()
			var merged core.EdgeTrafficBucket
			if found {
				merged = core.MergeEdgeTrafficBucket(existing, delta)
			} else {
				merged = core.MergeEdgeTrafficBucket(core.EdgeTrafficBucket{
					OrgID:         s.org,
					ServiceID:     delta.ServiceID,
					EnvironmentID: delta.EnvironmentID,
					Hour:          delta.Hour,
				}, delta)
			}
			hll := merged.VisitorHLL
			if hll == nil {
				hll = []byte{}
			}
			pagesJSON := mustJSONArray(merged.TopPages)
			brokenJSON := mustJSONArray(merged.BrokenLinks)
			refsJSON := mustJSONArray(merged.TopReferrers)
			codesJSON := mustJSONArray(merged.StatusCodes)
			probesJSON := mustJSONArray(merged.TopProbes)
			assetsJSON := mustJSONArray(merged.TopAssets)
			nodesJSON := mustJSONArray(merged.IngressNodes)

			_, err = upsertStmt.ExecContext(ctx,
				s.org, merged.ServiceID, merged.EnvironmentID, hourUnix,
				merged.Requests, merged.Pages, merged.Errors, merged.Bytes,
				merged.Status2xx, merged.Status3xx, merged.Status4xx, merged.Status5xx,
				merged.APIRequests, merged.BotRequests, merged.MonitorRequests, merged.PrefetchRequests,
				merged.AssetRequests, merged.AssetBytes, merged.ProbeRequests,
				hll,
				pagesJSON, merged.TopPagesOther,
				brokenJSON, merged.BrokenLinksOther,
				refsJSON, merged.TopReferrersOther,
				codesJSON, merged.StatusCodesOther,
				probesJSON, merged.TopProbesOther,
				assetsJSON, merged.TopAssetsOtherRequests, merged.TopAssetsOtherBytes,
				nodesJSON,
			)
			if err != nil {
				return mapErr(err, "edge traffic")
			}
		}
		return nil
	})
}

const edgeTrafficSelectCols = `hour_unix,requests,pages,errors,bytes,
	status_2xx,status_3xx,status_4xx,status_5xx,
	api_requests,bot_requests,monitor_requests,prefetch_requests,
	asset_requests,asset_bytes,probe_requests,
	visitor_hll,
	top_pages_json,top_pages_other,
	broken_links_json,broken_links_other,
	top_referrers_json,top_referrers_other,
	status_codes_json,status_codes_other,
	top_probes_json,top_probes_other,
	top_assets_json,top_assets_other_requests,top_assets_other_bytes,
	ingress_nodes_json`

func loadEdgeTrafficRowStmt(ctx context.Context, stmt *sqlStmt, orgID, serviceID, envID string, hourUnix int64) (core.EdgeTrafficBucket, bool, error) {
	row := stmt.QueryRowContext(ctx, orgID, serviceID, envID, hourUnix)
	b, err := scanEdgeTrafficBucket(row, orgID, serviceID, envID)
	if errors.Is(err, sql.ErrNoRows) {
		return core.EdgeTrafficBucket{}, false, nil
	}
	if err != nil {
		return core.EdgeTrafficBucket{}, false, err
	}
	return b, true, nil
}

func (s *orgStore) EdgeTraffic(ctx context.Context, serviceID, environmentID string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	if err := s.httpMetricScope(ctx, serviceID, environmentID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT `+edgeTrafficSelectCols+`
	FROM edge_traffic_hourly
	WHERE org_id=? AND service_id=? AND environment_id=? AND hour_unix>=? AND hour_unix<?
	ORDER BY hour_unix ASC`,
		s.org, serviceID, environmentID, from.UTC().Unix(), to.UTC().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.EdgeTrafficBucket
	for rows.Next() {
		b, err := scanEdgeTrafficBucket(rows, s.org, serviceID, environmentID)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

type edgeTrafficScanner interface {
	Scan(dest ...any) error
}

func scanEdgeTrafficBucket(sc edgeTrafficScanner, orgID, serviceID, envID string) (core.EdgeTrafficBucket, error) {
	var b core.EdgeTrafficBucket
	var hourUnix int64
	var pagesJSON, brokenJSON, refsJSON, codesJSON, probesJSON, assetsJSON, nodesJSON string
	err := sc.Scan(
		&hourUnix, &b.Requests, &b.Pages, &b.Errors, &b.Bytes,
		&b.Status2xx, &b.Status3xx, &b.Status4xx, &b.Status5xx,
		&b.APIRequests, &b.BotRequests, &b.MonitorRequests, &b.PrefetchRequests,
		&b.AssetRequests, &b.AssetBytes, &b.ProbeRequests,
		&b.VisitorHLL,
		&pagesJSON, &b.TopPagesOther,
		&brokenJSON, &b.BrokenLinksOther,
		&refsJSON, &b.TopReferrersOther,
		&codesJSON, &b.StatusCodesOther,
		&probesJSON, &b.TopProbesOther,
		&assetsJSON, &b.TopAssetsOtherRequests, &b.TopAssetsOtherBytes,
		&nodesJSON,
	)
	if err != nil {
		return core.EdgeTrafficBucket{}, err
	}
	b.OrgID = orgID
	b.ServiceID = serviceID
	b.EnvironmentID = envID
	b.Hour = time.Unix(hourUnix, 0).UTC()
	_ = json.Unmarshal([]byte(pagesJSON), &b.TopPages)
	_ = json.Unmarshal([]byte(brokenJSON), &b.BrokenLinks)
	_ = json.Unmarshal([]byte(refsJSON), &b.TopReferrers)
	_ = json.Unmarshal([]byte(codesJSON), &b.StatusCodes)
	_ = json.Unmarshal([]byte(probesJSON), &b.TopProbes)
	_ = json.Unmarshal([]byte(assetsJSON), &b.TopAssets)
	_ = json.Unmarshal([]byte(nodesJSON), &b.IngressNodes)
	return b, nil
}

func mustJSONArray(v any) string {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return "[]"
	}
	return string(b)
}

func (s *orgStore) EdgeRedirects(ctx context.Context, serviceID string) ([]core.EdgeRedirect, error) {
	if _, err := s.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	rows, err := s.d.q.QueryContext(ctx, `SELECT id,source_path,target_url,status_code,created_by,created_at,updated_at
		FROM service_edge_redirects
		WHERE org_id=? AND service_id=?
		ORDER BY source_path ASC`, s.org, serviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.EdgeRedirect
	for rows.Next() {
		var r core.EdgeRedirect
		var createdAt, updatedAt int64
		if err := rows.Scan(&r.ID, &r.SourcePath, &r.TargetURL, &r.StatusCode, &r.CreatedBy, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		r.OrgID = s.org
		r.ServiceID = serviceID
		r.CreatedAt = fromTS(createdAt)
		r.UpdatedAt = fromTS(updatedAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *orgStore) UpsertEdgeRedirect(ctx context.Context, r *core.EdgeRedirect) error {
	if r == nil {
		return core.ErrInvalid
	}
	src, dst, code, err := core.NormalizeEdgeRedirect(r.SourcePath, r.TargetURL, r.StatusCode)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(os *orgStore) error {
		t := os.d
		if _, err := os.Service(ctx, r.ServiceID); err != nil {
			return err
		}
		existingList, err := os.EdgeRedirects(ctx, r.ServiceID)
		if err != nil {
			return err
		}
		if err := core.CheckEdgeRedirectLoop(existingList, src, dst); err != nil {
			return err
		}
		var existingID string
		var existingCreated int64
		var existingCreatedBy string
		for _, cur := range existingList {
			if cur.SourcePath == src {
				existingID = cur.ID
				existingCreated = ts(cur.CreatedAt)
				existingCreatedBy = cur.CreatedBy
				break
			}
		}
		now := r.UpdatedAt
		if now.IsZero() {
			now = time.Now().UTC()
		}
		if existingID == "" {
			if len(existingList) >= core.EdgeRedirectMaxPerService {
				return fmt.Errorf("a service may have at most %d edge redirects: %w", core.EdgeRedirectMaxPerService, core.ErrInvalid)
			}
			createdAt := r.CreatedAt
			if createdAt.IsZero() {
				createdAt = now
			}
			_, err = t.q.ExecContext(ctx, `INSERT INTO service_edge_redirects(id,org_id,service_id,source_path,target_url,status_code,created_by,created_at,updated_at)
				VALUES (?,?,?,?,?,?,?,?,?)`,
				r.ID, s.org, r.ServiceID, src, dst, code, r.CreatedBy, ts(createdAt), ts(now))
			if err != nil {
				return mapErr(err, "edge redirect")
			}
			r.OrgID = s.org
			r.SourcePath = src
			r.TargetURL = dst
			r.StatusCode = code
			r.CreatedAt = createdAt
			r.UpdatedAt = now
			return nil
		}
		_, err = t.q.ExecContext(ctx, `UPDATE service_edge_redirects SET target_url=?,status_code=?,updated_at=?
			WHERE id=? AND org_id=? AND service_id=?`,
			dst, code, ts(now), existingID, s.org, r.ServiceID)
		if err != nil {
			return mapErr(err, "edge redirect")
		}
		r.ID = existingID
		r.OrgID = s.org
		r.SourcePath = src
		r.TargetURL = dst
		r.StatusCode = code
		r.CreatedBy = existingCreatedBy
		r.CreatedAt = fromTS(existingCreated)
		r.UpdatedAt = now
		return nil
	})
}

func (s *orgStore) DeleteEdgeRedirect(ctx context.Context, serviceID, id string) error {
	if _, err := s.Service(ctx, serviceID); err != nil {
		return err
	}
	res, err := s.d.q.ExecContext(ctx, `DELETE FROM service_edge_redirects WHERE id=? AND org_id=? AND service_id=?`, id, s.org, serviceID)
	if err != nil {
		return mapErr(err, "edge redirect")
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}
