package memstore

import (
	"context"
	"encoding/json"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"sort"
)

func copyHTTPS(c *store.HTTPSConfig) *store.HTTPSConfig {
	b, _ := json.Marshal(c)
	var out store.HTTPSConfig
	_ = json.Unmarshal(b, &out)
	return &out
}

func (y *system) PlatformHTTPS(ctx context.Context) (*store.HTTPSConfig, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.platformHTTPS == nil {
		return &store.HTTPSConfig{}, nil
	}
	return copyHTTPS(s.platformHTTPS), nil
}
func (y *system) PutPlatformHTTPS(ctx context.Context, c *store.HTTPSConfig) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.OrgID != "" {
		return core.ErrInvalid
	}
	var version int64
	if s.platformHTTPS != nil {
		version = s.platformHTTPS.Version
	}
	if c.Version != version {
		return core.ErrConflict
	}
	c.Version++
	s.platformHTTPS = copyHTTPS(c)
	return nil
}

func (o *orgStore) OrgHTTPS(ctx context.Context) (*store.HTTPSConfig, error) {
	defer o.lock()()
	if c := o.s.orgHTTPS[o.org]; c != nil {
		return copyHTTPS(c), nil
	}
	return &store.HTTPSConfig{OrgID: o.org}, nil
}

func (o *orgStore) PutOrgHTTPS(ctx context.Context, c *store.HTTPSConfig) error {
	defer o.lock()()
	if o.s.orgHTTPS == nil {
		o.s.orgHTTPS = map[string]*store.HTTPSConfig{}
	}
	old := o.s.orgHTTPS[o.org]
	version := int64(0)
	if old != nil {
		version = old.Version
	}
	if c.Version != version {
		return core.ErrConflict
	}
	c.OrgID = o.org
	c.Version++
	o.s.orgHTTPS[o.org] = copyHTTPS(c)
	return nil
}

func (o *orgStore) ProjectHTTPS(ctx context.Context, id string) (*store.HTTPSConfig, error) {
	defer o.lock()()
	if _, err := o.capProject(id); err != nil {
		return nil, err
	}
	if c := o.s.projectHTTPS[id]; c != nil && c.OrgID == o.org {
		return copyHTTPS(c), nil
	}
	return &store.HTTPSConfig{OrgID: o.org, ProjectID: id}, nil
}

func (o *orgStore) PutProjectHTTPS(ctx context.Context, c *store.HTTPSConfig) error {
	defer o.lock()()
	if _, err := o.capProject(c.ProjectID); err != nil {
		return err
	}
	if o.s.projectHTTPS == nil {
		o.s.projectHTTPS = map[string]*store.HTTPSConfig{}
	}
	old := o.s.projectHTTPS[c.ProjectID]
	version := int64(0)
	if old != nil {
		version = old.Version
	}
	if c.Version != version {
		return core.ErrConflict
	}
	c.OrgID = o.org
	c.Version++
	o.s.projectHTTPS[c.ProjectID] = copyHTTPS(c)
	return nil
}

func (y *system) HTTPSOrgs(ctx context.Context) ([]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	seen := map[string]bool{}
	for org := range s.orgHTTPS {
		if !seen[org] {
			out = append(out, org)
			seen[org] = true
		}
	}
	sort.Strings(out)
	return out, nil
}

// HTTPSProjects is deprecated; kept for backward compat in T1.
func (y *system) HTTPSProjects(ctx context.Context) ([][2]string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := [][2]string{}
	for _, c := range s.projectHTTPS {
		if p := s.projects[c.ProjectID]; p != nil && p.OrgID == c.OrgID {
			out = append(out, [2]string{c.OrgID, c.ProjectID})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1] < out[j][1] })
	return out, nil
}
