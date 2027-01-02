package memstore

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const platformOwner = "\x00platform"

func (s *system) PlatformIPBlocks() store.WAFIPBlockStore {
	return &orgStore{s: (*Store)(s), org: platformOwner}
}

func (o *orgStore) wafBlockOwner() string {
	if o.org == platformOwner {
		return ""
	}
	return o.org
}

func (o *orgStore) WAFIPBlocks(ctx context.Context, f core.WAFIPBlockFilter) ([]core.WAFIPBlock, error) {
	if f.ProjectID != "" {
		if _, err := o.Project(ctx, f.ProjectID); err != nil {
			return nil, err
		}
	}
	defer o.lock()()
	out := []core.WAFIPBlock{}
	for _, b := range slices.Backward(o.s.wafIPBlocks) {
		if b.OrgID != o.wafBlockOwner() || f.ProjectID != "" && b.ProjectID != f.ProjectID && b.Scope != core.WAFBanOrganization ||
			!f.ActiveAt.IsZero() && !b.Active(f.ActiveAt) || f.Before != "" && b.ID >= f.Before {
			continue
		}
		if out = append(out, b); len(out) == min(max(f.Limit, 1), core.WAFMaxOrgBlocks) {
			break
		}
	}
	return out, nil
}

func (o *orgStore) wafIPBlockAt(id string) int {
	return slices.IndexFunc(o.s.wafIPBlocks, func(b core.WAFIPBlock) bool { return b.ID == id && b.OrgID == o.wafBlockOwner() })
}

func (o *orgStore) WAFIPBlock(_ context.Context, id string) (*core.WAFIPBlock, error) {
	defer o.lock()()
	if i := o.wafIPBlockAt(id); i >= 0 {
		return cp(&o.s.wafIPBlocks[i]), nil
	}
	return nil, notFound("IP block", id)
}

func (o *orgStore) CreateWAFIPBlock(ctx context.Context, b *core.WAFIPBlock) error {
	if b.ID == "" {
		return core.ErrInvalid
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now().UTC()
	}
	b.OrgID = o.wafBlockOwner()
	if err := b.Normalize(); err != nil {
		return err
	}
	if b.ProjectID != "" {
		if _, err := o.Project(ctx, b.ProjectID); err != nil {
			return err
		}
	}
	if b.EnvironmentID != "" {
		if e, err := o.Environment(ctx, b.EnvironmentID); err != nil {
			return err
		} else if e.ProjectID != b.ProjectID {
			return core.ErrNotFound
		}
	}
	defer o.lock()()
	n := 0
	for _, x := range o.s.wafIPBlocks {
		if x.OrgID == b.OrgID && x.Active(b.CreatedAt) {
			if n++; x.ScopeID == b.ScopeID && x.Address == b.Address {
				return fmt.Errorf("%s: %w", b.Address, core.ErrConflict)
			}
		}
	}
	if n >= core.WAFMaxOrgBlocks {
		return core.ErrWAFBlockLimit{Limit: core.WAFMaxOrgBlocks}
	}
	o.s.wafIPBlocks = append(o.s.wafIPBlocks, *b)
	return nil
}

func (o *orgStore) RemoveWAFIPBlock(_ context.Context, id, by string, at time.Time) (*core.WAFIPBlock, error) {
	defer o.lock()()
	i := o.wafIPBlockAt(id)
	if i < 0 {
		return nil, notFound("IP block", id)
	}
	b := &o.s.wafIPBlocks[i]
	if !b.Active(at) {
		return nil, fmt.Errorf("IP block %s is not in force: %w", id, core.ErrConflict)
	}
	at = at.UTC()
	b.RemovedAt, b.RemovedBy = &at, by
	return cp(b), nil
}

func (o *orgStore) AddWAFIPBlockHits(_ context.Context, id string, n int64, at time.Time) error {
	defer o.lock()()
	i := o.wafIPBlockAt(id)
	if i < 0 {
		return notFound("IP block", id)
	}
	at = at.UTC()
	o.s.wafIPBlocks[i].Blocked += n
	o.s.wafIPBlocks[i].LastHitAt = &at
	return nil
}

func (o *orgStore) PruneWAFIPBlocks(_ context.Context, before time.Time) error {
	defer o.lock()()
	o.s.wafIPBlocks = slices.DeleteFunc(slices.Clone(o.s.wafIPBlocks), func(b core.WAFIPBlock) bool {
		return b.OrgID == o.wafBlockOwner() && (b.RemovedAt != nil && b.RemovedAt.Before(before) || b.ExpiresAt != nil && b.ExpiresAt.Before(before))
	})
	return nil
}
