package api

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/staticstore"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/staticbundle"
)

// StaticStorageManager is the API's interface to internal/panel/staticstore (*staticstore.Manager).
type StaticStorageManager interface {
	PlatformConfig(ctx context.Context) (*core.StaticStorageConfig, error)
	PutPlatformConfig(ctx context.Context, in staticstore.ConfigInput, by string) (*core.StaticStorageConfig, *core.StaticStoragePrepareResult, error)
	OrgConfig(ctx context.Context, orgID string) (cfg *core.StaticStorageConfig, overridden bool, err error)
	PutOrgConfig(ctx context.Context, orgID string, in staticstore.ConfigInput, by string) (*core.StaticStorageConfig, *core.StaticStoragePrepareResult, error)
	DeleteOrgConfig(ctx context.Context, orgID string) error
	PrepareServiceStorage(ctx context.Context, orgID, projectID string, sc *core.StaticConfig, by string) (*core.StaticStoragePrepareResult, error)
	PutFileForService(ctx context.Context, orgID, projectID, bundleID, localPath, expectedSHA256 string, svcStatic *core.StaticConfig, by string) (*core.StaticBundleLocation, error)
	Open(ctx context.Context, bundle *core.StaticBundle) (io.ReadCloser, error)
	Delete(ctx context.Context, bundle *core.StaticBundle) error
	CheckProjectNotBound(ctx context.Context, orgID, projectID string) error
}

type staticStorageView struct {
	Backend     core.StaticStorageBackend        `json:"backend"`
	OrgID       string                           `json:"org_id,omitempty"`
	ProjectID   string                           `json:"project_id,omitempty"`
	Bucket      string                           `json:"bucket,omitempty"`
	Endpoint    string                           `json:"endpoint,omitempty"`
	Region      string                           `json:"region,omitempty"`
	Prefix      string                           `json:"prefix,omitempty"`
	AccessKey   string                           `json:"access_key,omitempty"`
	SecretLast4 string                           `json:"secret_last4,omitempty"`
	HasSecret   bool                             `json:"has_secret,omitempty"`
	RetainCount int                              `json:"retain_count"`
	UpdatedBy   string                           `json:"updated_by,omitempty"`
	UpdatedAt   time.Time                        `json:"updated_at,omitzero"`
	Overridden  bool                             `json:"overridden,omitempty"`
	Inherited   bool                             `json:"inherited,omitempty"`
	Prepare     *core.StaticStoragePrepareResult `json:"prepare,omitempty"`
}

func makeStaticStorageView(cfg *core.StaticStorageConfig, overridden bool, prep *core.StaticStoragePrepareResult) staticStorageView {
	if cfg == nil {
		return staticStorageView{
			Backend:     core.StaticStorageLocal,
			RetainCount: core.DefaultStaticRetainCount,
			Inherited:   !overridden,
			Overridden:  overridden,
			Prepare:     prep,
		}
	}
	retain := cfg.RetainCount
	if retain <= 0 {
		retain = core.DefaultStaticRetainCount
	}
	// When an org inherits the platform default, expose only non-sensitive inheritance metadata
	// so platform/other-org IDs, buckets, endpoints, access keys, and timestamps never leak.
	if !overridden {
		return staticStorageView{
			Backend:     cfg.Backend,
			RetainCount: retain,
			Inherited:   true,
			Overridden:  false,
		}
	}
	return staticStorageView{
		Backend:     cfg.Backend,
		OrgID:       cfg.OrgID,
		ProjectID:   cfg.ProjectID,
		Bucket:      cfg.Bucket,
		Endpoint:    cfg.Endpoint,
		Region:      cfg.Region,
		Prefix:      cfg.Prefix,
		AccessKey:   cfg.AccessKey,
		SecretLast4: cfg.SecretLast4,
		HasSecret:   len(cfg.SecretCipher) > 0 || cfg.SecretLast4 != "",
		RetainCount: retain,
		UpdatedBy:   cfg.UpdatedBy,
		UpdatedAt:   cfg.UpdatedAt,
		Overridden:  true,
		Inherited:   false,
		Prepare:     prep,
	}
}

