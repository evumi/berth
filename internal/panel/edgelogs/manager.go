// Package edgelogs collects node runtime events independently of open viewers.
package edgelogs

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/evumi/berth/internal/panel/store"
)

type Store interface {
	store.EdgeLogSystemStore
	nodecleanup.SettingReader
	ListNodes(context.Context) ([]core.Node, error)
}
type Source interface {
	NodeEdgeLogs(context.Context, string) (core.EdgeLogSnapshot, error)
	EdgeLogState(string) string
}
type Manager struct {
	Store       Store
	Source      Source
	Log         *slog.Logger
	Now         func() time.Time
	mu          sync.Mutex
	nextPrune   time.Time
	policyDays  int
	policyBytes int64
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Run has a fixed worker limit and never overlaps collection cycles.
func (m *Manager) Run(ctx context.Context) {
	timer := time.NewTicker(5 * time.Second)
	defer timer.Stop()
	for {
		if err := m.Collect(ctx); err != nil && ctx.Err() == nil && m.Log != nil {
			m.Log.Warn("Edge log collection failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}
func (m *Manager) Collect(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	days, maxBytes, err := nodecleanup.LogRetention(ctx, m.Store)
	if err != nil {
		return err
	}
	nodes, err := m.Store.ListNodes(ctx)
	if err != nil {
		return err
	}
	now := m.now()
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	prune := !now.Before(m.nextPrune) || days != m.policyDays || maxBytes != m.policyBytes
	jobs := make(chan core.Node)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	record := func(err error) {
		if err != nil {
			mu.Lock()
			if first == nil {
				first = err
			}
			mu.Unlock()
		}
	}
	for i := 0; i < min(4, len(nodes)); i++ {
		wg.Go(func() {
			for n := range jobs {
				if n.Ingress && m.Source.EdgeLogState(n.ID) == "ready" {
					call, cancel := context.WithTimeout(ctx, 3*time.Second)
					v, err := m.Source.NodeEdgeLogs(call, n.ID)
					cancel()
					if err == nil && v.State == "ready" {
						err = m.Store.AppendNodeEdgeLogs(ctx, n.ID, v, now)
					}
					record(err)
				}
				if prune {
					record(m.Store.PruneNodeEdgeLogs(ctx, n.ID, since, maxBytes))
				}
			}
		})
	}
	for _, n := range nodes {
		select {
		case jobs <- n:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	if prune {
		m.nextPrune = now.Add(time.Minute)
		m.policyDays = days
		m.policyBytes = maxBytes
	}
	return first
}

func (m *Manager) NodeEdgeLogHistory(ctx context.Context, node string, f store.EdgeLogFilter) (core.EdgeLogPage, error) {
	days, maxBytes, err := nodecleanup.LogRetention(ctx, m.Store)
	if err != nil {
		return core.EdgeLogPage{}, err
	}
	f.Since = m.now().Add(-time.Duration(days) * 24 * time.Hour)
	v, err := m.Store.NodeEdgeLogPage(ctx, node, f)
	v.State = m.Source.EdgeLogState(node)
	v.RetentionDays = days
	v.MaxMB = int(maxBytes >> 20)
	return v, err
}
