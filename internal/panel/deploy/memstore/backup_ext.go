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

func (o *orgStore) OrgBackupKeys(ctx context.Context) ([]store.OrgBackupKey, error) {
	defer o.lock()()
	src := o.s.tables().backupKeys[o.org]
	var out []store.OrgBackupKey
	for _, k := range src {
		if k.Active {
			k.Salt = slices.Clone(k.Salt)
			k.Cipher = slices.Clone(k.Cipher)
			k.Nonce = slices.Clone(k.Nonce)
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].KeyVersion < out[j].KeyVersion })
	return out, nil
}

func (o *orgStore) OrgBackupKey(ctx context.Context, version int) (*store.OrgBackupKey, error) {
	defer o.lock()()
	for _, k := range o.s.tables().backupKeys[o.org] {
		if k.Active && k.KeyVersion == version {
			c := k
			c.Salt, c.Cipher, c.Nonce = slices.Clone(k.Salt), slices.Clone(k.Cipher), slices.Clone(k.Nonce)
			return &c, nil
		}
	}
	return nil, notFound("org backup key", fmt.Sprint(version))
}

func (o *orgStore) LatestOrgBackupKey(ctx context.Context) (*store.OrgBackupKey, error) {
	defer o.lock()()
	var best *store.OrgBackupKey
	for _, k := range o.s.tables().backupKeys[o.org] {
		if k.Active && (best == nil || k.KeyVersion > best.KeyVersion) {
			c := k
			best = &c
		}
	}
	if best == nil {
		return nil, notFound("org backup key", o.org)
	}
	best.Salt, best.Cipher, best.Nonce = slices.Clone(best.Salt), slices.Clone(best.Cipher), slices.Clone(best.Nonce)
	return best, nil
}

func (o *orgStore) AddOrgBackupKey(ctx context.Context, k *store.OrgBackupKey) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	if len(k.Salt) == 0 || len(k.Cipher) == 0 || len(k.Nonce) == 0 || k.KDFMemMiB <= 0 || k.KDFTime <= 0 || k.KDFThreads <= 0 {
		return fmt.Errorf("org backup key: %w", core.ErrInvalid)
	}
	list := o.s.tables().backupKeys[o.org]
	if k.KeyVersion <= 0 {
		maxV := 0
		for _, cur := range list {
			if cur.KeyVersion > maxV {
				maxV = cur.KeyVersion
			}
		}
		k.KeyVersion = maxV + 1
	} else {
		for _, cur := range list {
			if cur.KeyVersion == k.KeyVersion {
				return core.ErrConflict
			}
		}
	}
	k.OrgID = o.org
	k.Active = true
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	c := *k
	c.Salt, c.Cipher, c.Nonce = slices.Clone(k.Salt), slices.Clone(k.Cipher), slices.Clone(k.Nonce)
	o.s.tables().backupKeys[o.org] = append(list, c)
	return nil
}

func (o *orgStore) ServiceBackupSettingsOf(ctx context.Context, serviceID string) (*store.ServiceBackupSettings, error) {
	defer o.lock()()
	if _, err := o.svc(serviceID); err != nil {
		return nil, err
	}
	x, ok := o.s.tables().backupSettings[serviceID]
	if !ok || x.OrgID != o.org {
		return nil, notFound("service backup settings", serviceID)
	}
	c := *x
	c.ExcludeGlobs = slices.Clone(x.ExcludeGlobs)
	if c.ExcludeGlobs == nil {
		c.ExcludeGlobs = []string{}
	}
	return &c, nil
}

func (o *orgStore) PutServiceBackupSettings(ctx context.Context, cfg *store.ServiceBackupSettings) error {
	defer o.lock()()
	if cfg.ConsistencyMode == "" {
		cfg.ConsistencyMode = store.BackupConsistencyOnline
	}
	if cfg.ConsistencyMode != store.BackupConsistencyOnline && cfg.ConsistencyMode != store.BackupConsistencyQuiesce {
		return fmt.Errorf("service backup settings: %w", core.ErrInvalid)
	}
	if _, err := o.svc(cfg.ServiceID); err != nil {
		return err
	}
	if cfg.UpdatedAt.IsZero() {
		cfg.UpdatedAt = time.Now().UTC()
	}
	cfg.OrgID = o.org
	c := *cfg
	c.ExcludeGlobs = slices.Clone(cfg.ExcludeGlobs)
	if c.ExcludeGlobs == nil {
		c.ExcludeGlobs = []string{}
	}
	o.s.tables().backupSettings[cfg.ServiceID] = &c
	return nil
}

func (o *orgStore) CreateBackupRestore(ctx context.Context, r *store.BackupRestore) error {
	defer o.lock()()
	if r.Kind == "" {
		return fmt.Errorf("backup restore: %w", core.ErrInvalid)
	}
	if r.SourceEnvironmentID != "" {
		if err := o.serviceEnv(r.SourceServiceID, r.SourceEnvironmentID); err != nil {
			return err
		}
	} else if _, err := o.svc(r.SourceServiceID); err != nil {
		return err
	}
	if r.BackupID != "" {
		bak, ok := o.s.tables().backups[r.BackupID]
		if !ok || bak.OrgID != o.org || bak.ServiceID != r.SourceServiceID {
			return notFound("backup", r.BackupID)
		}
	}
	if r.ID == "" {
		r.ID = ids.New("rst")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	r.UpdatedAt = r.CreatedAt
	if r.Status == "" {
		r.Status = store.BackupRestorePreparing
	}
	r.OrgID = o.org
	c := *r
	o.s.tables().backupRestores[r.ID] = &c
	return nil
}

func (o *orgStore) UpdateBackupRestore(ctx context.Context, r *store.BackupRestore) error {
	defer o.lock()()
	x, ok := o.s.tables().backupRestores[r.ID]
	if !ok || x.OrgID != o.org {
		return notFound("backup restore", r.ID)
	}
	r.UpdatedAt = time.Now().UTC()
	x.TargetServiceID, x.TargetEnvironmentID, x.TargetNodeID = r.TargetServiceID, r.TargetEnvironmentID, r.TargetNodeID
	x.Status, x.PreviousGeneration, x.NewGeneration, x.RestoredBytes = r.Status, r.PreviousGeneration, r.NewGeneration, r.RestoredBytes
	x.Error, x.UpdatedAt, x.FinishedAt = r.Error, r.UpdatedAt, r.FinishedAt
	return nil
}

func (o *orgStore) BackupRestore(ctx context.Context, id string) (*store.BackupRestore, error) {
	defer o.lock()()
	if x, ok := o.s.tables().backupRestores[id]; ok && x.OrgID == o.org {
		c := *x
		return &c, nil
	}
	return nil, notFound("backup restore", id)
}

func (o *orgStore) BackupRestores(ctx context.Context, serviceID, backupID string, limit int) ([]store.BackupRestore, error) {
	defer o.lock()()
	var out []store.BackupRestore
	for _, r := range o.s.tables().backupRestores {
		if r.OrgID == o.org && r.SourceServiceID == serviceID && (backupID == "" || r.BackupID == backupID) {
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

func (y *system) BackupRestoresRunning(ctx context.Context) ([]store.BackupRestore, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.BackupRestore
	for _, r := range s.tables().backupRestores {
		if !r.Finished() {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}
