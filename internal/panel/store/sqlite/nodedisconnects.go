package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (s *systemStore) AddNodeDisconnect(ctx context.Context, d store.NodeDisconnect) error {
	if d.NodeID == "" || d.LeftAt.IsZero() {
		return fmt.Errorf("node disconnect: %w", core.ErrInvalid)
	}
	// Two streams of one node cannot end in the same nanosecond; a repeat is the same event.
	_, err := s.d.q.ExecContext(ctx, `INSERT INTO node_disconnects(node_id, left_at, back_at, reason, path, clean)
		VALUES (?,?,?,?,?,?) ON CONFLICT(node_id, left_at) DO NOTHING`,
		d.NodeID, ts(d.LeftAt), ts(d.BackAt), d.Reason, d.Path, b2i(d.Clean))
	return err
}

func (s *systemStore) EndNodeDisconnects(ctx context.Context, nodeID string, backAt time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `UPDATE node_disconnects SET back_at = ? WHERE node_id = ? AND back_at = 0`, ts(backAt), nodeID)
	return err
}

func (s *systemStore) NodeDisconnects(ctx context.Context, since time.Time) ([]store.NodeDisconnect, error) {
	rows, err := s.d.q.QueryContext(ctx, `SELECT node_id, left_at, back_at, reason, path, clean FROM node_disconnects
		WHERE left_at >= ? ORDER BY left_at, node_id`, ts(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.NodeDisconnect
	for rows.Next() {
		var d store.NodeDisconnect
		var left, back int64
		var clean int
		if err := rows.Scan(&d.NodeID, &left, &back, &d.Reason, &d.Path, &clean); err != nil {
			return nil, err
		}
		d.LeftAt, d.BackAt, d.Clean = fromTS(left), fromTS(back), clean != 0
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *systemStore) PruneNodeDisconnects(ctx context.Context, before time.Time) error {
	_, err := s.d.q.ExecContext(ctx, `DELETE FROM node_disconnects WHERE left_at < ?`, ts(before))
	return err
}
