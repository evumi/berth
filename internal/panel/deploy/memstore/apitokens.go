package memstore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Project API tokens (store.APITokenStore), created on first use.

func cpToken(t *store.APIToken) *store.APIToken {
	c := *t
	c.Permissions = slices.Clone(t.Permissions)
	c.Hash = bytes.Clone(t.Hash)
	return &c
}

func (o *orgStore) CreateAPIToken(ctx context.Context, t *store.APIToken, max int) error {
	defer o.lock()()
	if t.Name == "" || len(t.Hash) == 0 || len(t.Permissions) == 0 {
		return fmt.Errorf("api token: %w", core.ErrInvalid)
	}
	env, ok := o.s.envs[t.EnvironmentID]
	if !ok || env.OrgID != o.org || env.ProjectID != t.ProjectID || env.Status == core.EnvDeleted {
		return notFound("environment", t.EnvironmentID)
	}
	if o.s.apiTokens == nil {
		o.s.apiTokens = map[string]*store.APIToken{}
	}
	n := 0
	for _, x := range o.s.apiTokens {
		if bytes.Equal(x.Hash, t.Hash) {
			return fmt.Errorf("api token: %w", core.ErrConflict)
		}
		if x.OrgID == o.org && x.ProjectID == t.ProjectID && x.RevokedAt.IsZero() {
			n++
		}
	}
	if max > 0 && n >= max {
		return fmt.Errorf("at most %d api tokens per project: %w", max, core.ErrQuotaExceeded)
	}
	if t.ID == "" {
		t.ID = ids.New("tok")
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	t.OrgID = o.org
	o.s.apiTokens[t.ID] = cpToken(t)
	return nil
}

func (o *orgStore) APITokens(ctx context.Context, projectID string) ([]store.APIToken, error) {
	defer o.lock()()
	if p, ok := o.s.projects[projectID]; !ok || p.OrgID != o.org {
		return nil, notFound("project", projectID)
	}
	out := []store.APIToken{}
	for _, x := range o.s.apiTokens {
		if x.OrgID == o.org && x.ProjectID == projectID && x.RevokedAt.IsZero() {
			out = append(out, *cpToken(x))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return out[a].ID > out[b].ID
	})
	return out, nil
}

func (o *orgStore) APIToken(ctx context.Context, id string) (*store.APIToken, error) {
	defer o.lock()()
	if x, ok := o.s.apiTokens[id]; ok && x.OrgID == o.org {
		return cpToken(x), nil
	}
	return nil, notFound("api token", id)
}

func (o *orgStore) RevokeAPIToken(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	x, ok := o.s.apiTokens[id]
	if !ok || x.OrgID != o.org {
		return notFound("api token", id)
	}
	if x.RevokedAt.IsZero() {
		x.RevokedAt = at
	}
	return nil
}

func (o *orgStore) TouchAPIToken(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	x, ok := o.s.apiTokens[id]
	if !ok || x.OrgID != o.org {
		return notFound("api token", id)
	}
	x.LastUsedAt = at
	return nil
}

func (s *system) APITokenByHash(ctx context.Context, hash []byte) (*store.APIToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.apiTokens {
		if bytes.Equal(x.Hash, hash) {
			return cpToken(x), nil
		}
	}
	return nil, notFound("api token", "")
}
