package store

import (
	"context"
	"time"
)

// Alert rules, incidents and uptime monitors (ARCHITECTURE "Alerts and uptime monitors").
// Panel-only types, like cron.go's.

// Retention of alert data.
const (
	UptimeCheckRetention   = 7 * 24 * time.Hour
	AlertIncidentRetention = 30 * 24 * time.Hour
)

// Incident states. IncidentAcknowledged is never stored in State: an acknowledged incident is
// still open (IncidentFiring) and its condition still holds. It is what views and the filter of
// AlertIncidents call an open incident whose acknowledgement is in effect (Acknowledged).
const (
	IncidentFiring       = "firing"
	IncidentAcknowledged = "acknowledged"
	IncidentResolved     = "resolved"
)

// AlertRule is one alert rule of an org. A rule with no scope applies to the whole org;
// ProjectID narrows it to a project, ServiceID (optionally with EnvironmentID) to a service.
// For a target, the most specific enabled-or-disabled rule of its kind decides. Builtin rules
// are the org-wide defaults: they can be edited and disabled, not deleted.
type AlertRule struct {
	ID            string
	OrgID         string
	Kind          string
	ProjectID     string
	ServiceID     string
	EnvironmentID string
	Enabled       bool
	Builtin       bool
	Threshold     float64
	WindowSeconds int
	MinRequests   int
	RepeatSeconds int // 0: no reminder while firing
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// AlertIncident is one firing period of a rule kind on a target ("svc:<service>:<env>",
// "node:<id>", "mon:<id>"). At most one incident per (kind, target) is firing.
type AlertIncident struct {
	ID            string
	OrgID         string
	RuleID        string
	Kind          string
	TargetKey     string
	TargetName    string
	ProjectID     string
	ServiceID     string
	EnvironmentID string
	NodeID        string
	MonitorID     string
	State         string
	StartedAt     time.Time
	ResolvedAt    time.Time
	NotifiedAt    time.Time
	Value         float64
	Threshold     float64
	Silenced      bool
	// Detail is what the incident keeps beyond its target and value (zero for most kinds).
	Detail AlertIncidentDetail
	// EvidenceAt is the newest thing the open incident was seen firing on, for kinds that count
	// separate events from a stored history (node_flapping: the newest counted drop). Zero for
	// the others.
	EvidenceAt time.Time
	// Ack is the last acknowledgement. It outlives its effect: a reopened or resolved incident
	// keeps it. Written by AcknowledgeAlertIncident; PutAlertIncident only sets ReopenedAt and Reopens.
	Ack AlertAck
}

// AlertAck is who took note of an incident and up to where. An acknowledged incident sends no
// reminder and is not counted as firing, but it is still open and resolves like any other.
type AlertAck struct {
	At time.Time // zero: never acknowledged
	By string    // user id, or "token:<id>" of a machine token
	// Name is By's name (or email) then: members leave and tokens are revoked, the record stays.
	Name string
	// EvidenceAt is the EvidenceAt the acknowledgement covers; anything newer reopens the
	// incident. Zero when the incident had none.
	EvidenceAt time.Time
	// ReopenedAt is when newer evidence ended the acknowledgement's effect (zero: it has not).
	ReopenedAt time.Time
	// Reopens counts how often that happened over the incident's life. It names the reopening to
	// paging services, which ignore a repeated notice of an alert someone took there.
	Reopens int
}

// Acknowledged reports whether the incident is open and its acknowledgement in effect.
func (i *AlertIncident) Acknowledged() bool {
	return i.State == IncidentFiring && i.Ack.InEffect()
}

// InEffect reports whether there is an acknowledgement that nothing newer has ended.
func (a AlertAck) InEffect() bool { return !a.At.IsZero() && a.ReopenedAt.IsZero() }

// NextAck is the acknowledgement AcknowledgeAlertIncident stores on i for the requested one.
func NextAck(i *AlertIncident, ack AlertAck) AlertAck {
	next := AlertAck{At: ack.At.UTC(), By: ack.By, Name: ack.Name, EvidenceAt: i.EvidenceAt, Reopens: i.Ack.Reopens}
	if !ack.EvidenceAt.IsZero() && (i.EvidenceAt.IsZero() || ack.EvidenceAt.Before(i.EvidenceAt)) {
		next.EvidenceAt = ack.EvidenceAt.UTC()
	}
	// At tells acknowledgements of one incident apart (PutAlertIncident), whatever the clock does.
	if !next.At.After(i.Ack.At) {
		next.At = i.Ack.At.Add(1)
	}
	return next
}

// ViewState is the state people see and AlertIncidentFilter filters on.
func (i *AlertIncident) ViewState() string {
	if i.Acknowledged() {
		return IncidentAcknowledged
	}
	return i.State
}

// AlertIncidentDetail is the part of an incident that only its notice used to carry, kept so it
// can still be read when the notice is gone. edge_no_backend: the ingress nodes whose outage
// the incident was open for (not those whose outage was the service's own, or had ended
// before), the hostname, why their backends were out (connect, timeout, status) and the 503
// pages they answered, in total and per node.
type AlertIncidentDetail struct {
	IngressNodes []AlertIncidentNode `json:"ingress_nodes,omitempty"`
	Host         string              `json:"host,omitempty"`
	Reason       string              `json:"reason,omitempty"`
	Responses    int64               `json:"responses,omitempty"`
}

// AlertIncidentNode names a node in an incident's detail. The name is the one it had then;
// Responses are the 503 pages it answered (edge_no_backend).
type AlertIncidentNode struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Responses int64  `json:"responses,omitempty"`
}

