package memstore

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type flagTables struct {
	docs          map[string]*store.FlagDocument
	versions      map[string][]store.FlagVersion
	platformFlags map[string]*store.PlatformFeatureFlag
	orgFlags      map[string]map[string]store.OrgFeatureFlag // org_id -> key -> row
}

func (t *flagTables) init() {
	if t.docs == nil {
		t.docs = map[string]*store.FlagDocument{}
		t.versions = map[string][]store.FlagVersion{}
		t.platformFlags = map[string]*store.PlatformFeatureFlag{}
		t.orgFlags = map[string]map[string]store.OrgFeatureFlag{}
	}
}

func (o *orgStore) FlagDocument(ctx context.Context, envID string) (*store.FlagDocument, error) {
	defer o.lock()()
	if d, ok := o.s.flags.docs[envID]; ok && d.OrgID == o.org {
		c := *d
		c.Document = bytes.Clone(d.Document)
		return &c, nil
	}
	return nil, notFound("flag document", envID)
}

func cloneFlagDoc(d *store.FlagDocument) *store.FlagDocument {
	if d == nil {
		return nil
	}
	c := *d
	c.Document = bytes.Clone(d.Document)
	return &c
}

func (o *orgStore) PutFlagDocument(ctx context.Context, envID string, w store.FlagWrite) (*store.FlagDocument, error) {
	defer o.lock()()
	if len(w.Document) == 0 || w.Digest == "" {
		return nil, fmt.Errorf("flags: document and digest are required: %w", core.ErrInvalid)
	}
	env, err := o.cfgEnv(envID)
	if err != nil {
		return nil, err
	}
	t := &o.s.flags
	t.init()
	cur := t.docs[envID]
	var curV int64
	if cur != nil {
		curV = cur.Version
	}
	switch {
	case w.BaseVersion == -1 && cur != nil:
		return cloneFlagDoc(cur), nil
	case w.BaseVersion >= 0 && w.BaseVersion != curV:
		return nil, fmt.Errorf("flags at version %d: %w", curV, core.ErrConflict)
	}
	if cur != nil && cur.Digest == w.Digest && bytes.Equal(cur.Document, w.Document) {
		return cloneFlagDoc(cur), nil
	}
	if w.MaxOrgBytes > 0 {
		var total int64
		for id, d := range t.docs {
			if d.OrgID == o.org && id != envID {
				total += int64(len(d.Document))
			}
		}
		if total+int64(len(w.Document)) > w.MaxOrgBytes {
			return nil, fmt.Errorf("flags quota: %w", core.ErrQuotaExceeded)
		}
	}
	at := w.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	action := w.Action
	if action == "" {
		action = "update"
	}
	d := &store.FlagDocument{OrgID: o.org, ProjectID: env.ProjectID, EnvironmentID: envID, Version: curV + 1,
		Digest: w.Digest, Document: bytes.Clone(w.Document), UpdatedAt: at, UpdatedBy: w.By}
	t.docs[envID] = d
	vs := append(t.versions[envID], store.FlagVersion{OrgID: o.org, EnvironmentID: envID, Version: d.Version, Digest: w.Digest,
		Size: len(w.Document), Action: action, SourceVersion: w.SourceVersion, CreatedAt: at, CreatedBy: w.By, Document: bytes.Clone(w.Document)})
	if w.Keep > 0 && len(vs) > w.Keep {
		vs = vs[len(vs)-w.Keep:]
	}
	t.versions[envID] = vs
	return cloneFlagDoc(d), nil
}

func (o *orgStore) FlagVersions(ctx context.Context, envID string, before int64, limit int) ([]store.FlagVersion, error) {
	defer o.lock()()
	if limit <= 0 {
		limit = 20
	}
	var out []store.FlagVersion
	vs := o.s.flags.versions[envID]
	for i := len(vs) - 1; i >= 0 && len(out) < limit; i-- {
		v := vs[i]
		if v.OrgID != o.org || (before > 0 && v.Version >= before) {
			continue
		}
		v.Document = nil
		out = append(out, v)
	}
	return out, nil
}

func (o *orgStore) FlagVersion(ctx context.Context, envID string, version int64) (*store.FlagVersion, error) {
	defer o.lock()()
	for _, v := range o.s.flags.versions[envID] {
		if v.OrgID == o.org && v.Version == version {
			c := v
			c.Document = bytes.Clone(v.Document)
			return &c, nil
		}
	}
	return nil, notFound("flag version", envID)
}

func (o *orgStore) DeleteFlags(ctx context.Context, envID string) error {
	defer o.lock()()
	if _, err := o.cfgEnv(envID); err != nil {
		return err
	}
	delete(o.s.flags.docs, envID)
	delete(o.s.flags.versions, envID)
	return nil
}

func (o *orgStore) FlagBytes(ctx context.Context) (int64, error) {
	defer o.lock()()
	var n int64
	for _, d := range o.s.flags.docs {
		if d.OrgID == o.org {
			n += int64(len(d.Document))
		}
	}
	return n, nil
}

