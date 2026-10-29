package memstore

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// GitHub Actions builds and registry credentials (store.RemoteBuildStore), as the sqlite store.

func (o *orgStore) CreateRemoteBuild(ctx context.Context, b *core.RemoteBuild) error {
	defer o.lock()()
	if b.DeploymentID == "" || b.RepoID == 0 || b.WorkflowPath == "" || b.SourceSHA == "" || b.ImageRepo == "" ||
		b.Status == "" || b.DeadlineAt.IsZero() {
		return fmt.Errorf("remote build: %w", core.ErrInvalid)
	}
	d, ok := o.s.deployments[b.DeploymentID]
	if !ok || d.OrgID != o.org {
		return notFound("deployment", b.DeploymentID)
	}
	if o.s.remoteBuilds == nil {
		o.s.remoteBuilds = map[string]*core.RemoteBuild{}
	}
	for _, x := range o.s.remoteBuilds {
		if x.DeploymentID == b.DeploymentID || x.ID == b.ID {
			return fmt.Errorf("remote build: %w", core.ErrConflict)
		}
	}
	if b.ID == "" {
		b.ID = ids.New("rb")
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now().UTC()
	}
	b.UpdatedAt = b.CreatedAt
	b.ServiceID, b.EnvironmentID, b.OrgID = d.ServiceID, d.EnvironmentID, o.org
	o.s.remoteBuilds[b.ID] = cp(b)
	return nil
}

func (o *orgStore) RemoteBuild(ctx context.Context, id string) (*core.RemoteBuild, error) {
	defer o.lock()()
	if b, ok := o.s.remoteBuilds[id]; ok && b.OrgID == o.org {
		return cp(b), nil
	}
	return nil, notFound("remote build", id)
}

func (o *orgStore) RemoteBuildForDeployment(ctx context.Context, deploymentID string) (*core.RemoteBuild, error) {
	defer o.lock()()
	for _, b := range o.s.remoteBuilds {
		if b.OrgID == o.org && b.DeploymentID == deploymentID {
			return cp(b), nil
		}
	}
	return nil, notFound("remote build of deployment", deploymentID)
}

func (o *orgStore) RemoteBuildByRun(ctx context.Context, repoID, runID int64) (*core.RemoteBuild, error) {
	defer o.lock()()
	var best *core.RemoteBuild
	for _, b := range o.s.remoteBuilds {
		if runID != 0 && b.OrgID == o.org && b.RepoID == repoID && b.RunID == runID && (best == nil || b.CreatedAt.After(best.CreatedAt)) {
			best = b
		}
	}
	if best == nil {
		return nil, notFound("remote build of run", fmt.Sprint(runID))
	}
	return cp(best), nil
}

func (o *orgStore) UpdateRemoteBuild(ctx context.Context, b *core.RemoteBuild, from core.RemoteBuildStatus) error {
	defer o.lock()()
	if b.Status == "" {
		return fmt.Errorf("remote build: %w", core.ErrInvalid)
	}
	x, ok := o.s.remoteBuilds[b.ID]
	if !ok || x.OrgID != o.org {
		return notFound("remote build", b.ID)
	}
	if x.Status != from {
		return fmt.Errorf("remote build %s is no longer %s: %w", b.ID, from, core.ErrConflict)
	}
	b.UpdatedAt = time.Now().UTC()
	x.Repo, x.DispatchRef, x.BuiltSHA, x.RunID, x.RunAttempt, x.RunURL = b.Repo, b.DispatchRef, b.BuiltSHA, b.RunID, b.RunAttempt, b.RunURL
	x.RunnerEnv, x.ImageDigest, x.Status, x.Error, x.DeadlineAt, x.UpdatedAt = b.RunnerEnv, b.ImageDigest, b.Status, b.Error, b.DeadlineAt, b.UpdatedAt
	return nil
}

func (s *system) RemoteBuildOrg(ctx context.Context, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.remoteBuilds[id]; ok {
		return b.OrgID, nil
	}
	return "", notFound("remote build", id)
}

func (s *system) OpenRemoteBuilds(ctx context.Context) ([][2]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var bs []*core.RemoteBuild
	for _, b := range s.remoteBuilds {
		if b.Status.Waiting() || b.Status == core.RemoteReady {
			bs = append(bs, b)
		}
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].CreatedAt.Before(bs[j].CreatedAt) })
	var out [][2]string
	for _, b := range bs {
		out = append(out, [2]string{b.OrgID, b.ID})
	}
	return out, nil
}

