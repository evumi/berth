// Package statuspage manages public status pages, 90-day uptime rollups, public incidents,
// response caching, Atom feeds, and custom-domain dispatch.
package statuspage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	MaxPagesPerOrg        = 10
	MaxItemsPerPage       = 100
	MaxIncidentsOnPublic  = 30
	PublicIncidentDays    = 30
	RollupDays            = store.UptimeDailyRollupRetentionDays // 90
	CacheTTL              = 15 * time.Second
	PublicCacheControl    = "public, max-age=15, stale-while-revalidate=60"
	maxCacheEntries       = 1000
	maxTitleRunes         = 120
	maxDescriptionRunes   = 1000
	maxGroupNameRunes     = 80
	maxDisplayNameRunes   = 120
	maxIncidentTitleRunes = 200
	maxUpdateMsgRunes     = 4000
)

var slugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{1,62}[a-z0-9])$`)
var hostRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)

var reservedSlugs = map[string]bool{
	"api": true, "admin": true, "login": true, "logout": true, "setup": true,
	"status": true, "healthz": true, "metrics": true, "oauth": true, "mcp": true,
	"assets": true, "static": true, "public": true, "system": true, "feed": true,
}

// InputError is a user-facing 422 validation error carrying a field name.
type InputError struct{ Field, Message string }

func (e *InputError) Error() string { return e.Message }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// Config wires the status page manager.
type Config struct {
	Store store.Store
	// ReservedHosts returns platform-owned hostnames (panel, headscale, derp) that cannot be bound.
	ReservedHosts func() []string
	// PlatformHost reports hostnames under the platform's generated domain (base domain or sslip.io).
	PlatformHost func(string) bool
	// PanelURL returns the panel's public origin URL (for Atom feed links).
	PanelURL func() string
	// OnDomainChanged notifies routing and certs when a custom domain is added, changed or removed.
	OnDomainChanged func(context.Context)
	Now             func() time.Time
}

// Manager handles admin CRUD and cached sanitized public views.
type Manager struct {
	cfg Config

	mu        sync.RWMutex
	gen       uint64
	cache     map[string]*CachedPublic
	hostCache hostLookupCache
}

// CachedPublic holds pre-serialized sanitized JSON + Atom bytes and their ETags.
type CachedPublic struct {
	Slug      string
	JSON      []byte
	ETag      string
	Atom      []byte
	AtomETag  string
	ExpiresAt time.Time
}

// New builds a status page manager.
func New(cfg Config) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Manager{
		cfg:   cfg,
		cache: map[string]*CachedPublic{},
	}
}

func (m *Manager) now() time.Time { return m.cfg.Now().UTC() }

func (m *Manager) invalidate(slugs ...string) {
	m.hostCache.invalidate()
	m.mu.Lock()
	m.gen++
	for _, s := range slugs {
		if s != "" {
			delete(m.cache, strings.ToLower(s))
		}
	}
	m.mu.Unlock()
}

// CustomDomainOwners returns every enabled status page's custom domain and owning org (for ACME certs).
func (m *Manager) CustomDomainOwners(ctx context.Context) ([]store.StatusPageDomainOwner, error) {
	if m == nil || m.cfg.Store == nil {
		return nil, nil
	}
	return m.cfg.Store.System().StatusPageCustomDomainOwners(ctx)
}

func (m *Manager) isReservedHost(host string) bool {
	if m == nil || m.cfg.ReservedHosts == nil || host == "" {
		return false
	}
	for _, rh := range m.cfg.ReservedHosts() {
		if strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(rh), "."), host) {
			return true
		}
	}
	return false
}

// CustomDomains returns every enabled status page's custom domain (for certs/routing).
func (m *Manager) CustomDomains() []string {
	if m == nil || m.cfg.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ds, err := m.cfg.Store.System().StatusPageCustomDomains(ctx)
	if err != nil {
		return nil
	}
	return ds
}

// ---------- admin views & inputs ----------

type PageView struct {
	ID            string    `json:"id"`
	Slug          string    `json:"slug"`
	Title         string    `json:"title"`
	Description   string    `json:"description"`
	CustomDomain  string    `json:"custom_domain"`
	Enabled       bool      `json:"enabled"`
	ShowUptimePct bool      `json:"show_uptime_pct"`
	ShowLatency   bool      `json:"show_latency"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type ItemView struct {
	ID          string `json:"id"`
	GroupName   string `json:"group_name"`
	DisplayName string `json:"display_name"`
	MonitorID   string `json:"monitor_id"`
	SortOrder   int    `json:"sort_order"`
}

type IncidentUpdateView struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Message   string    `json:"message"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

type IncidentView struct {
	ID              string               `json:"id"`
	PageID          string               `json:"page_id"`
	Title           string               `json:"title"`
	Status          string               `json:"status"`
	Impact          string               `json:"impact"`
	AffectedItemIDs []string             `json:"affected_item_ids"`
	CreatedBy       string               `json:"created_by"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
	ResolvedAt      *time.Time           `json:"resolved_at"`
	Updates         []IncidentUpdateView `json:"updates"`
}

