package otel

import (
	"context"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/store"
)

// ProjectErrors lists grouped error issues across services in one project of orgID.
func (m *Manager) ProjectErrors(ctx context.Context, orgID, projectID, envID string, f ErrorFilter) (*core.OTelErrorIssueList, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := os.Project(ctx, projectID); err != nil {
		return nil, err
	}
	if envID != "" {
		env, err := resolveProjectEnv(ctx, os, projectID, envID)
		if err != nil {
			return nil, err
		}
		f.EnvironmentID = env.ID
	}
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	svcNames := make(map[string]string, len(svcs))
	var ids []string
	for i := range svcs {
		s := &svcs[i]
		if !s.Deleting && s.Platform == "" {
			svcNames[s.ID] = effectiveServiceName(s)
			ids = append(ids, s.ID)
		}
	}
	if f.ServiceID != "" {
		if _, ok := svcNames[f.ServiceID]; !ok {
			return nil, core.ErrNotFound
		}
	} else {
		if len(ids) == 0 {
			return &core.OTelErrorIssueList{Items: []core.OTelErrorIssue{}}, nil
		}
		f.ProjectID = projectID
		f.ProjectServiceIDs = ids
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return &core.OTelErrorIssueList{Items: []core.OTelErrorIssue{}}, nil
	}
	res, err := m.cfg.Telemetry.QueryErrors(ctx, orgID, org.Slug, f)
	if err != nil {
		return nil, err
	}
	m.enrichErrorIssues(ctx, os, svcNames, res.Items)
	return res, nil
}

// ServiceErrors lists grouped error issues for one org-scoped service/environment.
func (m *Manager) ServiceErrors(ctx context.Context, orgID, serviceID, envID string, f ErrorFilter) (*core.OTelErrorIssueList, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	env, err := resolveProjectEnv(ctx, os, svc.ProjectID, envID)
	if err != nil {
		return nil, err
	}
	f.ServiceID = svc.ID
	f.EnvironmentID = env.ID
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return &core.OTelErrorIssueList{Items: []core.OTelErrorIssue{}}, nil
	}
	res, err := m.cfg.Telemetry.QueryErrors(ctx, orgID, org.Slug, f)
	if err != nil {
		return nil, err
	}
	m.enrichErrorIssues(ctx, os, map[string]string{svc.ID: effectiveServiceName(svc)}, res.Items)
	return res, nil
}

// ErrorDetail returns full details (stacktrace, sample attributes, 14d buckets) for one
// error issue in orgID after verifying its owning service belongs to orgID.
func (m *Manager) ErrorDetail(ctx context.Context, orgID, issueID string) (*core.OTelErrorIssueDetail, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return nil, core.ErrNotFound
	}
	det, err := m.cfg.Telemetry.GetErrorIssue(ctx, orgID, org.Slug, issueID)
	if err != nil {
		return nil, err
	}
	svc, err := m.verifyIssueScope(ctx, os, det)
	if err != nil {
		return nil, err
	}
	det.ServiceName = effectiveServiceName(svc)
	if det.ProjectID == "" {
		det.ProjectID = svc.ProjectID
	}
	m.enrichSingleAssignee(ctx, os, &det.OTelErrorIssue)
	return det, nil
}

