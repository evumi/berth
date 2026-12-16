package flags

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	ff "github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/panel/store"
)

// EnvPusher notifies node agents when an environment's feature flags change (config.Syncer).
type EnvPusher interface {
	EnvChanged(orgID, envID string)
}

// EdgeRefresher refreshes ingress edge routes when client-exposed feature flags change.
type EdgeRefresher interface {
	RefreshRoutes(ctx context.Context) error
}

// ProjectDoc is a project environment's feature-flag document returned by the management API.
type ProjectDoc struct {
	EnvironmentID string              `json:"environment_id"`
	Version       int64               `json:"version"`
	Digest        string              `json:"digest"`
	Flags         []ff.Flag           `json:"flags"`
	Size          int                 `json:"size"`
	UpdatedAt     time.Time           `json:"updated_at"`
	UpdatedBy     string              `json:"updated_by"`
	Warnings      []configdoc.Warning `json:"warnings"`
}

// ProjectService manages per-environment feature flags for Berth tenant projects.
type ProjectService struct {
	Store   store.Store
	Pusher  EnvPusher     // nil: no agent push (tests)
	Routes  EdgeRefresher // nil: no edge refresh (tests)
	Now     func() time.Time
	Limiter *configdoc.Limiter

	notify configdoc.Notifier
}

func (s *ProjectService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *ProjectService) empty(envID string) *ProjectDoc {
	return &ProjectDoc{
		EnvironmentID: envID,
		Version:       0,
		Digest:        ff.Digest(ff.Empty),
		Flags:         []ff.Flag{},
		Size:          len(ff.Empty),
		Warnings:      []configdoc.Warning{},
	}
}

func (s *ProjectService) toDoc(d *store.FlagDocument) (*ProjectDoc, error) {
	parsed, err := ff.Parse(d.Document)
	if err != nil {
		return nil, err
	}
	warns := ff.ScanWarnings(d.Document)
	if warns == nil {
		warns = []configdoc.Warning{}
	}
	return &ProjectDoc{
		EnvironmentID: d.EnvironmentID,
		Version:       d.Version,
		Digest:        d.Digest,
		Flags:         parsed.Flags,
		Size:          len(d.Document),
		UpdatedAt:     d.UpdatedAt,
		UpdatedBy:     d.UpdatedBy,
		Warnings:      warns,
	}, nil
}

// Get returns the current feature-flag document for (orgID, envID).
func (s *ProjectService) Get(ctx context.Context, orgID, envID string) (*ProjectDoc, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Environment(ctx, envID); err != nil {
		return nil, err
	}
	d, err := os.FlagDocument(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		return s.empty(envID), nil
	}
	if err != nil {
		return nil, err
	}
	return s.toDoc(d)
}

// PutDocument replaces an environment's full flag set atomically (CAS on baseVersion).
func (s *ProjectService) PutDocument(ctx context.Context, orgID, envID string, flagList []ff.Flag, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	return s.writeDoc(ctx, orgID, envID, ff.Document{Flags: flagList}, baseVersion, "update", 0, actorID)
}

// UpsertFlag creates or updates a single flag inside an environment's document.
// Pass baseVersion = -2 to skip CAS (or >= 0 to enforce CAS).
func (s *ProjectService) UpsertFlag(ctx context.Context, orgID, envID string, flag ff.Flag, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Environment(ctx, envID); err != nil {
		return nil, nil, err
	}
	curDoc, curVer, err := s.loadCurrent(ctx, orgID, envID)
	if err != nil {
		return nil, nil, err
	}
	if baseVersion >= 0 && baseVersion != curVer {
		return nil, nil, core.ErrConflict
	}
	key := strings.TrimSpace(flag.Key)
	flag.UpdatedAt = s.now()
	flag.UpdatedBy = actorID
	next := make([]ff.Flag, 0, len(curDoc.Flags)+1)
	replaced := false
	for _, existing := range curDoc.Flags {
		if existing.Key == key {
			if strings.TrimSpace(flag.Salt) == "" {
				flag.Salt = existing.Salt
			}
			next = append(next, flag)
			replaced = true
		} else {
			next = append(next, existing)
		}
	}
	if !replaced {
		next = append(next, flag)
	}
	return s.writeDoc(ctx, orgID, envID, ff.Document{Flags: next}, curVer, "update", 0, actorID)
}

// DeleteFlag removes a single flag by key from an environment's document.
func (s *ProjectService) DeleteFlag(ctx context.Context, orgID, envID, key string, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Environment(ctx, envID); err != nil {
		return nil, nil, err
	}
	curDoc, curVer, err := s.loadCurrent(ctx, orgID, envID)
	if err != nil {
		return nil, nil, err
	}
	if baseVersion >= 0 && baseVersion != curVer {
		return nil, nil, core.ErrConflict
	}
	key = strings.TrimSpace(key)
	next := make([]ff.Flag, 0, len(curDoc.Flags))
	found := false
	for _, existing := range curDoc.Flags {
		if existing.Key == key {
			found = true
			continue
		}
		next = append(next, existing)
	}
	if !found {
		return nil, nil, core.ErrNotFound
	}
	return s.writeDoc(ctx, orgID, envID, ff.Document{Flags: next}, curVer, "update", 0, actorID)
}