func (s *server) auditStaticStoragePrepare(r *http.Request, os store.OrgStore, projectID string, prep *core.StaticStoragePrepareResult) {
	if prep == nil {
		return
	}
	if prep.AutoEnabled {
		s.audit(r, os, "project.capability", "project:"+projectID, map[string]any{
			"capability":  core.CapabilityStorage,
			"enabled":     true,
			"auto_enable": true,
			"source":      "static_site",
		})
	}
	if prep.BucketCreated || prep.BucketBound {
		s.audit(r, os, "storage.bucket_bind", "project:"+projectID, map[string]any{
			"bucket":  prep.Bucket,
			"created": prep.BucketCreated,
			"status":  prep.Status,
		})
	}
}

func (s *server) prepareServiceStaticStorage(r *http.Request, os store.OrgStore, projectID string, sc *core.StaticConfig) error {
	if s.d.StaticStore == nil {
		return unavailable("static site storage")
	}
	prep, err := s.d.StaticStore.PrepareServiceStorage(r.Context(), os.OrgID(), projectID, sc, s.user(r).ID)
	if err != nil {
		return err
	}
	s.auditStaticStoragePrepare(r, os, projectID, prep)
	if prep != nil && prep.AutoEnabled {
		s.routesChanged(r.Context())
	}
	return nil
}

func (s *server) getPlatformStaticStorage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.StaticStore == nil {
		s.writeError(w, r, unavailable("static site storage"))
		return
	}
	cfg, err := s.d.StaticStore.PlatformConfig(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, makeStaticStorageView(cfg, true, nil))
}

func (s *server) putPlatformStaticStorage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.StaticStore == nil {
		s.writeError(w, r, unavailable("static site storage"))
		return
	}
	var in staticstore.ConfigInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	cfg, prep, err := s.d.StaticStore.PutPlatformConfig(r.Context(), in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if prep != nil && cfg.OrgID != "" && cfg.ProjectID != "" {
		s.auditStaticStoragePrepare(r, s.d.Store.Org(cfg.OrgID), cfg.ProjectID, prep)
	}
	s.auditPlatform(r, "platform.static_storage.update", map[string]any{
		"backend":      cfg.Backend,
		"org_id":       cfg.OrgID,
		"project_id":   cfg.ProjectID,
		"bucket":       cfg.Bucket,
		"retain_count": cfg.RetainCount,
	})
	writeJSON(w, http.StatusOK, makeStaticStorageView(cfg, true, prep))
}

func (s *server) getOrgStaticStorage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.StaticStore == nil {
		s.writeError(w, r, unavailable("static site storage"))
		return
	}
	os := s.org(r)
	cfg, overridden, err := s.d.StaticStore.OrgConfig(r.Context(), os.OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, makeStaticStorageView(cfg, overridden, nil))
}

func (s *server) putOrgStaticStorage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.StaticStore == nil {
		s.writeError(w, r, unavailable("static site storage"))
		return
	}
	os := s.org(r)
	var in staticstore.ConfigInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	cfg, prep, err := s.d.StaticStore.PutOrgConfig(r.Context(), os.OrgID(), in, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if prep != nil && cfg.ProjectID != "" {
		s.auditStaticStoragePrepare(r, os, cfg.ProjectID, prep)
		if prep.AutoEnabled {
			s.routesChanged(r.Context())
		}
	}
	s.audit(r, os, "org.static_storage.update", "org:"+os.OrgID(), map[string]any{
		"backend":      cfg.Backend,
		"project_id":   cfg.ProjectID,
		"bucket":       cfg.Bucket,
		"retain_count": cfg.RetainCount,
	})
	writeJSON(w, http.StatusOK, makeStaticStorageView(cfg, true, prep))
}

func (s *server) deleteOrgStaticStorage(w http.ResponseWriter, r *http.Request) {
	if s.d.StaticStore == nil {
		s.writeError(w, r, unavailable("static site storage"))
		return
	}
	os := s.org(r)
	if err := s.d.StaticStore.DeleteOrgConfig(r.Context(), os.OrgID()); err != nil && !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "org.static_storage.delete", "org:"+os.OrgID(), nil)
	noContent(w)
}

const maxConcurrentStaticUploadsPerOrg = 2