// UpdateError changes status and/or assignee of an error issue in orgID.
// Assigning validates that the target user is a current member of orgID.
// Marking resolved records the service environment's current live deployment ID.
func (m *Manager) UpdateError(ctx context.Context, orgID, issueID string, in ErrorUpdateInput) (*core.OTelErrorIssueDetail, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return nil, err
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return nil, core.ErrNotFound
	}

	cur, err := m.cfg.Telemetry.GetErrorIssue(ctx, orgID, org.Slug, issueID)
	if err != nil {
		return nil, err
	}
	svc, err := m.verifyIssueScope(ctx, os, cur)
	if err != nil {
		return nil, err
	}

	if in.Status == nil && in.AssignedTo == nil {
		return nil, &InputError{Field: "status", Message: "status or assigned_to is required"}
	}
	var statusVal *string
	if in.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*in.Status))
		switch st {
		case core.ErrorStatusOpen, core.ErrorStatusResolved, core.ErrorStatusIgnored:
			statusVal = &st
		default:
			return nil, &InputError{Field: "status", Message: "status must be open, resolved, or ignored"}
		}
	}

	var assignedVal *string
	if in.AssignedTo != nil {
		uid := strings.TrimSpace(*in.AssignedTo)
		if uid != "" {
			ok, merr := m.isOrgMember(ctx, os, uid)
			if merr != nil {
				return nil, merr
			}
			if !ok {
				return nil, &InputError{Field: "assigned_to", Message: "assignee must be a member of this organization"}
			}
		}
		assignedVal = &uid
	}

	resolvedDepID := ""
	var resolvedDepAt int64
	if statusVal != nil && *statusVal == core.ErrorStatusResolved {
		if live, lerr := os.LiveDeployment(ctx, cur.ServiceID, cur.EnvironmentID); lerr == nil && live != nil {
			resolvedDepID = live.ID
			if !live.CreatedAt.IsZero() {
				resolvedDepAt = live.CreatedAt.UTC().UnixNano()
			}
		} else if cur.LastDeploymentID != "" {
			resolvedDepID = cur.LastDeploymentID
			if dep, derr := os.Deployment(ctx, cur.LastDeploymentID); derr == nil && dep != nil && !dep.CreatedAt.IsZero() {
				resolvedDepAt = dep.CreatedAt.UTC().UnixNano()
			}
		}
	}

	updated, err := m.cfg.Telemetry.UpdateErrorIssue(ctx, orgID, org.Slug, issueID, ErrorUpdate{
		Status:                 statusVal,
		AssignedTo:             assignedVal,
		ResolvedInDeploymentID: resolvedDepID,
		ResolvedInDeploymentAt: resolvedDepAt,
		Now:                    m.now(),
	})
	if err != nil {
		return nil, err
	}
	updated.ServiceName = effectiveServiceName(svc)
	if updated.ProjectID == "" {
		updated.ProjectID = svc.ProjectID
	}
	m.enrichSingleAssignee(ctx, os, &updated.OTelErrorIssue)
	return updated, nil
}

// DeleteError deletes an error issue in orgID after verifying org and service scope.
// Returns the owning service ID for audit metadata.
func (m *Manager) DeleteError(ctx context.Context, orgID, issueID string) (string, error) {
	os := m.cfg.Store.Org(orgID)
	org, err := os.Get(ctx)
	if err != nil {
		return "", err
	}
	if m.cfg.Telemetry == nil || !validOrgSlug(org.Slug) {
		return "", core.ErrNotFound
	}
	cur, err := m.cfg.Telemetry.GetErrorIssue(ctx, orgID, org.Slug, issueID)
	if err != nil {
		return "", err
	}
	if _, err := m.verifyIssueScope(ctx, os, cur); err != nil {
		return "", err
	}
	return m.cfg.Telemetry.DeleteErrorIssue(ctx, orgID, org.Slug, issueID)
}

// QueryAlertNewErrors returns newly opened or recently regressed error issues for
// internal/panel/alerts KindErrorNew evaluation.
func (m *Manager) QueryAlertNewErrors(ctx context.Context, orgID, serviceID, envID string, win time.Duration) ([]otelstore.RecentErrorIssue, bool) {
	if m.cfg.Telemetry == nil || m.cfg.Store == nil {
		return nil, false
	}
	org, err := m.cfg.Store.Org(orgID).Get(ctx)
	if err != nil || !validOrgSlug(org.Slug) {
		return nil, false
	}
	since := m.now().Add(-win)
	items, err := m.cfg.Telemetry.QueryRecentNewErrors(ctx, orgID, org.Slug, serviceID, envID, since)
	if err != nil {
		return nil, false
	}
	return items, true
}