// RotateSalt replaces a flag's salt (refused if running and holdout_required).
func (s *ProjectService) RotateSalt(ctx context.Context, orgID, envID, key string, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Environment(ctx, envID); err != nil {
		return nil, nil, err
	}
	curDoc, curVer, err := s.loadCurrent(ctx, orgID, envID)
	if err != nil {
		return nil, nil, err
	}
	if baseVersion >= 0 && baseVersion != curVer {
		return nil, nil, core.ErrConflict
	}
	key = strings.TrimSpace(key)
	next := make([]ff.Flag, len(curDoc.Flags))
	found := false
	for i, existing := range curDoc.Flags {
		if existing.Key == key {
			existing.Salt = ff.NewSalt()
			existing.UpdatedAt = s.now()
			existing.UpdatedBy = actorID
			found = true
		}
		next[i] = existing
	}
	if !found {
		return nil, nil, core.ErrNotFound
	}
	return s.writeDoc(ctx, orgID, envID, ff.Document{Flags: next}, curVer, "update", 0, actorID)
}

// Rollback creates a new version equal to historical version `version`.
func (s *ProjectService) Rollback(ctx context.Context, orgID, envID string, version, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	os := s.Store.Org(orgID)
	v, err := os.FlagVersion(ctx, envID, version)
	if err != nil {
		return nil, nil, err
	}
	doc, err := ff.Parse(v.Document)
	if err != nil {
		return nil, nil, err
	}
	return s.writeDoc(ctx, orgID, envID, doc, baseVersion, "rollback", version, actorID)
}

func (s *ProjectService) loadCurrent(ctx context.Context, orgID, envID string) (ff.Document, int64, error) {
	d, err := s.Store.Org(orgID).FlagDocument(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		return ff.Document{Flags: []ff.Flag{}}, 0, nil
	}
	if err != nil {
		return ff.Document{}, 0, err
	}
	parsed, err := ff.Parse(d.Document)
	if err != nil {
		return ff.Document{}, 0, err
	}
	return parsed, d.Version, nil
}

func (s *ProjectService) writeDoc(ctx context.Context, orgID, envID string, nextDoc ff.Document, baseVersion int64, action string, sourceVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Environment(ctx, envID); err != nil {
		return nil, nil, err
	}
	prevDoc, prevVer, err := s.loadCurrent(ctx, orgID, envID)
	if err != nil {
		return nil, nil, err
	}
	prevPtr := &prevDoc
	if prevVer == 0 {
		prevPtr = nil
	}
	prevEdge, _ := ff.ClientExposedDocument(prevDoc)

	normDoc, canon, err := ff.Canonical(nextDoc, prevPtr)
	if err != nil {
		return nil, nil, err
	}
	nextEdge, err := ff.ClientExposedDocument(normDoc)
	if err != nil {
		return nil, nil, &ff.FieldError{Field: "flags", Message: err.Error()}
	}
	ch := ff.Diff(prevDoc, normDoc)
	d, err := os.PutFlagDocument(ctx, envID, store.FlagWrite{
		Document:      canon,
		Digest:        ff.Digest(canon),
		BaseVersion:   baseVersion,
		Action:        action,
		SourceVersion: sourceVersion,
		By:            actorID,
		At:            s.now(),
		MaxOrgBytes:   ff.MaxOrgBytes,
		Keep:          configdoc.KeepVersions,
	})
	if err != nil {
		return nil, nil, err
	}
	if d.Version != prevVer {
		s.notify.Notify(envID)
		if s.Pusher != nil {
			s.Pusher.EnvChanged(orgID, envID)
		}
		if s.Routes != nil && !bytes.Equal(prevEdge, nextEdge) {
			_ = s.Routes.RefreshRoutes(ctx)
		}
	}
	view, err := s.toDoc(d)
	if err != nil {
		return nil, nil, err
	}
	return view, &ch, nil
}

// Versions lists historical versions newest first.
func (s *ProjectService) Versions(ctx context.Context, orgID, envID string, before int64, limit int) ([]store.FlagVersion, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Environment(ctx, envID); err != nil {
		return nil, err
	}
	return os.FlagVersions(ctx, envID, before, limit)
}

// Version returns one historical version including its document.
func (s *ProjectService) Version(ctx context.Context, orgID, envID string, n int64) (*store.FlagVersion, error) {
	return s.Store.Org(orgID).FlagVersion(ctx, envID, n)
}

