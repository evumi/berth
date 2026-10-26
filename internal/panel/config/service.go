// Package config is the panel side of project config (ARCHITECTURE "Config"): validated,
// versioned JSON documents per (project, environment), the per-environment read tokens, the
// public /v1/config fallback, and pushing documents to the agents that host each environment.
package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Sealer seals and opens org secrets (*secrets.Box).
type Sealer interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// Pusher brings agents up to date after a change (*Syncer); nil in tests without agents.
type Pusher interface {
	EnvChanged(orgID, envID string)
}

// TokenPurpose is the SealOrgSecret purpose of config tokens (id: the environment id).
const TokenPurpose = "config-token"

// RotationGrace is how long a rotated token keeps working.
const RotationGrace = 10 * time.Minute

// Service implements the management operations. It is safe for concurrent use.
type Service struct {
	Store  store.Store
	Box    Sealer
	Pusher Pusher
	Now    func() time.Time
	Log    *slog.Logger

	// MaxOrgBytes and Keep default to configdoc.MaxOrgBytes and configdoc.KeepVersions.
	MaxOrgBytes int64
	Keep        int

	notify configdoc.Notifier
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// Doc is a document as the API shows it: version 0 with {} before the first write.
type Doc struct {
	store.ConfigDocument
	Size     int
	Warnings []configdoc.Warning
}

// Change summarizes a write for the audit log (key names only).
type Change struct {
	BaseVersion             int64
	Added, Removed, Changed []string
}

func empty(envID string) *store.ConfigDocument {
	return &store.ConfigDocument{EnvironmentID: envID, Digest: configdoc.Digest(configdoc.Empty), Document: configdoc.Empty}
}

func view(d *store.ConfigDocument) *Doc {
	return &Doc{ConfigDocument: *d, Size: len(d.Document), Warnings: configdoc.Scan(d.Document)}
}

// env loads an environment of the org (core.ErrNotFound for other orgs and closed previews).
func env(ctx context.Context, os store.OrgStore, envID string) (*core.Environment, error) {
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if e.Status == core.EnvDeleted {
		return nil, fmt.Errorf("environment %s is deleted: %w", envID, core.ErrNotFound)
	}
	return e, nil
}

// Get returns the environment's current document.
func (s *Service) Get(ctx context.Context, orgID, envID string) (*Doc, error) {
	os := s.Store.Org(orgID)
	if _, err := env(ctx, os, envID); err != nil {
		return nil, err
	}
	d, err := os.ConfigDocument(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		d, err = empty(envID), nil
	}
	if err != nil {
		return nil, err
	}
	return view(d), nil
}

// Put validates raw and stores it as the next version. Validation errors are
// *configdoc.FieldError; a stale base is core.ErrConflict, the org cap core.ErrQuotaExceeded.
func (s *Service) Put(ctx context.Context, orgID, envID string, raw []byte, base int64, by string) (*Doc, *Change, error) {
	doc, err := configdoc.Canonical(raw, "document")
	if err != nil {
		return nil, nil, err
	}
	return s.write(ctx, orgID, envID, doc, base, by, "update", 0)
}

// Rollback stores the document of an earlier version as the next version.
func (s *Service) Rollback(ctx context.Context, orgID, envID string, version, base int64, by string) (*Doc, *Change, error) {
	os := s.Store.Org(orgID)
	if _, err := env(ctx, os, envID); err != nil {
		return nil, nil, err
	}
	v, err := os.ConfigVersion(ctx, envID, version)
	if err != nil {
		return nil, nil, err
	}
	return s.write(ctx, orgID, envID, v.Document, base, by, "rollback", version)
}

func (s *Service) write(ctx context.Context, orgID, envID string, doc []byte, base int64, by, action string, source int64) (*Doc, *Change, error) {
	os := s.Store.Org(orgID)
	if _, err := env(ctx, os, envID); err != nil {
		return nil, nil, err
	}
	old := configdoc.Empty
	if cur, err := os.ConfigDocument(ctx, envID); err == nil {
		old = cur.Document
	}
	max, keep := s.MaxOrgBytes, s.Keep
	if max == 0 {
		max = configdoc.MaxOrgBytes
	}
	if keep == 0 {
		keep = configdoc.KeepVersions
	}
	d, err := os.PutConfigDocument(ctx, envID, store.ConfigWrite{Document: doc, Digest: configdoc.Digest(doc), BaseVersion: base,
		Action: action, SourceVersion: source, By: by, At: s.now(), MaxOrgBytes: max, Keep: keep})
	if err != nil {
		return nil, nil, err
	}
	ch := &Change{BaseVersion: base}
	ch.Added, ch.Removed, ch.Changed = configdoc.Diff(old, d.Document)
	if d.Version != base { // something was written
		s.changed(orgID, envID)
	}
	return view(d), ch, nil
}

// Versions lists versions newest first.
func (s *Service) Versions(ctx context.Context, orgID, envID string, before int64, limit int) ([]store.ConfigVersion, error) {
	os := s.Store.Org(orgID)
	if _, err := env(ctx, os, envID); err != nil {
		return nil, err
	}
	return os.ConfigVersions(ctx, envID, before, limit)
}

// Version returns one version with its document.
func (s *Service) Version(ctx context.Context, orgID, envID string, n int64) (*store.ConfigVersion, error) {
	os := s.Store.Org(orgID)
	if _, err := env(ctx, os, envID); err != nil {
		return nil, err
	}
	return os.ConfigVersion(ctx, envID, n)
}

// SnapshotPreview gives a new preview a copy of production's current document. It does nothing
// when the preview has a document already (events repeat; a reopened preview keeps its own) or
// production has none.
func (s *Service) SnapshotPreview(ctx context.Context, orgID string, preview *core.Environment) error {
	os := s.Store.Org(orgID)
	envs, err := os.Environments(ctx, preview.ProjectID)
	if err != nil {
		return err
	}
	for _, e := range envs {
		if e.Kind != core.EnvProduction {
			continue
		}
		prod, err := os.ConfigDocument(ctx, e.ID)
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = os.PutConfigDocument(ctx, preview.ID, store.ConfigWrite{Document: prod.Document, Digest: prod.Digest, BaseVersion: -1,
			Action: "snapshot", SourceVersion: prod.Version, By: "", At: s.now(), MaxOrgBytes: s.maxOrg(), Keep: configdoc.KeepVersions})
		if errors.Is(err, core.ErrQuotaExceeded) {
			s.log().Warn("preview config not copied: the org's config quota is full", "org", orgID, "environment", preview.ID)
			return nil
		}
		if err != nil {
			return err
		}
		s.changed(orgID, preview.ID)
		return nil
	}
	return nil
}

func (s *Service) maxOrg() int64 {
	if s.MaxOrgBytes > 0 {
		return s.MaxOrgBytes
	}
	return configdoc.MaxOrgBytes
}

// Drop deletes an environment's document, versions and token (a closed preview).
func (s *Service) Drop(ctx context.Context, orgID, envID string) error {
	if err := s.Store.Org(orgID).DeleteConfig(ctx, envID); err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	s.changed(orgID, envID)
	return nil
}

func (s *Service) changed(orgID, envID string) {
	s.notify.Notify(envID)
	if s.Pusher != nil {
		s.Pusher.EnvChanged(orgID, envID)
	}
}

// ---- tokens ----

// Token returns the environment's token in plain text, creating one on first use. Only the
// deploy path calls it (the token goes into the container env over mTLS, rule 3's channel).
func (s *Service) Token(ctx context.Context, orgID, envID string) (string, error) {
	os := s.Store.Org(orgID)
	t, err := os.ConfigToken(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		nt, plain, nerr := s.newToken(ctx, orgID, envID)
		if nerr != nil {
			return "", nerr
		}
		if t, err = os.CreateConfigToken(ctx, nt); err != nil {
			return "", err
		}
		if string(t.Hash) == string(nt.Hash) {
			s.changed(orgID, envID) // agents learn the new hash
			return plain, nil
		}
	}
	if err != nil {
		return "", err
	}
	pt, err := s.Box.OpenOrgSecret(ctx, orgID, TokenPurpose, envID, t.Cipher, t.Nonce)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

func (s *Service) newToken(ctx context.Context, orgID, envID string) (*store.ConfigToken, string, error) {
	plain, err := configdoc.NewToken()
	if err != nil {
		return nil, "", err
	}
	c, n, err := s.Box.SealOrgSecret(ctx, orgID, TokenPurpose, envID, []byte(plain))
	if err != nil {
		return nil, "", err
	}
	return &store.ConfigToken{EnvironmentID: envID, Hash: configdoc.HashToken(plain), Cipher: c, Nonce: n, CreatedAt: s.now()}, plain, nil
}

// Tokens lists the project's tokens (metadata only).
func (s *Service) Tokens(ctx context.Context, orgID, projectID string) ([]store.ConfigToken, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Project(ctx, projectID); err != nil {
		return nil, err
	}
	return os.ConfigTokens(ctx, projectID)
}

// Rotate replaces the token of each environment (of the project) that has one; the old token
// keeps working for RotationGrace. It returns the environments rotated.
func (s *Service) Rotate(ctx context.Context, orgID, projectID string, envIDs []string) ([]string, error) {
	os := s.Store.Org(orgID)
	var done []string
	for _, id := range envIDs {
		e, err := os.Environment(ctx, id)
		if err != nil {
			return done, err
		}
		if e.ProjectID != projectID {
			return done, fmt.Errorf("environment %s: %w", id, core.ErrNotFound)
		}
		nt, _, err := s.newToken(ctx, orgID, id)
		if err != nil {
			return done, err
		}
		err = os.RotateConfigToken(ctx, nt, s.now().Add(RotationGrace))
		if errors.Is(err, core.ErrNotFound) {
			continue // never deployed: no token yet, the first deployment creates one
		}
		if err != nil {
			return done, err
		}
		done = append(done, id)
		s.changed(orgID, id)
	}
	return done, nil
}
