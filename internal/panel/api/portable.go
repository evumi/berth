package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/portable"
	"github.com/evumi/berth/internal/panel/portable/migrate"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// Export and import of projects, services, variables and domains (issue #95, docs/API.md
// "Export and import"). Values leave the server only sealed with the caller's passphrase,
// inside internal/panel/secrets; an import resolves every name through the target org.

const (
	// A document travels as a JSON string (document_text), so its escaping may grow it.
	transferBodyLimit = 3*portable.MaxBytes + 64<<10
	maxExportIDs      = 50
)

type exportSealer interface {
	SealExport(ctx context.Context, os store.OrgStore, refs []secrets.ExportRef, passphrase, apiVersion, digest string) (*secrets.Envelope, error)
}

type importStorer interface {
	StoreImported(ctx context.Context, o *secrets.OpenedExport, ref string, dst *core.Variable) error
	ImportedEqual(ctx context.Context, o *secrets.OpenedExport, ref string, cur *core.Variable) (bool, error)
}

type exportReq struct {
	ProjectIDs    []string `json:"project_ids"`
	ServiceIDs    []string `json:"service_ids"`
	IncludeValues bool     `json:"include_values"`
	Passphrase    string   `json:"passphrase"`
	Format        string   `json:"format"`
}

// bearerNeeds refuses an OAuth token that lacks any of scopes; sessions pass. The route's own
// scope (scopes.go) is one of them; these are the others the route's answer needs. High-risk
// scopes checked here also record an oauth.scope_used audit entry.
func (s *server) bearerNeeds(r *http.Request, scopes ...string) error {
	b := auth.BearerFrom(r.Context())
	if b == nil {
		return nil
	}
	for _, sc := range scopes {
		if !b.HasScope(sc) {
			return &Error{Status: http.StatusForbidden, Code: codeForbidden, RequiredScope: sc,
				Message: "the CLI sign-in was not granted " + sc + "; run `berth login` again to grant it"}
		}
	}
	for _, name := range scopes {
		sc, ok := oauth.LookupScope(name)
		if !ok || !sc.HighRisk {
			continue
		}
		pattern := ""
		org := ""
		if rctx := chi.RouteContext(r.Context()); rctx != nil {
			pattern = rctx.RoutePattern()
			org = rctx.URLParam("org")
		}
		meta := map[string]any{"grant_id": b.GrantID, "scope": name, "route": r.Method + " " + pattern}
		if org != "" && b.HasOrg(org) && s.isMember(r, org, b.User.ID) {
			s.audit(r, s.d.Store.Org(org), "oauth.scope_used", "user:"+b.User.ID, meta)
		} else {
			s.log.InfoContext(r.Context(), "oauth high-risk scope used", "user", b.User.ID, "grant_id", b.GrantID, "scope", name, "route", meta["route"])
		}
	}
	return nil
}

func (s *server) rateLimitSecrets(w http.ResponseWriter, r *http.Request) bool {
	if ok, wait := s.reveals.allow(s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many secret exports, imports or reveals; try again in a few minutes"})
		return false
	}
	return true
}

// kdfError maps a key derivation that ended with its request (cancelled, or queued past the
// deadline for one of the few KDF slots) to a retryable answer instead of an internal error.
func kdfError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable,
			Message: "the passphrase key derivation did not finish before the request ended; try again"}
	}
	return err
}

func portableError(err error) error {
	if pe, ok := errors.AsType[*portable.Error](err); ok {
		return invalid("", pe.Error())
	}
	return err
}

