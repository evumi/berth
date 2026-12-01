package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

type statusPageTables struct {
	rollups   map[string]map[string]*store.UptimeDailyRollup // monitorID -> dayUTC -> rollup
	pages     map[string]*store.StatusPage
	items     map[string][]store.StatusPageItem // pageID -> items
	incidents map[string]*store.StatusIncident
	updates   map[string][]store.StatusIncidentUpdate // incidentID -> updates
}

func (o *orgStore) spTables() *statusPageTables {
	if o.s.statusPages == nil {
		o.s.statusPages = &statusPageTables{
			rollups:   map[string]map[string]*store.UptimeDailyRollup{},
			pages:     map[string]*store.StatusPage{},
			items:     map[string][]store.StatusPageItem{},
			incidents: map[string]*store.StatusIncident{},
			updates:   map[string][]store.StatusIncidentUpdate{},
		}
	}
	return o.s.statusPages
}

func (o *orgStore) recordRollupLocked(monitorID, status string, c store.UptimeCheck) {
	t := o.spTables()
	days := t.rollups[monitorID]
	if days == nil {
		days = map[string]*store.UptimeDailyRollup{}
		t.rollups[monitorID] = days
	}
	day := c.At.UTC().Format("2006-01-02")
	r := days[day]
	if r == nil {
		r = &store.UptimeDailyRollup{OrgID: o.org, MonitorID: monitorID, DayUTC: day}
		days[day] = r
	}
	r.Total++
	if c.OK {
		lat := max(c.LatencyMS, 0)
		r.AvgLatencyMS = (r.AvgLatencyMS*r.OK + lat) / (r.OK + 1)
		r.OK++
	} else if status == "degraded" {
		r.Degraded++
	}
	cutoff := c.At.UTC().AddDate(0, 0, -store.UptimeDailyRollupRetentionDays).Format("2006-01-02")
	for d := range days {
		if d < cutoff {
			delete(days, d)
		}
	}
}

func (o *orgStore) UptimeDailyRollups(ctx context.Context, monitorID, sinceDayUTC string) ([]store.UptimeDailyRollup, error) {
	defer o.lock()()
	if _, err := o.monitor(monitorID); err != nil {
		return nil, err
	}
	out := []store.UptimeDailyRollup{}
	for d, r := range o.spTables().rollups[monitorID] {
		if r.OrgID == o.org && d >= sinceDayUTC {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].DayUTC < out[b].DayUTC })
	return out, nil
}

func (o *orgStore) StatusPages(ctx context.Context) ([]store.StatusPage, error) {
	defer o.lock()()
	out := []store.StatusPage{}
	for _, p := range o.spTables().pages {
		if p.OrgID == o.org {
			out = append(out, *p)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return out[a].ID > out[b].ID
	})
	return out, nil
}

func (o *orgStore) StatusPage(ctx context.Context, id string) (*store.StatusPage, error) {
	defer o.lock()()
	if p, ok := o.spTables().pages[id]; ok && p.OrgID == o.org {
		return cp(p), nil
	}
	return nil, notFound("status page", id)
}

func (o *orgStore) CreateStatusPage(ctx context.Context, p *store.StatusPage, max int) error {
	defer o.lock()()
	if p.Slug == "" || p.Title == "" {
		return fmt.Errorf("status page: %w", core.ErrInvalid)
	}
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	t := o.spTables()
	p.Slug = strings.ToLower(strings.TrimSpace(p.Slug))
	p.CustomDomain = strings.ToLower(strings.TrimSpace(p.CustomDomain))
	n := 0
	for _, x := range t.pages {
		if x.Slug == p.Slug || (p.CustomDomain != "" && x.CustomDomain == p.CustomDomain) {
			return fmt.Errorf("status page: %w", core.ErrConflict)
		}
		if x.OrgID == o.org {
			n++
		}
	}
	if max > 0 && n >= max {
		return fmt.Errorf("at most %d status pages per organization: %w", max, core.ErrQuotaExceeded)
	}
	if p.ID == "" {
		p.ID = ids.New("stp")
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = p.CreatedAt
	}
	p.OrgID = o.org
	t.pages[p.ID] = cp(p)
	return nil
}

