package flags

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	ff "github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/panel/store"
)

// ConfigPusher is notified when an environment's feature-flag document changes (*config.Syncer).
type ConfigPusher interface {
	EnvChanged(orgID, envID string)
}

// RouteRefresher triggers a Berth Edge table push when client_exposed flags change (*routing.Refresher).
type RouteRefresher interface {
	RefreshRoutes(ctx context.Context) error
}

// ProjectService manages per-(project, environment) feature flag documents, version history,
// evaluation, preview snapshots, and agent/edge push notifications.
type ProjectService struct {
	Store   store.Store
	Pusher  ConfigPusher
	Routes  RouteRefresher
	Limiter *configdoc.Limiter
	Now     func() time.Time

	notify configdoc.Notifier
}

// ProjectDoc is the panel view of one environment's current feature-flag document.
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

func activeEnv(ctx context.Context, os store.OrgStore, envID string) (*core.Environment, error) {
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if e.Status.RemovesData() {
		return nil, core.ErrNotFound
	}
	return e, nil
}

// Get returns the current feature-flag document for (orgID, envID).
func (s *ProjectService) Get(ctx context.Context, orgID, envID string) (*ProjectDoc, error) {
	os := s.Store.Org(orgID)
	if _, err := activeEnv(ctx, os, envID); err != nil {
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
	return s.mutateDoc(ctx, orgID, envID, baseVersion, "update", 0, actorID, func(_ store.OrgStore, _ ff.Document) (ff.Document, error) {
		return ff.Document{Flags: flagList}, nil
	})
}

// UpsertFlag creates or updates a single flag inside an environment's document.
// Pass baseVersion = -2 to serialize without caller CAS (or >= 0 to enforce CAS).
func (s *ProjectService) UpsertFlag(ctx context.Context, orgID, envID string, flag ff.Flag, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	return s.mutateDoc(ctx, orgID, envID, baseVersion, "update", 0, actorID, func(_ store.OrgStore, curDoc ff.Document) (ff.Document, error) {
		key := strings.TrimSpace(flag.Key)
		next := make([]ff.Flag, 0, len(curDoc.Flags)+1)
		replaced := false
		for _, existing := range curDoc.Flags {
			if existing.Key == key {
				cp := flag
				if strings.TrimSpace(cp.Salt) == "" {
					cp.Salt = existing.Salt
				}
				next = append(next, cp)
				replaced = true
			} else {
				next = append(next, existing)
			}
		}
		if !replaced {
			next = append(next, flag)
		}
		return ff.Document{Flags: next}, nil
	})
}

// DeleteFlag removes a single flag by key from an environment's document.
func (s *ProjectService) DeleteFlag(ctx context.Context, orgID, envID, key string, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	target := strings.TrimSpace(key)
	return s.mutateDoc(ctx, orgID, envID, baseVersion, "update", 0, actorID, func(_ store.OrgStore, curDoc ff.Document) (ff.Document, error) {
		next := make([]ff.Flag, 0, len(curDoc.Flags))
		found := false
		for _, existing := range curDoc.Flags {
			if existing.Key == target {
				found = true
				continue
			}
			next = append(next, existing)
		}
		if !found {
			return ff.Document{}, core.ErrNotFound
		}
		return ff.Document{Flags: next}, nil
	})
}

// RotateSalt replaces a flag's salt (refused if running and holdout_required).
func (s *ProjectService) RotateSalt(ctx context.Context, orgID, envID, key string, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	target := strings.TrimSpace(key)
	return s.mutateDoc(ctx, orgID, envID, baseVersion, "update", 0, actorID, func(_ store.OrgStore, curDoc ff.Document) (ff.Document, error) {
		next := make([]ff.Flag, len(curDoc.Flags))
		found := false
		for i, existing := range curDoc.Flags {
			if existing.Key == target {
				existing.Salt = ff.NewSalt()
				found = true
			}
			next[i] = existing
		}
		if !found {
			return ff.Document{}, core.ErrNotFound
		}
		return ff.Document{Flags: next}, nil
	})
}

// Rollback creates a new version equal to historical version `version`.
func (s *ProjectService) Rollback(ctx context.Context, orgID, envID string, version, baseVersion int64, actorID string) (*ProjectDoc, *ff.Change, error) {
	return s.mutateDoc(ctx, orgID, envID, baseVersion, "rollback", version, actorID, func(os store.OrgStore, _ ff.Document) (ff.Document, error) {
		v, err := os.FlagVersion(ctx, envID, version)
		if err != nil {
			return ff.Document{}, err
		}
		return ff.Parse(v.Document)
	})
}

func loadCurrentFrom(ctx context.Context, os store.OrgStore, envID string) (ff.Document, int64, error) {
	d, err := os.FlagDocument(ctx, envID)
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

func stripFlagAttribution(f ff.Flag) []byte {
	f.UpdatedAt = time.Time{}
	f.UpdatedBy = ""
	b, _ := json.Marshal(f)
	return b
}

// stampAttribution preserves existing UpdatedAt/UpdatedBy on unchanged flags and unconditionally
// stamps server time & actorID on newly added or modified flags (never trusting caller fields).
func stampAttribution(prev, next ff.Document, at time.Time, actorID string) ff.Document {
	prevByKey := make(map[string]ff.Flag, len(prev.Flags))
	for _, pf := range prev.Flags {
		prevByKey[pf.Key] = pf
	}
	out := make([]ff.Flag, len(next.Flags))
	for i, nf := range next.Flags {
		k := strings.TrimSpace(nf.Key)
		if pf, ok := prevByKey[k]; ok {
			// Normalize for comparison after copying existing salt if omitted.
			cmp := nf
			if strings.TrimSpace(cmp.Salt) == "" {
				cmp.Salt = pf.Salt
			}
			cmp = ff.NormalizeFlag(cmp)
			if bytes.Equal(stripFlagAttribution(pf), stripFlagAttribution(cmp)) {
				nf.UpdatedAt = pf.UpdatedAt
				nf.UpdatedBy = pf.UpdatedBy
				out[i] = nf
				continue
			}
		}
		nf.UpdatedAt = at
		nf.UpdatedBy = actorID
		out[i] = nf
	}
	return ff.Document{Flags: out}
}

func (s *ProjectService) mutateDoc(
	ctx context.Context,
	orgID, envID string,
	baseVersion int64,
	action string,
	sourceVersion int64,
	actorID string,
	transform func(os store.OrgStore, cur ff.Document) (ff.Document, error),
) (*ProjectDoc, *ff.Change, error) {
	var (
		saved    *store.FlagDocument
		prevVer  int64
		prevEdge []byte
		nextEdge []byte
		ch       ff.Change
	)
	err := s.Store.Tx(ctx, func(st store.Store) error {
		os := st.Org(orgID)
		if _, err := activeEnv(ctx, os, envID); err != nil {
			return err
		}
		prevDoc, curVer, err := loadCurrentFrom(ctx, os, envID)
		if err != nil {
			return err
		}
		prevVer = curVer
		// Enforce optimistic concurrency BEFORE transition validation so stale writes always get 409.
		if baseVersion >= 0 && baseVersion != curVer {
			return core.ErrConflict
		}
		nextDoc, err := transform(os, prevDoc)
		if err != nil {
			return err
		}
		at := s.now()
		nextDoc = stampAttribution(prevDoc, nextDoc, at, actorID)

		var prevPtr *ff.Document
		if curVer > 0 {
			prevPtr = &prevDoc
		}
		prevEdge, _ = ff.MarshalEdgePayload(prevDoc)

		normDoc, canon, err := ff.Canonical(nextDoc, prevPtr)
		if err != nil {
			return err
		}
		// Validate the exact Edge wire payload size (MaxEdgeBytes) so valid writes never drop on Edge.
		nextEdge, err = ff.MarshalEdgePayload(normDoc)
		if err != nil {
			return &ff.FieldError{Field: "flags", Message: err.Error()}
		}
		ch = ff.Diff(prevDoc, normDoc)
		d, err := os.PutFlagDocument(ctx, envID, store.FlagWrite{
			Document:      canon,
			Digest:        ff.Digest(canon),
			BaseVersion:   curVer,
			Action:        action,
			SourceVersion: sourceVersion,
			By:            actorID,
			At:            at,
			MaxOrgBytes:   ff.MaxOrgBytes,
			Keep:          configdoc.KeepVersions,
		})
		if err != nil {
			return err
		}
		saved = d
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if saved.Version != prevVer {
		s.notify.Notify(envID)
		if s.Pusher != nil {
			s.Pusher.EnvChanged(orgID, envID)
		}
		if s.Routes != nil && !bytes.Equal(prevEdge, nextEdge) {
			_ = s.Routes.RefreshRoutes(ctx)
		}
	}
	view, err := s.toDoc(saved)
	if err != nil {
		return nil, nil, err
	}
	return view, &ch, nil
}

// Versions lists historical versions newest first.
func (s *ProjectService) Versions(ctx context.Context, orgID, envID string, before int64, limit int) ([]store.FlagVersion, error) {
	os := s.Store.Org(orgID)
	if _, err := activeEnv(ctx, os, envID); err != nil {
		return nil, err
	}
	return os.FlagVersions(ctx, envID, before, limit)
}

// Version returns one historical version including its document.
func (s *ProjectService) Version(ctx context.Context, orgID, envID string, n int64) (*store.FlagVersion, error) {
	os := s.Store.Org(orgID)
	if _, err := activeEnv(ctx, os, envID); err != nil {
		return nil, err
	}
	return os.FlagVersion(ctx, envID, n)
}

// Evaluate runs the deterministic flag evaluator for the console simulator.
func (s *ProjectService) Evaluate(ctx context.Context, orgID, envID string, evalCtx ff.EvalContext, keys []string) (int64, string, map[string]ff.Result, error) {
	if err := ff.ValidateEvalInput(evalCtx, keys); err != nil {
		return 0, "", nil, err
	}
	os := s.Store.Org(orgID)
	if _, err := activeEnv(ctx, os, envID); err != nil {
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
// preview environment as version 1 (action=snapshot). No-op if production has no flags, preview
// already has one, or the org is at flag quota.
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
			Document:      prod.Document,
			Digest:        prod.Digest,
			BaseVersion:   -1,
			Action:        "snapshot",
			SourceVersion: prod.Version,
			At:            s.now(),
			MaxOrgBytes:   ff.MaxOrgBytes,
			Keep:          configdoc.KeepVersions,
		})
		if errors.Is(err, core.ErrQuotaExceeded) {
			return nil
		}
		if err != nil {
			return err
		}
		s.notify.Notify(preview.ID)
		if s.Pusher != nil {
			s.Pusher.EnvChanged(orgID, preview.ID)
		}
		if s.Routes != nil {
			if parsed, perr := ff.Parse(prod.Document); perr == nil {
				if edgeBytes, merr := ff.MarshalEdgePayload(parsed); merr == nil && len(edgeBytes) > 0 {
					_ = s.Routes.RefreshRoutes(ctx)
				}
			}
		}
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
	os := s.Store.Org(orgID)
	hadExposed := false
	if cur, err := os.FlagDocument(ctx, envID); err == nil {
		if parsed, perr := ff.Parse(cur.Document); perr == nil {
			if edgeBytes, merr := ff.MarshalEdgePayload(parsed); merr == nil && len(edgeBytes) > 0 {
				hadExposed = true
			}
		}
	}
	if err := os.DeleteFlags(ctx, envID); err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	s.notify.Notify(envID)
	if s.Pusher != nil {
		s.Pusher.EnvChanged(orgID, envID)
	}
	if hadExposed && s.Routes != nil {
		_ = s.Routes.RefreshRoutes(ctx)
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
	if _, err := activeEnv(ctx, os, t.EnvironmentID); err != nil {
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
