package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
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
	Delete(ctx context.Context, bundle *core.StaticBundle) error
	CheckProjectNotBound(ctx context.Context, orgID, projectID string) error
}

type staticStorageView struct {
	Backend     core.StaticStorageBackend         `json:"backend"`
	OrgID       string                            `json:"org_id,omitempty"`
	ProjectID   string                            `json:"project_id,omitempty"`
	Bucket      string                            `json:"bucket,omitempty"`
	Endpoint    string                            `json:"endpoint,omitempty"`
	Region      string                            `json:"region,omitempty"`
	Prefix      string                            `json:"prefix,omitempty"`
	AccessKey   string                            `json:"access_key,omitempty"`
	SecretLast4 string                            `json:"secret_last4,omitempty"`
	HasSecret   bool                              `json:"has_secret,omitempty"`
	RetainCount int                               `json:"retain_count"`
	UpdatedBy   string                            `json:"updated_by,omitempty"`
	UpdatedAt   time.Time                         `json:"updated_at,omitzero"`
	Overridden  bool                              `json:"overridden,omitempty"`
	Inherited   bool                              `json:"inherited,omitempty"`
	Prepare     *core.StaticStoragePrepareResult  `json:"prepare,omitempty"`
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

type maxDecompressedReader struct {
	r   io.Reader
	rem int64
}

func (m *maxDecompressedReader) Read(p []byte) (int, error) {
	if m.rem <= 0 {
		var probe [1]byte
		n, err := m.r.Read(probe[:])
		if n > 0 {
			return 0, errors.New("decompressed archive exceeds maximum allowed size")
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > m.rem {
		p = p[:m.rem]
	}
	n, err := m.r.Read(p)
	m.rem -= int64(n)
	return n, err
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

// uploadStaticSite accepts a tarball (raw tar, gzipped tar, or multipart/form-data file field),
// validates and packs it into a .site bundle using internal/staticbundle, checks org static
// quota, persists it to staticstore, and enqueues a staging -> switching -> live deployment.
func (s *server) uploadStaticSite(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	osStore := s.org(r)
	svc, err := osStore.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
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
	if err := s.checkDeployQuota(ctx, osStore, svc.ID); err != nil {
		s.writeError(w, r, err)
		return
	}

	// Enforce maximum upload size (256 MiB bundle + 2 MiB multipart overhead).
	r.Body = http.MaxBytesReader(w, r.Body, staticbundle.MaxBundleBytes+(2<<20))

	envParam := strings.TrimSpace(r.URL.Query().Get("environment_id"))
	if envParam == "" {
		envParam = strings.TrimSpace(r.URL.Query().Get("environment"))
	}
	message := strings.TrimSpace(r.URL.Query().Get("message"))

	ct := r.Header.Get("Content-Type")
	mt, _, _ := mime.ParseMediaType(ct)

	// For non-multipart uploads (including `berth deploy --dir`), resolve the environment and
	// run release-policy / freeze guards BEFORE reading a single byte of the body.
	var (
		env         *core.Environment
		earlyGuard  bool
		probeDeploy *core.Deployment
	)
	if mt != "multipart/form-data" {
		env, err = resolveStaticUploadEnv(ctx, s, osStore, svc, envParam)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := deployableEnv(env); err != nil {
			s.writeError(w, r, err)
			return
		}
		probeDeploy = &core.Deployment{
			OrgID:         osStore.OrgID(),
			ServiceID:     svc.ID,
			EnvironmentID: env.ID,
			Trigger:       "upload",
			CreatedBy:     s.user(r).ID,
		}
		if err := s.releaseGuard(r, osStore, probeDeploy); err != nil {
			s.writeError(w, r, err)
			return
		}
		earlyGuard = true
	}

	var archiveReader io.Reader
	var closeArchive func()

	if mt == "multipart/form-data" {
		mr, err := r.MultipartReader()
		if err != nil {
			s.writeError(w, r, invalid("archive", "invalid multipart upload"))
			return
		}
		// Copy the uploaded file part to a temp file so trailing form fields (environment_id, message)
		// can also be read regardless of part ordering.
		tmpUp, err := os.CreateTemp("", "berth-static-up-*.tar")
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		tmpUpPath := tmpUp.Name()
		defer os.Remove(tmpUpPath)
		gotArchive := false
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				_ = tmpUp.Close()
				s.writeError(w, r, err)
				return
			}
			name := part.FormName()
			switch name {
			case "environment_id", "environment":
				if b, rerr := io.ReadAll(io.LimitReader(part, 256)); rerr == nil && envParam == "" {
					envParam = strings.TrimSpace(string(b))
				}
			case "message":
				if b, rerr := io.ReadAll(io.LimitReader(part, 1024)); rerr == nil && message == "" {
					message = strings.TrimSpace(string(b))
				}
			case "archive", "bundle", "file":
				if !gotArchive {
					if _, cerr := io.Copy(tmpUp, part); cerr != nil {
						_ = part.Close()
						_ = tmpUp.Close()
						s.writeError(w, r, cerr)
						return
					}
					gotArchive = true
				}
			}
			_ = part.Close()
		}
		if !gotArchive {
			_ = tmpUp.Close()
			s.writeError(w, r, invalid("archive", "missing archive file field in multipart upload"))
			return
		}
		if _, err := tmpUp.Seek(0, io.SeekStart); err != nil {
			_ = tmpUp.Close()
			s.writeError(w, r, err)
			return
		}
		archiveReader = tmpUp
		closeArchive = func() { _ = tmpUp.Close() }
	} else {
		archiveReader = r.Body
		closeArchive = func() {}
	}
	defer closeArchive()

	if !earlyGuard {
		env, err = resolveStaticUploadEnv(ctx, s, osStore, svc, envParam)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := deployableEnv(env); err != nil {
			s.writeError(w, r, err)
			return
		}
		probeDeploy = &core.Deployment{
			OrgID:         osStore.OrgID(),
			ServiceID:     svc.ID,
			EnvironmentID: env.ID,
			Trigger:       "upload",
			CreatedBy:     s.user(r).ID,
		}
		if err := s.releaseGuard(r, osStore, probeDeploy); err != nil {
			s.writeError(w, r, err)
			return
		}
	}

	// Auto-detect gzip stream (0x1f 0x8b) and wrap with a strict decompressed byte cap to defeat gzip bombs.
	br := bufio.NewReader(archiveReader)
	var tarReader io.Reader = br
	if magic, err := br.Peek(2); err == nil && len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, gerr := gzip.NewReader(br)
		if gerr != nil {
			s.writeError(w, r, invalid("archive", "corrupt gzip archive"))
			return
		}
		defer gz.Close()
		tarReader = &maxDecompressedReader{r: gz, rem: staticbundle.MaxTarStreamBytes}
	}

	tmpDir, err := os.MkdirTemp("", "berth-static-pack-*")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer os.RemoveAll(tmpDir)
	bundlePath := filepath.Join(tmpDir, "upload.site")

	var packOpts staticbundle.PackOptions
	if svc.Static != nil {
		packOpts.Redirects = svc.Static.Redirects
		packOpts.Headers = svc.Static.Headers
	}
	packRes, err := staticbundle.PackTar(tarReader, bundlePath, packOpts)
	if err != nil {
		s.writeError(w, r, invalid("archive", fmt.Sprintf("invalid static archive: %v", err)))
		return
	}

	// Preliminary static quota check before uploading the bundle to storage.
	if err := s.quotaChecker().CheckStaticStorage(ctx, osStore, packRes.SizeBytes); err != nil {
		s.writeError(w, r, quotaError(err))
		return
	}

	depID := ids.New(ids.Deployment)
	loc, err := s.d.StaticStore.PutFileForService(
		ctx, osStore.OrgID(), svc.ProjectID, depID, bundlePath, packRes.SHA256, svc.Static, s.user(r).ID,
	)
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	bundle := &core.StaticBundle{
		DeploymentID:      depID,
		OrgID:             osStore.OrgID(),
		ServiceID:         svc.ID,
		EnvironmentID:     env.ID,
		SHA256:            loc.SHA256,
		SizeBytes:         loc.SizeBytes,
		FileCount:         packRes.FileCount,
		Backend:           loc.Backend,
		StorageKey:        loc.StorageKey,
		StorageMetaCipher: loc.MetaCipher,
		StorageMetaNonce:  loc.MetaNonce,
		CreatedAt:         s.now(),
	}
	if message == "" {
		message = "Direct upload"
	}
	if runes := []rune(message); len(runes) > 200 {
		message = string(runes[:200])
	}

	d := &core.Deployment{
		ID:                   depID,
		OrgID:                osStore.OrgID(),
		ServiceID:            svc.ID,
		EnvironmentID:        env.ID,
		Trigger:              "upload",
		CommitMessage:        message,
		CreatedBy:            s.user(r).ID,
		AwaitingApproval:     probeDeploy.AwaitingApproval,
		AwaitingSince:        probeDeploy.AwaitingSince,
		OverrideReason:       probeDeploy.OverrideReason,
		StaticBundleID:       depID,
		StaticBundleSHA256:   loc.SHA256,
		StaticBundleSize:     loc.SizeBytes,
		StaticFileCount:      packRes.FileCount,
		StaticStorageBackend: loc.Backend,
		StaticStorageKey:     loc.StorageKey,
		StaticRulesJSON:      string(packRes.RulesJSON),
	}

	created, err := s.ensureGeneratedDomain(ctx, osStore, svc, env)
	if err != nil {
		_ = s.d.StaticStore.Delete(context.WithoutCancel(ctx), bundle)
		s.writeError(w, r, err)
		return
	}

	// Atomically enforce org static storage quota and persist deployment + static_bundles under lockQuota.
	unlockQuota := lockQuota(osStore.OrgID())
	err = s.quotaChecker().CheckStaticStorage(ctx, osStore, loc.SizeBytes)
	if err == nil {
		err = s.d.Store.Tx(ctx, func(st store.Store) error {
			tos := st.Org(osStore.OrgID())
			if err := s.queueDeployment(ctx, tos, d); err != nil {
				return err
			}
			bundle.DeploymentID = d.ID
			return tos.PutStaticBundle(ctx, bundle)
		})
	}
	unlockQuota()
	if err != nil {
		_ = s.d.StaticStore.Delete(context.WithoutCancel(ctx), bundle)
		if errors.Is(err, core.ErrQuotaExceeded) {
			s.writeError(w, r, quotaError(err))
			return
		}
		s.writeError(w, r, err)
		return
	}
	s.kick()
	s.releaseQueued(r, osStore, d)
	if created {
		s.routesChanged(ctx)
	}
	s.audit(r, osStore, "deployment.static_upload", "deployment:"+d.ID, map[string]any{
		"service_id": svc.ID,
		"env_id":     env.ID,
		"size_bytes": loc.SizeBytes,
		"file_count": packRes.FileCount,
		"backend":    loc.Backend,
	})
	writeJSON(w, http.StatusCreated, d)
}