func (o *orgStore) UpdateStatusPage(ctx context.Context, p *store.StatusPage) error {
	defer o.lock()()
	t := o.spTables()
	cur, ok := t.pages[p.ID]
	if !ok || cur.OrgID != o.org {
		return notFound("status page", p.ID)
	}
	p.Slug = strings.ToLower(strings.TrimSpace(p.Slug))
	p.CustomDomain = strings.ToLower(strings.TrimSpace(p.CustomDomain))
	for _, x := range t.pages {
		if x.ID != p.ID && (x.Slug == p.Slug || (p.CustomDomain != "" && x.CustomDomain == p.CustomDomain)) {
			return fmt.Errorf("status page: %w", core.ErrConflict)
		}
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	cur.Slug, cur.Title, cur.Description, cur.CustomDomain = p.Slug, p.Title, p.Description, p.CustomDomain
	cur.Enabled, cur.ShowUptimePct, cur.ShowLatency, cur.UpdatedAt = p.Enabled, p.ShowUptimePct, p.ShowLatency, p.UpdatedAt
	return nil
}

func (o *orgStore) DeleteStatusPage(ctx context.Context, id string) error {
	defer o.lock()()
	t := o.spTables()
	if cur, ok := t.pages[id]; !ok || cur.OrgID != o.org {
		return notFound("status page", id)
	}
	delete(t.pages, id)
	delete(t.items, id)
	for iid, inc := range t.incidents {
		if inc.PageID == id {
			delete(t.incidents, iid)
			delete(t.updates, iid)
		}
	}
	return nil
}

func (o *orgStore) StatusPageItems(ctx context.Context, pageID string) ([]store.StatusPageItem, error) {
	defer o.lock()()
	t := o.spTables()
	if cur, ok := t.pages[pageID]; !ok || cur.OrgID != o.org {
		return nil, notFound("status page", pageID)
	}
	out := append([]store.StatusPageItem{}, t.items[pageID]...)
	sort.Slice(out, func(a, b int) bool {
		if out[a].SortOrder != out[b].SortOrder {
			return out[a].SortOrder < out[b].SortOrder
		}
		return out[a].ID < out[b].ID
	})
	return out, nil
}

func (o *orgStore) ReplaceStatusPageItems(ctx context.Context, pageID string, items []store.StatusPageItem) error {
	defer o.lock()()
	t := o.spTables()
	if cur, ok := t.pages[pageID]; !ok || cur.OrgID != o.org {
		return notFound("status page", pageID)
	}
	existing := map[string]bool{}
	for _, it := range t.items[pageID] {
		existing[it.ID] = true
	}
	used := map[string]bool{}
	for i := range items {
		if _, err := o.monitor(items[i].MonitorID); err != nil {
			return err
		}
		if items[i].ID == "" || !existing[items[i].ID] || used[items[i].ID] {
			items[i].ID = ids.New("spi")
		}
		used[items[i].ID] = true
		items[i].OrgID = o.org
		items[i].PageID = pageID
	}
	t.items[pageID] = append([]store.StatusPageItem{}, items...)
	return nil
}

func cpIncident(inc *store.StatusIncident) *store.StatusIncident {
	c := *inc
	c.AffectedItemIDs = slices.Clone(inc.AffectedItemIDs)
	if c.AffectedItemIDs == nil {
		c.AffectedItemIDs = []string{}
	}
	return &c
}

func (o *orgStore) StatusIncidents(ctx context.Context, pageID string, limit int) ([]store.StatusIncident, error) {
	defer o.lock()()
	t := o.spTables()
	if cur, ok := t.pages[pageID]; !ok || cur.OrgID != o.org {
		return nil, notFound("status page", pageID)
	}
	out := []store.StatusIncident{}
	for _, inc := range t.incidents {
		if inc.OrgID == o.org && inc.PageID == pageID {
			out = append(out, *cpIncident(inc))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		aActive := out[a].Status != "resolved"
		bActive := out[b].Status != "resolved"
		if aActive != bActive {
			return aActive
		}
		if !out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].CreatedAt.After(out[b].CreatedAt)
		}
		return out[a].ID > out[b].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (o *orgStore) StatusIncident(ctx context.Context, id string) (*store.StatusIncident, error) {
	defer o.lock()()
	if inc, ok := o.spTables().incidents[id]; ok && inc.OrgID == o.org {
		return cpIncident(inc), nil
	}
	return nil, notFound("status incident", id)
}

func (o *orgStore) CreateStatusIncident(ctx context.Context, inc *store.StatusIncident, initial *store.StatusIncidentUpdate) error {
	defer o.lock()()
	t := o.spTables()
	if cur, ok := t.pages[inc.PageID]; !ok || cur.OrgID != o.org {
		return notFound("status page", inc.PageID)
	}
	if inc.ID == "" {
		inc.ID = ids.New("sti")
	}
	if inc.CreatedAt.IsZero() {
		inc.CreatedAt = time.Now().UTC()
	}
	if inc.UpdatedAt.IsZero() {
		inc.UpdatedAt = inc.CreatedAt
	}
	inc.OrgID = o.org
	t.incidents[inc.ID] = cpIncident(inc)
	if initial != nil {
		if initial.ID == "" {
			initial.ID = ids.New("siu")
		}
		if initial.CreatedAt.IsZero() {
			initial.CreatedAt = inc.CreatedAt
		}
		initial.OrgID = o.org
		initial.IncidentID = inc.ID
		t.updates[inc.ID] = append(t.updates[inc.ID], *initial)
	}
	return nil
}

func (o *orgStore) UpdateStatusIncident(ctx context.Context, inc *store.StatusIncident) error {
	defer o.lock()()
	t := o.spTables()
	cur, ok := t.incidents[inc.ID]
	if !ok || cur.OrgID != o.org {
		return notFound("status incident", inc.ID)
	}
	cur.Title, cur.Status, cur.Impact = inc.Title, inc.Status, inc.Impact
	cur.AffectedItemIDs = slices.Clone(inc.AffectedItemIDs)
	cur.UpdatedAt, cur.ResolvedAt = inc.UpdatedAt, inc.ResolvedAt
	return nil
}

func (o *orgStore) DeleteStatusIncident(ctx context.Context, id string) error {
	defer o.lock()()
	t := o.spTables()
	if cur, ok := t.incidents[id]; !ok || cur.OrgID != o.org {
		return notFound("status incident", id)
	}
	delete(t.incidents, id)
	delete(t.updates, id)
	return nil
}

func (o *orgStore) StatusIncidentUpdates(ctx context.Context, incidentID string) ([]store.StatusIncidentUpdate, error) {
	defer o.lock()()
	t := o.spTables()
	if cur, ok := t.incidents[incidentID]; !ok || cur.OrgID != o.org {
		return nil, notFound("status incident", incidentID)
	}
	return append([]store.StatusIncidentUpdate{}, t.updates[incidentID]...), nil
}

func (o *orgStore) AddStatusIncidentUpdate(ctx context.Context, u *store.StatusIncidentUpdate, newStatus string, resolvedAt time.Time) error {
	defer o.lock()()
	t := o.spTables()
	cur, ok := t.incidents[u.IncidentID]
	if !ok || cur.OrgID != o.org {
		return notFound("status incident", u.IncidentID)
	}
	if u.ID == "" {
		u.ID = ids.New("siu")
	}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}
	u.OrgID = o.org
	u.Status = newStatus
	t.updates[u.IncidentID] = append(t.updates[u.IncidentID], *u)
	cur.Status, cur.UpdatedAt, cur.ResolvedAt = newStatus, u.CreatedAt, resolvedAt
	return nil
}

func (s *system) StatusPageBySlug(ctx context.Context, slug string) (*store.StatusPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statusPages == nil {
		return nil, notFound("status page", slug)
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	for _, p := range s.statusPages.pages {
		if p.Slug == slug {
			return cp(p), nil
		}
	}
	return nil, notFound("status page", slug)
}

func (s *system) StatusPageByCustomDomain(ctx context.Context, domain string) (*store.StatusPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statusPages == nil {
		return nil, notFound("status page", domain)
	}
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	for _, p := range s.statusPages.pages {
		if p.Enabled && p.CustomDomain != "" && p.CustomDomain == d {
			return cp(p), nil
		}
	}
	return nil, notFound("status page", domain)
}

func (s *system) StatusPageCustomDomainExists(ctx context.Context, domain string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statusPages == nil {
		return false, nil
	}
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if d == "" {
		return false, nil
	}
	for _, p := range s.statusPages.pages {
		if p.CustomDomain != "" && p.CustomDomain == d {
			return true, nil
		}
	}
	return false, nil
}

func (s *system) StatusPageCustomDomains(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	if s.statusPages == nil {
		return out, nil
	}
	for _, p := range s.statusPages.pages {
		if p.Enabled && p.CustomDomain != "" {
			out = append(out, p.CustomDomain)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *system) StatusPageCustomDomainOwners(ctx context.Context) ([]store.StatusPageDomainOwner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.StatusPageDomainOwner{}
	if s.statusPages == nil {
		return out, nil
	}
	for _, p := range s.statusPages.pages {
		if p.Enabled && p.CustomDomain != "" {
			out = append(out, store.StatusPageDomainOwner{OrgID: p.OrgID, CustomDomain: p.CustomDomain})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CustomDomain < out[j].CustomDomain })
	return out, nil
}
