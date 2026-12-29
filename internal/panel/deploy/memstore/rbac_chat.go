package memstore

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// ---------- project memberships ----------

func (o *orgStore) ProjectMembers(ctx context.Context, projectID string) ([]core.ProjectMembership, []core.User, error) {
	defer o.lock()()
	if p, ok := o.s.projects[projectID]; !ok || p.OrgID != o.org {
		return nil, nil, notFound("project", projectID)
	}
	var ms []core.ProjectMembership
	for k, pm := range o.s.projectMembers {
		if k[0] == o.org && k[1] == projectID {
			if _, ok := o.s.members[o.org][k[2]]; !ok {
				continue
			}
			pm.Role = core.NormalizeRole(pm.Role)
			ms = append(ms, pm)
		}
	}
	sort.Slice(ms, func(i, j int) bool {
		if !ms[i].CreatedAt.Equal(ms[j].CreatedAt) {
			return ms[i].CreatedAt.Before(ms[j].CreatedAt)
		}
		return ms[i].UserID < ms[j].UserID
	})
	us := make([]core.User, 0, len(ms))
	for _, pm := range ms {
		if u, ok := o.s.users[pm.UserID]; ok {
			us = append(us, *u)
		}
	}
	return ms, us, nil
}

func (o *orgStore) AllProjectMemberships(ctx context.Context) ([]core.ProjectMembership, error) {
	defer o.lock()()
	out := []core.ProjectMembership{}
	for k, pm := range o.s.projectMembers {
		if k[0] == o.org {
			if p, ok := o.s.projects[k[1]]; !ok || p.OrgID != o.org {
				continue
			}
			pm.Role = core.NormalizeRole(pm.Role)
			out = append(out, pm)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].ProjectID != out[j].ProjectID {
			return out[i].ProjectID < out[j].ProjectID
		}
		return out[i].UserID < out[j].UserID
	})
	return out, nil
}

func (o *orgStore) UserProjectMemberships(ctx context.Context, userID string) ([]core.ProjectMembership, error) {
	defer o.lock()()
	out := []core.ProjectMembership{}
	for k, pm := range o.s.projectMembers {
		if k[0] == o.org && k[2] == userID {
			if p, ok := o.s.projects[k[1]]; !ok || p.OrgID != o.org {
				continue
			}
			pm.Role = core.NormalizeRole(pm.Role)
			out = append(out, pm)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ProjectID < out[j].ProjectID })
	return out, nil
}

func (o *orgStore) ProjectMembership(ctx context.Context, projectID, userID string) (*core.ProjectMembership, error) {
	defer o.lock()()
	if p, ok := o.s.projects[projectID]; !ok || p.OrgID != o.org {
		return nil, notFound("project", projectID)
	}
	pm, ok := o.s.projectMembers[[3]string{o.org, projectID, userID}]
	if !ok {
		return nil, notFound("project member", userID)
	}
	pm.Role = core.NormalizeRole(pm.Role)
	return &pm, nil
}

func (o *orgStore) PutProjectMembership(ctx context.Context, pm *core.ProjectMembership) error {
	defer o.lock()()
	role := core.NormalizeRole(pm.Role)
	if !core.ValidProjectRole(role) {
		return fmt.Errorf("project role %q: %w", pm.Role, core.ErrInvalid)
	}
	if p, ok := o.s.projects[pm.ProjectID]; !ok || p.OrgID != o.org {
		return notFound("project", pm.ProjectID)
	}
	if _, ok := o.s.members[o.org][pm.UserID]; !ok {
		return notFound("member", pm.UserID)
	}
	if o.s.projectMembers == nil {
		o.s.projectMembers = map[[3]string]core.ProjectMembership{}
	}
	now := time.Now().UTC()
	k := [3]string{o.org, pm.ProjectID, pm.UserID}
	c := *pm
	c.OrgID, c.Role = o.org, role
	if existing, ok := o.s.projectMembers[k]; ok {
		c.CreatedAt = existing.CreatedAt
		if c.CreatedBy == "" {
			c.CreatedBy = existing.CreatedBy
		}
	} else if c.CreatedAt.IsZero() {
		c.CreatedAt = now
	}
	if c.UpdatedAt.IsZero() {
		c.UpdatedAt = now
	}
	o.s.projectMembers[k] = c
	*pm = c
	return nil
}

func (o *orgStore) DeleteProjectMembership(ctx context.Context, projectID, userID string) error {
	defer o.lock()()
	k := [3]string{o.org, projectID, userID}
	if _, ok := o.s.projectMembers[k]; !ok {
		return notFound("project member", userID)
	}
	delete(o.s.projectMembers, k)
	return nil
}

// ---------- alert silences ----------

