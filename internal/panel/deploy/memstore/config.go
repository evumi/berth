package memstore

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type configTables struct {
	docs     map[string]*store.ConfigDocument // env id
	versions map[string][]store.ConfigVersion // env id, oldest first
	tokens   map[string]*store.ConfigToken    // env id
}

func (t *configTables) init() {
	if t.docs == nil {
		t.docs, t.versions, t.tokens = map[string]*store.ConfigDocument{}, map[string][]store.ConfigVersion{}, map[string]*store.ConfigToken{}
	}
}

func (o *orgStore) cfgEnv(id string) (*core.Environment, error) {
	if e, ok := o.s.envs[id]; ok && e.OrgID == o.org {
		return e, nil
	}
	return nil, notFound("environment", id)
}

func (o *orgStore) ConfigDocument(ctx context.Context, envID string) (*store.ConfigDocument, error) {
	defer o.lock()()
	if d, ok := o.s.cfg.docs[envID]; ok && d.OrgID == o.org {
		c := *d
		c.Document = bytes.Clone(d.Document)
		return &c, nil
	}
	return nil, notFound("config document", envID)
}

func (o *orgStore) PutConfigDocument(ctx context.Context, envID string, w store.ConfigWrite) (*store.ConfigDocument, error) {
	defer o.lock()()
	env, err := o.cfgEnv(envID)
	if err != nil {
		return nil, err
	}
	t := &o.s.cfg
	t.init()
	cur := t.docs[envID]
	var curV int64
	if cur != nil {
		curV = cur.Version
	}
	switch {
	case w.BaseVersion == -1 && cur != nil:
		return cp(cur), nil
	case w.BaseVersion >= 0 && w.BaseVersion != curV:
		return nil, fmt.Errorf("config at version %d: %w", curV, core.ErrConflict)
	}
	if cur != nil && cur.Digest == w.Digest {
		return cp(cur), nil
	}
	if w.MaxOrgBytes > 0 {
		var total int64
		for id, d := range t.docs {
			if d.OrgID == o.org && id != envID {
				total += int64(len(d.Document))
			}
		}
		if total+int64(len(w.Document)) > w.MaxOrgBytes {
			return nil, fmt.Errorf("config quota: %w", core.ErrQuotaExceeded)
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
	d := &store.ConfigDocument{OrgID: o.org, ProjectID: env.ProjectID, EnvironmentID: envID, Version: curV + 1,
		Digest: w.Digest, Document: bytes.Clone(w.Document), UpdatedAt: at, UpdatedBy: w.By}
	t.docs[envID] = d
	vs := append(t.versions[envID], store.ConfigVersion{OrgID: o.org, EnvironmentID: envID, Version: d.Version, Digest: w.Digest,
		Size: len(w.Document), Action: action, SourceVersion: w.SourceVersion, CreatedAt: at, CreatedBy: w.By, Document: bytes.Clone(w.Document)})
	if w.Keep > 0 && len(vs) > w.Keep {
		vs = vs[len(vs)-w.Keep:]
	}
	t.versions[envID] = vs
	return cp(d), nil
}

func (o *orgStore) ConfigVersions(ctx context.Context, envID string, before int64, limit int) ([]store.ConfigVersion, error) {
	defer o.lock()()
	if limit <= 0 {
		limit = 20
	}
	var out []store.ConfigVersion
	vs := o.s.cfg.versions[envID]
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

func (o *orgStore) ConfigVersion(ctx context.Context, envID string, version int64) (*store.ConfigVersion, error) {
	defer o.lock()()
	for _, v := range o.s.cfg.versions[envID] {
		if v.OrgID == o.org && v.Version == version {
			c := v
			c.Document = bytes.Clone(v.Document)
			return &c, nil
		}
	}
	return nil, notFound("config version", envID)
}

func (o *orgStore) DeleteConfig(ctx context.Context, envID string) error {
	defer o.lock()()
	if _, err := o.cfgEnv(envID); err != nil {
		return err
	}
	delete(o.s.cfg.docs, envID)
	delete(o.s.cfg.versions, envID)
	delete(o.s.cfg.tokens, envID)
	return nil
}

func (o *orgStore) ConfigBytes(ctx context.Context) (int64, error) {
	defer o.lock()()
	var n int64
	for _, d := range o.s.cfg.docs {
		if d.OrgID == o.org {
			n += int64(len(d.Document))
		}
	}
	return n, nil
}

func (o *orgStore) ConfigToken(ctx context.Context, envID string) (*store.ConfigToken, error) {
	defer o.lock()()
	if t, ok := o.s.cfg.tokens[envID]; ok && t.OrgID == o.org {
		return cp(t), nil
	}
	return nil, notFound("config token", envID)
}

func (o *orgStore) ConfigTokens(ctx context.Context, projectID string) ([]store.ConfigToken, error) {
	defer o.lock()()
	var out []store.ConfigToken
	for _, t := range o.s.cfg.tokens {
		if t.OrgID == o.org && t.ProjectID == projectID {
			out = append(out, *t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EnvironmentID < out[j].EnvironmentID })
	return out, nil
}

func (o *orgStore) CreateConfigToken(ctx context.Context, tok *store.ConfigToken) (*store.ConfigToken, error) {
	defer o.lock()()
	env, err := o.cfgEnv(tok.EnvironmentID)
	if err != nil {
		return nil, err
	}
	t := &o.s.cfg
	t.init()
	if cur, ok := t.tokens[env.ID]; ok {
		return cp(cur), nil
	}
	c := cp(tok)
	c.OrgID, c.ProjectID = o.org, env.ProjectID
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	t.tokens[env.ID] = c
	return cp(c), nil
}

func (o *orgStore) RotateConfigToken(ctx context.Context, tok *store.ConfigToken, until time.Time) error {
	defer o.lock()()
	cur, ok := o.s.cfg.tokens[tok.EnvironmentID]
	if !ok || cur.OrgID != o.org {
		return notFound("config token", tok.EnvironmentID)
	}
	cur.PrevHash, cur.PrevValidUntil = cur.Hash, until
	cur.Hash, cur.Cipher, cur.Nonce, cur.CreatedAt = tok.Hash, tok.Cipher, tok.Nonce, tok.CreatedAt
	return nil
}

func (y *system) ConfigTokenByHash(ctx context.Context, hash []byte, at time.Time) (*store.ConfigToken, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.cfg.tokens {
		if bytes.Equal(t.Hash, hash) || (bytes.Equal(t.PrevHash, hash) && t.PrevValidUntil.After(at)) {
			return cp(t), nil
		}
	}
	return nil, notFound("config token", "")
}
