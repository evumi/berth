package memstore

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Database point-in-time recovery, mirroring store/sqlite/pitr.go.
type pitrTables struct {
	configs  map[string]*store.PitrConfig // service|env
	bases    map[string]*store.PitrBase
	gaps     map[string]*store.PitrGap
	restores map[string]*store.PitrRestore
}

// pitr returns the tables; call with the lock held.
func (s *Store) pitr() *pitrTables {
	if s.pitrT == nil {
		s.pitrT = &pitrTables{configs: map[string]*store.PitrConfig{}, bases: map[string]*store.PitrBase{},
			gaps: map[string]*store.PitrGap{}, restores: map[string]*store.PitrRestore{}}
	}
	return s.pitrT
}

// serviceEnv checks that the service and environment are the org's and of one project.
func (o *orgStore) serviceEnv(serviceID, envID string) error {
	sv, err := o.svc(serviceID)
	if err != nil {
		return err
	}
	e, ok := o.s.envs[envID]
	if !ok || e.OrgID != o.org || e.ProjectID != sv.ProjectID {
		return notFound("environment", envID)
	}
	return nil
}

func (o *orgStore) PitrConfigOf(ctx context.Context, serviceID, envID string) (*store.PitrConfig, error) {
	defer o.lock()()
	if c, ok := o.s.pitr().configs[serviceID+"|"+envID]; ok && c.OrgID == o.org {
		x := *c
		return &x, nil
	}
	return nil, notFound("pitr config", serviceID)
}

func (o *orgStore) PutPitrConfig(ctx context.Context, c *store.PitrConfig) error {
	defer o.lock()()
	if c.WindowDays <= 0 {
		return fmt.Errorf("pitr config: %w", core.ErrInvalid)
	}
	if err := o.serviceEnv(c.ServiceID, c.EnvironmentID); err != nil {
		return err
	}
	c.OrgID = o.org
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = time.Now().UTC()
	}
	x := *c
	o.s.pitr().configs[c.ServiceID+"|"+c.EnvironmentID] = &x
	return nil
}

func (o *orgStore) PutPitrStatus(ctx context.Context, c *store.PitrConfig) (bool, error) {
	defer o.lock()()
	cur, ok := o.s.pitr().configs[c.ServiceID+"|"+c.EnvironmentID]
	if !ok || cur.OrgID != o.org || !cur.Enabled {
		return false, nil
	}
	cur.Status, cur.StatusDetail, cur.NodeID, cur.ContainerID, cur.Timeline = c.Status, c.StatusDetail, c.NodeID, c.ContainerID, c.Timeline
	cur.ArchivedLSN, cur.ServerLSN, cur.LagBytes, cur.RecoverableUntil = c.ArchivedLSN, c.ServerLSN, c.LagBytes, c.RecoverableUntil
	cur.SlotWALStatus, cur.StorageBytes, cur.ReportedAt, cur.AlertState, cur.UpdatedAt, cur.KeyVersion = c.SlotWALStatus, c.StorageBytes, c.ReportedAt, c.AlertState, c.UpdatedAt, c.KeyVersion
	return true, nil
}

func (o *orgStore) FinishPitrStop(ctx context.Context, serviceID, envID string) error {
	defer o.lock()()
	if cur, ok := o.s.pitr().configs[serviceID+"|"+envID]; ok && cur.OrgID == o.org && !cur.Enabled && cur.Status == store.PitrStopping {
		cur.Status, cur.StatusDetail, cur.UpdatedAt = store.PitrDisabled, "", time.Now().UTC()
	}
	return nil
}

func (o *orgStore) CreatePitrBase(ctx context.Context, b *store.PitrBase) error {
	defer o.lock()()
	if err := o.serviceEnv(b.ServiceID, b.EnvironmentID); err != nil {
		return err
	}
	if b.ID == "" {
		b.ID = ids.New("pbk")
	}
	if b.StartedAt.IsZero() {
		b.StartedAt = time.Now().UTC()
	}
	if b.Status == "" {
		b.Status = store.PitrBaseRunning
	}
	b.OrgID = o.org
	x := *b
	o.s.pitr().bases[b.ID] = &x
	return nil
}

