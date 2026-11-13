package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Database import history, mirroring store/sqlite/dbimport.go. Must be called with the lock held.
func (s *Store) importTable() map[string]*store.DatabaseImport {
	if s.dbImports == nil {
		s.dbImports = map[string]*store.DatabaseImport{}
	}
	return s.dbImports
}

func cpImport(im *store.DatabaseImport) *store.DatabaseImport {
	c := *im
	c.Preflight.Notes = slices.Clone(im.Preflight.Notes)
	c.Preflight.Warnings = slices.Clone(im.Preflight.Warnings)
	return &c
}

func (o *orgStore) CreateDatabaseImport(ctx context.Context, im *store.DatabaseImport) error {
	defer o.lock()()
	sv, err := o.svc(im.ServiceID)
	if err != nil {
		return err
	}
	e, ok := o.s.envs[im.EnvironmentID]
	if !ok || e.OrgID != o.org || e.ProjectID != sv.ProjectID {
		return notFound("environment", im.EnvironmentID)
	}
	if im.Status == "" || (im.Source != "upload" && im.Source != "url") {
		return fmt.Errorf("database import: %w", core.ErrInvalid)
	}
	if im.ID == "" {
		im.ID = ids.New("imp")
	}
	if im.CreatedAt.IsZero() {
		im.CreatedAt = time.Now().UTC()
	}
	im.OrgID = o.org
	// database_imports_one_pending
	for _, x := range o.s.importTable() {
		if x.ServiceID == im.ServiceID && !x.Status.Finished() && !im.Status.Finished() {
			return fmt.Errorf("database import already exists: %w", core.ErrConflict)
		}
	}
	o.s.importTable()[im.ID] = cpImport(im)
	return nil
}

func (o *orgStore) UpdateDatabaseImport(ctx context.Context, im *store.DatabaseImport) error {
	defer o.lock()()
	x, ok := o.s.importTable()[im.ID]
	if !ok || x.OrgID != o.org {
		return notFound("database import", im.ID)
	}
	c := cpImport(im)
	c.OrgID, c.ServiceID, c.EnvironmentID, c.Source, c.Filename, c.SourceURL, c.CreatedBy, c.CreatedAt =
		x.OrgID, x.ServiceID, x.EnvironmentID, x.Source, x.Filename, x.SourceURL, x.CreatedBy, x.CreatedAt
	o.s.importTable()[im.ID] = c
	return nil
}

func (o *orgStore) DatabaseImport(ctx context.Context, id string) (*store.DatabaseImport, error) {
	defer o.lock()()
	if x, ok := o.s.importTable()[id]; ok && x.OrgID == o.org {
		return cpImport(x), nil
	}
	return nil, notFound("database import", id)
}

func (o *orgStore) DatabaseImports(ctx context.Context, serviceID string, limit int) ([]store.DatabaseImport, error) {
	defer o.lock()()
	var out []store.DatabaseImport
	for _, x := range o.s.importTable() {
		if x.OrgID == o.org && x.ServiceID == serviceID {
			out = append(out, *cpImport(x))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
