package api

// P2 routes: compose import, templates, database services and links, backups, notifications.
// The logic lives in internal/panel/{compose,templates,databases,backups,notify}; these
// handlers only load ids through the org-scoped store, check roles and quotas, and map errors.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbimport"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/templates"
)

// P2Deps are the P2 collaborators. A nil field makes its routes answer 503.
type P2Deps struct {
	Databases *databases.Manager
	Backups   *backups.Manager
	Notify    *notify.Notifier
	Imports   *dbimport.Manager // database dump imports (dbimport.go)
}

const composeBodyLimit = compose.MaxFileSize*2 + 4096

// p2Routes registers the P2 routes that have no stub in routes() (called inside /orgs/{org}).
func (s *server) p2Routes(r chi.Router) {
	owner := s.mw.RequireRole(core.RoleOwner)
	r.With(s.requireOrgWide).Get("/backup-target", s.getBackupTarget)
	r.With(owner).Delete("/backup-target", s.deleteBackupTarget)
	r.With(s.requireArch).Put("/services/{service}/backup-schedule", s.putBackupSchedule)
	r.With(s.requireOrgEng).Post("/backup-schedule/preview", s.previewBackupSchedule)
	r.Get("/services/{service}/links", s.listLinks)
	r.With(s.requireArch).Post("/services/{service}/links", s.addLink)
	r.With(s.requireArch).Delete("/services/{service}/links/{target}", s.deleteLink)
	// Switching rewrites the preview link variables of every linked service: owners only.
	r.With(owner).Put("/services/{service}/preview-database", s.putPreviewDatabase)
	// Sharing opens the database to every project of the org: owners only.
	r.With(owner).Put("/services/{service}/org-share", s.putOrgShare)
	r.With(s.requireOrgWide).Get("/shared-databases", s.listSharedDatabases)
	s.dbImportRoutes(r)
	r.Get("/services/{service}/storage", s.getDatabaseStorage)
	r.With(s.requireArch).Put("/services/{service}/storage", s.putDatabaseStorage)
	s.backupExtRoutes(r)
}

// p2Error maps the P2 packages' validation errors to API errors with their messages.
func p2Error(err error) error {
	var (
		ce *compose.Error
		te *templates.InputError
		be *backups.InputError
		ne *notify.InputError
		fe *templates.FetchError
		le *databases.LinkConflictError
	)
	switch {
	case errors.As(err, &ce):
		return invalid("", ce.Error())
	case errors.As(err, &te):
		return invalid(te.Field, te.Msg)
	case errors.As(err, &be):
		if be.Code != "" {
			return &Error{Status: http.StatusUnprocessableEntity, Code: be.Code, Message: be.Msg, Field: be.Field}
		}
		return invalid(be.Field, be.Msg)
	case errors.As(err, &ne):
		return invalid(ne.Field, ne.Msg)
	case errors.As(err, &fe):
		return &Error{Status: http.StatusBadGateway, Code: "template_fetch_failed", Message: fe.Msg}
	case errors.As(err, &le):
		return conflict(le.Message)
	case errors.Is(err, databases.ErrNotDatabase):
		return invalid("", "the service is not a database")
	}
	return quotaError(err)
}

// validateForImport runs the service API's validation on an imported service and returns a
// user-safe error.
func (s *server) validateForImport(svc *core.Service) error {
	if svc.Slug == "" {
		svc.Slug = slugify(svc.Name)
	}
	err := s.normalize(svc)
	if err == nil {
		err = checkMembers(nil, svc)
	}
	if err != nil {
		if e, ok := errors.AsType[*Error](err); ok {
			return errors.New(e.Message)
		}
		return errors.New("invalid service")
	}
	return nil
}

func (s *server) importer() *compose.Importer {
	return &compose.Importer{Secrets: s.d.Secrets, Validate: s.validateForImport, Now: s.d.Clock,
		CheckPublicPorts: s.checkImportPublicPorts, AssignPublicPorts: s.assignImportPublicPorts}
}

func (s *server) importerFor(r *http.Request) *compose.Importer {
	im := s.importer()
	if s.demoRestricted(r) {
		base := im.CheckPublicPorts
		im.CheckPublicPorts = func(ctx context.Context, os store.OrgStore, plan *compose.Plan) error {
			for _, p := range plan.Services {
				if len(p.PublicPorts) > 0 {
					return forbidden("public TCP/UDP ports are disabled in demo mode")
				}
			}
			return base(ctx, os, plan)
		}
	}
	return im
}

func dryRun(r *http.Request) bool {
	v := r.URL.Query().Get("dry_run")
	return v == "1" || v == "true"
}

// ---------- compose ----------

type composeReq struct {
	ComposeYAML string            `json:"compose_yaml"`
	RepoURL     string            `json:"repo_url"`
	Branch      string            `json:"branch"`
	Env         map[string]string `json:"env,omitempty"`
	AutoDeploy  bool              `json:"auto_deploy,omitempty"`
}

