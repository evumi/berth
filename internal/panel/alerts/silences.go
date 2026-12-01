package alerts

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/panel/store"
)

const (
	maxSilences       = 200
	maxSilenceReason  = 500
	maxSilenceSpan    = 90 * 24 * time.Hour
)

// SilenceInput creates or updates an alert silence.
type SilenceInput struct {
	RuleID    string     `json:"rule_id"`
	ProjectID string     `json:"project_id"`
	ServiceID string     `json:"service_id"`
	Kind      string     `json:"kind"`
	Reason    string     `json:"reason"`
	StartsAt  *time.Time `json:"starts_at"`
	EndsAt    *time.Time `json:"ends_at"`
}

// SilenceView is the API representation of an alert silence.
type SilenceView struct {
	store.AlertSilence
	Active bool `json:"active"`
}

func silenceActive(s store.AlertSilence, now time.Time) bool {
	return !now.Before(s.StartsAt) && now.Before(s.EndsAt)
}

// MatchesSilence reports whether s is active at now and suppresses incident inc.
func MatchesSilence(s store.AlertSilence, inc *store.AlertIncident, now time.Time) bool {
	if !silenceActive(s, now) {
		return false
	}
	if s.RuleID != "" && s.RuleID != inc.RuleID {
		return false
	}
	if s.ProjectID != "" && s.ProjectID != inc.ProjectID {
		return false
	}
	if s.ServiceID != "" && s.ServiceID != inc.ServiceID {
		return false
	}
	if s.Kind != "" && s.Kind != inc.Kind {
		return false
	}
	return true
}

func anySilenceMatches(silences []store.AlertSilence, inc *store.AlertIncident, now time.Time) bool {
	for _, s := range silences {
		if MatchesSilence(s, inc, now) {
			return true
		}
	}
	return false
}

// Silences lists all alert silences of an org with their active status at now.
func (m *Manager) Silences(ctx context.Context, orgID string) ([]SilenceView, error) {
	list, err := m.cfg.Store.Org(orgID).AlertSilences(ctx)
	if err != nil {
		return nil, err
	}
	now := m.now()
	out := make([]SilenceView, 0, len(list))
	for _, s := range list {
		out = append(out, SilenceView{AlertSilence: s, Active: silenceActive(s, now)})
	}
	return out, nil
}

// Silence returns one alert silence of an org.
func (m *Manager) Silence(ctx context.Context, orgID, id string) (*SilenceView, error) {
	s, err := m.cfg.Store.Org(orgID).AlertSilence(ctx, id)
	if err != nil {
		return nil, err
	}
	v := SilenceView{AlertSilence: *s, Active: silenceActive(*s, m.now())}
	return &v, nil
}

// CreateSilence validates and persists a new alert silence.
func (m *Manager) CreateSilence(ctx context.Context, orgID string, in SilenceInput, by string) (*SilenceView, error) {
	os := m.cfg.Store.Org(orgID)
	existing, err := os.AlertSilences(ctx)
	if err != nil {
		return nil, err
	}
	if len(existing) >= maxSilences {
		return nil, &InputError{"", "at most 200 alert silences per organization"}
	}
	if in.Kind != "" {
		if _, ok := specs[in.Kind]; !ok {
			return nil, &InputError{"kind", "unknown alert rule kind"}
		}
	}
	reason := strings.TrimSpace(in.Reason)
	if utf8.RuneCountInString(reason) > maxSilenceReason {
		return nil, &InputError{"reason", "reason must be at most 500 characters"}
	}
	now := m.now()
	startsAt := now
	if in.StartsAt != nil && !in.StartsAt.IsZero() {
		startsAt = in.StartsAt.UTC()
	}
	if in.EndsAt == nil || in.EndsAt.IsZero() {
		return nil, &InputError{"ends_at", "ends_at is required"}
	}
	endsAt := in.EndsAt.UTC()
	if !endsAt.After(startsAt) {
		return nil, &InputError{"ends_at", "ends_at must be after starts_at"}
	}
	if endsAt.Sub(startsAt) > maxSilenceSpan {
		return nil, &InputError{"ends_at", "silence duration cannot exceed 90 days"}
	}
	ruleID := strings.TrimSpace(in.RuleID)
	projectID := strings.TrimSpace(in.ProjectID)
	serviceID := strings.TrimSpace(in.ServiceID)
	kind := strings.TrimSpace(in.Kind)

	// Derive and persist canonical ProjectID from ServiceID / RuleID so org-scoped queries
	// and project-isolation checks see the true owning project in both SQLite and Postgres.
	if serviceID != "" {
		svc, err := os.Service(ctx, serviceID)
		if err != nil {
			return nil, err
		}
		if projectID != "" && projectID != svc.ProjectID {
			return nil, &InputError{"service_id", "service does not belong to project"}
		}
		projectID = svc.ProjectID
	}
	if ruleID != "" {
		rule, err := os.AlertRule(ctx, ruleID)
		if err != nil {
			return nil, err
		}
		ruleProj := rule.ProjectID
		if rule.ServiceID != "" {
			svc, err := os.Service(ctx, rule.ServiceID)
			if err != nil {
				return nil, err
			}
			ruleProj = svc.ProjectID
		}
		if ruleProj != "" {
			if projectID != "" && projectID != ruleProj {
				return nil, &InputError{"rule_id", "rule does not belong to project"}
			}
			projectID = ruleProj
		}
	}

	s := &store.AlertSilence{
		OrgID:     orgID,
		RuleID:    ruleID,
		ProjectID: projectID,
		ServiceID: serviceID,
		Kind:      kind,
		Reason:    reason,
		StartsAt:  startsAt,
		EndsAt:    endsAt,
		CreatedBy: by,
		CreatedAt: now,
	}
	if err := os.CreateAlertSilence(ctx, s); err != nil {
		return nil, err
	}
	v := SilenceView{AlertSilence: *s, Active: silenceActive(*s, now)}
	return &v, nil
}

// UpdateSilence updates a silence's reason or window.
func (m *Manager) UpdateSilence(ctx context.Context, orgID, id string, in SilenceInput) (*SilenceView, error) {
	os := m.cfg.Store.Org(orgID)
	cur, err := os.AlertSilence(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.Reason != "" {
		reason := strings.TrimSpace(in.Reason)
		if utf8.RuneCountInString(reason) > maxSilenceReason {
			return nil, &InputError{"reason", "reason must be at most 500 characters"}
		}
		cur.Reason = reason
	}
	if in.StartsAt != nil && !in.StartsAt.IsZero() {
		cur.StartsAt = in.StartsAt.UTC()
	}
	if in.EndsAt != nil && !in.EndsAt.IsZero() {
		cur.EndsAt = in.EndsAt.UTC()
	}
	if !cur.EndsAt.After(cur.StartsAt) {
		return nil, &InputError{"ends_at", "ends_at must be after starts_at"}
	}
	if cur.EndsAt.Sub(cur.StartsAt) > maxSilenceSpan {
		return nil, &InputError{"ends_at", "silence duration cannot exceed 90 days"}
	}
	if err := os.UpdateAlertSilence(ctx, cur); err != nil {
		return nil, err
	}
	v := SilenceView{AlertSilence: *cur, Active: silenceActive(*cur, m.now())}
	return &v, nil
}

// DeleteSilence deletes a silence.
func (m *Manager) DeleteSilence(ctx context.Context, orgID, id string) (*store.AlertSilence, error) {
	os := m.cfg.Store.Org(orgID)
	s, err := os.AlertSilence(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := os.DeleteAlertSilence(ctx, id); err != nil {
		return nil, err
	}
	return s, nil
}
