package otelstore

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

const sourceMapSchemaDDL = `
CREATE TABLE IF NOT EXISTS error_sourcemaps (
	id             TEXT PRIMARY KEY,
	org_id         TEXT NOT NULL,
	service_id     TEXT NOT NULL,
	release        TEXT NOT NULL,
	deployment_id  TEXT NOT NULL DEFAULT '',
	file_path      TEXT NOT NULL,
	size_bytes     INTEGER NOT NULL,
	map_gzip       BLOB NOT NULL,
	uploaded_by    TEXT NOT NULL DEFAULT '',
	created_at_ms  INTEGER NOT NULL,
	UNIQUE(org_id, service_id, release, file_path)
);
CREATE INDEX IF NOT EXISTS idx_error_sourcemaps_lookup
	ON error_sourcemaps(org_id, service_id, release);
CREATE INDEX IF NOT EXISTS idx_error_sourcemaps_created
	ON error_sourcemaps(created_at_ms ASC);
`

func ensureSourceMapSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, sourceMapSchemaDDL)
	return err
}

// ExternalErrorInput carries one normalized error event from an external protocol adapter
// (such as Sentry Envelope/Store ingestion) directly into the org's error_issues store.
type ExternalErrorInput struct {
	ProjectID           string
	ServiceID           string
	EnvironmentID       string
	DeploymentID        string
	DeploymentCreatedAt int64
	CommitSHA           string
	TraceID             string
	SpanID              string
	TimestampMS         int64
	ErrorType           string
	Message             string
	Stacktrace          string
	Route               string
	SpanName            string
	Attributes          map[string]string
}

// IngestExternalErrors writes normalized error events (e.g. from Sentry SDKs) directly into the
// organization's isolated traces.db error_issues and 1m/1h rollup tables, sharing the exact
// fingerprinting, regression detection, and alerting pipeline as OTLP errors.
func (s *Store) IngestExternalErrors(ctx context.Context, orgID, orgSlug string, events []ExternalErrorInput, now time.Time) (int, error) {
	if len(events) == 0 {
		return 0, nil
	}
	if now.IsZero() {
		now = s.now()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, true)
	if err != nil {
		return 0, err
	}
	defer release()

	// Prepare normalized events and attrsJSON outside the write lock.
	prepared := make([]extractedErrorEvent, 0, len(events))
	for _, in := range events {
		if in.ServiceID == "" {
			continue
		}
		prepared = append(prepared, extractedErrorEvent{
			orgID:               orgID,
			projectID:           in.ProjectID,
			serviceID:           in.ServiceID,
			environmentID:       in.EnvironmentID,
			deploymentID:        in.DeploymentID,
			deploymentCreatedAt: in.DeploymentCreatedAt,
			commitSHA:           in.CommitSHA,
			traceID:             strings.ToLower(strings.TrimSpace(in.TraceID)),
			spanID:              strings.ToLower(strings.TrimSpace(in.SpanID)),
			eventTsMs:           in.TimestampMS,
			errorType:           in.ErrorType,
			message:             truncateUTF8(in.Message, maxSampleMessageBytes),
			stacktrace:          truncateUTF8(in.Stacktrace, maxSampleStacktraceBytes),
			route:               truncateUTF8(in.Route, maxSampleRouteBytes),
			spanName:            in.SpanName,
			attrsJSON:           buildSampleAttrsJSON(in.Attributes, nil),
		})
	}
	if len(prepared) == 0 {
		return 0, nil
	}

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	db, err := h.getTracesDB(ctx, true, now)
	if err != nil {
		return 0, err
	}
	if err := h.ensureErrorSchema(ctx, db); err != nil {
		return 0, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	written := 0
	for _, ev := range prepared {
		if err := upsertExtractedError(ctx, tx, ev, now); err != nil {
			return 0, err
		}
		written++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return written, nil
}

// PutSourceMap validates, compresses, and stores a Source Map v3 artifact for (serviceID, release, filePath).
func (s *Store) PutSourceMap(ctx context.Context, orgID, orgSlug, serviceID, release, deploymentID, filePath, uploadedBy string, rawMap []byte, now time.Time) (*core.OTelSourceMapMeta, error) {
	if strings.TrimSpace(serviceID) == "" || strings.TrimSpace(release) == "" {
		return nil, fmt.Errorf("service_id and release are required: %w", core.ErrInvalid)
	}
	normPath := NormalizeSourceMapPath(filePath)
	if normPath == "" || len(normPath) > 512 {
		return nil, fmt.Errorf("invalid source map file_path: %w", core.ErrInvalid)
	}
	if _, err := ParseSourceMapContext(ctx, rawMap); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, fmt.Errorf("%s: %w", err.Error(), core.ErrInvalid)
	}
	var gzBuf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := gz.Write(rawMap); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = s.now()
	}

	h, releaseHandle, err := s.acquire(ctx, orgID, orgSlug, true)
	if err != nil {
		return nil, err
	}
	defer releaseHandle()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	db, err := h.getTracesDB(ctx, true, now)
	if err != nil {
		return nil, err
	}
	if err := ensureSourceMapSchema(ctx, db); err != nil {
		return nil, err
	}

	var existingID string
	var existingMS int64
	err = db.QueryRowContext(ctx,
		`SELECT id, created_at_ms FROM error_sourcemaps WHERE org_id = ? AND service_id = ? AND release = ? AND file_path = ?`,
		orgID, serviceID, release, normPath).Scan(&existingID, &existingMS)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if existingID == "" {
		var count int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM error_sourcemaps WHERE org_id = ? AND service_id = ? AND release = ?`,
			orgID, serviceID, release).Scan(&count); err != nil {
			return nil, err
		}
		if count >= MaxSourceMapsPerRelease {
			return nil, fmt.Errorf("release %q already has %d source maps (max %d): %w", release, count, MaxSourceMapsPerRelease, core.ErrInvalid)
		}
	}

	id := existingID
	if id == "" {
		id = ids.New("smap_")
	}
	// created_at_ms is part of the parsed-map cache key.
	tsMs := max(now.UTC().UnixMilli(), existingMS+1)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO error_sourcemaps (id, org_id, service_id, release, deployment_id, file_path, size_bytes, map_gzip, uploaded_by, created_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(org_id, service_id, release, file_path) DO UPDATE SET
			deployment_id = excluded.deployment_id,
			size_bytes = excluded.size_bytes,
			map_gzip = excluded.map_gzip,
			uploaded_by = excluded.uploaded_by,
			created_at_ms = excluded.created_at_ms`,
		id, orgID, serviceID, release, deploymentID, normPath, int64(len(rawMap)), gzBuf.Bytes(), uploadedBy, tsMs,
	); err != nil {
		return nil, err
	}
	sourceMaps.drop(orgID, id)
	return &core.OTelSourceMapMeta{
		ID:           id,
		ServiceID:    serviceID,
		Release:      release,
		DeploymentID: deploymentID,
		FilePath:     normPath,
		SizeBytes:    int64(len(rawMap)),
		UploadedBy:   uploadedBy,
		CreatedAt:    time.UnixMilli(tsMs).UTC(),
	}, nil
}