type importResult struct {
	Services []core.Service    `json:"services"`
	Preview  *core.Environment `json:"preview,omitempty"`
	// Environment and Commit: where a Git template deploys first and the commit it copied.
	Environment *core.Environment  `json:"environment,omitempty"`
	Commit      string             `json:"commit,omitempty"`
	Deployment  *core.Deployment   `json:"deployment,omitempty"`
	Planned     []*compose.Planned `json:"planned,omitempty"`
	// PublicPorts: the public TCP/UDP ports created from x-berth-public-ports, with their host ports.
	PublicPorts []compose.AllocatedPublicPort `json:"public_ports,omitempty"`
	Database    *core.Service                 `json:"database,omitempty"`
	// Databases and Bound report a multi-database template install: every "new" database
	// created (Databases includes Database's own entry too) and every "existing" one bound.
	Databases []core.Service            `json:"databases,omitempty"`
	Bound     []templates.BoundDatabase `json:"bound,omitempty"`
	D2        bool                      `json:"d2,omitempty"`
	Warnings  []compose.Warning         `json:"warnings"`
}

// withRegions makes the created services' Auto lists [] on the wire (they are built in memory,
// not read back from the store).
func withRegions(r importResult) importResult {
	fix := func(svcs []core.Service) []core.Service {
		if svcs == nil {
			return nil
		}
		out := slices.Clone(svcs)
		for i := range out {
			out[i].DeploymentRegions = nonNil(out[i].DeploymentRegions)
		}
		return out
	}
	r.Services, r.Databases = fix(r.Services), fix(r.Databases)
	if r.Database != nil {
		d := *r.Database
		d.DeploymentRegions = nonNil(d.DeploymentRegions)
		r.Database = &d
	}
	return r
}

func (s *server) importCompose(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req composeReq
	if err := decode(w, r, &req, composeBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.RepoURL != "" && !validRepoURL(req.RepoURL) {
		s.writeError(w, r, invalid("repo_url", "repo_url must be an https URL without credentials"))
		return
	}
	if req.Branch != "" && !validBranch(req.Branch) {
		s.writeError(w, r, invalid("branch", "invalid branch name"))
		return
	}
	plan, err := compose.Parse(ctx, []byte(req.ComposeYAML), compose.Options{RepoURL: req.RepoURL, Branch: req.Branch, Env: req.Env})
	if err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	im := s.importerFor(r)
	if err := im.Check(ctx, os, p.ID, plan); err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	svcs := make([]*core.Service, len(plan.Services))
	for i := range plan.Services {
		if s.demoRestricted(r) && len(plan.Services[i].PublicPorts) > 0 {
			s.writeError(w, r, forbidden("public TCP/UDP ports are disabled in demo mode"))
			return
		}
		s.clampDemoServiceForImport(r, &plan.Services[i].Service)
		svcs[i] = &plan.Services[i].Service
	}
	unlock := lockQuota(os.OrgID())
	if err := quotaError(s.quotaChecker().CheckServices(ctx, s.quotaOrg(os), svcs...)); err != nil {
		unlock()
		s.writeError(w, r, err)
		return
	}
	if dryRun(r) {
		unlock()
		writeJSON(w, http.StatusOK, withRegions(importResult{Services: []core.Service{}, Planned: plan.Services, Warnings: plan.Warnings}))
		return
	}
	created, err := im.Apply(ctx, s.d.Store, os.OrgID(), p.ID, s.user(r).ID, plan)
	unlock()
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("a service with one of these names already exists in the project")
		}
		s.writeError(w, r, err)
		return
	}
	for _, c := range created {
		s.audit(r, os, "service.create", "service:"+c.ID, map[string]any{"name": c.Name, "project_id": p.ID, "from": "compose"})
	}
	if req.AutoDeploy && s.d.Deploys != nil && len(created) > 0 {
		if envs, err := os.Environments(ctx, p.ID); err == nil {
			var prod *core.Environment
			for i := range envs {
				if envs[i].Kind == core.EnvProduction && !envs[i].CapabilityScope && envs[i].Status == core.EnvActive {
					prod = &envs[i]
					break
				}
			}
			if prod != nil {
				anyDomain := false
				// Queue databases first, then application services so linked DBs start immediately.
				for pass := range 2 {
					for i := range created {
						svc := &created[i]
						isDB := svc.Source.Type == core.SourceDatabase
						if (pass == 0 && !isDB) || (pass == 1 && isDB) {
							continue
						}
						d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: prod.ID, Trigger: "compose", CreatedBy: s.user(r).ID}
						if err := s.releaseGuard(r, os, d); err != nil {
							continue
						}
						if made, err := s.ensureGeneratedDomain(ctx, os, svc, prod); err == nil && made {
							anyDomain = true
						}
						_ = s.enqueue(r, os, d)
					}
				}
				if anyDomain {
					s.routesChanged(ctx)
				}
			}
		}
	}
	s.emitOrgEvent(os.OrgID(), orgEvent{Kind: "service", ProjectID: p.ID})
	writeJSON(w, http.StatusCreated, withRegions(importResult{Services: created, PublicPorts: plan.AllocatedPublicPorts(), Warnings: plan.Warnings}))
}

// ---------- templates ----------

const publicTemplatesCacheControl = "public, max-age=60, stale-while-revalidate=300"