// QueryAlertErrorIssues returns current status and metadata for tracked error issue IDs in
// orgID for internal/panel/alerts KindErrorNew open-incident lifecycle evaluation.
func (m *Manager) QueryAlertErrorIssues(ctx context.Context, orgID string, issueIDs []string) (map[string]otelstore.RecentErrorIssue, bool) {
	if m.cfg.Telemetry == nil || m.cfg.Store == nil {
		return nil, false
	}
	org, err := m.cfg.Store.Org(orgID).Get(ctx)
	if err != nil || !validOrgSlug(org.Slug) {
		return nil, false
	}
	items, err := m.cfg.Telemetry.QueryErrorIssuesByIDs(ctx, orgID, org.Slug, issueIDs)
	if err != nil {
		return nil, false
	}
	return items, true
}

// QueryAlertErrorSpike returns total exception occurrences over win plus top issue metadata
// for internal/panel/alerts KindErrorSpike evaluation.
func (m *Manager) QueryAlertErrorSpike(ctx context.Context, orgID, serviceID, envID string, win time.Duration) (otelstore.ErrorSpikeSummary, bool) {
	if m.cfg.Telemetry == nil || m.cfg.Store == nil {
		return otelstore.ErrorSpikeSummary{}, false
	}
	org, err := m.cfg.Store.Org(orgID).Get(ctx)
	if err != nil || !validOrgSlug(org.Slug) {
		return otelstore.ErrorSpikeSummary{}, false
	}
	now := m.now()
	sum, err := m.cfg.Telemetry.QueryErrorSpike(ctx, orgID, org.Slug, serviceID, envID, now.Add(-win), now)
	if err != nil {
		return otelstore.ErrorSpikeSummary{}, false
	}
	return sum, true
}

// verifyIssueScope enforces Rule 2: both the issue's owning service and project must belong
// to orgID; otherwise the issue is treated as not found.
func (m *Manager) verifyIssueScope(ctx context.Context, os store.OrgStore, det *core.OTelErrorIssueDetail) (*core.Service, error) {
	if det == nil || det.OrgID != os.OrgID() {
		return nil, core.ErrNotFound
	}
	svc, err := os.Service(ctx, det.ServiceID)
	if err != nil || svc == nil {
		return nil, core.ErrNotFound
	}
	if det.ProjectID != "" && svc.ProjectID != det.ProjectID {
		return nil, core.ErrNotFound
	}
	if _, err := os.Project(ctx, svc.ProjectID); err != nil {
		return nil, core.ErrNotFound
	}
	return svc, nil
}

func (m *Manager) isOrgMember(ctx context.Context, os store.OrgStore, userID string) (bool, error) {
	members, _, err := os.Members(ctx)
	if err != nil {
		return false, err
	}
	for _, mem := range members {
		if mem.UserID == userID {
			return true, nil
		}
	}
	return false, nil
}

func (m *Manager) enrichErrorIssues(ctx context.Context, os store.OrgStore, svcNames map[string]string, items []core.OTelErrorIssue) {
	if len(items) == 0 {
		return
	}
	needMembers := false
	for i := range items {
		if name := svcNames[items[i].ServiceID]; name != "" {
			items[i].ServiceName = name
		}
		if items[i].AssignedTo != "" {
			needMembers = true
		}
	}
	if !needMembers {
		return
	}
	byID := m.loadAssigneeMap(ctx, os)
	for i := range items {
		if items[i].AssignedTo != "" {
			if a, ok := byID[items[i].AssignedTo]; ok {
				cp := a
				items[i].Assignee = &cp
			}
		}
	}
}

func (m *Manager) enrichSingleAssignee(ctx context.Context, os store.OrgStore, item *core.OTelErrorIssue) {
	if item == nil || item.AssignedTo == "" {
		return
	}
	byID := m.loadAssigneeMap(ctx, os)
	if a, ok := byID[item.AssignedTo]; ok {
		cp := a
		item.Assignee = &cp
	}
}

func (m *Manager) loadAssigneeMap(ctx context.Context, os store.OrgStore) map[string]core.OTelErrorAssignee {
	_, users, err := os.Members(ctx)
	if err != nil || len(users) == 0 {
		return nil
	}
	out := make(map[string]core.OTelErrorAssignee, len(users))
	for _, u := range users {
		out[u.ID] = core.OTelErrorAssignee{ID: u.ID, Name: u.Name, Email: u.Email}
	}
	return out
}
