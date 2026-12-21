package alerts

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// InputError is a validation problem safe to show (API 422).
type InputError struct{ Field, Message string }

func (e *InputError) Error() string { return e.Message }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// ErrBuiltin: a default rule cannot be deleted (API 409).
var ErrBuiltin = fmt.Errorf("default rules cannot be deleted; disable them instead: %w", core.ErrConflict)

// maxRules bounds an org's rules (defaults plus overrides).
const maxRules = 200

// Rule is the API view of a rule.
type Rule struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	Event         string    `json:"event"`
	ProjectID     string    `json:"project_id"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	Enabled       bool      `json:"enabled"`
	Builtin       bool      `json:"builtin"`
	Threshold     float64   `json:"threshold"`
	WindowSeconds int       `json:"window_seconds"`
	MinRequests   int       `json:"min_requests"`
	RepeatSeconds int       `json:"repeat_seconds"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func ruleView(r store.AlertRule) Rule {
	return Rule{ID: r.ID, Kind: r.Kind, Event: Event(r.Kind), ProjectID: r.ProjectID, ServiceID: r.ServiceID, EnvironmentID: r.EnvironmentID,
		Enabled: r.Enabled, Builtin: r.Builtin, Threshold: r.Threshold, WindowSeconds: r.WindowSeconds, MinRequests: r.MinRequests,
		RepeatSeconds: r.RepeatSeconds, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

// RuleInput creates a scoped rule (all fields) or changes one (nil fields keep their value).
type RuleInput struct {
	Kind          string   `json:"kind"`
	ProjectID     string   `json:"project_id"`
	ServiceID     string   `json:"service_id"`
	EnvironmentID string   `json:"environment_id"`
	Enabled       *bool    `json:"enabled"`
	Threshold     *float64 `json:"threshold"`
	WindowSeconds *int     `json:"window_seconds"`
	MinRequests   *int     `json:"min_requests"`
	RepeatSeconds *int     `json:"repeat_seconds"`
}

// Incident is the API view of an incident.
type Incident struct {
	ID            string     `json:"id"`
	RuleID        string     `json:"rule_id"`
	Kind          string     `json:"kind"`
	Event         string     `json:"event"`
	State         string     `json:"state"`
	TargetName    string     `json:"target_name"`
	ProjectID     string     `json:"project_id,omitempty"`
	ServiceID     string     `json:"service_id,omitempty"`
	EnvironmentID string     `json:"environment_id,omitempty"`
	NodeID        string     `json:"node_id,omitempty"`
	MonitorID     string     `json:"monitor_id,omitempty"`
	StartedAt     time.Time  `json:"started_at"`
	ResolvedAt    *time.Time `json:"resolved_at"`
	Value         float64    `json:"value"`
	Threshold     float64    `json:"threshold"`
	Silenced      bool       `json:"silenced"`
	// Detail: edge_no_backend only, the ingress nodes, hostname and reason. Absent otherwise.
	Detail *store.AlertIncidentDetail `json:"detail,omitempty"`
}

func incidentView(i store.AlertIncident) Incident {
	v := Incident{ID: i.ID, RuleID: i.RuleID, Kind: i.Kind, Event: Event(i.Kind), State: i.State, TargetName: i.TargetName,
		ProjectID: i.ProjectID, ServiceID: i.ServiceID, EnvironmentID: i.EnvironmentID, NodeID: i.NodeID, MonitorID: i.MonitorID,
		StartedAt: i.StartedAt, Value: i.Value, Threshold: i.Threshold, Silenced: i.Silenced}
	if !i.ResolvedAt.IsZero() {
		r := i.ResolvedAt
		v.ResolvedAt = &r
	}
	if !i.Detail.Empty() {
		d := i.Detail
		v.Detail = &d
	}
	return v
}

// ensure materializes the defaults so new and existing orgs see them; edits are kept.
func (m *Manager) ensure(ctx context.Context, orgID string) error {
	if _, done := m.ensured.Load(orgID); done {
		return nil
	}
	first, err := m.cfg.Store.System().FirstOrgID(ctx)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	if err := m.cfg.Store.Org(orgID).EnsureAlertRules(ctx, Defaults(first == orgID)); err != nil {
		return err
	}
	m.ensured.Store(orgID, struct{}{})
	return nil
}

// Rules lists the org's rules, defaults first per kind.
func (m *Manager) Rules(ctx context.Context, orgID string) ([]Rule, error) {
	if err := m.ensure(ctx, orgID); err != nil {
		return nil, err
	}
	rules, err := m.cfg.Store.Org(orgID).AlertRules(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Rule, 0, len(rules))
	for _, k := range Kinds { // display order
		for _, r := range rules {
			if r.Kind == k {
				out = append(out, ruleView(r))
			}
		}
	}
	return out, nil
}

// apply validates in onto r (the kind is already known and valid).
func apply(r *store.AlertRule, in RuleInput) error {
	s := specs[r.Kind]
	if in.Enabled != nil {
		r.Enabled = *in.Enabled
	}
	if in.Threshold != nil {
		if s.tMax == 0 {
			return &InputError{"threshold", "this kind of rule has no threshold"}
		}
		v := *in.Threshold
		if math.IsNaN(v) || v < s.tMin || v > s.tMax || (s.integer && v != math.Trunc(v)) {
			kind := "a number"
			if s.integer {
				kind = "a whole number"
			}
			return &InputError{"threshold", fmt.Sprintf("threshold must be %s from %g to %g", kind, s.tMin, s.tMax)}
		}
		r.Threshold = v
	}
	if in.WindowSeconds != nil {
		if s.wMax == 0 {
			return &InputError{"window_seconds", "this kind of rule has no window"}
		}
		v := *in.WindowSeconds
		if step := s.windowStep(); v < s.wMin || v > s.wMax || v%step != 0 {
			unit := "whole minutes"
			if step != 60 {
				unit = fmt.Sprintf("a multiple of %d seconds", step)
			}
			return &InputError{"window_seconds", fmt.Sprintf("window_seconds must be %s from %d to %d", unit, s.wMin, s.wMax)}
		}
		r.WindowSeconds = v
	}
	if in.MinRequests != nil {
		if s.minRequests == 0 {
			return &InputError{"min_requests", "this kind of rule has no minimum request count"}
		}
		if v := *in.MinRequests; v < 1 || v > 1_000_000 {
			return &InputError{"min_requests", "min_requests must be from 1 to 1000000"}
		}
		r.MinRequests = *in.MinRequests
	}
	if in.RepeatSeconds != nil {
		if v := *in.RepeatSeconds; v != 0 && (v < minRepeat || v > maxRepeat) {
			return &InputError{"repeat_seconds", fmt.Sprintf("repeat_seconds must be 0 (off) or from %d to %d", minRepeat, maxRepeat)}
		}
		r.RepeatSeconds = *in.RepeatSeconds
	}
	return nil
}

// CreateRule adds a scoped override. Unset parameters start from the org-wide rule of the
// kind, so an override only needs what differs.
func (m *Manager) CreateRule(ctx context.Context, orgID string, in RuleInput) (*Rule, error) {
	s, ok := specs[in.Kind]
	if !ok {
		return nil, &InputError{"kind", "unknown kind; kinds are " + strings.Join(Kinds, ", ")}
	}
	if !s.serviceScoped {
		return nil, &InputError{"kind", "this kind of rule applies to the whole organization only; edit the default rule"}
	}
	if in.ProjectID == "" && in.ServiceID == "" {
		return nil, &InputError{"service_id", "an override needs a project or a service; edit the default rule for the whole organization"}
	}
	if in.EnvironmentID != "" && in.ServiceID == "" {
		return nil, &InputError{"environment_id", "an environment narrows a service; set service_id too"}
	}
	if err := m.ensure(ctx, orgID); err != nil {
		return nil, err
	}
	os := m.cfg.Store.Org(orgID)
	rules, err := os.AlertRules(ctx)
	if err != nil {
		return nil, err
	}
	if len(rules) >= maxRules {
		return nil, &InputError{"kind", fmt.Sprintf("an organization has at most %d alert rules", maxRules)}
	}
	r := store.AlertRule{Kind: in.Kind, ProjectID: in.ProjectID, ServiceID: in.ServiceID, EnvironmentID: in.EnvironmentID, Enabled: true,
		Threshold: s.tDefault, WindowSeconds: s.wDefault, MinRequests: s.minRequests}
	for _, base := range rules {
		if base.Kind == in.Kind && base.Builtin {
			r.Threshold, r.WindowSeconds, r.MinRequests, r.RepeatSeconds = base.Threshold, base.WindowSeconds, base.MinRequests, base.RepeatSeconds
		}
	}
	if err := apply(&r, in); err != nil {
		return nil, err
	}
	r.CreatedAt = m.now()
	if err := os.CreateAlertRule(ctx, &r); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, &InputError{"service_id", "a rule of this kind already exists for this scope; edit it instead"}
		}
		return nil, err
	}
	v := ruleView(r)
	return &v, nil
}