func (s *server) listTemplates(w http.ResponseWriter, r *http.Request) {
	key := templates.SnapshotKey()
	snap := s.publicTemplates.Load()
	if snap == nil || snap.key != key {
		body, err := json.Marshal(items(templates.All()))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		sum := sha256.Sum256(body)
		snap = &publicTemplatesSnapshot{
			key:  key,
			body: body,
			etag: `"` + hex.EncodeToString(sum[:16]) + `"`,
		}
		s.publicTemplates.Store(snap)
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("ETag", snap.etag)
	if etagMatches(r.Header.Get("If-None-Match"), snap.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(snap.body)
}

type publicTemplatesSnapshot struct {
	key  string
	body []byte
	etag string
}

// publicListTemplates serves the read-only template catalog for the public /templates page
// without requiring a session. The catalog contains only built-in and remote public metadata
// (Compose source is excluded via json:"-"); no tenant data is ever included.
func (s *server) publicListTemplates(w http.ResponseWriter, r *http.Request) {
	key := templates.SnapshotKey()
	snap := s.publicTemplates.Load()
	if snap == nil || snap.key != key {
		body, err := json.Marshal(items(templates.All()))
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		sum := sha256.Sum256(body)
		snap = &publicTemplatesSnapshot{
			key:  key,
			body: body,
			etag: `"` + hex.EncodeToString(sum[:16]) + `"`,
		}
		s.publicTemplates.Store(snap)
	}
	w.Header().Set("Cache-Control", publicTemplatesCacheControl)
	w.Header().Set("ETag", snap.etag)
	if etagMatches(r.Header.Get("If-None-Match"), snap.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(snap.body)
}

func (s *server) installTemplate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	tpl, ok := templates.Get(chi.URLParam(r, "template"))
	if !ok {
		s.writeError(w, r, notFound("template"))
		return
	}
	if s.d.Secrets == nil || s.d.P2.Databases == nil {
		s.writeError(w, r, unavailable("templates"))
		return
	}
	var req templateInstallRequest
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	s.runTemplateInstall(w, r, os, p, tpl, &req)
}

// templateInstallRequest is the body of a template install (catalog or custom).
type templateInstallRequest struct {
	Variables           map[string]string `json:"variables"`
	VariableEnvironment string            `json:"variable_environment"`
	RegistryCredentials map[string]string `json:"registry_credentials"`
	// Databases resolves every one of the template's declared databases whose bind is not
	// fixed to "new" (templates.Database.Bind), keyed by its env_prefix. Never a host, port
	// or credential: ServiceID is re-read and re-validated server side (templates.Installer).
	Databases map[string]templates.DatabaseChoice `json:"databases"`
}

// maxCustomTemplateBody bounds a custom install's whole body (the YAML document plus inputs).
const maxCustomTemplateBody = 256 << 10

// installCustomTemplate installs a template given as a YAML document instead of a catalog id,
// through the same loader (strict) and installer. It is a platform admin tool: one document can
// create several services and databases and has not passed the signed catalog's review.
func (s *server) installCustomTemplate(w http.ResponseWriter, r *http.Request) {
	if !s.isPlatformAdmin(r.Context(), s.user(r).ID) {
		s.writeError(w, r, forbidden("platform admin only"))
		return
	}
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Secrets == nil || s.d.P2.Databases == nil {
		s.writeError(w, r, unavailable("templates"))
		return
	}
	var req struct {
		// Template is the template document (YAML, the catalog's format).
		Template string `json:"template"`
		templateInstallRequest
	}
	if err := decode(w, r, &req, maxCustomTemplateBody); err != nil {
		s.writeError(w, r, err)
		return
	}
	if strings.TrimSpace(req.Template) == "" {
		s.writeError(w, r, invalid("template", "template is required"))
		return
	}
	tpl, err := templates.ParseCustom([]byte(req.Template))
	if err != nil {
		// The loader's own message (it never quotes variable values: the document holds none).
		s.writeError(w, r, invalid("template", err.Error()))
		return
	}
	s.runTemplateInstall(w, r, os, p, tpl, &req.templateInstallRequest)
}

// runTemplateInstall is the install shared by catalog and custom templates.
func (s *server) runTemplateInstall(w http.ResponseWriter, r *http.Request, os store.OrgStore, p *core.Project, tpl *templates.Template, reqp *templateInstallRequest) {
	ctx := r.Context()
	req := *reqp
	if len(req.Databases) > 64 {
		s.writeError(w, r, invalid("databases", "too many database choices"))
		return
	}
	if len(req.RegistryCredentials) > 64 {
		s.writeError(w, r, invalid("registry_credentials", "too many image pull credential choices"))
		return
	}
	for _, ch := range req.Databases {
		if ch.ServiceID != "" {
			if _, err := os.Service(ctx, ch.ServiceID); err != nil {
				s.writeError(w, r, err)
				return
			}
		}
	}
	fetcher := s.d.TemplateFetcher
	if fetcher == nil {
		fetcher = &templates.GitHub{}
	}
	in := &templates.Installer{
		Store: s.d.Store, Importer: s.importerFor(r), Databases: s.d.P2.Databases, D2: s.d.D2, Fetcher: fetcher,
		Quota: func(ctx2 context.Context, os store.OrgStore, svcs ...*core.Service) error {
			for _, svc := range svcs {
				s.clampDemoServiceForImport(r, svc)
			}
			return s.quotaChecker().CheckServices(ctx2, s.quotaOrg(os), svcs...)
		},
		ValidateDatabase:    s.validateForImport,
		VariableEnvironment: req.VariableEnvironment,
		RegistryCredentials: req.RegistryCredentials,
		AuthorizeRegistryCredential: func() error {
			if membership(r).Role != core.RoleOwner {
				return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change image pull credentials", Field: "registry_credentials"}
			}
			return nil
		},
		PreviewQuota: func(ctx context.Context, os store.OrgStore) error {
			return s.quotaChecker().CheckPreview(ctx, s.quotaOrg(os))
		},
		Queue: func(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment) (*core.Deployment, error) {
			if s.d.Deploys == nil {
				return nil, unavailable("deployments")
			}
			if err := s.d.P2.Databases.PrepareDeploy(ctx, os, svc, env); err != nil {
				return nil, err
			}
			d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: "manual", CreatedBy: s.user(r).ID}
			// A Worker from the editor deploys its saved revision.
			if svc.Source.Type == core.SourceWorker && !svc.Source.WorkerApp() {
				doc, err := os.WorkerDocument(ctx, svc.ProjectID)
				if err != nil {
					return nil, err
				}
				d.CommitSHA = doc.Revision
			}
			if err := s.releaseGuard(r, os, d); err != nil {
				return nil, err
			}
			created, err := s.ensureGeneratedDomain(ctx, os, svc, env)
			if err != nil {
				return nil, err
			}
			if created {
				s.routesChanged(ctx)
			}
			if err := s.enqueue(r, os, d); err != nil {
				return nil, err
			}
			return d, nil
		},
	}
	unlock := lockQuota(os.OrgID()) // Install checks the quota and then creates
	res, err := in.Install(ctx, os.OrgID(), p.ID, s.user(r).ID, tpl, req.Variables, dryRun(r), req.Databases)
	unlock()
	if err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	if dryRun(r) {
		writeJSON(w, http.StatusOK, withRegions(importResult{Services: []core.Service{}, Planned: res.Planned, Database: res.Database, Databases: res.Databases, Bound: res.Bound, D2: res.D2, Warnings: res.Warnings, Preview: res.Preview, Environment: res.Environment, Deployment: res.Deployment}))
		return
	}
	for _, c := range res.Services {
		meta := map[string]any{"name": c.Name, "project_id": p.ID, "template": tpl.ID}
		if tpl.Source == templates.SourceCustom {
			meta["custom_template"] = true
		}
		if res.Commit != "" {
			meta["template_commit"] = res.Commit
		}
		s.audit(r, os, "service.create", "service:"+c.ID, meta)
	}
	if res.Database != nil {
		s.audit(r, os, "service.create", "service:"+res.Database.ID, map[string]any{"name": res.Database.Name, "project_id": p.ID, "template": tpl.ID, "custom_template": tpl.Source == templates.SourceCustom})
	}
	writeJSON(w, http.StatusCreated, withRegions(importResult{Services: res.Services, Database: res.Database, Databases: res.Databases, Bound: res.Bound, D2: res.D2, Warnings: res.Warnings, Preview: res.Preview, Environment: res.Environment, Commit: res.Commit, Deployment: res.Deployment, PublicPorts: res.PublicPorts}))
}

// ---------- database services ----------

type databaseReq struct {
	core.Service
	LinkTo     []string `json:"link_to"`
	BackupHour *int     `json:"backup_hour"`
	// BackupSchedule replaces BackupHour when set (docs/API.md "Backups").
	BackupSchedule *scheduleBody `json:"backup_schedule"`
	// PerEnvironmentPreviews gives every preview its own copy (the default is one copy shared
	// by the project's previews).
	PerEnvironmentPreviews bool `json:"per_environment_previews"`
	// VolumeSizeGB is the data volume's size threshold (0: none); see GET .../storage.
	VolumeSizeGB int `json:"volume_size_gb"`
}

type databaseView struct {
	core.Service
	LinkTo     []string `json:"link_to"`
	BackupHour int      `json:"backup_hour"`
	// BackupSchedule is the full schedule; BackupHour is the legacy view of it (-1 off).
	BackupSchedule backups.ScheduleView `json:"backup_schedule"`
	URLKey         string               `json:"url_variable"`
	// LinkKeys are every variable linked services receive (libSQL: URL and token).
	LinkKeys []string `json:"link_variables"`
	// PreviewMode is "shared" (one copy for all the project's previews), "environment" (one per
	// preview), or "" (one per preview, from before shared previews; nothing was migrated).
	PreviewMode string `json:"preview_mode"`
	// PreviewGatewayPort is the port previews reach a shared database at (0: never shared).
	PreviewGatewayPort int `json:"preview_gateway_port,omitempty"`
	// OrgShared: the org's other projects may link to it (ARCHITECTURE "Org-shared databases").
	OrgShared bool `json:"org_shared"`
	// SharedConsumers are the services of other projects linked to it (not in LinkTo).
	SharedConsumers []databases.SharedConsumer `json:"shared_consumers"`
}

// createServiceP2 sends source.type=database to createDatabase and everything else to the
// regular service handler.
func (s *server) createServiceP2(w http.ResponseWriter, r *http.Request) {
	if err := requireJSON(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, defaultBodyLimit))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var probe struct {
		Source struct {
			Type core.SourceType `json:"type"`
		} `json:"source"`
	}
	_ = json.Unmarshal(body, &probe)
	if probe.Source.Type != core.SourceDatabase {
		r.Body = io.NopCloser(bytes.NewReader(body))
		s.createService(w, r)
		return
	}
	s.createDatabase(w, r, body)
}