func (s *server) acquireStaticUploadSlot(orgID string) (release func(), ok bool) {
	s.staticUploadMu.Lock()
	defer s.staticUploadMu.Unlock()
	if s.staticUploadActive == nil {
		s.staticUploadActive = map[string]int{}
	}
	if s.staticUploadActive[orgID] >= maxConcurrentStaticUploadsPerOrg {
		return nil, false
	}
	s.staticUploadActive[orgID]++
	released := false
	return func() {
		s.staticUploadMu.Lock()
		defer s.staticUploadMu.Unlock()
		if released {
			return
		}
		released = true
		if s.staticUploadActive[orgID] <= 1 {
			delete(s.staticUploadActive, orgID)
		} else {
			s.staticUploadActive[orgID]--
		}
	}, true
}

func resolveStaticUploadEnv(ctx context.Context, s *server, osStore store.OrgStore, svc *core.Service, envParam string) (*core.Environment, error) {
	if envParam == "" {
		envs, eerr := osStore.Environments(ctx, svc.ProjectID)
		if eerr != nil {
			return nil, eerr
		}
		for i := range envs {
			if envs[i].Kind == core.EnvProduction {
				return &envs[i], nil
			}
		}
		return nil, notFound("environment")
	}
	return s.envForService(ctx, osStore, svc, envParam)
}

type fileInput struct {
	Path     string  `json:"path"`
	Content  *string `json:"content"`
	Encoding string  `json:"encoding"`
}

type staticPublish struct {
	ArtifactKind *string     `json:"artifact_kind"`
	Title        *string     `json:"title"`
	Description  *string     `json:"description"`
	Tags         *[]string   `json:"tags"`
	Upsert       []fileInput `json:"upsert"`
	Delete       []string    `json:"delete"`
	patch        bool
	diff         *staticbundle.Diff
	create       bool
	fork         *core.Deployment
	sandbox      *core.Sandbox
	sandboxPath  string
	Environment  string      `json:"environment_id"`
	Source       string      `json:"source"`
	Message      string      `json:"message"`
	Base         *string     `json:"base_deployment_id"`
	Force        bool        `json:"force"`
	AutoEvumi    *bool       `json:"auto_evumi"`
	TTL          *int64      `json:"ttl_seconds"`
	SPA          *bool       `json:"spa_fallback"`
	Clean        *bool       `json:"clean_urls"`
	Viewer       *bool       `json:"auto_viewer"`
	Listing      *bool       `json:"directory_listing"`
	Promote      *bool       `json:"promote_single_html"`
	Files        []fileInput `json:"files"`
}

type staticPublishResponse struct {
	DeploymentID string `json:"deployment_id"`
	*core.Deployment
	URL       string `json:"url"`
	Unchanged bool   `json:"unchanged"`
}

func (s *server) uploadStaticSite(w http.ResponseWriter, r *http.Request) {
	s.publishStatic(w, r, false)
}

func (s *server) publishStaticFiles(w http.ResponseWriter, r *http.Request) {
	s.publishStatic(w, r, true)
}

func (s *server) patchStaticFiles(w http.ResponseWriter, r *http.Request) {
	s.publishStatic(w, r, true)
}

func (s *server) publishStatic(w http.ResponseWriter, r *http.Request, inline bool) {
	ctx := r.Context()
	osStore := s.org(r)
	svc, err := osStore.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.publishArtifact(w, r, svc, staticPublish{patch: r.Method == http.MethodPatch}, inline)
}