type PageDetail struct {
	PageView
	Items     []ItemView     `json:"items"`
	Incidents []IncidentView `json:"incidents"`
}

type PageInput struct {
	Slug          *string `json:"slug"`
	Title         *string `json:"title"`
	Description   *string `json:"description"`
	CustomDomain  *string `json:"custom_domain"`
	Enabled       *bool   `json:"enabled"`
	ShowUptimePct *bool   `json:"show_uptime_pct"`
	ShowLatency   *bool   `json:"show_latency"`
}

type ItemInput struct {
	ID          string `json:"id,omitempty"`
	GroupName   string `json:"group_name"`
	DisplayName string `json:"display_name"`
	MonitorID   string `json:"monitor_id"`
	SortOrder   int    `json:"sort_order"`
}

type IncidentInput struct {
	Title           *string  `json:"title"`
	Status          *string  `json:"status"`
	Impact          *string  `json:"impact"`
	AffectedItemIDs []string `json:"affected_item_ids"`
	Message         *string  `json:"message"` // optional initial update on create
}

type IncidentUpdateInput struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

func pageView(p store.StatusPage) PageView {
	return PageView{
		ID:            p.ID,
		Slug:          p.Slug,
		Title:         p.Title,
		Description:   p.Description,
		CustomDomain:  p.CustomDomain,
		Enabled:       p.Enabled,
		ShowUptimePct: p.ShowUptimePct,
		ShowLatency:   p.ShowLatency,
		CreatedAt:     p.CreatedAt,
		UpdatedAt:     p.UpdatedAt,
	}
}

func optTimePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func validSlug(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !slugRe.MatchString(s) || reservedSlugs[s] {
		return "", &InputError{"slug", "slug must be 3 to 64 lowercase letters, digits or hyphens"}
	}
	return s, nil
}

func validIncidentStatus(s string) bool {
	switch s {
	case "investigating", "identified", "monitoring", "resolved":
		return true
	}
	return false
}

func validIncidentImpact(s string) bool {
	switch s {
	case "none", "minor", "major", "critical":
		return true
	}
	return false
}

func (m *Manager) validateCustomDomain(ctx context.Context, raw string) (string, error) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	if d == "" {
		return "", nil
	}
	if len(d) > 253 || !hostRe.MatchString(d) {
		return "", &InputError{"custom_domain", "custom_domain must be a valid DNS hostname"}
	}
	if _, err := netip.ParseAddr(d); err == nil {
		return "", &InputError{"custom_domain", "custom_domain cannot be an IP address"}
	}
	if d == "localhost" || strings.HasSuffix(d, ".localhost") || strings.HasSuffix(d, ".internal") {
		return "", &InputError{"custom_domain", "custom_domain must be a public hostname"}
	}
	if m.isReservedHost(d) {
		return "", &InputError{"custom_domain", "this hostname is reserved by the platform"}
	}
	if m.cfg.PlatformHost != nil && m.cfg.PlatformHost(d) {
		return "", &InputError{"custom_domain", "hostnames under the platform domain are assigned automatically"}
	}
	domains, err := m.cfg.Store.System().AllDomains(ctx)
	if err != nil {
		return "", err
	}
	for _, dm := range domains {
		if strings.EqualFold(strings.TrimSuffix(dm.Hostname, "."), d) {
			return "", fmt.Errorf("hostname is already attached to a service: %w", core.ErrConflict)
		}
	}
	return d, nil
}

// List returns the org's status pages.
func (m *Manager) List(ctx context.Context, orgID string) ([]PageView, error) {
	ps, err := m.cfg.Store.Org(orgID).StatusPages(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]PageView, 0, len(ps))
	for _, p := range ps {
		out = append(out, pageView(p))
	}
	return out, nil
}