func (s *server) exportOrg(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, os := r.Context(), s.org(r)
	// The document holds service configuration and variable metadata.
	if err := s.bearerNeeds(r, oauth.ScopeProjectsRead, oauth.ScopeServicesRead, oauth.ScopeVariablesRead); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req exportReq
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if req.Format == "" {
		req.Format = "json"
	}
	if req.Format != "json" && req.Format != "yaml" {
		s.writeError(w, r, invalid("format", "format must be json or yaml"))
		return
	}
	if len(req.ProjectIDs) > maxExportIDs || len(req.ServiceIDs) > maxExportIDs {
		s.writeError(w, r, invalid("project_ids", "at most "+itoa(maxExportIDs)+" projects and services per export"))
		return
	}
	var sealer exportSealer
	if req.IncludeValues {
		if role := membership(r).Role; role != core.RoleMember && role != core.RoleOwner {
			s.writeError(w, r, forbidden("only members and owners can export variable values"))
			return
		}
		if err := s.bearerNeeds(r, oauth.ScopeSecretsReveal); err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := secrets.ValidPassphrase(req.Passphrase); err != nil {
			s.writeError(w, r, invalid("passphrase", "a passphrase of "+itoa(secrets.MinPassphrase)+" to "+itoa(secrets.MaxPassphrase)+" characters is required to export values"))
			return
		}
		var ok bool
		if sealer, ok = s.d.Secrets.(exportSealer); !ok {
			s.writeError(w, r, unavailable("exporting variable values"))
			return
		}
	} else if req.Passphrase != "" {
		s.writeError(w, r, invalid("passphrase", "passphrase is only used with include_values"))
		return
	}
	doc, refs, err := portable.Export(ctx, os, portable.Selection{ProjectIDs: req.ProjectIDs, ServiceIDs: req.ServiceIDs, Values: req.IncludeValues, Now: s.now()})
	if err != nil {
		s.writeError(w, r, portableError(err))
		return
	}
	if req.IncludeValues {
		// Exporting encrypted values acts as a secret reveal: every exported project must permit
		// revealing production secrets (blocks exfiltrating demo_protected showcase secrets).
		if allProjects, perr := os.Projects(ctx); perr == nil {
			bySlug := make(map[string]core.Project, len(allProjects))
			for _, p := range allProjects {
				bySlug[p.Slug] = p
			}
			for _, dp := range doc.Projects {
				if p, ok := bySlug[dp.Slug]; ok && !core.CanRevealSecrets(s.effectiveRole(r, p.ID), core.EnvProduction) {
					s.writeError(w, r, forbidden("you do not have permission to export variable values from a read-only project"))
					return
				}
			}
		}
	}
	if req.IncludeValues {
		if !s.rateLimitSecrets(w, r) {
			return
		}
		digest, err := doc.Digest()
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if doc.Secrets, err = sealer.SealExport(ctx, os, refs, req.Passphrase, portable.APIVersion, digest); err != nil {
			s.writeError(w, r, kdfError(err))
			return
		}
	}
	body, err := portable.Marshal(doc, req.Format)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Never hand out a file the import would refuse (size, counts): sealed values grow by a
	// third as base64.
	if _, err := portable.Parse(body); err != nil {
		msg := err.Error()
		if pe, ok := errors.AsType[*portable.Error](err); ok {
			msg = pe.Error()
		}
		s.writeError(w, r, invalid("", "this export could not be imported ("+msg+"); export one project at a time, or without values"))
		return
	}
	services, variables := 0, 0
	projectIDs := make([]string, 0, len(doc.Projects))
	for _, p := range doc.Projects {
		services += len(p.Services)
		for _, e := range p.Environments {
			variables += len(e.Variables)
		}
	}
	if pp, err := os.Projects(ctx); err == nil {
		for _, p := range pp {
			for _, dp := range doc.Projects {
				if dp.Slug == p.Slug {
					projectIDs = append(projectIDs, p.ID)
				}
			}
		}
	}
	s.audit(r, os, "org.exported", "org:"+os.OrgID(), map[string]any{"scope": doc.Metadata.Scope, "project_ids": projectIDs,
		"services": services, "variables": variables, "sealed": req.IncludeValues, "format": req.Format})
	name := "berth-export"
	if len(doc.Projects) == 1 {
		name += "-" + doc.Projects[0].Slug
	}
	if req.Format == "yaml" {
		w.Header().Set("Content-Type", "application/yaml")
		name += ".yaml"
	} else {
		w.Header().Set("Content-Type", "application/json")
		name += ".json"
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// ---- import ----

// Conflict policies: what an import does with a resource that exists and differs.
const (
	policySkip      = "skip"
	policyOverwrite = "overwrite"
	policyRename    = "rename"
)

// Plan statuses and actions.
const (
	statusCreate    = "create"
	statusUpdate    = "update"
	statusUnchanged = "unchanged"
	statusConflict  = "conflict"

	actionCreate = "create"
	actionUpdate = "update"
	actionRename = "rename"
	actionSkip   = "skip"
	actionNone   = "none"
)

type importReq struct {
	Document     json.RawMessage `json:"document"`
	DocumentText string          `json:"document_text"`
	Passphrase   string          `json:"passphrase"`
	Conflict     string          `json:"conflict"`
	ProjectID    string          `json:"project_id"`
	// SourceFormat optionally converts external platform exports (auto, coolify, dokploy,
	// caprover, vercel, compose) into a Berth portable document before planning/applying.
	// Empty or "berth" preserves strict Berth portable parsing.
	SourceFormat string `json:"source_format"`
	// ProjectName overrides the fallback project name when converting an external export.
	ProjectName string `json:"project_name"`
}

type planItem struct {
	Kind        string   `json:"kind"` // project | environment | service | variable | config_file | domain
	Project     string   `json:"project"`
	Environment string   `json:"environment,omitempty"`
	Service     string   `json:"service,omitempty"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	Action      string   `json:"action"`
	Target      string   `json:"target,omitempty"` // the new slug of a renamed resource
	ID          string   `json:"id,omitempty"`     // in the target org; empty for a dry-run create
	Changes     []string `json:"changes,omitempty"`
	// Details are the settings a create, rename or overwrite writes (source, image, command,
	// build; copy keys, protection), so a reviewer sees what the file asks for.
	Details map[string]any `json:"details,omitempty"`
	Reason  string         `json:"reason,omitempty"`
}

type importSummary struct {
	Create    int `json:"create"`
	Update    int `json:"update"`
	Unchanged int `json:"unchanged"`
	Conflict  int `json:"conflict"`
	Skipped   int `json:"skipped"`
}

type importResultView struct {
	DryRun       bool          `json:"dry_run"`
	SourceFormat string        `json:"source_format,omitempty"`
	Conflict     string        `json:"conflict"`
	Values       string        `json:"values"` // none | excluded | encrypted | imported
	Items        []planItem    `json:"items"`
	Summary      importSummary `json:"summary"`
	// Warnings are the server's own findings (dropped regions, conversion notes); raw file metadata
	// from berth exports is never echoed verbatim.
	Warnings []portable.Warning `json:"warnings"`
}

// domainDNS is a custom hostname's expected records, looked up before the transaction.
type domainDNS struct {
	expected []core.DomainDNSRecord
	apex     bool
}

var errImportDryRun = errors.New("dry run")

func (s *server) importOrg(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx, os := r.Context(), s.org(r)
	if s.d.Secrets == nil {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	if err := s.bearerNeeds(r, oauth.ScopeServicesWrite, oauth.ScopeVariablesWrite); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req importReq
	if err := decode(w, r, &req, transferBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Conflict == "" {
		req.Conflict = policySkip
	}
	if req.Conflict != policySkip && req.Conflict != policyOverwrite && req.Conflict != policyRename {
		s.writeError(w, r, invalid("conflict", "conflict must be skip, overwrite or rename"))
		return
	}
	raw := []byte(req.DocumentText)
	switch {
	case len(req.Document) > 0 && req.DocumentText != "":
		s.writeError(w, r, invalid("document", "send document or document_text, not both"))
		return
	case len(req.Document) > 0:
		raw = req.Document
	case req.DocumentText == "":
		s.writeError(w, r, invalid("document", "document or document_text is required"))
		return
	}
	if !migrate.ValidFormat(req.SourceFormat) {
		s.writeError(w, r, invalid("source_format", "source_format must be berth, auto, coolify, dokploy, caprover, vercel, railway, render, fly, heroku, or compose"))
		return
	}
	var doc *portable.Document
	var convertWarnings []portable.Warning
	detectedFormat := strings.ToLower(strings.TrimSpace(req.SourceFormat))
	if detectedFormat == "" || detectedFormat == migrate.FormatBerth {
		detectedFormat = migrate.FormatBerth
		var perr error
		doc, perr = portable.Parse(raw)
		if perr != nil {
			s.writeError(w, r, portableError(perr))
			return
		}
	} else {
		conv, cerr := migrate.Convert(raw, migrate.Options{
			Format:      detectedFormat,
			ProjectName: strings.TrimSpace(req.ProjectName),
			Now:         s.now(),
		})
		if cerr != nil {
			s.writeError(w, r, portableError(cerr))
			return
		}
		detectedFormat = conv.Format
		doc = conv.Document
		convertWarnings = conv.Warnings
	}
	// A plan compares sealed values with stored ones, so whoever supplies an envelope or a
	// passphrase could test guesses: that is a reveal.
	if doc.Secrets != nil || req.Passphrase != "" {
		if err := s.bearerNeeds(r, oauth.ScopeSecretsReveal); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if req.ProjectID != "" && len(doc.Projects) != 1 {
		s.writeError(w, r, invalid("project_id", "project_id needs a document with exactly one project"))
		return
	}
	storer, ok := s.d.Secrets.(importStorer)
	if !ok {
		s.writeError(w, r, unavailable("importing variables"))
		return
	}
	values := "none"
	var opened *secrets.OpenedExport
	switch {
	case doc.Secrets != nil && req.Passphrase != "":
		if !s.rateLimitSecrets(w, r) {
			return
		}
		digest, err := doc.Digest()
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if opened, err = secrets.OpenExport(ctx, doc.Secrets, req.Passphrase, doc.APIVersion, digest); err != nil {
			switch {
			case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
				err = kdfError(err)
			case errors.Is(err, secrets.ErrExportEdited):
				// Also what a file sealed before the digest existed gets.
				err = invalid("document", "the file's settings were changed after it was exported, or it was exported by an older Berth, so its encrypted values cannot be used; re-export the file, or import it without the passphrase")
			case errors.Is(err, core.ErrInvalid):
				err = invalid("passphrase", "the passphrase is wrong or the secrets block is damaged")
			}
			s.writeError(w, r, err)
			return
		}
		defer opened.Close()
		values = "imported"
	case doc.Secrets != nil:
		values = "encrypted"
	case req.Passphrase != "":
		s.writeError(w, r, invalid("passphrase", "the document holds no encrypted values"))
		return
	default:
		for _, p := range doc.Projects {
			for _, e := range p.Environments {
				if len(e.Variables) > 0 {
					values = "excluded"
				}
			}
		}
	}
	dry := dryRun(r)
	im := &importer{s: s, r: r, orgID: os.OrgID(), user: s.user(r).ID, role: membership(r).Role, policy: req.Conflict,
		dry: dry, opened: opened, values: storer}
	if !dry {
		// DNS lookups happen here, never while the transaction holds the write lock.
		im.dns = s.lookupDomainDNS(ctx, doc)
	}
	unlock := lockQuota(os.OrgID())
	err := s.d.Store.Tx(ctx, func(tx store.Store) error {
		s.importTx.Add(1)
		defer s.importTx.Add(-1)
		im.reset(tx)
		if err := im.run(ctx, doc, req.ProjectID); err != nil {
			return err
		}
		if dry {
			return errImportDryRun
		}
		return nil
	})
	unlock()
	if err != nil && !errors.Is(err, errImportDryRun) {
		s.writeError(w, r, err)
		return
	}
	allWarnings := make([]portable.Warning, 0, len(convertWarnings)+len(im.warnings))
	allWarnings = append(allWarnings, convertWarnings...)
	allWarnings = append(allWarnings, im.warnings...)
	view := importResultView{DryRun: dry, SourceFormat: detectedFormat, Conflict: req.Conflict, Values: values, Items: make([]planItem, 0, len(im.items)), Warnings: allWarnings}
	if view.Warnings == nil {
		view.Warnings = []portable.Warning{}
	}
	for _, it := range im.items {
		if dry && (it.Action == actionCreate || it.Action == actionRename) {
			it.ID = "" // rolled back
		}
		switch it.Status {
		case statusCreate:
			view.Summary.Create++
		case statusUpdate:
			view.Summary.Update++
		case statusUnchanged:
			view.Summary.Unchanged++
		case statusConflict:
			view.Summary.Conflict++
		}
		if it.Action == actionSkip {
			view.Summary.Skipped++
		}
		view.Items = append(view.Items, *it)
	}
	meta := map[string]any{"projects": len(doc.Projects), "conflict": req.Conflict,
		"create": view.Summary.Create, "update": view.Summary.Update, "unchanged": view.Summary.Unchanged,
		"conflicts": view.Summary.Conflict, "skipped": view.Summary.Skipped, "sealed_mode": values, "sealed_count": opened.Len()}
	if dry {
		if opened != nil {
			// A plan that opened an envelope compared values: recorded like a reveal, with the
			// compared variables' ids (never their values).
			meta["compared_variable_ids"] = nonNil(im.compared)
			s.audit(r, os, "org.import_planned", "org:"+os.OrgID(), meta)
		}
	} else {
		im.afterCommit(ctx)
		meta["variables_written"] = im.varsWritten
		s.audit(r, os, "org.imported", "org:"+os.OrgID(), meta)
	}
	writeJSON(w, http.StatusOK, view)
}

// lookupDomainDNS resolves the expected records of every valid custom hostname of doc.
func (s *server) lookupDomainDNS(ctx context.Context, doc *portable.Document) map[string]domainDNS {
	m, ok := s.dnsManager()
	if !ok {
		return nil
	}
	out := map[string]domainDNS{}
	for _, p := range doc.Projects {
		for _, e := range p.Environments {
			for _, d := range e.Domains {
				host := normalizeHost(d.Hostname)
				if _, done := out[host]; done || !validHostname(host) || s.reservedHost(host) || s.platformHost(host) {
					continue
				}
				if expected, apex, err := m.DomainDNSExpected(ctx, host); err == nil {
					out[host] = domainDNS{expected, apex}
				}
			}
		}
	}
	return out
}

func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// importer applies one document inside one transaction. Every lookup goes through os, the
// target org's store: names in the file are matched, IDs never read from it.
type importer struct {
	s      *server
	r      *http.Request
	orgID  string
	user   string
	role   core.Role
	policy string
	dry    bool
	opened *secrets.OpenedExport
	values importStorer
	dns    map[string]domainDNS

	tx       store.Store
	os       store.OrgStore
	items    []*planItem
	warnings []portable.Warning
	// hosts maps every hostname of the org to "<service>|<environment>".
	hosts   map[string]string
	regions map[string]bool

	routes        bool
	otelChanged   bool
	closePreviews []string
	// background: imported services (by target ID) that are background services, which take
	// no domains.
	background  map[string]bool
	varsWritten int
	// compared lists the variables whose stored values a plan compared with sealed ones.
	compared []string
	audits   []importAudit
}

type importAudit struct {
	action, target string
	meta           map[string]any
}

func (im *importer) reset(tx store.Store) {
	im.tx, im.os = tx, tx.Org(im.orgID)
	im.items, im.warnings, im.hosts, im.regions = nil, nil, nil, nil
	im.routes, im.otelChanged, im.closePreviews, im.varsWritten, im.audits, im.compared = false, false, nil, 0, nil, nil
}

func (im *importer) add(it planItem) *planItem {
	p := &it
	im.items = append(im.items, p)
	return p
}

func (im *importer) audit(action, target string, meta map[string]any) {
	im.audits = append(im.audits, importAudit{action, target, meta})
}

// userError is the safe message of a validation error, or ok=false for an internal one.
func userError(err error) (string, bool) {
	var e *Error
	var re *core.RegionError
	switch {
	case errors.As(err, &e):
		return e.Message, true
	case errors.As(err, &re):
		return "deployment_regions: " + re.Msg, true
	case errors.Is(err, core.ErrConflict):
		return "it conflicts with an existing resource", true
	case errors.Is(err, core.ErrNotFound):
		return "something it refers to does not exist", true
	case errors.Is(err, core.ErrInvalid):
		return "it is invalid", true
	}
	return "", false
}

func (im *importer) run(ctx context.Context, doc *portable.Document, targetProject string) error {
	projects, err := im.os.Projects(ctx)
	if err != nil {
		return err
	}
	im.hosts = map[string]string{}
	for _, p := range projects {
		doms, err := im.os.ProjectDomains(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, d := range doms {
			im.hosts[d.Hostname] = d.ServiceID + "|" + d.EnvironmentID
		}
	}
	// A renamed project must not take a slug the document itself imports next.
	taken := map[string]bool{}
	for _, p := range projects {
		taken[p.Slug] = true
	}
	for _, dp := range doc.Projects {
		taken[dp.Slug] = true
	}
	for i := range doc.Projects {
		if err := im.project(ctx, &doc.Projects[i], projects, taken, targetProject); err != nil {
			return err
		}
		if projects, err = im.os.Projects(ctx); err != nil {
			return err
		}
	}
	return nil
}

func projectChanges(cur *core.Project, dp *portable.Project, keys []string) []string {
	var ch []string
	if pv := dp.Previews; pv != nil {
		if cur.PreviewsEnabled != pv.Enabled {
			ch = append(ch, "previews.enabled")
		}
		if cur.PreviewIdleHours != pv.IdleHours {
			ch = append(ch, "previews.idle_hours")
		}
		if want := copyKeys(pv.CopyKeys); !slices.Equal(keys, want) && !(len(keys) == 0 && len(want) == 0) {
			ch = append(ch, "previews.copy_keys")
		}
	}
	if dp.Protection != nil && cur.Protection != *dp.Protection {
		ch = append(ch, "protection")
	}
	if dp.Toolbar != nil && cur.Toolbar != *dp.Toolbar {
		ch = append(ch, "toolbar")
	}
	return ch
}

func copyKeys(keys []string) []string {
	k := slices.Clone(keys)
	sort.Strings(k)
	k = slices.Compact(k)
	if k == nil {
		k = []string{}
	}
	return k
}

func validProjectSettings(dp *portable.Project) error {
	pv := dp.Previews
	if pv == nil {
		return nil
	}
	if pv.IdleHours < 0 || pv.IdleHours > 720 {
		return invalid("previews.idle_hours", "previews.idle_hours must be between 0 and 720")
	}
	if len(pv.CopyKeys) > maxPreviewCopyKeys {
		return invalid("previews.copy_keys", "at most "+itoa(maxPreviewCopyKeys)+" preview copy keys")
	}
	for _, k := range pv.CopyKeys {
		if !validVarKey(k) {
			return invalid("previews.copy_keys", "invalid variable key "+strconv.Quote(trimSlug(k, 64)))
		}
	}
	return nil
}

// projectSettings is a project as the document asks for it; absent sections keep base's.
func projectSettings(base core.Project, dp *portable.Project) core.Project {
	if pv := dp.Previews; pv != nil {
		base.PreviewsEnabled, base.PreviewIdleHours = pv.Enabled, pv.IdleHours
	}
	if dp.Protection != nil {
		base.Protection = *dp.Protection
	}
	if dp.Toolbar != nil {
		base.Toolbar = *dp.Toolbar
	}
	return base
}

func projectDetails(p core.Project, keys []string) map[string]any {
	return map[string]any{"previews": map[string]any{"enabled": p.PreviewsEnabled, "idle_hours": p.PreviewIdleHours, "copy_keys": keys},
		"protection": p.Protection, "toolbar": p.Toolbar}
}

// freeSlug is base-2, base-3, ... (at most 32 characters) not in taken; "" when none is free.
func freeSlug(base string, taken map[string]bool) string {
	for n := 2; n < 1000; n++ {
		suf := "-" + strconv.Itoa(n)
		b := base
		if len(b)+len(suf) > maxSlug {
			b = strings.TrimRight(b[:maxSlug-len(suf)], "-")
		}
		if !taken[b+suf] {
			return b + suf
		}
	}
	return ""
}

// renamedName is name with the renamed slug's number, within 64 characters.
func renamedName(name, slug string) string {
	suf := " " + slug[strings.LastIndex(slug, "-")+1:]
	r := []rune(name)
	if max := 64 - utf8.RuneCountInString(suf); len(r) > max {
		r = r[:max]
	}
	return strings.TrimSpace(string(r)) + suf
}

func (im *importer) project(ctx context.Context, dp *portable.Project, projects []core.Project, taken map[string]bool, targetID string) error {
	it := im.add(planItem{Kind: "project", Project: dp.Slug, Name: dp.Slug})
	var cur *core.Project
	if targetID != "" {
		p, err := im.os.Project(ctx, targetID)
		if err != nil {
			return err // another org's project is "not found"
		}
		cur = p
	} else {
		for i := range projects {
			if projects[i].Slug == dp.Slug {
				cur = &projects[i]
			}
		}
	}
	conflict := func(reason string) error {
		it.Status, it.Action, it.Reason = statusConflict, actionSkip, reason
		return nil
	}
	if cur != nil && cur.Deleting {
		return conflict("the project is being deleted")
	}
	if cur != nil && cur.DemoProtected && im.s.demoRestricted(im.r) {
		if targetID != "" || im.policy != policyRename {
			return conflict("protected showcase projects are read-only in demo mode")
		}
		if err := validProjectSettings(dp); err != nil {
			msg, _ := userError(err)
			return conflict(msg)
		}
		name, err := validName("name", dp.Name, 64)
		if err != nil {
			msg, _ := userError(err)
			return conflict(msg)
		}
		slug := freeSlug(dp.Slug, taken)
		if slug == "" {
			return conflict("no free name to rename it to")
		}
		it.Status, it.Action, it.Target = statusUpdate, actionRename, slug
		taken[slug] = true
		target, err := im.createProject(ctx, dp, slug, name, it)
		if err != nil {
			return err
		}
		it.ID = target.ID
		return im.contents(ctx, dp, target)
	}
	if err := validProjectSettings(dp); err != nil {
		msg, _ := userError(err)
		return conflict(msg)
	}
	name, err := validName("name", dp.Name, 64)
	if err != nil {
		msg, _ := userError(err)
		return conflict(msg)
	}
	var target *core.Project
	switch {
	case cur == nil:
		it.Status, it.Action = statusCreate, actionCreate
		if target, err = im.createProject(ctx, dp, dp.Slug, name, it); err != nil {
			return err
		}
	default:
		keys, err := im.os.PreviewCopyKeys(ctx, cur.ID)
		if err != nil {
			return err
		}
		it.ID, it.Changes = cur.ID, projectChanges(cur, dp, keys)
		target = cur
		switch {
		case len(it.Changes) == 0:
			it.Status, it.Action = statusUnchanged, actionNone
		case im.policy == policyOverwrite:
			it.Status, it.Action = statusUpdate, actionUpdate
			if err := im.updateProject(ctx, cur, dp, keys, it); err != nil {
				return err
			}
		case im.policy == policyRename:
			slug := freeSlug(dp.Slug, taken)
			if slug == "" {
				return conflict("no free name to rename it to")
			}
			it.Status, it.Action, it.Target = statusUpdate, actionRename, slug
			taken[slug] = true
			if target, err = im.createProject(ctx, dp, slug, name, it); err != nil {
				return err
			}
		default:
			it.Status, it.Action, it.Reason = statusUpdate, actionSkip, "the project's settings differ; existing settings are kept"
		}
	}
	if it.Action == actionCreate || it.Action == actionRename {
		it.ID = target.ID
	}
	return im.contents(ctx, dp, target)
}

func (im *importer) createProject(ctx context.Context, dp *portable.Project, slug, name string, it *planItem) (*core.Project, error) {
	base := core.Project{Protection: core.DefaultProtection, Toolbar: core.DefaultToolbar}
	set := projectSettings(base, dp)
	p := &set
	p.Slug, p.Name, p.CreatedAt = slug, name, im.s.now()
	if _, err := im.os.CreateProject(ctx, p); err != nil {
		return nil, err
	}
	// CreateProject may not store every setting; write them like PATCH does.
	p.PreviewsEnabled, p.PreviewIdleHours, p.Protection, p.Toolbar = set.PreviewsEnabled, set.PreviewIdleHours, set.Protection, set.Toolbar
	if err := im.os.UpdateProject(ctx, p); err != nil {
		return nil, err
	}
	var keys []string
	if dp.Previews != nil {
		keys = copyKeys(dp.Previews.CopyKeys)
		if err := im.os.SetPreviewCopyKeys(ctx, p.ID, keys); err != nil {
			return nil, err
		}
	}
	it.Details = projectDetails(*p, nonNil(keys))
	im.audit("project.create", "project:"+p.ID, map[string]any{"name": name, "from": "import"})
	if p.Protection != core.DefaultProtection || p.Toolbar != core.DefaultToolbar {
		im.routes = true
	}
	return p, nil
}

func (im *importer) updateProject(ctx context.Context, cur *core.Project, dp *portable.Project, keys []string, it *planItem) error {
	p := projectSettings(*cur, dp)
	if cur.PreviewsEnabled && !p.PreviewsEnabled {
		im.closePreviews = append(im.closePreviews, p.ID)
	}
	if err := im.os.UpdateProject(ctx, &p); err != nil {
		return err
	}
	if dp.Previews != nil {
		keys = copyKeys(dp.Previews.CopyKeys)
		if err := im.os.SetPreviewCopyKeys(ctx, p.ID, keys); err != nil {
			return err
		}
		im.audit("project.preview_copy_keys", "project:"+p.ID, map[string]any{"keys": keys, "from": "import"})
	}
	it.Details = projectDetails(p, nonNil(keys))
	im.audit("project.update", "project:"+p.ID, map[string]any{"from": "import", "changes": it.Changes})
	if p.Protection != cur.Protection || p.Toolbar != cur.Toolbar {
		im.routes = true
		im.audit("project.protection", "project:"+p.ID, map[string]any{"protection": p.Protection, "toolbar": p.Toolbar, "from": "import"})
	}
	return nil
}

// servicePlan is one document service between planning and writing.
type servicePlan struct {
	it   *planItem
	ds   *portable.Service
	cur  *core.Service // the existing service (update, skip, unchanged)
	next *core.Service // what is written (create, rename, update)
	// shares maps a volume the service mounts from another service to that owner's slug in
	// the document; writeService resolves it to the owner's id in the target.
	shares map[string]string
}

// contents imports the services, variables and domains of dp into p. Services are planned
// first and quota-checked together, then written.
func (im *importer) contents(ctx context.Context, dp *portable.Project, p *core.Project) error {
	envs, err := im.os.Environments(ctx, p.ID)
	if err != nil {
		return err
	}
	var prod *core.Environment
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			prod = &envs[i]
		}
	}
	if prod == nil {
		return fmt.Errorf("project %s has no production environment: %w", p.ID, core.ErrNotFound)
	}
	existing, err := im.os.Services(ctx, p.ID)
	if err != nil {
		return err
	}
	bySlug := map[string]*core.Service{}
	taken := map[string]bool{}
	for i := range existing {
		bySlug[existing[i].Slug] = &existing[i]
		taken[existing[i].Slug] = true
	}
	// A renamed service must not take a slug the document imports into this project.
	for _, ds := range dp.Services {
		taken[ds.Slug] = true
	}
	plans := make([]*servicePlan, 0, len(dp.Services))
	for i := range dp.Services {
		sp, err := im.planService(ctx, dp, &dp.Services[i], p, bySlug, taken)
		if err != nil {
			return err
		}
		plans = append(plans, sp)
	}
	// One quota check for everything the project's import writes.
	var writes []*core.Service
	for _, sp := range plans {
		if sp.next != nil {
			writes = append(writes, sp.next)
		}
	}
	if len(writes) > 0 {
		if err := quotaError(im.s.quotaChecker().CheckServices(ctx, im.s.quotaOrg(im.os), writes...)); err != nil {
			msg, ok := userError(err)
			if !ok {
				return err
			}
			for _, sp := range plans {
				if sp.next != nil {
					sp.it.Status, sp.it.Action, sp.it.Reason, sp.next = statusConflict, actionSkip, "together with the rest of the import: "+msg, nil
					if sp.cur == nil || sp.it.Target != "" {
						sp.it.ID = ""
					}
				}
			}
		}
	}
	// target service ID per document service slug; absent when the service was not imported.
	ids := map[string]string{}
	ownerID := func(slug string) string {
		if id := ids[slug]; id != "" {
			return id
		}
		if s := bySlug[slug]; s != nil && !s.Deleting {
			return s.ID
		}
		return ""
	}
	// Owners first: a service that mounts another's volume is written once that one has an id.
	order := slices.Clone(plans)
	slices.SortStableFunc(order, func(a, b *servicePlan) int { return cmpBool(len(a.shares) > 0, len(b.shares) > 0) })
	for _, sp := range order {
		if err := im.writeService(ctx, sp, p, ownerID); err != nil {
			return err
		}
		switch {
		case sp.it.Action == actionCreate || sp.it.Action == actionRename:
			if sp.it.ID != "" {
				ids[sp.ds.Slug] = sp.it.ID
			}
		case sp.cur != nil && sp.it.Status != statusConflict:
			ids[sp.ds.Slug] = sp.cur.ID
		}
		if id, ok := ids[sp.ds.Slug]; ok {
			kind := core.ServiceHTTP
			if sp.next != nil {
				kind = sp.next.Kind
			} else if sp.cur != nil {
				kind = sp.cur.Kind
			}
			if kind == core.ServiceBackground {
				if im.background == nil {
					im.background = map[string]bool{}
				}
				im.background[id] = true
			}
		}
	}
	for i := range dp.Environments {
		e := &dp.Environments[i]
		if e.Name != portable.ProductionName {
			im.add(planItem{Kind: "environment", Project: dp.Slug, Name: e.Name, Status: statusConflict, Action: actionSkip,
				Reason: "only the production environment is imported; previews are created from pull requests"})
			continue
		}
		if err := im.variables(ctx, dp, e, prod, ids); err != nil {
			return err
		}
		if err := im.configFiles(ctx, dp, e, prod, ids); err != nil {
			return err
		}
		if err := im.domains(ctx, dp, e, prod, ids); err != nil {
			return err
		}
	}
	return nil
}

// configFiles reports the config files the document lists. Their content is never exported, so
// each one the target service does not have yet is skipped as missing, like a variable
// without a value: the user adds it after the import (the service fails to start without it).
func (im *importer) configFiles(ctx context.Context, dp *portable.Project, e *portable.Environment, prod *core.Environment, ids map[string]string) error {
	have := map[[2]string]bool{}
	for _, cf := range e.ConfigFiles {
		it := im.add(planItem{Kind: "config_file", Project: dp.Slug, Environment: e.Name, Service: cf.Service, Name: cf.Path})
		serviceID, ok := ids[cf.Service]
		if !ok {
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "its service was not imported"
			continue
		}
		if _, loaded := have[[2]string{serviceID, ""}]; !loaded {
			files, err := im.os.ServiceFiles(ctx, prod.ID, serviceID)
			if err != nil {
				return err
			}
			have[[2]string{serviceID, ""}] = true
			for _, f := range files {
				have[[2]string{serviceID, f.Path}] = true
			}
		}
		if have[[2]string{serviceID, cf.Path}] {
			it.Status, it.Action = statusUnchanged, actionNone
			continue
		}
		it.Status, it.Action, it.Reason = statusCreate, actionSkip, "the file lists the config file without its content; add it to the service after the import"
	}
	return nil
}

// serviceChanges lists the exported fields in which a and b differ.
func serviceChanges(a, b *portable.Service) []string {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	var ma, mb map[string]any
	_ = json.Unmarshal(ja, &ma)
	_ = json.Unmarshal(jb, &mb)
	var out []string
	for k := range mb {
		if k != "slug" && !reflect.DeepEqual(ma[k], mb[k]) {
			out = append(out, k)
		}
	}
	for k := range ma {
		if _, ok := mb[k]; !ok && k != "slug" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// lockedFields are not changed on an existing service by an import: they move data or need a
// placement check the import does not run.
var lockedFields = []string{"volumes", "volume_overlap", "duckdb", "instance_addressing", "deployment_regions"}

func serviceDetails(s *core.Service) map[string]any {
	ps, _ := portable.FromService(s)
	d := map[string]any{"source": ps.Source, "command": nonNil(ps.Command), "entrypoint": nonNil(ps.Entrypoint), "user": ps.User, "build": ps.Build, "port": ps.Port, "public": ps.Public}
	if len(s.ExtraPorts) > 0 {
		d["extra_ports"] = slices.Clone(s.ExtraPorts)
	}
	if s.OTel != nil {
		d["otel"] = cloneServiceOTel(s.OTel)
	}
	if s.ScaleToZero != nil {
		c := *s.ScaleToZero
		d["scale_to_zero"] = &c
	}
	return d
}

// prepareService normalizes and validates a service exactly like the service API.
func (im *importer) prepareService(ctx context.Context, cur, next *core.Service) error {
	next.Defaults()
	if err := im.s.normalize(next); err != nil {
		return err
	}
	if err := im.s.checkDemoService(im.r, next); err != nil {
		return err
	}
	if err := checkMembers(cur, next); err != nil {
		return err
	}
	if cur != nil {
		if err := checkKindChange(ctx, im.os, cur, next); err != nil {
			return err
		}
	}
	var saved []string
	if cur != nil {
		saved = cur.DeploymentRegions
	}
	var err error
	if next.DeploymentRegions, err = im.s.normalizeRegions(ctx, saved, next.DeploymentRegions); err != nil {
		return err
	}
	if err := im.s.checkBuildChange(ctx, im.os, cur, next, im.role); err != nil {
		return err
	}
	var curOTel *core.ServiceOTel
	if cur != nil {
		curOTel = cur.OTel
	}
	return im.s.validateServiceOTelScripts(ctx, im.r, im.os, next.ProjectID, curOTel, next.OTel)
}

// knownRegions filters regions to those a node of this panel has, warning about the rest: a
// file from another panel names its regions.
func (im *importer) knownRegions(ctx context.Context, project, service string, regions []string) ([]string, error) {
	if len(regions) == 0 {
		return regions, nil
	}
	if im.regions == nil {
		nodes, err := im.s.d.Store.System().ListNodes(ctx)
		if err != nil {
			return nil, err
		}
		im.regions = map[string]bool{}
		for _, n := range nodes {
			if n.Region != "" {
				im.regions[n.Region] = true
			}
		}
	}
	var out []string
	for _, r := range regions {
		if im.regions[r] {
			out = append(out, r)
			continue
		}
		im.warnings = append(im.warnings, serverWarning(project, service, fmt.Sprintf("deployment region %q is not on this panel and was dropped", trimSlug(r, 64))))
	}
	return out, nil
}

// serverWarning builds a warning of the import itself.
func serverWarning(project, service, msg string) portable.Warning {
	return portable.Warning{Project: project, Service: service, Message: msg}
}

// applySafe is cur with the settings an import may change on an existing service.
func applySafe(cur *core.Service, want *core.Service) core.Service {
	next := *cur
	next.Command = slices.Clone(want.Command)
	next.Entrypoint = slices.Clone(want.Entrypoint)
	next.User = want.User
	next.Volumes = slices.Clone(cur.Volumes)
	next.DeploymentRegions = slices.Clone(cur.DeploymentRegions)
	next.Name, next.Kind, next.Port, next.Public, next.Replicas, next.Strategy, next.Canary = want.Name, want.Kind, want.Port, want.Public, want.Replicas, want.Strategy, want.Canary
	next.Health, next.DrainSecs, next.StopGrace, next.Build, next.ProductionDeploy = want.Health, want.DrainSecs, want.StopGrace, want.Build, want.ProductionDeploy
	next.Resources.CPUMilli, next.Resources.CPURequestMilli, next.Resources.MemoryMB = want.Resources.CPUMilli, want.Resources.CPURequestMilli, want.Resources.MemoryMB
	next.Resources.MemoryRequestMB, next.Resources.MemoryPriority = want.Resources.MemoryRequestMB, want.Resources.MemoryPriority
	next.ExtraPorts = slices.Clone(want.ExtraPorts)
	next.OTel = cloneServiceOTel(want.OTel)
	if want.ScaleToZero != nil {
		c := *want.ScaleToZero
		next.ScaleToZero = &c
	} else {
		next.ScaleToZero = nil
	}
	if want.Source.Type == cur.Source.Type {
		src := want.Source
		src.GitHubRepoID, src.RegistryCredentialID = cur.Source.GitHubRepoID, cur.Source.RegistryCredentialID
		src.GitConnectionID, src.GitRepoID = cur.Source.GitConnectionID, cur.Source.GitRepoID
		if !cur.Source.Repo().IsZero() {
			src.RepoURL = cur.Source.RepoURL // a connected service's repository is its id
		}
		next.Source = src
	}
	if next.Build.Actions != nil {
		a := *next.Build.Actions
		a.RunsOn.Labels = slices.Clone(a.RunsOn.Labels)
		a.RegistryCredentialID = ""
		if cur.Build.Actions != nil {
			a.RegistryCredentialID = cur.Build.Actions.RegistryCredentialID
		}
		next.Build.Actions = &a
	}
	return next
}

func (im *importer) planService(ctx context.Context, dp *portable.Project, ds *portable.Service, p *core.Project, bySlug map[string]*core.Service, taken map[string]bool) (*servicePlan, error) {
	sp := &servicePlan{it: im.add(planItem{Kind: "service", Project: dp.Slug, Name: ds.Slug}), ds: ds}
	it := sp.it
	fail := func(err error) (*servicePlan, error) {
		msg, ok := userError(err)
		if !ok {
			return nil, err
		}
		it.Status, it.Action, it.Reason, it.Details, sp.next = statusConflict, actionSkip, msg, nil, nil
		return sp, nil
	}
	if !portable.Supported(ds.Source.Type) {
		it.Status, it.Action, it.Reason = statusConflict, actionSkip, string(ds.Source.Type)+" services cannot be imported yet"
		return sp, nil
	}
	want := ds.ToCore()
	want.OrgID, want.ProjectID = im.orgID, p.ID
	for i, v := range want.Volumes {
		if v.FromService != "" { // the owner's slug in the document, resolved when written
			if sp.shares == nil {
				sp.shares = map[string]string{}
			}
			sp.shares[v.Name] = v.FromService
			want.Volumes[i].FromService = ""
		}
	}
	regions, err := im.knownRegions(ctx, dp.Slug, ds.Slug, want.DeploymentRegions)
	if err != nil {
		return nil, err
	}
	want.DeploymentRegions = regions
	cur := bySlug[ds.Slug]
	if cur != nil && (cur.Platform != "" || cur.Deleting) {
		it.Status, it.Action, it.Reason = statusConflict, actionSkip, "the name is used by a platform service or a service being deleted"
		return sp, nil
	}
	create := func(slug, name string) (*servicePlan, error) {
		svc := want
		svc.Slug, svc.Name = slug, name
		if err := im.prepareService(ctx, nil, &svc); err != nil {
			return fail(err)
		}
		svc.ID, svc.CreatedAt = "", im.s.now()
		sp.next, it.Details = &svc, serviceDetails(&svc)
		return sp, nil
	}
	if cur == nil {
		it.Status, it.Action = statusCreate, actionCreate
		return create(ds.Slug, ds.Name)
	}
	sp.cur, it.ID = cur, cur.ID
	if !portable.Supported(cur.Source.Type) {
		it.Status, it.Action, it.Reason = statusConflict, actionSkip, "a "+string(cur.Source.Type)+" service with this name exists"
		return sp, nil
	}
	// Only the fields an overwrite applies are validated; locked ones are compared as given.
	next := applySafe(cur, &want)
	if err := im.prepareService(ctx, cur, &next); err != nil {
		return fail(err)
	}
	have, _ := portable.FromService(cur)
	applied, _ := portable.FromService(&next)
	slugOf := map[string]string{}
	for _, s := range bySlug {
		slugOf[s.ID] = s.Slug
	}
	have.Volumes, applied.Volumes = portable.VolumesBySlug(have.Volumes, slugOf), portable.VolumesBySlug(applied.Volumes, slugOf)
	it.Changes = serviceChanges(&have, &applied)
	if !slices.Equal(cur.ExtraPorts, next.ExtraPorts) && !slices.Contains(it.Changes, "extra_ports") {
		it.Changes = append(it.Changes, "extra_ports")
	}
	asked := *ds
	asked.DeploymentRegions = regions
	var kept []string
	for _, f := range append(slices.Clone(lockedFields), "source.type") {
		var differs bool
		switch f {
		case "volumes":
			differs = (len(have.Volumes) > 0 || len(asked.Volumes) > 0) && !slices.Equal(have.Volumes, asked.Volumes)
		case "volume_overlap":
			differs = have.VolumeOverlap != asked.VolumeOverlap
		case "duckdb":
			differs = !reflect.DeepEqual(have.DuckDB, asked.DuckDB)
		case "instance_addressing":
			differs = have.InstanceAddressing != asked.InstanceAddressing
		case "deployment_regions":
			differs = !slices.Equal(have.DeploymentRegions, asked.DeploymentRegions)
		case "source.type":
			differs = have.Source.Type != asked.Source.Type
		}
		if differs {
			kept = append(kept, f)
			if !slices.Contains(it.Changes, f) {
				it.Changes = append(it.Changes, f)
			}
		}
	}
	sort.Strings(it.Changes)
	switch {
	case len(it.Changes) == 0:
		it.Status, it.Action = statusUnchanged, actionNone
		return sp, nil
	case im.policy == policyRename:
		slug := freeSlug(ds.Slug, taken)
		if slug == "" {
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "no free name to rename it to"
			return sp, nil
		}
		taken[slug] = true
		it.Status, it.Action, it.Target = statusUpdate, actionRename, slug
		// A copy of a service of this org may keep its GitHub App repository (an Actions build
		// needs it); the file never carries one.
		if want.Source.Type == cur.Source.Type && cur.Source.GitHubRepoID != 0 && github.SameRepoURL(want.Source.RepoURL, cur.Source.RepoURL) {
			want.Source.GitHubRepoID, want.Source.RepoURL = cur.Source.GitHubRepoID, cur.Source.RepoURL
		}
		sp.cur = nil
		return create(slug, renamedName(ds.Name, slug))
	case im.policy != policyOverwrite:
		it.Status, it.Action, it.Reason = statusUpdate, actionSkip, "the service's settings differ; existing settings are kept"
		return sp, nil
	}
	it.Status, it.Action = statusUpdate, actionUpdate
	if len(kept) > 0 {
		it.Reason = "not changed on an existing service: " + strings.Join(kept, ", ")
	}
	sp.next, it.Details = &next, serviceDetails(&next)
	return sp, nil
}

func (im *importer) writeService(ctx context.Context, sp *servicePlan, p *core.Project, ownerID func(slug string) string) error {
	it := sp.it
	if sp.next == nil {
		return nil
	}
	fail := func(err error) error {
		msg, ok := userError(err)
		if !ok {
			return err
		}
		it.Status, it.Action, it.Reason, it.Details = statusConflict, actionSkip, msg, nil
		if sp.cur == nil {
			it.ID = ""
		}
		return nil
	}
	if it.Action == actionUpdate {
		if err := checkVolumeShares(ctx, im.os, sp.next); err != nil {
			return fail(err)
		}
		if pubPorts, err := im.os.ServicePublicPorts(ctx, sp.next.ID); err != nil {
			return err
		} else if len(pubPorts) > 0 {
			if err := directPortExtraConflict("extra_ports", sp.next, pubPorts); err != nil {
				return fail(err)
			}
		}
		if err := im.os.UpdateService(ctx, sp.next); err != nil {
			return fail(err)
		}
		if sp.cur.Sleeping && !sp.next.ScaleToZeroActive() {
			_ = im.os.SetServiceSleeping(ctx, sp.next.ID, time.Time{})
		}
		if !sp.cur.ScaleToZeroActive() && sp.next.ScaleToZeroActive() {
			_ = im.os.UpdateServiceLastActive(ctx, sp.next.ID, im.s.now())
		}
		if !reflect.DeepEqual(sp.cur.OTel, sp.next.OTel) {
			im.otelChanged = true
		}
		im.audit("service.update", "service:"+sp.next.ID, map[string]any{"from": "import", "changes": it.Changes})
		return nil
	}
	if len(sp.shares) > 0 {
		if err := im.resolveShares(ctx, sp, ownerID); err != nil {
			return fail(err)
		}
	}
	if err := im.os.CreateService(ctx, sp.next); err != nil {
		return fail(err)
	}
	if sp.next.OTel != nil {
		im.otelChanged = true
	}
	it.ID = sp.next.ID
	im.audit("service.create", "service:"+sp.next.ID, map[string]any{"name": sp.next.Name, "project_id": p.ID, "from": "import"})
	return nil
}

func (im *importer) variables(ctx context.Context, dp *portable.Project, e *portable.Environment, prod *core.Environment, ids map[string]string) error {
	vars, err := im.os.Variables(ctx, prod.ID)
	if err != nil {
		return err
	}
	cur := map[[2]string]*core.Variable{}
	for i := range vars {
		cur[[2]string{vars[i].ServiceID, vars[i].Key}] = &vars[i]
	}
	for _, dv := range e.Variables {
		it := im.add(planItem{Kind: "variable", Project: dp.Slug, Environment: e.Name, Service: dv.Service, Name: dv.Key})
		serviceID := ""
		if dv.Service != "" {
			var ok bool
			if serviceID, ok = ids[dv.Service]; !ok {
				it.Status, it.Action, it.Reason = statusConflict, actionSkip, "its service was not imported"
				continue
			}
		}
		ref := portable.Ref(dp.Slug, e.Name, dv.Service, dv.Key)
		has := im.opened.Has(ref)
		if has && im.opened.Size(ref) > maxValueLen {
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "values are limited to 64 KiB"
			continue
		}
		old := cur[[2]string{serviceID, dv.Key}]
		if old == nil {
			it.Status = statusCreate
			if !has {
				it.Action, it.Reason = actionSkip, "the file has no value for it (exported without values, or no passphrase given); set it after the import"
				continue
			}
			it.Action = actionCreate
			v := &core.Variable{OrgID: im.orgID, ProjectID: prod.ProjectID, EnvironmentID: prod.ID, ServiceID: serviceID, Key: dv.Key,
				BuildTime: dv.BuildTime, UpdatedBy: im.user, UpdatedAt: im.s.now()}
			if err := im.values.StoreImported(ctx, im.opened, ref, v); err != nil {
				return err
			}
			if err := im.os.SetVariable(ctx, v); err != nil {
				return err
			}
			it.ID = v.ID
			im.wroteVariable(v, prod.ID)
			continue
		}
		it.ID = old.ID
		if old.BuildTime != dv.BuildTime {
			it.Changes = append(it.Changes, "build_time")
		}
		if has {
			im.compared = append(im.compared, old.ID)
			same, err := im.values.ImportedEqual(ctx, im.opened, ref, old)
			if err != nil {
				return err
			}
			if !same {
				it.Changes = append(it.Changes, "value")
			}
		}
		switch {
		case len(it.Changes) == 0:
			it.Status, it.Action = statusUnchanged, actionNone
			continue
		case im.policy != policyOverwrite:
			it.Status, it.Action, it.Reason = statusUpdate, actionSkip, "the variable differs; the existing one is kept"
			if im.policy == policyRename {
				it.Reason = "variables are never renamed; the existing one is kept"
			}
			continue
		}
		it.Status, it.Action = statusUpdate, actionUpdate
		v := *old
		v.BuildTime, v.UpdatedBy, v.UpdatedAt = dv.BuildTime, im.user, im.s.now()
		if has {
			if err := im.values.StoreImported(ctx, im.opened, ref, &v); err != nil {
				return err
			}
		}
		if err := im.os.SetVariable(ctx, &v); err != nil {
			return err
		}
		im.wroteVariable(&v, prod.ID)
	}
	return nil
}

func (im *importer) wroteVariable(v *core.Variable, envID string) {
	im.varsWritten++
	im.audit("variable.set", "variable:"+v.ID, map[string]any{"key": v.Key, "environment_id": envID, "service_id": v.ServiceID, "from": "import"})
}

func (im *importer) domains(ctx context.Context, dp *portable.Project, e *portable.Environment, prod *core.Environment, ids map[string]string) error {
	for _, dd := range e.Domains {
		host := normalizeHost(dd.Hostname)
		it := im.add(planItem{Kind: "domain", Project: dp.Slug, Environment: e.Name, Service: dd.Service, Name: host})
		serviceID, ok := ids[dd.Service]
		switch {
		case !ok:
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "its service was not imported"
			continue
		case !validHostname(host):
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "not a fully qualified domain name"
			continue
		case im.background[serviceID]:
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "background services receive no traffic, so they have no domains"
			continue
		case im.s.reservedHost(host):
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "this hostname is used by the platform itself"
			continue
		case im.s.platformHost(host):
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "hostnames under the platform domain are assigned automatically"
			continue
		case im.s.demoRestricted(im.r):
			it.Status, it.Action, it.Reason = statusConflict, actionSkip, "custom domains are disabled in demo mode; use the generated hostname instead"
			continue
		}
		if owner, ok := im.hosts[host]; ok {
			if owner == serviceID+"|"+prod.ID {
				it.Status, it.Action = statusUnchanged, actionNone
			} else {
				it.Status, it.Action, it.Reason = statusConflict, actionSkip, "the hostname is attached to another service of this organization; it is never moved"
			}
			continue
		}
		d := &core.Domain{ServiceID: serviceID, EnvironmentID: prod.ID, Hostname: host}
		if exp, ok := im.dns[host]; ok {
			d.CertStatus = "waiting_dns"
			d.DNS = &core.DomainDNS{Status: core.DomainDNSVerifying, Expected: exp.expected, Apex: exp.apex, Found: []core.DomainDNSRecord{},
				Message: "Checking DNS. Create the records below if you have not yet."}
		}
		if err := im.os.CreateDomain(ctx, d); err != nil {
			if errors.Is(err, core.ErrConflict) {
				// Held by another organization: report it, never reassign it or say whose it is.
				it.Status, it.Action, it.Reason = statusConflict, actionSkip, "the hostname is already in use on this panel"
				continue
			}
			return err
		}
		it.Status, it.Action, it.ID = statusCreate, actionCreate, d.ID
		im.hosts[host] = serviceID + "|" + prod.ID
		im.routes = true
		im.audit("domain.create", "domain:"+d.ID, map[string]any{"hostname": host, "service_id": serviceID, "environment_id": prod.ID, "from": "import"})
	}
	return nil
}

func (im *importer) afterCommit(ctx context.Context) {
	os := im.s.org(im.r)
	for _, a := range im.audits {
		im.s.audit(im.r, os, a.action, a.target, a.meta)
	}
	if len(im.closePreviews) > 0 {
		if c, ok := im.s.d.Previews.(previewCloser); ok {
			for _, id := range im.closePreviews {
				n, err := c.CloseAll(ctx, im.orgID, id)
				if err != nil {
					im.s.log.WarnContext(ctx, "close previews of an imported project that turned them off", "project", id, "err", err)
				}
				if n > 0 {
					im.s.audit(im.r, os, "project.previews_closed", "project:"+id, map[string]any{"closed": n, "from": "import"})
				}
			}
		}
	}
	if im.routes {
		im.s.routesChanged(ctx)
	}
	if im.otelChanged && im.s.d.OTel != nil {
		im.s.d.OTel.NotifyConfigChanged()
	}
}

// resolveShares points the volumes a created service mounts from another service at that
// owner's id in the target (the document names it by slug), then checks the share like the
// service API does. An owner that is neither imported nor in the target project is a conflict.
func (im *importer) resolveShares(ctx context.Context, sp *servicePlan, ownerID func(slug string) string) error {
	vols := slices.Clone(sp.next.Volumes)
	for i, v := range vols {
		slug, ok := sp.shares[v.Name]
		if !ok {
			continue
		}
		id := ownerID(slug)
		if id == "" {
			return invalid("volumes", "it mounts volume "+v.Name+" of "+slug+", which is neither imported nor a service of the target project")
		}
		vols[i].FromService = id
	}
	sp.next.Volumes = vols
	return checkVolumeShares(ctx, im.os, sp.next)
}

func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}