// Every producer shares admission, release policy, storage, queueing and log persistence.
func (s *server) publishArtifact(w http.ResponseWriter, r *http.Request, svc *core.Service, in staticPublish, inline bool) {
	ctx := r.Context()
	osStore := s.org(r)
	if core.NormalizeRole(s.effectiveRole(r, svc.ProjectID)) == core.RoleViewer {
		s.writeError(w, r, forbidden("viewers cannot upload static sites"))
		return
	}
	if svc.Kind != core.ServiceKindStatic {
		s.writeError(w, r, invalid("service", "direct static uploads are only allowed for static services"))
		return
	}
	if svc.Paused {
		s.writeError(w, r, errServicePaused)
		return
	}
	if s.d.StaticStore == nil {
		s.writeError(w, r, unavailable("static site storage"))
		return
	}
	if s.d.Deploys == nil {
		s.writeError(w, r, unavailable("the deployment orchestrator"))
		return
	}

	// Per-org and per-user upload rate limit + per-org concurrency cap before reading body.
	if ok, wait := s.staticUploads.allowAll(s.now(), "org:"+osStore.OrgID(), "user:"+s.user(r).ID); !ok {
		secs := max(int(wait.Seconds())+1, 1)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many static uploads; retry shortly"})
		return
	}
	releaseSlot, ok := s.acquireStaticUploadSlot(osStore.OrgID())
	if !ok {
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many concurrent static uploads for this organization"})
		return
	}
	defer releaseSlot()

	// Preliminary deploy-quota check BEFORE reading/unpacking up to 256 MiB.
	if in.create {
		if err := s.checkQuota(ctx, osStore, svc, true); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if err := quotaError(s.quotaChecker().CheckDeployment(ctx, s.quotaOrg(osStore), svc)); err != nil {
		s.writeError(w, r, err)
		return
	}

	tmpDir, err := os.MkdirTemp("", "berth-static-pack-*")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer os.RemoveAll(tmpDir)
	var archive staticArchive
	switch {
	case inline:
		err = decode(w, r, &in, 16<<20)
	case in.fork == nil && in.sandbox == nil:
		archive, err = readStaticUpload(w, r, &in, tmpDir)
		if archive.file != nil {
			defer archive.file.Close()
		}
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if (in.patch && (len(in.Files) != 0 || len(in.Upsert)+len(in.Delete) == 0)) || (!in.patch && (len(in.Upsert)+len(in.Delete) > 0)) {
		s.writeError(w, r, invalid("files", "use upsert or delete for a patch and files for replacement"))
		return
	}
	in.Source = cmp.Or(in.Source, "web")
	trigger := map[string]string{"web": core.TriggerStaticUpload, "cli": core.TriggerStaticCLI, "mcp": core.TriggerStaticMCP}[in.Source]
	if in.fork != nil {
		in.Source = "fork"
		trigger = "fork"
	} else if in.sandbox != nil {
		in.Source = "sandbox"
		trigger = "sandbox"
	}
	if trigger == "" {
		s.writeError(w, r, invalid("source", "source must be web, cli or mcp"))
		return
	}
	if in.TTL != nil && (*in.TTL < 0 || *in.TTL > int64(core.MaxStaticTTL/time.Second)) {
		s.writeError(w, r, invalid("ttl_seconds", "TTL must be between 0 and 31536000 seconds"))
		return
	}
	if in.changesSettings() {
		if !core.CanEditArchitecture(s.effectiveRole(r, svc.ProjectID)) {
			s.writeError(w, r, forbidden("you cannot change site-wide settings"))
			return
		}
		if err := s.bearerNeeds(r, oauth.ScopeServicesWrite); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	env, err := resolveStaticUploadEnv(ctx, s, osStore, svc, in.Environment)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := deployableEnv(env); err != nil {
		s.writeError(w, r, err)
		return
	}
	d := &core.Deployment{
		ID: ids.New(ids.Deployment), OrgID: osStore.OrgID(), ServiceID: svc.ID, EnvironmentID: env.ID,
		Trigger: trigger, CreatedBy: s.user(r).ID,
	}
	// Raw uploads reach the release guard before a byte of the body is consumed.
	if err := s.guardReleaseTarget(r, osStore, d, svc, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	var live *core.Deployment
	if !in.create {
		live, err = in.checkBase(ctx, osStore, d)
	}
	if err == nil && in.patch {
		if live == nil || live.StaticBundleID == "" {
			s.writeError(w, r, conflict("publish an initial snapshot before patching"))
			return
		}
		if in.Base == nil && !in.Force {
			in.Base = &live.ID
			live, err = in.checkBase(ctx, osStore, d)
		}
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	bundlePath := filepath.Join(tmpDir, "upload.site")
	opts := staticbundle.PackOptions{StripSingleRoot: archive.stripRoot, PromoteSingleHTML: in.Promote == nil || *in.Promote}
	if svc.Static != nil {
		opts.Redirects, opts.Headers = svc.Static.Redirects, svc.Static.Headers
	}
	var pack *staticbundle.PackResult
	switch {
	case in.fork != nil:
		pack, err = s.copySnapshot(w, r, in.fork, bundlePath)
	case in.sandbox != nil:
		pack, err = s.packSandbox(ctx, in.sandbox, in.sandboxPath, bundlePath, opts)
	case in.patch:
		pack, err = s.patchSnapshot(w, r, &in, live, bundlePath, opts)
	case inline:
		pack, err = in.packFiles(bundlePath, opts)
	default:
		pack, err = archive.pack(bundlePath, opts)
	}
	if err != nil {
		// Rule compiler and archive errors can quote arbitrary uploaded content.
		if _, ok := errors.AsType[*http.MaxBytesError](err); !ok && !errors.Is(err, core.ErrNotFound) {
			if _, ok := errors.AsType[*Error](err); !ok {
				err = invalid("archive", "invalid static files, archive, path, rules or size limit")
			}
		}
		s.writeError(w, r, err)
		return
	}
	same := !in.Force && live != nil && live.StaticBundleSHA256 == pack.SHA256 && live.StaticRulesJSON == string(pack.RulesJSON)
	var bundle *core.StaticBundle
	if !same {
		if err := s.quotaChecker().CheckStaticStorage(ctx, s.quotaOrg(osStore), pack.SizeBytes); err != nil {
			s.writeError(w, r, quotaError(err))
			return
		}
		loc, err := s.d.StaticStore.PutFileForService(ctx, d.OrgID, svc.ProjectID, d.ID, bundlePath, pack.SHA256, svc.Static, d.CreatedBy)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		bundle = &core.StaticBundle{
			DeploymentID: d.ID, OrgID: d.OrgID, ServiceID: svc.ID, EnvironmentID: env.ID,
			SHA256: loc.SHA256, SizeBytes: loc.SizeBytes, FileCount: pack.FileCount, Backend: loc.Backend,
			StorageKey: loc.StorageKey, StorageMetaCipher: loc.MetaCipher, StorageMetaNonce: loc.MetaNonce, CreatedAt: s.now(),
		}
		message := []rune(cmp.Or(strings.TrimSpace(in.Message), "Direct upload"))
		d.CommitMessage = string(message[:min(len(message), 200)])
		d.StaticBundleID, d.StaticBundleSHA256, d.StaticBundleSize = d.ID, loc.SHA256, loc.SizeBytes
		d.StaticFileCount, d.StaticStorageBackend, d.StaticStorageKey, d.StaticRulesJSON = pack.FileCount, loc.Backend, loc.StorageKey, string(pack.RulesJSON)
	}
	var url string
	var created, updated bool
	// Recheck the pointer and settings after packing and remote storage I/O. All
	// deployment rows, early logs, domain and settings commit together.
	unlock := lockQuota(d.OrgID)
	if in.create {
		err = s.checkQuota(ctx, osStore, svc, true)
	}
	if err == nil {
		err = s.d.Store.Tx(ctx, func(tx store.Store) error {
			scoped := tx.Org(d.OrgID)
			if in.create {
				if err := scoped.CreateService(ctx, svc); err != nil {
					return err
				}
			}
			cur, err := scoped.Service(ctx, svc.ID)
			if err != nil {
				return err
			}
			if cur.Paused {
				return errServicePaused
			}
			if cur.Deleting {
				return core.ErrNotFound
			}
			if cur.Kind != core.ServiceKindStatic || (!in.create && !reflect.DeepEqual(cur.Static, svc.Static)) {
				return conflict("site settings changed while uploading; retry the publish")
			}
			current, err := in.checkBase(ctx, scoped, d)
			if err != nil {
				return err
			}
			if (same || in.patch) && (current == nil || current.ID != live.ID) {
				return staticVersionConflict(current)
			}
			if in.changesSettings() {
				updated = in.applySettings(cur, s.now())
				if err := normalizeArtifact(cur.Static); err != nil {
					return err
				}
				if updated {
					if err := scoped.UpdateService(ctx, cur); err != nil {
						return err
					}
				}
			}
			created, err = s.ensureGeneratedDomain(ctx, scoped, cur, env)
			if err != nil {
				return err
			}
			domains, err := scoped.Domains(ctx, svc.ID, env.ID)
			if err != nil {
				return err
			}
			for _, dom := range domains {
				url = "https://" + dom.Hostname
				if !dom.Generated {
					break
				}
			}
			if same {
				return nil
			}
			if err := s.quotaChecker().CheckStaticStorage(ctx, scoped, bundle.SizeBytes); err != nil {
				return quotaError(err)
			}
			if err := s.queueDeployment(ctx, scoped, d); err != nil {
				return err
			}
			if err := scoped.PutStaticBundle(ctx, bundle); err != nil {
				return err
			}
			return in.recordUpload(ctx, scoped, d, pack)
		})
	}
	unlock()
	if err != nil {
		if bundle != nil {
			_ = s.d.StaticStore.Delete(context.WithoutCancel(ctx), bundle)
		}
		s.writeError(w, r, err)
		return
	}
	status := http.StatusCreated
	if same {
		d, status = live, http.StatusOK
	}
	if in.create {
		s.audit(r, osStore, "service.create", "service:"+svc.ID, map[string]any{"project_id": svc.ProjectID})
	}
	if in.fork != nil {
		s.audit(r, osStore, "service.static_fork", "service:"+svc.ID, map[string]any{"from_deployment": in.fork.ID, "deployment_id": d.ID})
	}
	if in.sandbox != nil {
		s.audit(r, osStore, "sandbox.publish_static", "sandbox:"+in.sandbox.ID, map[string]any{"service_id": svc.ID, "deployment_id": d.ID})
	}
	if in.create || in.AutoEvumi != nil || updated && in.TTL != nil {
		s.scheduleStaticAnalytics(r, svc)
	}
	if created || updated {
		s.routesChanged(ctx)
	}
	if !same {
		s.kick()
		s.releaseQueued(r, osStore, d)
	}
	s.audit(r, osStore, "deployment.static_upload", "deployment:"+d.ID, map[string]any{
		"service_id": svc.ID, "env_id": env.ID, "source": in.Source, "size_bytes": pack.SizeBytes,
		"file_count": pack.FileCount, "backend": d.StaticStorageBackend, "unchanged": same, "settings_changed": updated,
	})
	writeJSON(w, status, staticPublishResponse{DeploymentID: d.ID, Deployment: d, URL: url, Unchanged: same})
}

func (in *staticPublish) changesSettings() bool {
	return in.ArtifactKind != nil || in.Title != nil || in.Description != nil || in.Tags != nil || in.AutoEvumi != nil || in.TTL != nil || in.SPA != nil || in.Clean != nil || in.Viewer != nil || in.Listing != nil
}

func (in *staticPublish) applySettings(svc *core.Service, now time.Time) bool {
	if svc.Static == nil {
		svc.Static = core.DefaultStaticConfig()
	}
	sc := *svc.Static
	if in.ArtifactKind != nil {
		sc.ArtifactKind = *in.ArtifactKind
	}
	if in.Title != nil {
		sc.Title = *in.Title
	}
	if in.Description != nil {
		sc.Description = *in.Description
	}
	if in.Tags != nil {
		sc.Tags = *in.Tags
	}
	if in.AutoEvumi != nil {
		sc.AutoEvumi = in.AutoEvumi
	}
	if in.TTL != nil {
		sc.ExpiresAt = nil
		if *in.TTL > 0 {
			at := now.Add(time.Duration(*in.TTL) * time.Second)
			sc.ExpiresAt = &at
		}
	}
	if in.SPA != nil {
		sc.SPAFallback = *in.SPA
	}
	if in.Clean != nil {
		sc.CleanURLs = *in.Clean
	}
	if in.Viewer != nil {
		sc.AutoViewer = *in.Viewer
	}
	if in.Listing != nil {
		sc.DirectoryListing = *in.Listing
	}
	changed := !reflect.DeepEqual(svc.Static, &sc)
	svc.Static = &sc
	return changed
}

func (in *staticPublish) checkBase(ctx context.Context, scoped store.OrgStore, d *core.Deployment) (*core.Deployment, error) {
	live, err := scoped.LiveDeployment(ctx, d.ServiceID, d.EnvironmentID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if !in.Force && in.Base != nil {
		id := ""
		if live != nil {
			id = live.ID
		}
		if id != *in.Base {
			return nil, staticVersionConflict(live)
		}
		// A second editor can arrive after a checked publish was queued but
		// before it became live. Do not silently supersede that publish.
		pending, err := scoped.DeploymentPage(ctx, d.ServiceID, store.DeploymentFilter{
			EnvironmentID: d.EnvironmentID, Limit: 1,
			Statuses: []core.DeployStatus{core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner,
				core.DeployBuilding, core.DeployArtifactReady, core.DeployStaging, core.DeploySwitching},
		})
		if err != nil {
			return nil, err
		}
		if len(pending) != 0 {
			return nil, staticVersionConflict(live)
		}
	}
	return live, nil
}

func staticVersionConflict(live *core.Deployment) error {
	info := &staticConflict{}
	if live != nil {
		info.LiveID, info.LiveTrigger, info.LiveAt = live.ID, live.Trigger, live.FinishedAt
	}
	return &Error{Status: http.StatusConflict, Code: "version_conflict", Message: "another deployment is pending or live changed; inspect the current deployment before publishing again", StaticConflict: info}
}

func (in *staticPublish) packFiles(dest string, opts staticbundle.PackOptions) (*staticbundle.PackResult, error) {
	if len(in.Files) == 0 || len(in.Files) > staticbundle.MaxFiles {
		return nil, invalid("files", "provide 1 to 20000 files")
	}
	files, err := decodeArtifactFiles(in.Files)
	if err != nil {
		return nil, err
	}
	return staticbundle.PackMemoryFiles(files, dest, opts)
}

func decodeArtifactFiles(input []fileInput) ([]staticbundle.MemoryFile, error) {
	files := make([]staticbundle.MemoryFile, 0, len(input))
	for _, f := range input {
		if f.Content == nil {
			return nil, invalid("files.content", "file content is required")
		}
		var data []byte
		switch f.Encoding {
		case "", "utf8":
			data = []byte(*f.Content)
		case "base64":
			var err error
			data, err = base64.StdEncoding.Strict().DecodeString(*f.Content)
			if err != nil {
				return nil, invalid("files.content", "invalid base64")
			}
		default:
			return nil, invalid("files.encoding", "encoding must be utf8 or base64")
		}
		files = append(files, staticbundle.MemoryFile{Path: f.Path, Data: data})
	}
	return files, nil
}

func (in *staticPublish) recordUpload(ctx context.Context, scoped store.OrgStore, d *core.Deployment, pack *staticbundle.PackResult) error {
	m := pack.Manifest
	var br, gz int64
	for _, f := range m.Files {
		if f.BrotliSize > 0 {
			br += f.Size - f.BrotliSize
		}
		if f.GzipSize > 0 {
			gz += f.Size - f.GzipSize
		}
	}
	stamp := d.CreatedAt.UTC().Format(time.RFC3339)
	summary := fmt.Sprintf("%s · files: %d · %d bytes", in.Source, pack.FileCount, m.RawBytes)
	var log strings.Builder
	var events []string
	switch {
	case in.diff != nil:
		events = append(events, "Patch: "+writePatchLog(&log, *in.diff))
		// Rule files are compiled separately and never appear in the asset diff.
		for _, file := range in.Upsert {
			if file.Path == staticbundle.RedirectsFile || file.Path == staticbundle.HeadersFile {
				fmt.Fprintf(&log, "Compiled %s\n", file.Path)
			}
		}
		for _, name := range in.Delete {
			if name == staticbundle.RedirectsFile || name == staticbundle.HeadersFile {
				fmt.Fprintf(&log, "Removed file rules from %s\n", name)
			}
		}
	case in.fork != nil:
		fmt.Fprintf(&log, "==> Fork\nSnapshot %s\n", in.fork.ID)
		events = append(events, "Forked snapshot "+in.fork.ID)
	case in.sandbox != nil:
		log.WriteString("==> Sandbox\nReceived workspace files\n")
		events = append(events, "Received sandbox workspace files")
	}
	fmt.Fprintf(&log, "==> Upload\n%s %s\n==> Validate & Pack\n%s %d bytes stored (%s) · SHA-256 %s\n", stamp, summary, stamp, pack.SizeBytes, d.StaticStorageBackend, pack.SHA256)
	fmt.Fprintf(&log, "Savings: Brotli %d bytes, gzip %d bytes · %d redirects, %d header groups\n", br, gz, len(m.Redirects), len(m.Headers))
	if pack.StrippedRoot != "" {
		fmt.Fprintf(&log, "Stripped root %q\n", pack.StrippedRoot)
	}
	if pack.PromotedHTML != "" {
		fmt.Fprintf(&log, "Promoted %q to index.html\n", pack.PromotedHTML)
	}
	if err := scoped.AppendBuildLog(ctx, d.ID, []byte(log.String())); err != nil {
		return err
	}
	events = append(events, "Upload: "+summary, fmt.Sprintf("Validated and packed %d bytes (%s).", pack.SizeBytes, d.StaticStorageBackend))
	for _, msg := range events {
		if err := scoped.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: d.CreatedAt, Status: core.DeployQueued, Message: msg}); err != nil {
			return err
		}
	}
	return nil
}