// Get returns a single org status page with its items and incidents.
func (m *Manager) Get(ctx context.Context, orgID, pageID string) (*PageDetail, error) {
	os := m.cfg.Store.Org(orgID)
	p, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	its, err := os.StatusPageItems(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	incs, err := os.StatusIncidents(ctx, p.ID, 50)
	if err != nil {
		return nil, err
	}
	itemViews := make([]ItemView, 0, len(its))
	for _, it := range its {
		itemViews = append(itemViews, ItemView{
			ID: it.ID, GroupName: it.GroupName, DisplayName: it.DisplayName,
			MonitorID: it.MonitorID, SortOrder: it.SortOrder,
		})
	}
	incViews := make([]IncidentView, 0, len(incs))
	for _, inc := range incs {
		upds, err := os.StatusIncidentUpdates(ctx, inc.ID)
		if err != nil {
			return nil, err
		}
		uv := make([]IncidentUpdateView, 0, len(upds))
		for _, u := range upds {
			uv = append(uv, IncidentUpdateView{ID: u.ID, Status: u.Status, Message: u.Message, CreatedBy: u.CreatedBy, CreatedAt: u.CreatedAt})
		}
		incViews = append(incViews, IncidentView{
			ID: inc.ID, PageID: inc.PageID, Title: inc.Title, Status: inc.Status, Impact: inc.Impact,
			AffectedItemIDs: inc.AffectedItemIDs, CreatedBy: inc.CreatedBy,
			CreatedAt: inc.CreatedAt, UpdatedAt: inc.UpdatedAt, ResolvedAt: optTimePtr(inc.ResolvedAt),
			Updates: uv,
		})
	}
	return &PageDetail{PageView: pageView(*p), Items: itemViews, Incidents: incViews}, nil
}

// Create creates a new status page. Only owners may configure custom_domain.
func (m *Manager) Create(ctx context.Context, orgID string, in PageInput, isOwner bool) (*PageDetail, error) {
	if in.Slug == nil {
		return nil, &InputError{"slug", "slug is required"}
	}
	slug, err := validSlug(*in.Slug)
	if err != nil {
		return nil, err
	}
	title := ""
	if in.Title != nil {
		title = strings.TrimSpace(*in.Title)
	}
	if title == "" || utf8.RuneCountInString(title) > maxTitleRunes || strings.ContainsAny(title, "\r\n") {
		return nil, &InputError{"title", "title must be 1 to 120 characters on one line"}
	}
	desc := ""
	if in.Description != nil {
		desc = strings.TrimSpace(*in.Description)
		if utf8.RuneCountInString(desc) > maxDescriptionRunes {
			return nil, &InputError{"description", "description must be at most 1000 characters"}
		}
	}
	customDomain := ""
	if in.CustomDomain != nil && strings.TrimSpace(*in.CustomDomain) != "" {
		if !isOwner {
			return nil, fmt.Errorf("only owners can configure a custom domain: %w", core.ErrForbidden)
		}
		customDomain, err = m.validateCustomDomain(ctx, *in.CustomDomain)
		if err != nil {
			return nil, err
		}
	}
	now := m.now()
	p := &store.StatusPage{
		Slug:          slug,
		Title:         title,
		Description:   desc,
		CustomDomain:  customDomain,
		Enabled:       true,
		ShowUptimePct: true,
		ShowLatency:   false,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if in.Enabled != nil {
		p.Enabled = *in.Enabled
	}
	if in.ShowUptimePct != nil {
		p.ShowUptimePct = *in.ShowUptimePct
	}
	if in.ShowLatency != nil {
		p.ShowLatency = *in.ShowLatency
	}
	if err := m.cfg.Store.Org(orgID).CreateStatusPage(ctx, p, MaxPagesPerOrg); err != nil {
		return nil, err
	}
	m.invalidate(p.Slug)
	if customDomain != "" && m.cfg.OnDomainChanged != nil {
		m.cfg.OnDomainChanged(ctx)
	}
	return m.Get(ctx, orgID, p.ID)
}

// Update patches a status page. Only owners may change custom_domain.
func (m *Manager) Update(ctx context.Context, orgID, pageID string, in PageInput, isOwner bool) (*PageDetail, error) {
	os := m.cfg.Store.Org(orgID)
	cur, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	oldSlug, oldDomain, oldEnabled := cur.Slug, cur.CustomDomain, cur.Enabled
	if in.Slug != nil {
		slug, err := validSlug(*in.Slug)
		if err != nil {
			return nil, err
		}
		cur.Slug = slug
	}
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" || utf8.RuneCountInString(title) > maxTitleRunes || strings.ContainsAny(title, "\r\n") {
			return nil, &InputError{"title", "title must be 1 to 120 characters on one line"}
		}
		cur.Title = title
	}
	if in.Description != nil {
		desc := strings.TrimSpace(*in.Description)
		if utf8.RuneCountInString(desc) > maxDescriptionRunes {
			return nil, &InputError{"description", "description must be at most 1000 characters"}
		}
		cur.Description = desc
	}
	if in.CustomDomain != nil {
		nextDomain := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(*in.CustomDomain), "."))
		if nextDomain != oldDomain {
			if !isOwner {
				return nil, fmt.Errorf("only owners can change a custom domain: %w", core.ErrForbidden)
			}
			validated, err := m.validateCustomDomain(ctx, nextDomain)
			if err != nil {
				return nil, err
			}
			cur.CustomDomain = validated
		}
	}
	if in.Enabled != nil {
		if *in.Enabled != oldEnabled && (cur.CustomDomain != "" || oldDomain != "") && !isOwner {
			return nil, fmt.Errorf("only owners can enable or disable a status page with a custom domain: %w", core.ErrForbidden)
		}
		cur.Enabled = *in.Enabled
	}
	if cur.Enabled && !oldEnabled && cur.CustomDomain != "" && cur.CustomDomain == oldDomain {
		if _, err := m.validateCustomDomain(ctx, cur.CustomDomain); err != nil {
			return nil, err
		}
	}
	if in.ShowUptimePct != nil {
		cur.ShowUptimePct = *in.ShowUptimePct
	}
	if in.ShowLatency != nil {
		cur.ShowLatency = *in.ShowLatency
	}
	cur.UpdatedAt = m.now()
	if err := os.UpdateStatusPage(ctx, cur); err != nil {
		return nil, err
	}
	m.invalidate(oldSlug, cur.Slug)
	if (oldDomain != cur.CustomDomain || (cur.CustomDomain != "" && oldEnabled != cur.Enabled)) && m.cfg.OnDomainChanged != nil {
		m.cfg.OnDomainChanged(ctx)
	}
	return m.Get(ctx, orgID, cur.ID)
}