// Empty reports whether there is nothing to store.
func (d AlertIncidentDetail) Empty() bool {
	return len(d.IngressNodes) == 0 && d.Host == "" && d.Reason == "" && d.Responses == 0
}

// AlertSilence suppresses outbound notifications for matching alert incidents while rules
// continue evaluating and recording incidents. Empty scope fields match any incident in the org.
type AlertSilence struct {
	ID        string    `json:"id"`
	OrgID     string    `json:"org_id"`
	RuleID    string    `json:"rule_id,omitempty"`
	ProjectID string    `json:"project_id,omitempty"`
	ServiceID string    `json:"service_id,omitempty"`
	Kind      string    `json:"kind,omitempty"`
	Reason    string    `json:"reason"`
	StartsAt  time.Time `json:"starts_at"`
	EndsAt    time.Time `json:"ends_at"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// AlertIncidentFilter narrows AlertIncidents. State is a view state (AlertIncident.ViewState):
// IncidentFiring leaves acknowledged incidents out. Limit <= 0 means 50; Before and BeforeID
// (exclusive, on (StartedAt, ID)) page back: one evaluation round opens many incidents at
// the same instant, so the time alone would skip some.
type AlertIncidentFilter struct {
	State    string
	Limit    int
	Before   time.Time
	BeforeID string
}

// UptimeMonitor is an HTTP(S) probe the panel runs. ServiceID/EnvironmentID optionally link it
// to the service whose domain it checks. Last*, Status and ConsecutiveFailures are written by
// the prober only (RecordUptimeCheck), never by configuration updates.
type UptimeMonitor struct {
	ID                  string
	OrgID               string
	Name                string
	URL                 string
	Method              string
	IntervalSeconds     int
	TimeoutSeconds      int
	StatusMin           int
	StatusMax           int
	Keyword             string
	FailuresBeforeAlert int
	Enabled             bool
	ServiceID           string
	EnvironmentID       string
	Status              string // "" (not checked yet), "up" or "down"
	ConsecutiveFailures int
	LastCheckedAt       time.Time
	LastStatusCode      int
	LastLatencyMS       int
	LastError           string // error class of the last failed check
	CreatedBy           string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// UptimeCheck is one probe result. ErrorClass is empty on success.
type UptimeCheck struct {
	At         time.Time
	OK         bool
	StatusCode int
	LatencyMS  int
	ErrorClass string
}

// UptimeBucket aggregates the checks of one time bucket.
type UptimeBucket struct {
	At           time.Time
	Total        int
	OK           int
	AvgLatencyMS int // successful checks only; 0 when none
}

// AlertStore is the org-scoped part.
type AlertStore interface {
	AlertRules(ctx context.Context) ([]AlertRule, error)
	AlertRule(ctx context.Context, id string) (*AlertRule, error)
	// CreateAlertRule checks that the scope's project, service and environment belong to the
	// org (core.ErrNotFound otherwise); a second rule with the same kind and scope is
	// core.ErrConflict.
	CreateAlertRule(ctx context.Context, r *AlertRule) error
	// UpdateAlertRule writes enabled, threshold, window, min requests and repeat only.
	UpdateAlertRule(ctx context.Context, r *AlertRule) error
	DeleteAlertRule(ctx context.Context, id string) error
	// EnsureAlertRules inserts the rules whose (kind, scope) has no rule yet, so defaults
	// appear for new and existing orgs without overwriting edits.
	EnsureAlertRules(ctx context.Context, rules []AlertRule) error
	OpenAlertIncidents(ctx context.Context) ([]AlertIncident, error)
	// AlertIncidents lists newest first.
	AlertIncidents(ctx context.Context, f AlertIncidentFilter) ([]AlertIncident, error)
	AlertIncident(ctx context.Context, id string) (*AlertIncident, error)
	// PutAlertIncident inserts or replaces by ID. A second firing incident of the same
	// (kind, target) is core.ErrConflict. The evaluator writes incidents it read a moment ago,
	// so a stored incident's acknowledgement is never overwritten: only Ack.ReopenedAt and
	// Ack.Reopens are written, and only when i carries the acknowledgement that is stored. i.Ack is set to what
	// is stored after the write.
	PutAlertIncident(ctx context.Context, i *AlertIncident) error
	// AcknowledgeAlertIncident records ack (At, By, Name) on an open incident and returns it.
	// The acknowledgement covers the evidence stored with the incident, or only up to
	// ack.EvidenceAt when that is older (what the caller had seen). changed is false when an
	// acknowledgement is already in effect: the first one stays, also when the incident has ended
	// since. Any other incident that has ended is core.ErrConflict.
	AcknowledgeAlertIncident(ctx context.Context, id string, ack AlertAck) (i *AlertIncident, changed bool, err error)

	AlertSilences(ctx context.Context) ([]AlertSilence, error)
	AlertSilence(ctx context.Context, id string) (*AlertSilence, error)
	CreateAlertSilence(ctx context.Context, s *AlertSilence) error
	UpdateAlertSilence(ctx context.Context, s *AlertSilence) error
	DeleteAlertSilence(ctx context.Context, id string) error

	UptimeMonitors(ctx context.Context) ([]UptimeMonitor, error)
	UptimeMonitor(ctx context.Context, id string) (*UptimeMonitor, error)
	// CreateUptimeMonitor checks a linked service and environment like CreateAlertRule; the
	// same URL twice in one org is core.ErrConflict.
	CreateUptimeMonitor(ctx context.Context, m *UptimeMonitor) error
	// UpdateUptimeMonitor writes the configuration fields only.
	UpdateUptimeMonitor(ctx context.Context, m *UptimeMonitor) error
	DeleteUptimeMonitor(ctx context.Context, id string) error
	// RecordUptimeCheck stores c and the monitor's resulting state in one transaction.
	RecordUptimeCheck(ctx context.Context, monitorID string, c UptimeCheck) error
	// UptimeBuckets aggregates the monitor's checks at or after since into buckets of the
	// given size, oldest first; empty buckets are omitted.
	UptimeBuckets(ctx context.Context, monitorID string, since time.Time, bucket time.Duration) ([]UptimeBucket, error)
	// UptimeChecks returns the monitor's newest checks, newest first.
	UptimeChecks(ctx context.Context, monitorID string, limit int) ([]UptimeCheck, error)
}

// AlertSystemStore is the cross-org part (the prober and retention).
type AlertSystemStore interface {
	// EnabledUptimeMonitors lists every org's enabled monitors; callers write results back
	// through Org(m.OrgID).
	EnabledUptimeMonitors(ctx context.Context) ([]UptimeMonitor, error)
	// PruneAlertData deletes checks older than checksBefore and resolved incidents that
	// ended before incidentsBefore.
	PruneAlertData(ctx context.Context, checksBefore, incidentsBefore time.Time) error
}
