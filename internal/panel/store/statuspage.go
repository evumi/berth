package store

import (
	"context"
	"time"
)

// UptimeDailyRollupRetentionDays is how many UTC days of per-monitor daily rollups are kept.
const UptimeDailyRollupRetentionDays = 90

// UptimeDailyRollup is one UTC day's aggregated probe stats for a monitor.
type UptimeDailyRollup struct {
	OrgID        string
	MonitorID    string
	DayUTC       string // YYYY-MM-DD
	Total        int
	OK           int
	Degraded     int
	AvgLatencyMS int
}

// StatusPage is one public status page belonging to an org.
type StatusPage struct {
	ID            string
	OrgID         string
	Slug          string
	Title         string
	Description   string
	CustomDomain  string
	Enabled       bool
	ShowUptimePct bool
	ShowLatency   bool
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// StatusPageItem maps one uptime monitor onto a public status page with a public-safe name.
type StatusPageItem struct {
	ID          string
	OrgID       string
	PageID      string
	GroupName   string
	DisplayName string
	MonitorID   string
	SortOrder   int
}

// StatusIncident is a public incident posted to a status page.
type StatusIncident struct {
	ID              string
	OrgID           string
	PageID          string
	Title           string
	Status          string // investigating | identified | monitoring | resolved
	Impact          string // none | minor | major | critical
	AffectedItemIDs []string
	CreatedBy       string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ResolvedAt      time.Time
}

// StatusIncidentUpdate is one timeline update on a public status incident.
type StatusIncidentUpdate struct {
	ID         string
	OrgID      string
	IncidentID string
	Status     string
	Message    string
	CreatedBy  string
	CreatedAt  time.Time
}

// StatusPageStore is the org-scoped store contract for status pages and daily rollups (embedded in OrgStore).
type StatusPageStore interface {
	UptimeDailyRollups(ctx context.Context, monitorID, sinceDayUTC string) ([]UptimeDailyRollup, error)

	StatusPages(ctx context.Context) ([]StatusPage, error)
	StatusPage(ctx context.Context, id string) (*StatusPage, error)
	CreateStatusPage(ctx context.Context, p *StatusPage, max int) error
	UpdateStatusPage(ctx context.Context, p *StatusPage) error
	DeleteStatusPage(ctx context.Context, id string) error

	StatusPageItems(ctx context.Context, pageID string) ([]StatusPageItem, error)
	ReplaceStatusPageItems(ctx context.Context, pageID string, items []StatusPageItem) error

	StatusIncidents(ctx context.Context, pageID string, limit int) ([]StatusIncident, error)
	StatusIncident(ctx context.Context, id string) (*StatusIncident, error)
	CreateStatusIncident(ctx context.Context, inc *StatusIncident, initial *StatusIncidentUpdate) error
	UpdateStatusIncident(ctx context.Context, inc *StatusIncident) error
	DeleteStatusIncident(ctx context.Context, id string) error

	StatusIncidentUpdates(ctx context.Context, incidentID string) ([]StatusIncidentUpdate, error)
	AddStatusIncidentUpdate(ctx context.Context, u *StatusIncidentUpdate, newStatus string, resolvedAt time.Time) error
}

// StatusPageDomainOwner pairs an enabled status page's custom domain with its owning org.
type StatusPageDomainOwner struct {
	OrgID        string
	CustomDomain string
}

// StatusPageSystemStore is the unscoped lookup contract needed by public endpoints, routing, and certs.
type StatusPageSystemStore interface {
	StatusPageBySlug(ctx context.Context, slug string) (*StatusPage, error)
	StatusPageByCustomDomain(ctx context.Context, domain string) (*StatusPage, error)
	// StatusPageCustomDomainExists reports whether any status page (enabled or disabled) reserves domain.
	StatusPageCustomDomainExists(ctx context.Context, domain string) (bool, error)
	StatusPageCustomDomains(ctx context.Context) ([]string, error)
	StatusPageCustomDomainOwners(ctx context.Context) ([]StatusPageDomainOwner, error)
}