// Evaluate runs the deterministic flag evaluator for the console simulator.
func (s *ProjectService) Evaluate(ctx context.Context, orgID, envID string, evalCtx ff.EvalContext, keys []string) (int64, string, map[string]ff.Result, error) {
	os := s.Store.Org(orgID)
	if _, err := os.Environment(ctx, envID); err != nil {
		return 0, "", nil, err
	}
	d, err := os.FlagDocument(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		return 0, ff.Digest(ff.Empty), ff.EvaluateAll(ff.Document{}, evalCtx, keys), nil
	}
	if err != nil {
		return 0, "", nil, err
	}
	doc, err := ff.Parse(d.Document)
	if err != nil {
		return 0, "", nil, err
	}
	return d.Version, d.Digest, ff.EvaluateAll(doc, evalCtx, keys), nil
}

// SnapshotPreview copies production's current flag document into a newly created (or approved)
// preview environment as version 1 (action=snapshot). No-op if production has no flags or preview
// already has one.
func (s *ProjectService) SnapshotPreview(ctx context.Context, orgID string, preview *core.Environment) error {
	os := s.Store.Org(orgID)
	envs, err := os.Environments(ctx, preview.ProjectID)
	if err != nil {
		return err
	}
	for _, e := range envs {
		if e.Kind != core.EnvProduction {
			continue
		}
		prod, err := os.FlagDocument(ctx, e.ID)
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = os.PutFlagDocument(ctx, preview.ID, store.FlagWrite{
			Document:    prod.Document,
			Digest:      prod.Digest,
			BaseVersion: -1,
			Action:      "snapshot",
			At:          s.now(),
			MaxOrgBytes: ff.MaxOrgBytes,
			Keep:        configdoc.KeepVersions,
		})
		if err != nil {
			return err
		}
		s.notify.Notify(preview.ID)
		return nil
	}
	return nil
}

// Drop satisfies previews.ConfigHooks (deletes a closed preview's flags and versions).
func (s *ProjectService) Drop(ctx context.Context, orgID, envID string) error {
	return s.DeleteEnv(ctx, orgID, envID)
}

// DeleteEnv deletes an environment's flag document and version history (closed preview).
func (s *ProjectService) DeleteEnv(ctx context.Context, orgID, envID string) error {
	if err := s.Store.Org(orgID).DeleteFlags(ctx, envID); err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	s.notify.Notify(envID)
	if s.Pusher != nil {
		s.Pusher.EnvChanged(orgID, envID)
	}
	return nil
}

// EnvFlags supplies canonical environment flag bytes to config.Syncer.
func (s *ProjectService) EnvFlags(ctx context.Context, orgID, _, envID string) (version int64, digest string, doc []byte, err error) {
	d, err := s.Store.Org(orgID).FlagDocument(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		return 0, ff.Digest(ff.Empty), ff.Empty, nil
	}
	if err != nil {
		return 0, "", nil, err
	}
	return d.Version, d.Digest, d.Document, nil
}

// PublicHandler serves <panel>/v1/flags, /v1/flags/{key}, and /v1/flags/evaluate authenticated
// by BERTH_CONFIG_TOKEN (for local dev and nodes without the local agent listener).
func (s *ProjectService) PublicHandler() http.Handler {
	lim := s.Limiter
	if lim == nil {
		lim = &configdoc.Limiter{}
	}
	return &ff.Handler{Source: publicFlagsSource{s}, Limiter: lim}
}

type publicFlagsSource struct{ s *ProjectService }

func (p publicFlagsSource) LookupFlags(r *http.Request, tok string) (string, ff.Snapshot, <-chan struct{}, error) {
	ctx := r.Context()
	t, err := p.s.Store.System().ConfigTokenByHash(ctx, configdoc.HashToken(tok), p.s.now())
	if errors.Is(err, core.ErrNotFound) {
		return "", ff.Snapshot{}, nil, configdoc.ErrUnauthorized
	}
	if err != nil {
		return "", ff.Snapshot{}, nil, err
	}
	os := p.s.Store.Org(t.OrgID)
	if _, err := os.Environment(ctx, t.EnvironmentID); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return "", ff.Snapshot{}, nil, configdoc.ErrUnauthorized
		}
		return "", ff.Snapshot{}, nil, err
	}
	ch := p.s.notify.Wait(t.EnvironmentID)
	d, err := os.FlagDocument(ctx, t.EnvironmentID)
	if errors.Is(err, core.ErrNotFound) {
		return t.EnvironmentID, ff.Snapshot{Version: 0, Digest: ff.Digest(ff.Empty), Doc: ff.Empty}, ch, nil
	}
	if err != nil {
		return "", ff.Snapshot{}, nil, err
	}
	return t.EnvironmentID, ff.Snapshot{Version: d.Version, Digest: d.Digest, Doc: d.Document}, ch, nil
}