// Delete removes a status page. Deleting a page with a custom domain requires owner.
func (m *Manager) Delete(ctx context.Context, orgID, pageID string, isOwner bool) (*store.StatusPage, error) {
	os := m.cfg.Store.Org(orgID)
	cur, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	if cur.CustomDomain != "" && !isOwner {
		return nil, fmt.Errorf("only owners can delete a status page with a custom domain: %w", core.ErrForbidden)
	}
	if err := os.DeleteStatusPage(ctx, cur.ID); err != nil {
		return nil, err
	}
	m.invalidate(cur.Slug)
	if cur.CustomDomain != "" && m.cfg.OnDomainChanged != nil {
		m.cfg.OnDomainChanged(ctx)
	}
	return cur, nil
}

// ReplaceItems replaces the monitor bindings of a status page.
func (m *Manager) ReplaceItems(ctx context.Context, orgID, pageID string, in []ItemInput) ([]ItemView, error) {
	if len(in) > MaxItemsPerPage {
		return nil, &InputError{"items", fmt.Sprintf("at most %d items per status page", MaxItemsPerPage)}
	}
	os := m.cfg.Store.Org(orgID)
	p, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	items := make([]store.StatusPageItem, 0, len(in))
	seenMonitors := map[string]bool{}
	for i, it := range in {
		g := strings.TrimSpace(it.GroupName)
		if utf8.RuneCountInString(g) > maxGroupNameRunes || strings.ContainsAny(g, "\r\n\t") {
			return nil, &InputError{fmt.Sprintf("items[%d].group_name", i), "group_name must be at most 80 characters on one line"}
		}
		dn := strings.TrimSpace(it.DisplayName)
		if dn == "" || utf8.RuneCountInString(dn) > maxDisplayNameRunes || strings.ContainsAny(dn, "\r\n\t") {
			return nil, &InputError{fmt.Sprintf("items[%d].display_name", i), "display_name must be 1 to 120 characters on one line"}
		}
		monID := strings.TrimSpace(it.MonitorID)
		if monID == "" {
			return nil, &InputError{fmt.Sprintf("items[%d].monitor_id", i), "monitor_id is required"}
		}
		if seenMonitors[monID] {
			return nil, &InputError{fmt.Sprintf("items[%d].monitor_id", i), "each monitor can appear at most once per status page"}
		}
		seenMonitors[monID] = true
		sortOrder := it.SortOrder
		if sortOrder == 0 {
			sortOrder = i
		}
		items = append(items, store.StatusPageItem{
			ID:          strings.TrimSpace(it.ID),
			GroupName:   g,
			DisplayName: dn,
			MonitorID:   monID,
			SortOrder:   sortOrder,
		})
	}
	if err := os.ReplaceStatusPageItems(ctx, p.ID, items); err != nil {
		return nil, err
	}
	m.invalidate(p.Slug)
	saved, err := os.StatusPageItems(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	out := make([]ItemView, 0, len(saved))
	for _, it := range saved {
		out = append(out, ItemView{ID: it.ID, GroupName: it.GroupName, DisplayName: it.DisplayName, MonitorID: it.MonitorID, SortOrder: it.SortOrder})
	}
	return out, nil
}

// CreateIncident posts a new public incident on pageID.
func (m *Manager) CreateIncident(ctx context.Context, orgID, pageID string, in IncidentInput, by string) (*IncidentView, error) {
	os := m.cfg.Store.Org(orgID)
	p, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	title := ""
	if in.Title != nil {
		title = strings.TrimSpace(*in.Title)
	}
	if title == "" || utf8.RuneCountInString(title) > maxIncidentTitleRunes || strings.ContainsAny(title, "\r\n") {
		return nil, &InputError{"title", "title must be 1 to 200 characters on one line"}
	}
	status := "investigating"
	if in.Status != nil && strings.TrimSpace(*in.Status) != "" {
		status = strings.TrimSpace(*in.Status)
	}
	if !validIncidentStatus(status) {
		return nil, &InputError{"status", "status must be investigating, identified, monitoring or resolved"}
	}
	impact := "minor"
	if in.Impact != nil && strings.TrimSpace(*in.Impact) != "" {
		impact = strings.TrimSpace(*in.Impact)
	}
	if !validIncidentImpact(impact) {
		return nil, &InputError{"impact", "impact must be none, minor, major or critical"}
	}
	aff, err := validateAffectedItems(ctx, os, p.ID, in.AffectedItemIDs)
	if err != nil {
		return nil, err
	}
	now := m.now()
	var resolvedAt time.Time
	if status == "resolved" {
		resolvedAt = now
	}
	inc := &store.StatusIncident{
		PageID: p.ID, Title: title, Status: status, Impact: impact,
		AffectedItemIDs: aff, CreatedBy: by, CreatedAt: now, UpdatedAt: now, ResolvedAt: resolvedAt,
	}
	var initial *store.StatusIncidentUpdate
	if in.Message != nil && strings.TrimSpace(*in.Message) != "" {
		msg := strings.TrimSpace(*in.Message)
		if utf8.RuneCountInString(msg) > maxUpdateMsgRunes {
			return nil, &InputError{"message", "message must be at most 4000 characters"}
		}
		initial = &store.StatusIncidentUpdate{Status: status, Message: msg, CreatedBy: by, CreatedAt: now}
	}
	if err := os.CreateStatusIncident(ctx, inc, initial); err != nil {
		return nil, err
	}
	m.invalidate(p.Slug)
	return m.incidentView(ctx, os, inc)
}

// UpdateIncident edits an incident's metadata or status.
func (m *Manager) UpdateIncident(ctx context.Context, orgID, pageID, incidentID string, in IncidentInput) (*IncidentView, error) {
	os := m.cfg.Store.Org(orgID)
	p, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	inc, err := os.StatusIncident(ctx, incidentID)
	if err != nil {
		return nil, err
	}
	if inc.PageID != p.ID {
		return nil, fmt.Errorf("status incident %s: %w", incidentID, core.ErrNotFound)
	}
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" || utf8.RuneCountInString(title) > maxIncidentTitleRunes || strings.ContainsAny(title, "\r\n") {
			return nil, &InputError{"title", "title must be 1 to 200 characters on one line"}
		}
		inc.Title = title
	}
	now := m.now()
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		if !validIncidentStatus(st) {
			return nil, &InputError{"status", "status must be investigating, identified, monitoring or resolved"}
		}
		inc.Status = st
		if st == "resolved" && inc.ResolvedAt.IsZero() {
			inc.ResolvedAt = now
		} else if st != "resolved" {
			inc.ResolvedAt = time.Time{}
		}
	}
	if in.Impact != nil {
		imp := strings.TrimSpace(*in.Impact)
		if !validIncidentImpact(imp) {
			return nil, &InputError{"impact", "impact must be none, minor, major or critical"}
		}
		inc.Impact = imp
	}
	if in.AffectedItemIDs != nil {
		aff, err := validateAffectedItems(ctx, os, p.ID, in.AffectedItemIDs)
		if err != nil {
			return nil, err
		}
		inc.AffectedItemIDs = aff
	}
	inc.UpdatedAt = now
	if err := os.UpdateStatusIncident(ctx, inc); err != nil {
		return nil, err
	}
	m.invalidate(p.Slug)
	return m.incidentView(ctx, os, inc)
}

