package statuspage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func TestComputeOverallStatus(t *testing.T) {
	cases := []struct {
		name           string
		active, dn, dg int
		impact         string
		want           string
	}{
		{"all ok", 3, 0, 0, "", "operational"},
		{"none impact ok", 2, 0, 0, "none", "operational"},
		{"minor incident", 2, 0, 0, "minor", "degraded"},
		{"degraded monitor", 2, 0, 1, "", "degraded"},
		{"one down of two", 2, 1, 0, "", "partial_outage"},
		{"major incident", 2, 0, 0, "major", "partial_outage"},
		{"all down", 2, 2, 0, "", "major_outage"},
		{"critical incident", 2, 0, 0, "critical", "major_outage"},
		{"no monitors no incident", 0, 0, 0, "", "operational"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := computeOverallStatus(tc.active, tc.dn, tc.dg, tc.impact); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidSlug(t *testing.T) {
	for _, ok := range []string{"acme-status", "abc", "status-2026"} {
		if _, err := validSlug(ok); err != nil {
			t.Errorf("validSlug(%q) unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "ab", "api", "admin", "status", "-bad", "bad-", "Bad_Slug", "a/b"} {
		if _, err := validSlug(bad); err == nil {
			t.Errorf("validSlug(%q) expected error", bad)
		}
	}
}

func TestPublicPagePreservesActiveIncidentPastResolvedLimit(t *testing.T) {
	st, err := sqlite.Open(t.TempDir() + "/status.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.com", Name: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Name: "Acme", Slug: "acme1"}, "usr_1", &core.OrgKey{OrgID: "org_1", WrappedDEK: make([]byte, 32), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	mgr := New(Config{
		Store:    st,
		PanelURL: func() string { return "https://panel.example.com" },
		Now:      func() time.Time { return now },
	})
	slug, title := "acme-live", "Acme Status"
	page, err := mgr.Create(ctx, "org_1", PageInput{Slug: &slug, Title: &title}, true)
	if err != nil {
		t.Fatal(err)
	}
	// Create one older ongoing major outage.
	active := &store.StatusIncident{
		ID:              "inc_active_old",
		OrgID:           "org_1",
		PageID:          page.ID,
		Title:           "Ongoing DB degradation",
		Status:          "investigating",
		Impact:          "critical",
		AffectedItemIDs: []string{},
		CreatedBy:       "usr_1",
		CreatedAt:       now.Add(-48 * time.Hour),
		UpdatedAt:       now.Add(-48 * time.Hour),
	}
	if err := st.Org("org_1").CreateStatusIncident(ctx, active, &store.StatusIncidentUpdate{
		ID: "siu_active", OrgID: "org_1", IncidentID: active.ID, Status: "investigating", Message: "Looking into it", CreatedBy: "usr_1", CreatedAt: active.CreatedAt,
	}); err != nil {
		t.Fatal(err)
	}
	// Create 65 newer resolved incidents (exceeding both MaxIncidentsOnPublic=30 and old query limit=60).
	for i := 0; i < 65; i++ {
		ts := now.Add(-time.Duration(65-i) * time.Minute)
		inc := &store.StatusIncident{
			ID:              fmt.Sprintf("inc_res_%03d", i),
			OrgID:           "org_1",
			PageID:          page.ID,
			Title:           fmt.Sprintf("Resolved blip %d", i),
			Status:          "resolved",
			Impact:          "minor",
			AffectedItemIDs: []string{},
			CreatedBy:       "usr_1",
			CreatedAt:       ts,
			UpdatedAt:       ts,
			ResolvedAt:      ts,
		}
		if err := st.Org("org_1").CreateStatusIncident(ctx, inc, nil); err != nil {
			t.Fatal(err)
		}
	}
	cached, err := mgr.Public(ctx, slug)
	if err != nil {
		t.Fatal(err)
	}
	var pub PublicPage
	if err := json.Unmarshal(cached.JSON, &pub); err != nil {
		t.Fatal(err)
	}
	if pub.OverallStatus != "major_outage" {
		t.Fatalf("overall_status = %q, want major_outage", pub.OverallStatus)
	}
	if len(pub.Incidents) != MaxIncidentsOnPublic {
		t.Fatalf("incidents len = %d, want %d", len(pub.Incidents), MaxIncidentsOnPublic)
	}
	if pub.Incidents[0].ID != active.ID {
		t.Fatalf("first incident = %q, want active %q", pub.Incidents[0].ID, active.ID)
	}
	if !strings.Contains(string(cached.Atom), active.Title) {
		t.Fatalf("atom feed missing active incident %q", active.Title)
	}
}

// hostStore serves one custom domain and runs a hook after each read, to change the page
// between a lookup's query and its cache write.
type hostStore struct {
	store.Store
	sys *hostSystem
}

type hostSystem struct {
	store.SystemStore
	domains   []string
	slug      string
	afterRead func()
}

func (s hostStore) System() store.SystemStore { return s.sys }

func (s *hostSystem) StatusPageCustomDomains(context.Context) ([]string, error) {
	ds := s.domains
	s.afterRead()
	return ds, nil
}

func (s *hostSystem) StatusPageByCustomDomain(_ context.Context, d string) (*store.StatusPage, error) {
	if !slices.Contains(s.domains, d) {
		return nil, core.ErrNotFound
	}
	p := &store.StatusPage{Slug: s.slug, CustomDomain: d}
	s.afterRead()
	return p, nil
}

func TestCustomHostChangeDuringLookupIsNotCached(t *testing.T) {
	const host = "status.example.com"
	ctx := context.Background()
	newManager := func(sys *hostSystem) *Manager {
		now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		return New(Config{Store: hostStore{sys: sys}, Now: func() time.Time { return now }})
	}

	// Added while the domain list is read: the old list would send it to the control plane.
	sys := &hostSystem{slug: "acme"}
	m := newManager(sys)
	sys.afterRead = func() {
		if sys.domains == nil {
			sys.domains = []string{host}
			m.invalidate("acme")
		}
	}
	_, _ = m.lookupCustomHost(ctx, host) // overlaps the change: either answer is right
	if _, err := m.lookupCustomHost(ctx, host); err != nil {
		t.Errorf("the added domain does not answer: %v", err)
	}

	// Renamed while the page is read, with another request refilling the cache in between.
	sys = &hostSystem{slug: "old", domains: []string{host}, afterRead: func() {}}
	m = newManager(sys)
	_, _ = m.lookupCustomHost(ctx, "other.example.com") // caches the list
	sys.afterRead = func() {
		if sys.slug == "old" {
			sys.slug = "new"
			m.invalidate("old", "new")
			_, _ = m.lookupCustomHost(ctx, "other.example.com")
		}
	}
	_, _ = m.lookupCustomHost(ctx, host)
	if p, err := m.lookupCustomHost(ctx, host); err != nil || p.Slug != "new" {
		t.Errorf("after the rename: %+v %v", p, err)
	}
}

func TestCustomHostLookupsAreCachedUntilTheTTL(t *testing.T) {
	const host = "status.example.com"
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	reads := 0
	sys := &hostSystem{domains: []string{host}, slug: "acme", afterRead: func() { reads++ }}
	m := New(Config{Store: hostStore{sys: sys}, Now: func() time.Time { return now }})
	for range 3 {
		if p, err := m.lookupCustomHost(ctx, host); err != nil || p.Slug != "acme" {
			t.Fatalf("lookup: %+v %v", p, err)
		}
		if _, err := m.lookupCustomHost(ctx, "other.example.com"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("unknown host: %v", err)
		}
	}
	if reads != 2 {
		t.Fatalf("store reads = %d, want 2", reads)
	}
	sys.domains = nil // changed by another replica
	now = now.Add(hostCacheTTL)
	if _, err := m.lookupCustomHost(ctx, host); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("a domain another replica removed still answers after the TTL: %v", err)
	}
}