// ListSourceMaps returns source map metadata for a service (optionally filtered by release).
func (s *Store) ListSourceMaps(ctx context.Context, orgID, orgSlug, serviceID, release string) ([]core.OTelSourceMapMeta, error) {
	h, releaseHandle, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return []core.OTelSourceMapMeta{}, nil
	}
	defer releaseHandle()

	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	db, err := h.getTracesDB(ctx, false, s.now())
	if err != nil || db == nil {
		return []core.OTelSourceMapMeta{}, err
	}
	if !hasSourceMapSchema(ctx, db) {
		return []core.OTelSourceMapMeta{}, nil
	}

	query := `SELECT id, service_id, release, deployment_id, file_path, size_bytes, uploaded_by, created_at_ms
		FROM error_sourcemaps WHERE org_id = ? AND service_id = ?`
	args := []any{orgID, serviceID}
	if strings.TrimSpace(release) != "" {
		query += ` AND release = ?`
		args = append(args, strings.TrimSpace(release))
	}
	query += ` ORDER BY created_at_ms DESC, file_path ASC LIMIT 500`

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []core.OTelSourceMapMeta{}
	for rows.Next() {
		var m core.OTelSourceMapMeta
		var createdMs int64
		if err := rows.Scan(&m.ID, &m.ServiceID, &m.Release, &m.DeploymentID, &m.FilePath, &m.SizeBytes, &m.UploadedBy, &createdMs); err != nil {
			return nil, err
		}
		m.CreatedAt = time.UnixMilli(createdMs).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteSourceMap removes one uploaded source map by ID within (orgID, serviceID).
func (s *Store) DeleteSourceMap(ctx context.Context, orgID, orgSlug, serviceID, id string) error {
	h, releaseHandle, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil {
		return err
	}
	if h == nil {
		return core.ErrNotFound
	}
	defer releaseHandle()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	db, err := h.getTracesDB(ctx, false, s.now())
	if err != nil || db == nil {
		return core.ErrNotFound
	}
	if !hasSourceMapSchema(ctx, db) {
		return core.ErrNotFound
	}
	res, err := db.ExecContext(ctx,
		`DELETE FROM error_sourcemaps WHERE org_id = ? AND service_id = ? AND id = ?`,
		orgID, serviceID, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return core.ErrNotFound
	}
	sourceMaps.drop(orgID, id)
	return nil
}

// LookupSourceMap loads and parses the best matching SourceMap for serviceID across candidate
// releases (in priority order). Matches exact normalized file_path first, then basename fallback.
// The returned map is shared: callers must not modify it.
func (s *Store) LookupSourceMap(ctx context.Context, orgID, orgSlug, serviceID string, releases []string, filePath string) (*SourceMap, error) {
	normPath := NormalizeSourceMapPath(filePath)
	if normPath == "" || serviceID == "" {
		return nil, nil
	}
	h, releaseHandle, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer releaseHandle()

	cleanReleases := make([]string, 0, len(releases))
	seen := map[string]bool{}
	for _, r := range releases {
		r = strings.TrimSpace(r)
		if r != "" && !seen[r] {
			seen[r] = true
			cleanReleases = append(cleanReleases, r)
		}
	}
	if len(cleanReleases) == 0 {
		return nil, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Resolve under RLock and release it BEFORE gunzip + VLQ decoding.
	var (
		key     sourceMapKey
		ok      bool
		openErr error
	)
	func() {
		h.writeMu.RLock()
		defer h.writeMu.RUnlock()

		db, derr := h.getTracesDB(ctx, false, s.now())
		if derr != nil {
			openErr = derr
			return
		}
		if db == nil || !hasSourceMapSchema(ctx, db) {
			return
		}
		key, ok = resolveSourceMap(ctx, db, orgID, serviceID, cleanReleases, normPath)
	}()
	if openErr != nil {
		return nil, openErr
	}
	if !ok {
		return nil, nil
	}
	memo, _ := ctx.Value(sourceMapMemoContextKey{}).(SourceMapMemo)
	return loadSourceMap(ctx, func(fctx context.Context, k sourceMapKey) ([]byte, error) {
		return h.fetchSourceMapBlob(fctx, k, s.now())
	}, key, memo)
}

// fetchSourceMapBlob reads and scans the stored gzip blob while holding the org's read lock
// through Scan so the SQLite connection is released before writeMu.RUnlock.
func (h *orgHandle) fetchSourceMapBlob(ctx context.Context, k sourceMapKey, now time.Time) ([]byte, error) {
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	db, err := h.getTracesDB(ctx, false, now)
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, sql.ErrNoRows
	}
	var blob []byte
	err = db.QueryRowContext(ctx,
		`SELECT map_gzip FROM error_sourcemaps WHERE org_id = ? AND id = ? AND created_at_ms = ?`,
		k.orgID, k.rowID, k.createdMS).Scan(&blob)
	return blob, err
}

// resolveSourceMap picks the stored row for normPath without reading its blob.
func resolveSourceMap(ctx context.Context, q rowQuerier, orgID, serviceID string, releases []string, normPath string) (sourceMapKey, bool) {
	key := sourceMapKey{orgID: orgID}
	for _, rel := range releases {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			continue
		}
		err := q.QueryRowContext(ctx,
			`SELECT id, created_at_ms FROM error_sourcemaps WHERE org_id = ? AND service_id = ? AND (release = ? OR deployment_id = ?) AND file_path = ? ORDER BY created_at_ms DESC LIMIT 1`,
			orgID, serviceID, rel, rel, normPath).Scan(&key.rowID, &key.createdMS)
		if err == nil {
			return key, true
		}
	}
	// Basename fallback within matching releases (handles CDN/subpath prefixes like /_next/static/chunks/app.js).
	base := path.Base(normPath)
	if base == "" || base == "." || base == "/" {
		return key, false
	}
	suffix := "%/" + escapeLike(base)
	for _, rel := range releases {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			continue
		}
		err := q.QueryRowContext(ctx,
			`SELECT id, created_at_ms FROM error_sourcemaps WHERE org_id = ? AND service_id = ? AND (release = ? OR deployment_id = ?) AND (file_path = ? OR file_path LIKE ? ESCAPE '\') ORDER BY created_at_ms DESC LIMIT 1`,
			orgID, serviceID, rel, rel, "/"+base, suffix).Scan(&key.rowID, &key.createdMS)
		if err == nil {
			return key, true
		}
	}
	return key, false
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func hasSourceMapSchema(ctx context.Context, q rowQuerier) bool {
	if q == nil {
		return false
	}
	var name string
	err := q.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'error_sourcemaps'`).Scan(&name)
	return err == nil && name == "error_sourcemaps"
}

func pruneExpiredSourceMaps(ctx context.Context, db *sql.DB, cutoffMS int64) {
	if db == nil || cutoffMS <= 0 || !hasSourceMapSchema(ctx, db) {
		return
	}
	_, _ = db.ExecContext(ctx, `DELETE FROM error_sourcemaps WHERE created_at_ms < ?`, cutoffMS)
}

func deleteOldestSourceMaps(ctx context.Context, db *sql.DB, limit int) (int64, error) {
	if db == nil || limit <= 0 || !hasSourceMapSchema(ctx, db) {
		return 0, nil
	}
	res, err := db.ExecContext(ctx, `
		DELETE FROM error_sourcemaps
		WHERE id IN (SELECT id FROM error_sourcemaps ORDER BY created_at_ms ASC LIMIT ?)`, limit)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func gunzipAndParseSourceMap(ctx context.Context, gzBytes []byte) (*SourceMap, error) {
	if err := acquireSourceMapDecodeSlot(ctx); err != nil {
		return nil, err
	}
	defer func() { <-sourceMapDecodeSlots }()
	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	raw, err := io.ReadAll(io.LimitReader(gr, MaxSourceMapRawBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxSourceMapRawBytes {
		return nil, errors.New("decompressed source map exceeds limit")
	}
	sm, err := parseSourceMap(raw)
	if sm != nil {
		sm.SourcesContent = nil // never symbolicated from, and too large to keep
	}
	return sm, err
}