// DeleteIncident deletes an incident and its timeline updates.
func (m *Manager) DeleteIncident(ctx context.Context, orgID, pageID, incidentID string) error {
	os := m.cfg.Store.Org(orgID)
	p, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return err
	}
	inc, err := os.StatusIncident(ctx, incidentID)
	if err != nil {
		return err
	}
	if inc.PageID != p.ID {
		return fmt.Errorf("status incident %s: %w", incidentID, core.ErrNotFound)
	}
	if err := os.DeleteStatusIncident(ctx, inc.ID); err != nil {
		return err
	}
	m.invalidate(p.Slug)
	return nil
}

// AddIncidentUpdate appends a status update to an incident.
func (m *Manager) AddIncidentUpdate(ctx context.Context, orgID, pageID, incidentID string, in IncidentUpdateInput, by string) (*IncidentView, error) {
	os := m.cfg.Store.Org(orgID)
	p, err := os.StatusPage(ctx, pageID)
	if err != nil {
		return nil, err
	}
	inc, err := os.StatusIncident(ctx, incidentID)
	if err != nil {
		return nil, err
	}
	if inc.PageID != p.ID {
		return nil, fmt.Errorf("status incident %s: %w", incidentID, core.ErrNotFound)
	}
	st := strings.TrimSpace(in.Status)
	if st == "" {
		st = inc.Status
	}
	if !validIncidentStatus(st) {
		return nil, &InputError{"status", "status must be investigating, identified, monitoring or resolved"}
	}
	msg := strings.TrimSpace(in.Message)
	if msg == "" || utf8.RuneCountInString(msg) > maxUpdateMsgRunes {
		return nil, &InputError{"message", "message must be 1 to 4000 characters"}
	}
	now := m.now()
	resolvedAt := inc.ResolvedAt
	if st == "resolved" && resolvedAt.IsZero() {
		resolvedAt = now
	} else if st != "resolved" {
		resolvedAt = time.Time{}
	}
	u := &store.StatusIncidentUpdate{IncidentID: inc.ID, Status: st, Message: msg, CreatedBy: by, CreatedAt: now}
	if err := os.AddStatusIncidentUpdate(ctx, u, st, resolvedAt); err != nil {
		return nil, err
	}
	m.invalidate(p.Slug)
	updated, err := os.StatusIncident(ctx, inc.ID)
	if err != nil {
		return nil, err
	}
	return m.incidentView(ctx, os, updated)
}

