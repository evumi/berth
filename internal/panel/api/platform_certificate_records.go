package api

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/store"
)

// Deliberately separate from the storage types: neither sealed keys nor provider
// payloads belong in the platform's read-only certificate inventory.
type certificateRecord struct {
	ID           string     `json:"id"`
	Names        []string   `json:"names"`
	Scope        string     `json:"scope"`
	OrgID        string     `json:"org_id,omitempty"`
	OrgName      string     `json:"org_name,omitempty"`
	ProjectID    string     `json:"project_id,omitempty"`
	ProjectName  string     `json:"project_name,omitempty"`
	Usages       []string   `json:"usages"`
	Status       string     `json:"status"`
	Issuer       string     `json:"issuer,omitempty"`
	NotBefore    *time.Time `json:"not_before,omitempty"`
	NotAfter     *time.Time `json:"not_after,omitempty"`
	RenewAfter   *time.Time `json:"renew_after,omitempty"`
	UpdatedAt    *time.Time `json:"updated_at,omitempty"`
	ProviderName string     `json:"provider_name,omitempty"`
	Attempts     int        `json:"attempts,omitempty"`
	Error        string     `json:"error,omitempty"`
	RetryAt      *time.Time `json:"retry_at,omitempty"`
	Domains      []string   `json:"domains,omitempty"`
}

type certificateDomain struct {
	core.Domain
	ProjectID string
}

type certificateInventoryEntry struct {
	certificateRecord
	org, project string // persisted scope, unaffected by display-only HTTP-01 attribution
	legacy       bool
	hasRequest   bool
	owners       map[[2]string]bool
	platformUse  bool
}

