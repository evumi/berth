package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *systemStore) AppendNodeEdgeLogs(ctx context.Context, node string, v core.EdgeLogSnapshot, now time.Time) error {
	if !store.ValidEdgeLogSnapshot(v) {
		return core.ErrInvalid
	}
	return s.d.atomic(ctx, func(t *DB) error {
		var boot string
		var last int64
		err := t.q.QueryRowContext(ctx, `SELECT boot_id,sequence FROM node_edge_log_cursors WHERE node_id=?`, node).Scan(&boot, &last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if boot != v.BootID {
			last = 0
		}
		stmt, err := t.q.PrepareContext(ctx, `INSERT OR IGNORE INTO node_edge_logs(node_id,boot_id,sequence,at,received_at,level,message,size_bytes) VALUES(?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		nowTS := ts(now)
		insert := func(e core.EdgeLogEntry) error {
			_, err := stmt.ExecContext(ctx, node, v.BootID, e.Sequence, ts(e.At), nowTS, e.Level, e.Message, len(e.Message)+128)
			return err
		}
		changed := false
		for _, e := range v.Entries {
			if e.Sequence <= last {
				continue
			}
			if e.Sequence > last+1 {
				if err := insert(core.EdgeLogEntry{Sequence: e.Sequence - 1, At: now, Level: "WARN", Message: "edge: runtime events lost before collection"}); err != nil {
					return err
				}
			}
			if err := insert(e); err != nil {
				return err
			}
			last, changed = e.Sequence, true
		}
		if !changed {
			return nil
		}
		_, err = t.q.ExecContext(ctx, `INSERT INTO node_edge_log_cursors(node_id,boot_id,sequence) VALUES(?,?,?) ON CONFLICT(node_id) DO UPDATE SET boot_id=excluded.boot_id,sequence=excluded.sequence`, node, v.BootID, last)
		return err
	})
}

func (s *systemStore) NodeEdgeLogPage(ctx context.Context, node string, f store.EdgeLogFilter) (core.EdgeLogPage, error) {
	out := core.EdgeLogPage{Entries: []core.StoredEdgeLog{}}
	if !store.ValidEdgeLogLevel(f.Level) || f.Before < 0 {
		return out, core.ErrInvalid
	}
	limit := f.Limit
	if limit <= 0 || limit > core.EdgeLogLimit {
		limit = core.EdgeLogLimit
	}
	query := `SELECT id,sequence,at,level,message FROM node_edge_logs WHERE node_id=? AND received_at>=?`
	args := []any{node, ts(f.Since)}
	if f.Before > 0 {
		query += ` AND id<?`
		args = append(args, f.Before)
	}
	if f.Level != "" {
		query += ` AND level=?`
		args = append(args, f.Level)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := s.d.q.QueryContext(ctx, query, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var e core.StoredEdgeLog
		var at int64
		if err := rows.Scan(&e.ID, &e.Sequence, &at, &e.Level, &e.Message); err != nil {
			return out, err
		}
		e.At = fromTS(at)
		out.Entries = append(out.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Entries) > limit {
		out.Entries = out.Entries[:limit]
		out.Next = strconv.FormatInt(out.Entries[limit-1].ID, 10)
	}
	slices.Reverse(out.Entries)
	return out, nil
}

func (s *systemStore) PruneNodeEdgeLogs(ctx context.Context, node string, since time.Time, maxBytes int64) error {
	if maxBytes <= 0 {
		return core.ErrInvalid
	}
	if err := pruneChunks(ctx, s.d.q,
		`DELETE FROM node_edge_logs WHERE id IN (SELECT id FROM node_edge_logs WHERE node_id = ? AND received_at < ? LIMIT ?)`,
		node, ts(since), pruneChunk); err != nil {
		return err
	}
	// The payload budget includes a per-entry metadata allowance. SQLite indexes
	// and allocated database pages are separate from this retained-log budget.
	// Find the highest id whose cumulative newest-first size exceeds maxBytes, then
	// delete all rows at or below that boundary in bounded lock-yielding chunks.
	var cutoffID int64
	err := s.d.q.QueryRowContext(ctx, `SELECT id FROM (
		SELECT id, SUM(size_bytes) OVER (ORDER BY id DESC) AS total
		FROM node_edge_logs WHERE node_id = ?
	) AS ranked WHERE total > ? ORDER BY id DESC LIMIT 1`, node, maxBytes).Scan(&cutoffID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return pruneChunks(ctx, s.d.q,
		`DELETE FROM node_edge_logs WHERE id IN (SELECT id FROM node_edge_logs WHERE node_id = ? AND id <= ? LIMIT ?)`,
		node, cutoffID, pruneChunk)
}