func (o *orgStore) AlertSilences(ctx context.Context) ([]store.AlertSilence, error) {
	defer o.lock()()
	out := []store.AlertSilence{}
	for _, s := range o.alertTables().silences {
		if s.OrgID != o.org {
			continue
		}
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].EndsAt.Equal(out[j].EndsAt) {
			return out[i].EndsAt.After(out[j].EndsAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (o *orgStore) AlertSilence(ctx context.Context, id string) (*store.AlertSilence, error) {
	defer o.lock()()
	if s, ok := o.alertTables().silences[id]; ok && s.OrgID == o.org {
		return cp(s), nil
	}
	return nil, notFound("alert silence", id)
}

func (o *orgStore) CreateAlertSilence(ctx context.Context, s *store.AlertSilence) error {
	defer o.lock()()
	if s.EndsAt.IsZero() || (!s.StartsAt.IsZero() && !s.EndsAt.After(s.StartsAt)) {
		return fmt.Errorf("alert silence window: %w", core.ErrInvalid)
	}
	if s.RuleID != "" {
		if r, ok := o.alertTables().rules[s.RuleID]; !ok || r.OrgID != o.org {
			return notFound("alert rule", s.RuleID)
		}
	}
	if err := o.alertScope(s.ProjectID, s.ServiceID, ""); err != nil {
		return err
	}
	if s.ServiceID != "" && s.ProjectID == "" {
		s.ProjectID = o.s.services[s.ServiceID].ProjectID
	}
	now := time.Now().UTC()
	if s.ID == "" {
		s.ID = ids.New("sil")
	}
	if s.CreatedAt.IsZero() {
		s.CreatedAt = now
	}
	if s.StartsAt.IsZero() {
		s.StartsAt = now
	}
	s.OrgID = o.org
	o.alertTables().silences[s.ID] = cp(s)
	return nil
}

func (o *orgStore) UpdateAlertSilence(ctx context.Context, s *store.AlertSilence) error {
	defer o.lock()()
	cur, ok := o.alertTables().silences[s.ID]
	if !ok || cur.OrgID != o.org {
		return notFound("alert silence", s.ID)
	}
	if s.EndsAt.IsZero() || (!s.StartsAt.IsZero() && !s.EndsAt.After(s.StartsAt)) {
		return fmt.Errorf("alert silence window: %w", core.ErrInvalid)
	}
	if !s.StartsAt.IsZero() {
		cur.StartsAt = s.StartsAt
	}
	cur.EndsAt = s.EndsAt
	cur.Reason = s.Reason
	return nil
}

func (o *orgStore) DeleteAlertSilence(ctx context.Context, id string) error {
	defer o.lock()()
	if cur, ok := o.alertTables().silences[id]; !ok || cur.OrgID != o.org {
		return notFound("alert silence", id)
	}
	delete(o.alertTables().silences, id)
	return nil
}

// ---------- chat identities (system-scoped) ----------

func (y *system) ChatIdentitiesForUser(ctx context.Context, userID string) ([]store.ChatIdentity, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []store.ChatIdentity{}
	for _, ci := range s.chatIdentities {
		if ci.UserID == userID {
			out = append(out, *ci)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (y *system) ChatIdentityByExternal(ctx context.Context, provider, workspaceID, externalUserID string) (*store.ChatIdentity, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ci := range s.chatIdentities {
		if ci.Provider == provider && ci.WorkspaceID == workspaceID && ci.ExternalUserID == externalUserID {
			return cp(ci), nil
		}
	}
	return nil, notFound("chat identity", externalUserID)
}

func (y *system) PutChatIdentity(ctx context.Context, ci *store.ChatIdentity) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ci.UserID == "" || ci.Provider == "" || ci.ExternalUserID == "" {
		return fmt.Errorf("chat identity: %w", core.ErrInvalid)
	}
	if s.users[ci.UserID] == nil {
		return notFound("user", ci.UserID)
	}
	if s.chatIdentities == nil {
		s.chatIdentities = map[string]*store.ChatIdentity{}
	}
	for id, x := range s.chatIdentities {
		if x.Provider == ci.Provider && x.WorkspaceID == ci.WorkspaceID && x.ExternalUserID == ci.ExternalUserID {
			if x.UserID != ci.UserID {
				return fmt.Errorf("chat identity already linked to another user: %w", core.ErrConflict)
			}
			ci.ID = id
			x.DisplayName = ci.DisplayName
			return nil
		}
	}
	if ci.ID == "" {
		ci.ID = ids.New("cid")
	}
	if ci.CreatedAt.IsZero() {
		ci.CreatedAt = time.Now().UTC()
	}
	s.chatIdentities[ci.ID] = cp(ci)
	return nil
}

func (y *system) DeleteChatIdentity(ctx context.Context, userID, id string) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	ci, ok := s.chatIdentities[id]
	if !ok || ci.UserID != userID {
		return notFound("chat identity", id)
	}
	delete(s.chatIdentities, id)
	return nil
}

func (y *system) CreateChatIdentityPairing(ctx context.Context, p *store.ChatIdentityPairing) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.UserID == "" || p.Provider == "" || len(p.CodeHash) == 0 || p.ExpiresAt.IsZero() {
		return fmt.Errorf("chat pairing: %w", core.ErrInvalid)
	}
	if s.users[p.UserID] == nil {
		return notFound("user", p.UserID)
	}
	if s.chatPairings == nil {
		s.chatPairings = map[string]*store.ChatIdentityPairing{}
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	c := *p
	c.CodeHash = append([]byte(nil), p.CodeHash...)
	s.chatPairings[string(p.CodeHash)] = &c
	return nil
}

func (y *system) ConsumeChatIdentityPairing(ctx context.Context, codeHash []byte, provider string, now time.Time) (*store.ChatIdentityPairing, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	for key, p := range s.chatPairings {
		if p.Provider == provider && bytes.Equal(p.CodeHash, codeHash) && p.ExpiresAt.After(now) {
			delete(s.chatPairings, key)
			c := *p
			c.CodeHash = append([]byte(nil), p.CodeHash...)
			return &c, nil
		}
	}
	return nil, notFound("chat pairing", provider)
}