func (s *server) getPlatformCertificateRecords(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sys := s.d.Store.System()
	certificates, err := sys.Certificates(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	domains, err := sys.AllDomains(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	platform, err := sys.PlatformHTTPS(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	identities, err := sys.HTTPSProjects(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	configs := []*store.HTTPSConfig{platform}
	projectNames := map[[2]string]string{}
	loadProject := func(org, project string) error {
		key := [2]string{org, project}
		if _, ok := projectNames[key]; ok || org == "" || project == "" {
			return nil
		}
		p, err := s.d.Store.Org(org).Project(ctx, project)
		if errors.Is(err, core.ErrNotFound) {
			projectNames[key] = ""
			return nil // retained certificate after a project was deleted
		}
		if err == nil {
			projectNames[key] = p.Name
		}
		return err
	}
	for _, id := range identities {
		cfg, err := s.d.Store.Org(id[0]).ProjectHTTPS(ctx, id[1])
		if errors.Is(err, core.ErrNotFound) {
			continue // concurrent project deletion
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		configs = append(configs, cfg)
		if err = loadProject(id[0], id[1]); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	for _, cert := range certificates {
		if err = loadProject(cert.OrgID, cert.ProjectID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	serviceProjects := map[[2]string]string{}
	var domainScopes []certificateDomain
	for _, domain := range domains {
		key := [2]string{domain.OrgID, domain.ServiceID}
		project, loaded := serviceProjects[key]
		if !loaded {
			// This admin inventory includes managed S3 sources hidden by userStore.
			// The raw lookup remains org-scoped and only supplies public ownership.
			svc, err := s.storageStore.Org(domain.OrgID).Service(ctx, domain.ServiceID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				s.writeError(w, r, err)
				return
			}
			if svc != nil {
				project = svc.ProjectID
			}
			serviceProjects[key] = project
			if err = loadProject(domain.OrgID, project); err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		domainScopes = append(domainScopes, certificateDomain{Domain: domain, ProjectID: project})
	}
	panelHosts := map[string]paneldomain.CertView{}
	if s.d.PanelURL != nil {
		for _, host := range s.d.PanelURL.Hosts() {
			panelHosts[host] = paneldomain.CertView{}
		}
	} else if s.d.PanelHost != "" {
		panelHosts[s.d.PanelHost] = paneldomain.CertView{}
	}
	if s.d.PanelDomain != nil {
		view, err := s.d.PanelDomain.Get(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if view.Domain != "" {
			panelHosts[view.Domain] = view.Cert
		}
		if view.Active != "" && view.ActiveCert != nil {
			panelHosts[view.Active] = *view.ActiveCert
		}
	}
	records := collectCertificateRecords(certificates, configs, domainScopes, panelHosts, projectNames, s.d.BaseDomain, s.now())
	orgNames := map[string]string{}
	for i := range records {
		id := records[i].OrgID
		if id == "" {
			continue
		}
		name, loaded := orgNames[id]
		if !loaded {
			org, err := s.d.Store.Org(id).Get(ctx)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				s.writeError(w, r, err)
				return
			}
			if org != nil {
				name = org.Name
			}
			orgNames[id] = name
		}
		records[i].OrgName = name
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, items(records))
}

func collectCertificateRecords(certificates []core.Certificate, configs []*store.HTTPSConfig, domains []certificateDomain, panelHosts map[string]paneldomain.CertView, projectNames map[[2]string]string, baseDomain string, now time.Time) []certificateRecord {
	entries := map[[3]string]*certificateInventoryEntry{}
	add := func(org, project, id string) *certificateInventoryEntry {
		key := [3]string{org, project, id}
		if entry := entries[key]; entry != nil {
			return entry
		}
		entry := &certificateInventoryEntry{certificateRecord: certificateRecord{ID: id, Names: []string{}, Scope: "platform", Usages: []string{}, Status: "pending"}, org: org, project: project, owners: map[[2]string]bool{}}
		if project != "" {
			entry.Scope, entry.OrgID, entry.ProjectID = "project", org, project
		}
		entries[key] = entry
		return entry
	}
	for _, cert := range certificates {
		e := add(cert.OrgID, cert.ProjectID, cert.ID)
		e.Names = append([]string{}, cert.Domains...)
		e.Status, e.NotAfter, e.RenewAfter, e.UpdatedAt = "issued", recordTime(cert.NotAfter), recordTime(cert.RenewAfter), recordTime(cert.UpdatedAt)
		e.legacy = cert.OrgID == "" && cert.ProjectID == "" && !cert.DNSManaged
		block, _ := pem.Decode(cert.CertPEM)
		var leaf *x509.Certificate
		if block != nil {
			leaf, _ = x509.ParseCertificate(block.Bytes)
		}
		if leaf == nil {
			e.Status, e.Error = "failed", "Stored certificate could not be parsed."
		} else {
			e.NotBefore, e.NotAfter = recordTime(leaf.NotBefore), recordTime(leaf.NotAfter)
			e.Issuer = leaf.Issuer.CommonName
			if len(leaf.Issuer.Organization) > 0 {
				e.Issuer = strings.Join(leaf.Issuer.Organization, ", ") + " / " + e.Issuer
			}
			if !leaf.NotAfter.After(now) {
				e.Status, e.Error = "failed", "Certificate has expired."
			} else if leaf.NotBefore.After(now) {
				e.Status, e.Error = "failed", "Certificate is not valid yet."
			}
		}
	}
	for _, cfg := range configs {
		providers := map[string]string{}
		for _, p := range cfg.Providers {
			providers[p.ID] = p.Name
		}
		for _, request := range cfg.Requests {
			e := add(cfg.OrgID, cfg.ProjectID, request.ID)
			e.hasRequest = true
			e.Names = appendUnique(e.Names, request.Name)
			// A renewal failure remains visible alongside the existing certificate's
			// validity. An issued request must not hide an expired or corrupt cert.
			if request.Status != "issued" || e.NotAfter == nil || e.Status != "failed" {
				e.Status, e.Error = recordCertStatus(request.Status), request.Error
			}
			e.ProviderName, e.Attempts, e.RetryAt = providers[request.ProviderID], request.Attempts, recordTime(request.RetryAt)
			if e.UpdatedAt == nil || request.UpdatedAt.After(*e.UpdatedAt) {
				e.UpdatedAt = recordTime(request.UpdatedAt)
			}
		}
	}
	for _, d := range domains {
		selected := core.SelectDomainCertificate(certificates, d.Domain, d.ProjectID, now)
		usage := "service"
		if d.Generated {
			usage = "preview"
		}
		if d.StorageEndpoint || d.StorageBucket != "" {
			usage = "storage"
		}
		covered := false
		for _, e := range entries {
			if e.project != "" && (d.UsesPlatformCertificate() || e.org != d.OrgID || e.project != d.ProjectID) || !recordCovers(e.Names, d.Hostname) {
				continue
			}
			covered = true
			e.Usages, e.Domains = appendUnique(e.Usages, usage), appendUnique(e.Domains, d.Hostname)
			if !e.hasRequest && selected != nil && selected.ID == e.ID {
				e.mergeDomainStatus(d.CertStatus, d.CertError)
			}
			if d.UsesPlatformCertificate() {
				e.platformUse = true
			} else if d.ProjectID != "" {
				e.owners[[2]string{d.OrgID, d.ProjectID}] = true
			}
		}
		if !covered {
			org, project := d.OrgID, d.ProjectID
			if d.UsesPlatformCertificate() {
				org, project = "", ""
			}
			e := add(org, project, "domain:"+d.ID)
			e.Names, e.Domains, e.Usages = []string{d.Hostname}, []string{d.Hostname}, []string{usage}
			e.Status, e.Error, e.UpdatedAt = recordCertStatus(d.CertStatus), d.CertError, recordTime(d.CreatedAt)
			if e.Status == "issued" {
				e.Status, e.Error = "pending", "No stored certificate covers this domain."
			}
		}
	}
	for host, status := range panelHosts {
		covered := false
		for _, e := range entries {
			if e.project != "" || !recordCovers(e.Names, host) {
				continue
			}
			covered, e.platformUse = true, true
			e.Usages, e.Domains = appendUnique(e.Usages, "platform"), appendUnique(e.Domains, host)
			if status.Error != "" {
				e.Error, e.RetryAt = status.Error, recordTime(status.RetryAt)
				e.Status = "failed"
			} else if !e.hasRequest && status.Status != "" {
				e.mergeDomainStatus(status.Status, "")
			}
		}
		if !covered {
			e := add("", "", "panel:"+host)
			e.Names, e.Domains, e.Usages = []string{host}, []string{host}, []string{"platform"}
			e.Status, e.Error, e.RetryAt = recordCertStatus(status.Status), status.Error, recordTime(status.RetryAt)
			if status.Status == "disabled" {
				e.Status, e.Error = "failed", "Automatic certificate issuance is disabled."
			} else if e.Status == "issued" {
				e.Status, e.Error = "pending", "No stored certificate covers this domain."
			}
		}
	}
	out := make([]certificateRecord, 0, len(entries))
	for _, e := range entries {
		if e.legacy && !e.platformUse && len(e.owners) == 1 {
			for owner := range e.owners {
				e.Scope, e.OrgID, e.ProjectID = "project", owner[0], owner[1]
			}
		}
		if len(e.Usages) == 0 && e.Scope == "platform" {
			usage := "platform"
			for _, name := range e.Names {
				if baseDomain != "" && (name == baseDomain || strings.HasSuffix(name, "."+baseDomain)) {
					usage = "preview"
				}
			}
			e.Usages = []string{usage}
		}
		e.ProjectName = projectNames[[2]string{e.OrgID, e.ProjectID}]
		sort.Strings(e.Names)
		sort.Strings(e.Usages)
		sort.Strings(e.Domains)
		out = append(out, e.certificateRecord)
	}
	sort.Slice(out, func(i, j int) bool {
		var a, b time.Time
		if out[i].UpdatedAt != nil {
			a = *out[i].UpdatedAt
		}
		if out[j].UpdatedAt != nil {
			b = *out[j].UpdatedAt
		}
		if !a.Equal(b) {
			return a.After(b)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (e *certificateInventoryEntry) mergeDomainStatus(status, message string) {
	// Legacy HTTP-01 orders persist their lifecycle on domains instead of HTTPS
	// requests. Surface routing/renewal failures without splitting a wildcard row.
	priority := map[string]int{"issued": 0, "pending": 1, "issuing": 2, "deploying": 3, "failed": 4}
	if message != "" {
		status = "failed"
	}
	if p, ok := priority[status]; ok && p > priority[e.Status] {
		e.Status, e.Error = status, message
	}
}

func recordCovers(names []string, host string) bool {
	for _, name := range names {
		if core.CertificateCovers(name, host) {
			return true
		}
	}
	return false
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func recordTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func recordCertStatus(status string) string {
	switch status {
	case "waiting_dns", "issuing", "deploying", "issued", "failed":
		return status
	default:
		return "pending"
	}
}
