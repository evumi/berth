package memstore

import (
	"context"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

func (o *orgStore) CreateShareLink(ctx context.Context, l *core.ShareLink) error {
	defer o.lock()()
	if e, ok := o.s.envs[l.EnvironmentID]; !ok || e.OrgID != o.org {
		return notFound("environment", l.EnvironmentID)
	}
	if l.ID == "" {
		l.ID = ids.New("shr")
	}
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now()
	}
	l.OrgID = o.org
	if o.s.shares == nil {
		o.s.shares = map[string]*core.ShareLink{}
	}
	if _, dup := o.s.shares[l.ID]; dup {
		return core.ErrConflict
	}
	o.s.shares[l.ID] = cp(l)
	return nil
}

func (o *orgStore) ShareLink(ctx context.Context, id string) (*core.ShareLink, error) {
	defer o.lock()()
	if l, ok := o.s.shares[id]; ok && l.OrgID == o.org {
		return cp(l), nil
	}
	return nil, notFound("share link", id)
}

func (o *orgStore) ShareLinks(ctx context.Context, environmentID string, since time.Time) ([]core.ShareLink, error) {
	defer o.lock()()
	var out []core.ShareLink
	for _, l := range o.s.shares {
		if l.OrgID != o.org || l.EnvironmentID != environmentID || !l.ExpiresAt.After(since) ||
			(l.RevokedAt != nil && !l.RevokedAt.After(since)) {
			continue
		}
		out = append(out, *l)
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return out[a].ID > out[b].ID
	})
	return out, nil
}

func (o *orgStore) RevokeShareLink(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	l, ok := o.s.shares[id]
	if !ok || l.OrgID != o.org {
		return notFound("share link", id)
	}
	if l.RevokedAt == nil {
		t := at
		l.RevokedAt = &t
	}
	return nil
}

func (y *system) RevokedShareLinks(ctx context.Context, now time.Time) ([]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, l := range s.shares {
		if l.RevokedAt != nil && l.ExpiresAt.After(now) {
			out = append(out, l.ID)
		}
	}
	sort.Strings(out)
	return out, nil
}