// UpdateRule changes a rule's parameters; its kind and scope never change.
func (m *Manager) UpdateRule(ctx context.Context, orgID, id string, in RuleInput) (*Rule, error) {
	os := m.cfg.Store.Org(orgID)
	r, err := os.AlertRule(ctx, id)
	if err != nil {
		return nil, err
	}
	if (in.Kind != "" && in.Kind != r.Kind) || (in.ProjectID != "" && in.ProjectID != r.ProjectID) ||
		(in.ServiceID != "" && in.ServiceID != r.ServiceID) || (in.EnvironmentID != "" && in.EnvironmentID != r.EnvironmentID) {
		return nil, &InputError{"kind", "a rule's kind and scope cannot change; add a new rule"}
	}
	if err := apply(r, in); err != nil {
		return nil, err
	}
	r.UpdatedAt = m.now()
	if err := os.UpdateAlertRule(ctx, r); err != nil {
		return nil, err
	}
	v := ruleView(*r)
	return &v, nil
}

// DeleteRule removes an override. Default rules are disabled, not deleted.
func (m *Manager) DeleteRule(ctx context.Context, orgID, id string) (*Rule, error) {
	os := m.cfg.Store.Org(orgID)
	r, err := os.AlertRule(ctx, id)
	if err != nil {
		return nil, err
	}
	if r.Builtin {
		return nil, ErrBuiltin
	}
	if err := os.DeleteAlertRule(ctx, id); err != nil {
		return nil, err
	}
	v := ruleView(*r)
	return &v, nil
}

// Incidents lists the org's incidents, newest first. state is "", "firing" or "resolved".
func (m *Manager) Incidents(ctx context.Context, orgID, state string, limit int, before time.Time, beforeID string) ([]Incident, error) {
	if state != "" && state != store.IncidentFiring && state != store.IncidentResolved {
		return nil, &InputError{"state", "state must be firing or resolved"}
	}
	os := m.cfg.Store.Org(orgID)
	list, err := os.AlertIncidents(ctx, store.AlertIncidentFilter{State: state, Limit: limit, Before: before, BeforeID: beforeID})
	if err != nil {
		return nil, err
	}
	silences, _ := os.AlertSilences(ctx)
	now := m.now()
	out := make([]Incident, 0, len(list))
	for i := range list {
		v := incidentView(list[i])
		if list[i].State == store.IncidentFiring && anySilenceMatches(silences, &list[i], now) {
			v.Silenced = true
		}
		out = append(out, v)
	}
	return out, nil
}

// Kinds lists the rule kinds of the org with their parameter bounds.
func (m *Manager) Kinds(ctx context.Context, orgID string) ([]KindInfo, error) {
	first, err := m.cfg.Store.System().FirstOrgID(ctx)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	return KindInfos(first == orgID), nil
}