func (s *system) UseBuildToken(ctx context.Context, jti string, expires, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if jti == "" {
		return fmt.Errorf("build token: %w", core.ErrInvalid)
	}
	if s.buildTokens == nil {
		s.buildTokens = map[string]time.Time{}
	}
	for k, exp := range s.buildTokens {
		if exp.Before(now) {
			delete(s.buildTokens, k)
		}
	}
	if _, seen := s.buildTokens[jti]; seen {
		return fmt.Errorf("build token: %w", core.ErrConflict)
	}
	s.buildTokens[jti] = expires
	return nil
}

type regCred struct {
	c      core.RegistryCredential
	sealed store.SealedSecret
}

func cpSealed(s store.SealedSecret) store.SealedSecret {
	return store.SealedSecret{Cipher: bytes.Clone(s.Cipher), Nonce: bytes.Clone(s.Nonce)}
}

func validRegCred(c *core.RegistryCredential) error {
	if c.ID == "" || c.Name == "" || c.Server == "" || c.Username == "" {
		return fmt.Errorf("registry credential: %w", core.ErrInvalid)
	}
	return nil
}

func (o *orgStore) CreateRegistryCredential(ctx context.Context, c *core.RegistryCredential, sealed store.SealedSecret) error {
	defer o.lock()()
	if err := validRegCred(c); err != nil {
		return err
	}
	if len(sealed.Cipher) == 0 || len(sealed.Nonce) == 0 {
		return fmt.Errorf("registry credential password: %w", core.ErrInvalid)
	}
	if o.s.regCreds == nil {
		o.s.regCreds = map[string]*regCred{}
	}
	for _, x := range o.s.regCreds {
		if x.c.ID == c.ID || x.c.OrgID == o.org && x.c.Name == c.Name {
			return fmt.Errorf("registry credential: %w", core.ErrConflict)
		}
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	c.UpdatedAt, c.OrgID = c.CreatedAt, o.org
	o.s.regCreds[c.ID] = &regCred{c: *c, sealed: cpSealed(sealed)}
	return nil
}

func (o *orgStore) RegistryCredentials(ctx context.Context) ([]core.RegistryCredential, error) {
	defer o.lock()()
	out := []core.RegistryCredential{}
	for _, x := range o.s.regCreds {
		if x.c.OrgID == o.org {
			out = append(out, x.c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (o *orgStore) regCredLocked(id string) (*regCred, error) {
	if x, ok := o.s.regCreds[id]; ok && x.c.OrgID == o.org {
		return x, nil
	}
	return nil, notFound("registry credential", id)
}

func (o *orgStore) RegistryCredential(ctx context.Context, id string) (*core.RegistryCredential, error) {
	defer o.lock()()
	x, err := o.regCredLocked(id)
	if err != nil {
		return nil, err
	}
	c := x.c
	return &c, nil
}

func (o *orgStore) RegistryCredentialSecret(ctx context.Context, id string) (store.SealedSecret, error) {
	defer o.lock()()
	x, err := o.regCredLocked(id)
	if err != nil {
		return store.SealedSecret{}, err
	}
	return cpSealed(x.sealed), nil
}

func (o *orgStore) UpdateRegistryCredential(ctx context.Context, c *core.RegistryCredential, sealed *store.SealedSecret) error {
	defer o.lock()()
	if err := validRegCred(c); err != nil {
		return err
	}
	x, err := o.regCredLocked(c.ID)
	if err != nil {
		return err
	}
	for id, other := range o.s.regCreds {
		if id != c.ID && other.c.OrgID == o.org && other.c.Name == c.Name {
			return fmt.Errorf("registry credential: %w", core.ErrConflict)
		}
	}
	if sealed != nil {
		if len(sealed.Cipher) == 0 || len(sealed.Nonce) == 0 {
			return fmt.Errorf("registry credential password: %w", core.ErrInvalid)
		}
		x.sealed, x.c.Last4 = cpSealed(*sealed), c.Last4
	}
	c.UpdatedAt = time.Now().UTC()
	x.c.Name, x.c.Server, x.c.Username, x.c.UpdatedAt = c.Name, c.Server, c.Username, c.UpdatedAt
	return nil
}

func (o *orgStore) DeleteRegistryCredential(ctx context.Context, id string) error {
	defer o.lock()()
	if _, err := o.regCredLocked(id); err != nil {
		return err
	}
	for _, sv := range o.s.services {
		if sv.OrgID == o.org && (sv.Source.RegistryCredentialID == id || sv.Build.Actions != nil && sv.Build.Actions.RegistryCredentialID == id) {
			return fmt.Errorf("registry credential is used by a service: %w", core.ErrConflict)
		}
	}
	delete(o.s.regCreds, id)
	return nil
}