func (m *Manager) incidentView(ctx context.Context, os store.OrgStore, inc *store.StatusIncident) (*IncidentView, error) {
	upds, err := os.StatusIncidentUpdates(ctx, inc.ID)
	if err != nil {
		return nil, err
	}
	uv := make([]IncidentUpdateView, 0, len(upds))
	for _, u := range upds {
		uv = append(uv, IncidentUpdateView{ID: u.ID, Status: u.Status, Message: u.Message, CreatedBy: u.CreatedBy, CreatedAt: u.CreatedAt})
	}
	return &IncidentView{
		ID: inc.ID, PageID: inc.PageID, Title: inc.Title, Status: inc.Status, Impact: inc.Impact,
		AffectedItemIDs: inc.AffectedItemIDs, CreatedBy: inc.CreatedBy,
		CreatedAt: inc.CreatedAt, UpdatedAt: inc.UpdatedAt, ResolvedAt: optTimePtr(inc.ResolvedAt),
		Updates: uv,
	}, nil
}

func validateAffectedItems(ctx context.Context, os store.OrgStore, pageID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	pageItems, err := os.StatusPageItems(ctx, pageID)
	if err != nil {
		return nil, err
	}
	valid := map[string]bool{}
	for _, it := range pageItems {
		valid[it.ID] = true
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !valid[id] {
			return nil, &InputError{"affected_item_ids", "unknown status page item id"}
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// ---------- strictly sanitized public types ----------

// PublicPage is the sanitized payload returned by GET /api/v1/public/status/{slug}.
// It intentionally excludes org_id, service_id, monitor_id, monitor.url, raw errors, users, and node IPs.
type PublicPage struct {
	Slug          string           `json:"slug"`
	Title         string           `json:"title"`
	Description   string           `json:"description"`
	OverallStatus string           `json:"overall_status"` // operational | degraded | partial_outage | major_outage
	ShowUptimePct bool             `json:"show_uptime_pct"`
	ShowLatency   bool             `json:"show_latency"`
	Groups        []PublicGroup    `json:"groups"`
	Incidents     []PublicIncident `json:"incidents"`
	GeneratedAt   time.Time        `json:"generated_at"`
}

type PublicGroup struct {
	Name  string       `json:"name"`
	Items []PublicItem `json:"items"`
}

type PublicItem struct {
	ID           string      `json:"id"`
	DisplayName  string      `json:"display_name"`
	Status       string      `json:"status"` // operational | degraded | down | unknown
	Uptime90d    *float64    `json:"uptime_90d,omitempty"`
	AvgLatencyMS *int        `json:"avg_latency_ms,omitempty"`
	Days         []PublicDay `json:"days"`
}

type PublicDay struct {
	Day          string `json:"day"`
	Total        int    `json:"total"`
	OK           int    `json:"ok"`
	Degraded     int    `json:"degraded"`
	Status       string `json:"status"` // operational | degraded | down | no_data
	AvgLatencyMS *int   `json:"avg_latency_ms,omitempty"`
}

type PublicIncident struct {
	ID              string                 `json:"id"`
	Title           string                 `json:"title"`
	Status          string                 `json:"status"`
	Impact          string                 `json:"impact"`
	AffectedItemIDs []string               `json:"affected_item_ids"`
	CreatedAt       time.Time              `json:"created_at"`
	UpdatedAt       time.Time              `json:"updated_at"`
	ResolvedAt      *time.Time             `json:"resolved_at"`
	Updates         []PublicIncidentUpdate `json:"updates"`
}

type PublicIncidentUpdate struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

// Public returns the cached (15s TTL) sanitized JSON and Atom XML for slug.
func (m *Manager) Public(ctx context.Context, slug string) (*CachedPublic, error) {
	key := strings.ToLower(strings.TrimSpace(slug))
	if key == "" {
		return nil, fmt.Errorf("status page: %w", core.ErrNotFound)
	}
	now := m.now()

	m.mu.RLock()
	gen := m.gen
	if hit, ok := m.cache[key]; ok && now.Before(hit.ExpiresAt) {
		m.mu.RUnlock()
		return hit, nil
	}
	m.mu.RUnlock()

	p, err := m.cfg.Store.System().StatusPageBySlug(ctx, key)
	if err != nil {
		return nil, err
	}
	if !p.Enabled {
		return nil, fmt.Errorf("status page %s: %w", key, core.ErrNotFound)
	}

	os := m.cfg.Store.Org(p.OrgID)
	items, err := os.StatusPageItems(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	mons, err := os.UptimeMonitors(ctx)
	if err != nil {
		return nil, err
	}
	monByID := make(map[string]store.UptimeMonitor, len(mons))
	for _, mon := range mons {
		monByID[mon.ID] = mon
	}

	// Build 90-day UTC calendar oldest-to-newest ending today.
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	startDay := today.AddDate(0, 0, -(RollupDays - 1))
	sinceStr := startDay.Format("2006-01-02")
	dayKeys := make([]string, RollupDays)
	for i := range RollupDays {
		dayKeys[i] = startDay.AddDate(0, 0, i).Format("2006-01-02")
	}

	// Preserve group insertion order according to item sort_order.
	groupIndex := map[string]int{}
	groups := []PublicGroup{}
	downCount, degradedCount, activeItemCount := 0, 0, 0

	for _, it := range items {
		mon, exists := monByID[it.MonitorID]
		if !exists {
			continue
		}
		rollups, err := os.UptimeDailyRollups(ctx, mon.ID, sinceStr)
		if err != nil {
			return nil, err
		}
		byDay := make(map[string]store.UptimeDailyRollup, len(rollups))
		for _, r := range rollups {
			byDay[r.DayUTC] = r
		}

		days := make([]PublicDay, 0, RollupDays)
		var total90, ok90, latWeightedSum int
		for _, dk := range dayKeys {
			r, has := byDay[dk]
			if !has || r.Total == 0 {
				days = append(days, PublicDay{Day: dk, Status: "no_data"})
				continue
			}
			total90 += r.Total
			ok90 += r.OK
			latWeightedSum += r.AvgLatencyMS * r.OK
			dayStatus := "operational"
			failed := r.Total - r.OK
			if failed > 0 {
				if float64(r.OK)/float64(r.Total) < 0.95 {
					dayStatus = "down"
				} else {
					dayStatus = "degraded"
				}
			}
			pd := PublicDay{Day: dk, Total: r.Total, OK: r.OK, Degraded: r.Degraded, Status: dayStatus}
			if p.ShowLatency && r.OK > 0 {
				lat := r.AvgLatencyMS
				pd.AvgLatencyMS = &lat
			}
			days = append(days, pd)
		}

		itemStatus := "unknown"
		if mon.Enabled {
			activeItemCount++
			switch mon.Status {
			case "up":
				itemStatus = "operational"
			case "degraded":
				itemStatus = "degraded"
				degradedCount++
			case "down":
				itemStatus = "down"
				downCount++
			default:
				itemStatus = "unknown"
			}
		}

		pi := PublicItem{
			ID:          it.ID,
			DisplayName: it.DisplayName,
			Status:      itemStatus,
			Days:        days,
		}
		if p.ShowUptimePct && total90 > 0 {
			pct := float64(ok90*10000/total90) / 100
			pi.Uptime90d = &pct
		}
		if p.ShowLatency && ok90 > 0 {
			avg := latWeightedSum / ok90
			pi.AvgLatencyMS = &avg
		}

		idx, ok := groupIndex[it.GroupName]
		if !ok {
			idx = len(groups)
			groupIndex[it.GroupName] = idx
			groups = append(groups, PublicGroup{Name: it.GroupName, Items: []PublicItem{}})
		}
		groups[idx].Items = append(groups[idx].Items, pi)
	}

	// Load active + recent resolved incidents. The store orders unresolved incidents first, so
	// ongoing outages are never displaced by newer resolved history or omitted from overall status.
	rawIncs, err := os.StatusIncidents(ctx, p.ID, 200)
	if err != nil {
		return nil, err
	}
	incCutoff := now.AddDate(0, 0, -PublicIncidentDays)
	var activeIncs, resolvedIncs []store.StatusIncident
	maxIncidentImpact := ""
	for _, inc := range rawIncs {
		if inc.Status != "resolved" {
			maxIncidentImpact = higherImpact(maxIncidentImpact, inc.Impact)
			activeIncs = append(activeIncs, inc)
			continue
		}
		if !inc.ResolvedAt.IsZero() && inc.ResolvedAt.Before(incCutoff) {
			continue
		}
		resolvedIncs = append(resolvedIncs, inc)
	}
	selected := make([]store.StatusIncident, 0, max(MaxIncidentsOnPublic, len(activeIncs)))
	selected = append(selected, activeIncs...)
	if rem := MaxIncidentsOnPublic - len(selected); rem > 0 {
		if len(resolvedIncs) > rem {
			resolvedIncs = resolvedIncs[:rem]
		}
		selected = append(selected, resolvedIncs...)
	}
	pubIncs := make([]PublicIncident, 0, len(selected))
	for _, inc := range selected {
		upds, err := os.StatusIncidentUpdates(ctx, inc.ID)
		if err != nil {
			return nil, err
		}
		pu := make([]PublicIncidentUpdate, 0, len(upds))
		for _, u := range upds {
			pu = append(pu, PublicIncidentUpdate{ID: u.ID, Status: u.Status, Message: u.Message, CreatedAt: u.CreatedAt})
		}
		pubIncs = append(pubIncs, PublicIncident{
			ID: inc.ID, Title: inc.Title, Status: inc.Status, Impact: inc.Impact,
			AffectedItemIDs: inc.AffectedItemIDs, CreatedAt: inc.CreatedAt,
			UpdatedAt: inc.UpdatedAt, ResolvedAt: optTimePtr(inc.ResolvedAt), Updates: pu,
		})
	}

	overall := computeOverallStatus(activeItemCount, downCount, degradedCount, maxIncidentImpact)

	pub := PublicPage{
		Slug:          p.Slug,
		Title:         p.Title,
		Description:   p.Description,
		OverallStatus: overall,
		ShowUptimePct: p.ShowUptimePct,
		ShowLatency:   p.ShowLatency,
		Groups:        groups,
		Incidents:     pubIncs,
		GeneratedAt:   now,
	}
	jsonBytes, err := json.Marshal(pub)
	if err != nil {
		return nil, err
	}
	atomBytes, err := m.renderAtom(p, pub)
	if err != nil {
		return nil, err
	}
	entry := &CachedPublic{
		Slug:      p.Slug,
		JSON:      jsonBytes,
		ETag:      etagOf(jsonBytes),
		Atom:      atomBytes,
		AtomETag:  etagOf(atomBytes),
		ExpiresAt: now.Add(CacheTTL),
	}

	m.mu.Lock()
	if m.gen == gen {
		if len(m.cache) >= maxCacheEntries {
			for k, v := range m.cache {
				if !now.Before(v.ExpiresAt) {
					delete(m.cache, k)
				}
			}
			if len(m.cache) >= maxCacheEntries {
				clear(m.cache)
			}
		}
		m.cache[key] = entry
	}
	m.mu.Unlock()

	return entry, nil
}

func higherImpact(a, b string) string {
	rank := map[string]int{"": 0, "none": 1, "minor": 2, "major": 3, "critical": 4}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func computeOverallStatus(activeItems, down, degraded int, maxImpact string) string {
	if maxImpact == "critical" || (activeItems > 0 && down == activeItems) {
		return "major_outage"
	}
	if maxImpact == "major" || down > 0 {
		return "partial_outage"
	}
	if maxImpact == "minor" || degraded > 0 {
		return "degraded"
	}
	return "operational"
}

func etagOf(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

// ---------- Atom 1.0 feed ----------

type atomFeed struct {
	XMLName  xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	Title    string      `xml:"title"`
	Subtitle string      `xml:"subtitle,omitempty"`
	ID       string      `xml:"id"`
	Updated  string      `xml:"updated"`
	Links    []atomLink  `xml:"link"`
	Entries  []atomEntry `xml:"entry"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
	Type string `xml:"type,attr,omitempty"`
}

type atomEntry struct {
	Title   string `xml:"title"`
	ID      string `xml:"id"`
	Updated string `xml:"updated"`
	Summary string `xml:"summary"`
}

func (m *Manager) renderAtom(p *store.StatusPage, pub PublicPage) ([]byte, error) {
	updated := p.UpdatedAt
	if len(pub.Incidents) > 0 && pub.Incidents[0].UpdatedAt.After(updated) {
		updated = pub.Incidents[0].UpdatedAt
	}
	if updated.IsZero() {
		updated = pub.GeneratedAt
	}

	var links []atomLink
	baseURL := ""
	if p.CustomDomain != "" {
		baseURL = "https://" + p.CustomDomain
	} else if m.cfg.PanelURL != nil {
		baseURL = strings.TrimRight(m.cfg.PanelURL(), "/")
	}
	if baseURL != "" {
		links = append(links,
			atomLink{Href: baseURL + "/status/" + p.Slug, Rel: "alternate", Type: "text/html"},
			atomLink{Href: baseURL + "/api/v1/public/status/" + p.Slug + "/feed.atom", Rel: "self", Type: "application/atom+xml"},
		)
	}

	entries := make([]atomEntry, 0, len(pub.Incidents))
	for _, inc := range pub.Incidents {
		summary := fmt.Sprintf("Status: %s (Impact: %s)", inc.Status, inc.Impact)
		if n := len(inc.Updates); n > 0 {
			latest := inc.Updates[n-1]
			summary = fmt.Sprintf("[%s] %s", latest.Status, latest.Message)
		}
		entries = append(entries, atomEntry{
			Title:   inc.Title,
			ID:      "urn:berth:status:" + p.Slug + ":incident:" + inc.ID,
			Updated: inc.UpdatedAt.UTC().Format(time.RFC3339),
			Summary: summary,
		})
	}

	feed := atomFeed{
		Title:    p.Title,
		Subtitle: p.Description,
		ID:       "urn:berth:status:" + p.Slug,
		Updated:  updated.UTC().Format(time.RFC3339),
		Links:    links,
		Entries:  entries,
	}
	out, err := xml.MarshalIndent(feed, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), out...), nil
}