func (o *orgStore) OrgFeatureFlags(ctx context.Context) ([]store.OrgFeatureFlag, error) {
	defer o.lock()()
	return listOrgFlagsLocked(o.s, o.org), nil
}

func listOrgFlagsLocked(s *Store, orgID string) []store.OrgFeatureFlag {
	m := s.flags.orgFlags[orgID]
	out := make([]store.OrgFeatureFlag, 0, len(m))
	for _, f := range m {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (y *system) PlatformFeatureFlags(ctx context.Context) ([]store.PlatformFeatureFlag, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.PlatformFeatureFlag, 0, len(s.flags.platformFlags))
	for _, f := range s.flags.platformFlags {
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (y *system) PlatformFeatureFlag(ctx context.Context, key string) (*store.PlatformFeatureFlag, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.flags.platformFlags[key]; ok {
		return cp(f), nil
	}
	return nil, notFound("platform feature flag", key)
}

func (y *system) PutPlatformFeatureFlag(ctx context.Context, f *store.PlatformFeatureFlag) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flags.init()
	c := *f
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = time.Now().UTC()
	}
	s.flags.platformFlags[c.Key] = &c
	f.UpdatedAt = c.UpdatedAt
	return nil
}

func (y *system) DeletePlatformFeatureFlag(ctx context.Context, key string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.flags.platformFlags[key]; !ok {
		return notFound("platform feature flag", key)
	}
	delete(s.flags.platformFlags, key)
	for _, m := range s.flags.orgFlags {
		delete(m, key)
	}
	return nil
}

func (y *system) CountOrgFeatureFlags(ctx context.Context) (map[string]int, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for _, m := range s.flags.orgFlags {
		for k := range m {
			out[k]++
		}
	}
	return out, nil
}

func (y *system) ListOrgFeatureFlagsByKey(ctx context.Context, key string, limit, offset int) ([]store.OrgFeatureFlagWithOrg, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.OrgFeatureFlagWithOrg
	for orgID, m := range s.flags.orgFlags {
		if f, ok := m[key]; ok {
			org := s.orgs[orgID]
			slug, name := "", ""
			if org != nil {
				slug, name = org.Slug, org.Name
			}
			out = append(out, store.OrgFeatureFlagWithOrg{
				OrgID: orgID, OrgSlug: slug, OrgName: name, Key: f.Key, Variant: f.Variant,
				UpdatedAt: f.UpdatedAt, UpdatedBy: f.UpdatedBy,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OrgName != out[j].OrgName {
			return out[i].OrgName < out[j].OrgName
		}
		return out[i].OrgID < out[j].OrgID
	})
	if offset < 0 {
		offset = 0
	}
	if offset >= len(out) {
		return nil, nil
	}
	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (y *system) OrgFeatureFlagsByOrg(ctx context.Context, orgID string) ([]store.OrgFeatureFlag, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.orgs[orgID]; !ok {
		return nil, notFound("org", orgID)
	}
	return listOrgFlagsLocked(s, orgID), nil
}

func (y *system) ReplaceOrgFeatureFlags(ctx context.Context, orgID string, flags []store.OrgFeatureFlag) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.orgs[orgID]; !ok {
		return notFound("org", orgID)
	}
	s.flags.init()
	m := map[string]store.OrgFeatureFlag{}
	for _, f := range flags {
		k := strings.TrimSpace(f.Key)
		if k == "" {
			continue
		}
		if f.Variant == "" {
			f.Variant = "treatment"
		}
		f.OrgID = orgID
		f.Key = k
		if f.UpdatedAt.IsZero() {
			f.UpdatedAt = time.Now().UTC()
		}
		m[k] = f
	}
	s.flags.orgFlags[orgID] = m
	return nil
}

func (y *system) SetOrgFeatureFlag(ctx context.Context, f store.OrgFeatureFlag) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	orgID := strings.TrimSpace(f.OrgID)
	key := strings.TrimSpace(f.Key)
	if orgID == "" || key == "" {
		return fmt.Errorf("org feature flag: org_id and key required: %w", core.ErrInvalid)
	}
	if _, ok := s.orgs[orgID]; !ok {
		return notFound("org", orgID)
	}
	s.flags.init()
	if s.flags.orgFlags[orgID] == nil {
		s.flags.orgFlags[orgID] = map[string]store.OrgFeatureFlag{}
	}
	v := strings.TrimSpace(f.Variant)
	if v == "" {
		v = "treatment"
	}
	f.OrgID = orgID
	f.Key = key
	f.Variant = v
	if f.UpdatedAt.IsZero() {
		f.UpdatedAt = time.Now().UTC()
	}
	s.flags.orgFlags[orgID][key] = f
	return nil
}

func (y *system) DeleteOrgFeatureFlag(ctx context.Context, orgID, key string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.flags.orgFlags[orgID]; m != nil {
		delete(m, key)
	}
	return nil
}