func (s *server) createDatabase(w http.ResponseWriter, r *http.Request, body []byte) {
	ctx := r.Context()
	if s.d.Secrets == nil || s.d.P2.Databases == nil {
		s.writeError(w, r, unavailable("database services"))
		return
	}
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req databaseReq
	if err := json.Unmarshal(body, &req); err != nil {
		s.writeError(w, r, invalid("", "malformed JSON body"))
		return
	}
	svc := req.Service
	svc.OwnerServiceID = ""
	svc.ID, svc.OrgID, svc.ProjectID, svc.CreatedAt = "", os.OrgID(), p.ID, s.now()
	if svc.Name == "" {
		svc.Name = svc.Source.DatabaseKind
	}
	svc.Slug = slugify(svc.Name)
	if k, ok := databases.Lookup(svc.Source.DatabaseKind); ok && svc.Resources.MemoryMB == 0 {
		svc.Resources.MemoryMB = k.MemoryMB
	}
	svc.Defaults()
	svc.Volumes = []core.Volume{{Name: "data", SizeGB: req.VolumeSizeGB}}
	if err := s.normalize(&svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkDemoService(r, &svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := checkMembers(nil, &svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	// End-of-life versions keep running where they already do; new databases start supported.
	if v, ok := databases.VersionOf(&svc); ok && !databases.Creatable(v, s.now()) {
		s.writeError(w, r, invalid("source.database_version", v.Label+" has reached its upstream end of life and is not offered for new databases"))
		return
	}
	// A private custom image pulls with an org registry credential, exactly as image services.
	if err := s.checkBuildChange(ctx, os, nil, &svc, membership(r).Role); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.validateServiceOTelScripts(ctx, r, os, p.ID, nil, svc.OTel); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.BackupHour != nil && (*req.BackupHour < -1 || *req.BackupHour > 23) {
		s.writeError(w, r, invalid("backup_hour", "backup_hour is the UTC hour 0-23, or -1 to disable daily backups"))
		return
	}
	var enableField string
	if req.BackupSchedule != nil {
		schedule, err := backups.Normalize(req.BackupSchedule.schedule())
		if err != nil {
			s.writeError(w, r, prefixField(p2Error(err), "backup_"))
			return
		}
		if schedule.Enabled {
			enableField = "backup_schedule.enabled"
		}
	} else if req.BackupHour != nil && *req.BackupHour >= 0 {
		enableField = "backup_hour"
	}
	if len(req.LinkTo) > 50 {
		s.writeError(w, r, invalid("link_to", "at most 50 linked services"))
		return
	}
	unlock := lockQuota(os.OrgID())
	if err := s.checkQuota(ctx, os, &svc, true); err != nil {
		unlock()
		s.writeError(w, r, err)
		return
	}
	err = s.d.Store.Tx(ctx, func(tx store.Store) error {
		org := tx.Org(os.OrgID())
		if enableField != "" {
			if err := requireScheduleTarget(ctx, org, enableField); err != nil {
				return err
			}
		}
		if err := s.d.P2.Databases.Create(ctx, tx, os.OrgID(), &svc, databases.CreateOptions{LinkTo: req.LinkTo, UpdatedBy: s.user(r).ID,
			PerEnvironmentPreviews: req.PerEnvironmentPreviews}); err != nil {
			return err
		}
		if req.BackupSchedule != nil {
			_, err := backups.SaveSchedule(ctx, org, svc.ID, req.BackupSchedule.schedule())
			return err
		}
		if req.BackupHour != nil {
			return org.SetBackupSchedule(ctx, svc.ID, *req.BackupHour)
		}
		return nil
	})
	unlock()
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = &Error{Status: http.StatusConflict, Code: codeConflict, Message: "a service with this name already exists in the project", Field: "name"}
		}
		s.writeError(w, r, p2Error(err))
		return
	}
	s.audit(r, os, "service.create", "service:"+svc.ID, map[string]any{"name": svc.Name, "project_id": p.ID, "database": svc.Source.DatabaseKind,
		"database_version": svc.Source.DatabaseVersion, "custom_image": svc.Source.DatabaseCustomImage})
	if len(req.LinkTo) > 0 {
		s.d.P2.Databases.PushPreviews(ctx, os.OrgID(), p.ID)
	}
	v, err := s.databaseView(r, os, &svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (s *server) databaseView(r *http.Request, os store.OrgStore, svc *core.Service) (*databaseView, error) {
	ctx := r.Context()
	v := &databaseView{Service: *svc, LinkTo: []string{}, BackupHour: -1}
	if k, ok := databases.Lookup(svc.Source.DatabaseKind); ok {
		v.URLKey = k.URLKey
		v.LinkKeys = databases.LinkKeys(k.Name, "")
	}
	links, err := os.ServiceLinks(ctx, svc.ID)
	if err != nil {
		return nil, err
	}
	if v.SharedConsumers, err = databases.SharedConsumers(ctx, os, svc); err != nil {
		return nil, err
	}
	other := map[string]bool{}
	for _, c := range v.SharedConsumers {
		other[c.ServiceID] = true
	}
	for _, l := range links {
		if other[l.ServiceID] {
			continue
		}
		if _, err := os.Service(ctx, l.ServiceID); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			return nil, err
		}
		v.LinkTo = append(v.LinkTo, l.ServiceID)
	}
	if _, err := os.SharedDatabase(ctx, svc.ID); err == nil {
		v.OrgShared = true
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if sc, err := os.BackupScheduleOf(ctx, svc.ID); err == nil {
		v.BackupHour = sc.Hour
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	sched, err := backups.LoadSchedule(ctx, os, svc.ID)
	if err != nil {
		return nil, err
	}
	v.BackupSchedule = backups.ViewSchedule(sched, s.now())
	pd, err := databases.PreviewMode(ctx, os, svc)
	if err != nil {
		return nil, err
	}
	if pd != nil {
		v.PreviewMode, v.PreviewGatewayPort = pd.Mode, pd.GatewayPort
	}
	return v, nil
}

// putPreviewDatabase switches a database between one copy shared by the project's previews and
// one per preview. Nothing is moved, merged or deleted: the response lists which link variables
// were rewritten, which were left alone because they were customized, and what to redeploy.
func (s *server) putPreviewDatabase(w http.ResponseWriter, r *http.Request) {
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Secrets == nil || s.d.P2.Databases == nil {
		s.writeError(w, r, unavailable("database services"))
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Mode != store.PreviewDatabaseShared && req.Mode != store.PreviewDatabaseEnvironment {
		s.writeError(w, r, invalid("mode", "mode must be shared or environment"))
		return
	}
	os := s.org(r)
	res, err := s.d.P2.Databases.SetPreviewMode(r.Context(), os.OrgID(), svc.ID, req.Mode, s.user(r).ID)
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("this database's previews cannot be switched (a platform database, being deleted, or the project's 64 shared database ports are in use)")
		}
		s.writeError(w, r, p2Error(err))
		return
	}
	s.audit(r, os, "service.preview_database", "service:"+svc.ID, map[string]any{"mode": res.Mode, "previous": res.Previous,
		"rewritten": len(res.Rewritten), "customized": len(res.Customized)})
	writeJSON(w, http.StatusOK, res)
}

// putOrgShare shares a Postgres or Redis with the org's other projects, or stops sharing it
// (409 while another project's service is linked). Only this org's projects ever see it.
func (s *server) putOrgShare(w http.ResponseWriter, r *http.Request) {
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Databases == nil {
		s.writeError(w, r, unavailable("database services"))
		return
	}
	var req struct {
		Shared *bool `json:"shared"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Shared == nil {
		s.writeError(w, r, invalid("shared", "shared must be true or false"))
		return
	}
	os := s.org(r)
	if *req.Shared {
		if _, err := s.d.P2.Databases.Share(r.Context(), os.OrgID(), svc.ID, s.user(r).ID); err != nil {
			if errors.Is(err, core.ErrConflict) {
				err = conflict("this database cannot be shared (being deleted, or the organization's 64 shared database ports are in use)")
			}
			s.writeError(w, r, p2Error(err))
			return
		}
	} else if err := s.d.P2.Databases.Unshare(r.Context(), os.OrgID(), svc.ID); err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("services of other projects are linked to this database; unlink them first")
		} else if errors.Is(err, core.ErrNotFound) {
			err = nil
		}
		if err != nil {
			s.writeError(w, r, p2Error(err))
			return
		}
	}
	s.audit(r, os, "service.org_share", "service:"+svc.ID, map[string]any{"shared": *req.Shared})
	v, err := s.databaseView(r, os, svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type sharedDatabaseView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
	// LinkedServices are this org's services of other projects linked to it.
	LinkedServices []string `json:"linked_services"`
}

// listSharedDatabases lists the org's shared databases (names only, never a credential), for
// linking a service of another project. ?project= leaves out that project's own databases.
func (s *server) listSharedDatabases(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	rows, err := os.SharedDatabases(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	skip := r.URL.Query().Get("project")
	out := []sharedDatabaseView{}
	for _, d := range rows {
		db, err := os.Service(ctx, d.ServiceID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if db.Deleting || db.ProjectID == skip {
			continue
		}
		v := sharedDatabaseView{ID: db.ID, Name: db.Name, Kind: db.Source.DatabaseKind, ProjectID: db.ProjectID, LinkedServices: []string{}}
		if p, err := os.Project(ctx, db.ProjectID); err == nil {
			v.ProjectName = p.Name
		}
		consumers, err := databases.SharedConsumers(ctx, os, db)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, c := range consumers {
			v.LinkedServices = append(v.LinkedServices, c.ServiceID)
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// createDomainP2 refuses domains for database services (they are never public).
func (s *server) createDomainP2(w http.ResponseWriter, r *http.Request) {
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if databases.IsDatabase(svc) {
		s.writeError(w, r, invalid("", "database services are never public and cannot have a domain"))
		return
	}
	if s.demoRestricted(r) {
		s.writeError(w, r, forbidden("custom domains are disabled in demo mode; use the generated hostname instead"))
		return
	}
	s.createDomain(w, r)
}

func (s *server) databaseService(r *http.Request) (*core.Service, error) {
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		return nil, err
	}
	if !databases.IsDatabase(svc) {
		return nil, invalid("", "the service is not a database")
	}
	return svc, nil
}

func (s *server) listLinks(w http.ResponseWriter, r *http.Request) {
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.databaseView(r, s.org(r), svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) addLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Databases == nil {
		s.writeError(w, r, unavailable("database services"))
		return
	}
	var req struct {
		ServiceID string `json:"service_id"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if strings.TrimSpace(req.ServiceID) == "" {
		s.writeError(w, r, invalid("service_id", "service_id is required"))
		return
	}
	os := s.org(r)
	targetSvc, err := os.Service(ctx, req.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !core.CanEditArchitecture(s.effectiveRole(r, targetSvc.ProjectID)) {
		s.writeError(w, r, forbidden("requires engineer, project admin, or owner role on the target service's project"))
		return
	}
	if err := s.d.P2.Databases.Link(ctx, os.OrgID(), svc.ID, req.ServiceID, s.user(r).ID); err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	s.audit(r, os, "service.link", "service:"+svc.ID, map[string]any{"service_id": req.ServiceID})
	v, err := s.databaseView(r, os, svc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deleteLink(w http.ResponseWriter, r *http.Request) {
	svc, err := s.databaseService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Databases == nil {
		s.writeError(w, r, unavailable("database services"))
		return
	}
	os := s.org(r)
	target := chi.URLParam(r, "target")
	targetSvc, err := os.Service(r.Context(), target)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !core.CanEditArchitecture(s.effectiveRole(r, targetSvc.ProjectID)) {
		s.writeError(w, r, forbidden("requires engineer, project admin, or owner role on the target service's project"))
		return
	}
	if err := s.d.P2.Databases.Unlink(r.Context(), os.OrgID(), svc.ID, target); err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	s.audit(r, os, "service.unlink", "service:"+svc.ID, map[string]any{"service_id": target})
	noContent(w)
}

// ---------- backups ----------

func (s *server) runBackup(w http.ResponseWriter, r *http.Request) {
	svc, err := s.backupableService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	var req struct {
		EnvironmentID string `json:"environment_id"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	os := s.org(r)
	b, err := s.d.P2.Backups.Run(r.Context(), os.OrgID(), svc.ID, backups.RunOptions{EnvironmentID: req.EnvironmentID, Trigger: "manual", By: s.user(r).ID})
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("a backup of this service is already running")
		}
		s.writeError(w, r, p2Error(err))
		return
	}
	s.audit(r, os, "backup.run", "service:"+svc.ID, map[string]any{"backup_id": b.ID, "backup_type": b.BackupType})
	writeJSON(w, http.StatusCreated, b)
}

func (s *server) listBackups(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, 500)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	list, err := os.Backups(r.Context(), svc.ID, limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(list))
}

// Check inside the schedule write transaction. Project-scoped callers may
// schedule backups without being allowed to read the target's credentials.
func requireScheduleTarget(ctx context.Context, org store.OrgStore, field string) error {
	_, err := org.BackupTarget(ctx)
	if errors.Is(err, core.ErrNotFound) {
		return invalid(field, backups.ErrNoTarget.Msg)
	}
	return err
}

func (s *server) putBackupSchedule(w http.ResponseWriter, r *http.Request) {
	svc, err := s.backupableService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// The legacy {hour} field shadows the schedule's hour in the full form.
	var req struct {
		Hour *int `json:"hour"`
		scheduleBody
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Frequency == "" && (req.Hour == nil || *req.Hour < -1 || *req.Hour > 23) {
		s.writeError(w, r, invalid("hour", "hour is 0-23 (the backup hour in the schedule's timezone), or -1 to pause the schedule (or send a schedule with frequency)"))
		return
	}
	ctx := r.Context()
	os := s.org(r)
	var sched backups.Schedule
	err = s.d.Store.Tx(ctx, func(tx store.Store) error {
		org := tx.Org(os.OrgID())
		in := req.schedule()
		field := "schedule.enabled"
		if req.Frequency == "" {
			// Preserve the current timezone and retention even across concurrent edits.
			cur, err := backups.LoadSchedule(ctx, org, svc.ID)
			if err != nil {
				return err
			}
			in = backups.WithLegacyHour(cur, *req.Hour)
			field = "hour"
		} else if req.Hour != nil {
			in.Hour = *req.Hour
		}
		if in.Enabled {
			if err := requireScheduleTarget(ctx, org, field); err != nil {
				return err
			}
		}
		var err error
		sched, err = backups.SaveSchedule(ctx, org, svc.ID, in)
		return err
	})
	if err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	hour, _ := backups.Encode(sched)
	s.audit(r, os, "backup.schedule", "service:"+svc.ID, map[string]any{"hour": hour, "enabled": sched.Enabled, "frequency": sched.Frequency,
		"timezone": sched.Timezone})
	writeJSON(w, http.StatusOK, backupScheduleResponse{ServiceID: svc.ID, Hour: hour, Schedule: backups.ViewSchedule(sched, s.now())})
}

// scheduleBody is a schedule in a request: enabled defaults to true when omitted, the same
// on create and on PUT.
type scheduleBody struct {
	Enabled *bool `json:"enabled"`
	backups.Schedule
}

func (b scheduleBody) schedule() backups.Schedule {
	s := b.Schedule
	s.Enabled = b.Enabled == nil || *b.Enabled
	return s
}

type backupScheduleResponse struct {
	ServiceID string               `json:"service_id"`
	Hour      int                  `json:"hour"` // legacy: -1 off
	Schedule  backups.ScheduleView `json:"schedule"`
}

// previewBackupSchedule validates a schedule and lists its next runs without saving it (the
// UI's live preview).
func (s *server) previewBackupSchedule(w http.ResponseWriter, r *http.Request) {
	var in backups.Schedule
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	in.Enabled = true
	sched, err := backups.Normalize(in)
	if err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	writeJSON(w, http.StatusOK, backups.ViewSchedule(sched, s.now()))
}

// prefixField renames the field of a validation error (schedule.hour → backup_schedule.hour).
func prefixField(err error, prefix string) error {
	if e, ok := errors.AsType[*Error](err); ok && e.Field != "" {
		c := *e
		c.Field = prefix + c.Field
		return &c
	}
	return err
}

func (s *server) putBackupTarget(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	var req backups.TargetInput
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	hasPass := req.EncryptionPassphrase != nil
	if hasPass {
		if ok, wait := s.backupKeyRotations.allowAll(s.now(), "user:"+s.user(r).ID, "org:"+os.OrgID()); !ok {
			req.EncryptionPassphrase = nil
			s.writeError(w, r, rateLimited(w, wait, "too many backup encryption key rotations; wait before retrying"))
			return
		}
	}
	t, err := s.d.P2.Backups.PutTarget(r.Context(), os.OrgID(), s.user(r).ID, req)
	req.EncryptionPassphrase = nil
	if err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	v := s.backupTargetView(r, os, t)
	s.audit(r, os, "backup_target.set", "org:"+os.OrgID(), map[string]any{"endpoint": t.Endpoint, "bucket": t.Bucket})
	if hasPass {
		s.audit(r, os, "backup_encryption.set", "org:"+os.OrgID(), map[string]any{"key_version": v.EncryptionKeyVersion})
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) getBackupTarget(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	os := s.org(r)
	t, err := os.BackupTarget(r.Context())
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			err = notFound("backup target")
		}
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.backupTargetView(r, os, t))
}

func (s *server) deleteBackupTarget(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	// Serialize removal with schedule writes on both SQLite and PostgreSQL.
	ctx := r.Context()
	err := s.d.Store.Tx(ctx, func(tx store.Store) error {
		return tx.Org(os.OrgID()).DeleteBackupTarget(ctx)
	})
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			err = notFound("backup target")
		}
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "backup_target.delete", "org:"+os.OrgID(), nil)
	noContent(w)
}

// ---------- notifications ----------

func (s *server) getNotifications(w http.ResponseWriter, r *http.Request) {
	if s.d.P2.Notify == nil {
		s.writeError(w, r, unavailable("notifications"))
		return
	}
	st, err := s.d.P2.Notify.Get(r.Context(), s.org(r).OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// telegramPreview serves an example Telegram widget card as its own sandboxed HTML document,
// for the iframe on the settings page. It holds sample data only.
func (s *server) telegramPreview(w http.ResponseWriter, r *http.Request) {
	if s.d.P2.Notify == nil {
		s.writeError(w, r, unavailable("notifications"))
		return
	}
	q := r.URL.Query()
	doc, ok := s.d.P2.Notify.WidgetPreview(q.Get("sample"), q.Get("lang"), q.Get("scheme"))
	if !ok {
		s.writeError(w, r, invalid("sample", "sample must be one of "+strings.Join(notify.PreviewSamples, ", ")+"; lang zh or en; scheme light or dark"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", notify.PreviewCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc)
}

func (s *server) putNotifications(w http.ResponseWriter, r *http.Request) {
	if s.d.P2.Notify == nil {
		s.writeError(w, r, unavailable("notifications"))
		return
	}
	var req struct {
		Language string                `json:"language"`
		Items    []notify.ChannelInput `json:"items"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Items == nil {
		req.Items = []notify.ChannelInput{}
	}
	os := s.org(r)
	st, err := s.d.P2.Notify.Put(r.Context(), os.OrgID(), req.Language, req.Items)
	if err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	kinds := make([]string, len(st.Items))
	for i, c := range st.Items {
		kinds[i] = c.Kind
	}
	s.audit(r, os, "notifications.set", "org:"+os.OrgID(), map[string]any{"channels": kinds, "language": st.Language})
	writeJSON(w, http.StatusOK, st)
}

// notifyTestsPerMinute bounds test sends per channel and per user: each one is a real message
// to a chat or an outbound request.
const notifyTestsPerMinute = 6

// testNotification sends a sample event to one saved channel and reports how it went. A
// delivery failure is a 200 with ok false; the error never carries the channel's secrets.
func (s *server) testNotification(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	channel := chi.URLParam(r, "channel")
	// The id is looked up first, so another org's channel is "not found" even here.
	chans, err := os.NotificationChannels(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !slices.ContainsFunc(chans, func(c store.NotificationChannel) bool { return c.ID == channel }) {
		s.writeError(w, r, notFound("notification channel"))
		return
	}
	if s.d.P2.Notify == nil {
		s.writeError(w, r, unavailable("notifications"))
		return
	}
	var in notify.TestInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	// Bad input is refused before it spends the budget.
	if err := notify.ValidateTestInput(in); err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	if ok, wait := s.notifyTests.allowAll(s.now(), "channel:"+os.OrgID()+"|"+channel, "user:"+s.user(r).ID); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many test notifications; wait before retrying"))
		return
	}
	res, err := s.d.P2.Notify.Test(r.Context(), os.OrgID(), channel, in)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			err = notFound("notification channel")
		}
		s.writeError(w, r, p2Error(err))
		return
	}
	s.audit(r, os, "notifications.test", "notification_channel:"+channel, map[string]any{"event": in.Event, "state": in.State, "format": in.Format, "ok": res.OK})
	writeJSON(w, http.StatusOK, res)
}