func (o *orgStore) UpdatePitrBase(ctx context.Context, b *store.PitrBase) error {
	defer o.lock()()
	x, ok := o.s.pitr().bases[b.ID]
	if !ok || x.OrgID != o.org {
		return notFound("pitr base", b.ID)
	}
	x.Status, x.ObjectKey, x.MetaKey, x.SizeBytes, x.StartLSN, x.EndLSN = b.Status, b.ObjectKey, b.MetaKey, b.SizeBytes, b.StartLSN, b.EndLSN
	x.Timeline, x.ServerVersion, x.Encryption, x.KeyVersion, x.FinishedAt, x.Error = b.Timeline, b.ServerVersion, b.Encryption, b.KeyVersion, b.FinishedAt, b.Error
	return nil
}

func (o *orgStore) PitrBases(ctx context.Context, serviceID, envID string, limit int) ([]store.PitrBase, error) {
	defer o.lock()()
	var out []store.PitrBase
	for _, b := range o.s.pitr().bases {
		if b.OrgID == o.org && b.ServiceID == serviceID && b.EnvironmentID == envID {
			out = append(out, *b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *orgStore) AddPitrGap(ctx context.Context, g *store.PitrGap) (bool, error) {
	defer o.lock()()
	if err := o.serviceEnv(g.ServiceID, g.EnvironmentID); err != nil {
		return false, err
	}
	for _, x := range o.s.pitr().gaps {
		if x.ServiceID == g.ServiceID && x.EnvironmentID == g.EnvironmentID && x.Timeline == g.Timeline && x.FromLSN == g.FromLSN {
			return false, nil
		}
	}
	if g.ID == "" {
		g.ID = ids.New("pgp")
	}
	if g.DetectedAt.IsZero() {
		g.DetectedAt = time.Now().UTC()
	}
	g.OrgID = o.org
	x := *g
	o.s.pitr().gaps[g.ID] = &x
	return true, nil
}

func (o *orgStore) PitrGaps(ctx context.Context, serviceID, envID string) ([]store.PitrGap, error) {
	defer o.lock()()
	var out []store.PitrGap
	for _, g := range o.s.pitr().gaps {
		if g.OrgID == o.org && g.ServiceID == serviceID && g.EnvironmentID == envID {
			out = append(out, *g)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].From.Equal(out[j].From) {
			return out[i].From.Before(out[j].From)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (o *orgStore) CreatePitrRestore(ctx context.Context, r *store.PitrRestore) error {
	defer o.lock()()
	if err := o.serviceEnv(r.SourceServiceID, r.SourceEnvironmentID); err != nil {
		return err
	}
	if r.ID == "" {
		r.ID = ids.New("prs")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	r.UpdatedAt = r.CreatedAt
	if r.Status == "" {
		r.Status = store.PitrRestorePreparing
	}
	r.OrgID = o.org
	x := *r
	o.s.pitr().restores[r.ID] = &x
	return nil
}

func (o *orgStore) UpdatePitrRestore(ctx context.Context, r *store.PitrRestore) error {
	defer o.lock()()
	x, ok := o.s.pitr().restores[r.ID]
	if !ok || x.OrgID != o.org {
		return notFound("pitr restore", r.ID)
	}
	r.UpdatedAt = time.Now().UTC()
	x.NewServiceID, x.NewEnvironmentID, x.NodeID, x.BaseID, x.Status = r.NewServiceID, r.NewEnvironmentID, r.NodeID, r.BaseID, r.Status
	x.ReplayedUntil, x.Error, x.UpdatedAt, x.FinishedAt = r.ReplayedUntil, r.Error, r.UpdatedAt, r.FinishedAt
	return nil
}

func (o *orgStore) PitrRestore(ctx context.Context, id string) (*store.PitrRestore, error) {
	defer o.lock()()
	if x, ok := o.s.pitr().restores[id]; ok && x.OrgID == o.org {
		c := *x
		return &c, nil
	}
	return nil, notFound("pitr restore", id)
}

func (o *orgStore) PitrRestores(ctx context.Context, serviceID string, limit int) ([]store.PitrRestore, error) {
	defer o.lock()()
	var out []store.PitrRestore
	for _, r := range o.s.pitr().restores {
		if r.OrgID == o.org && r.SourceServiceID == serviceID {
			out = append(out, *r)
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

func (y *system) PitrConfigs(ctx context.Context) ([]store.PitrConfig, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.PitrConfig
	for _, c := range s.pitr().configs {
		if c.Enabled || c.Status == store.PitrStopping {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].OrgID+out[i].ServiceID+out[i].EnvironmentID < out[j].OrgID+out[j].ServiceID+out[j].EnvironmentID
	})
	return out, nil
}

func (y *system) PitrRestoresRunning(ctx context.Context) ([]store.PitrRestore, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.PitrRestore
	for _, r := range s.pitr().restores {
		if !r.Finished() {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}
