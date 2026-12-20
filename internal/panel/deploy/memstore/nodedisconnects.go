package memstore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (y *system) AddNodeDisconnect(ctx context.Context, d store.NodeDisconnect) error {
	if d.NodeID == "" || d.LeftAt.IsZero() {
		return fmt.Errorf("node disconnect: %w", core.ErrInvalid)
	}
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.nodeDisconnects {
		if old.NodeID == d.NodeID && old.LeftAt.Equal(d.LeftAt) {
			return nil
		}
	}
	s.nodeDisconnects = append(s.nodeDisconnects, d)
	return nil
}

func (y *system) EndNodeDisconnects(ctx context.Context, nodeID string, backAt time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.nodeDisconnects {
		if d := &s.nodeDisconnects[i]; d.NodeID == nodeID && d.BackAt.IsZero() {
			d.BackAt = backAt
		}
	}
	return nil
}

func (y *system) NodeDisconnects(ctx context.Context, since time.Time) ([]store.NodeDisconnect, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.NodeDisconnect
	for _, d := range s.nodeDisconnects {
		if !d.LeftAt.Before(since) {
			out = append(out, d)
		}
	}
	slices.SortStableFunc(out, func(a, b store.NodeDisconnect) int { return a.LeftAt.Compare(b.LeftAt) })
	return out, nil
}

func (y *system) PruneNodeDisconnects(ctx context.Context, before time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodeDisconnects = slices.DeleteFunc(s.nodeDisconnects, func(d store.NodeDisconnect) bool { return d.LeftAt.Before(before) })
	return nil
}
