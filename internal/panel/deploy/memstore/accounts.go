package memstore

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

type passwordReset struct {
	hash    []byte
	expires time.Time
}

func (y *system) ListUsers(_ context.Context, search string, limit, offset int) ([]core.User, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []core.User{}
	for _, u := range s.users {
		if strings.Contains(strings.ToLower(u.Email), strings.ToLower(search)) || strings.Contains(strings.ToLower(u.Name), strings.ToLower(search)) {
			out = append(out, *u)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	if offset >= len(out) {
		return []core.User{}, nil
	}
	out = out[offset:]
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (y *system) PutPasswordReset(_ context.Context, userID string, hash []byte, expires time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users[userID] == nil {
		return core.ErrNotFound
	}
	if s.passwordResets == nil {
		s.passwordResets = map[string]passwordReset{}
	}
	s.passwordResets[userID] = passwordReset{append([]byte(nil), hash...), expires}
	return nil
}
func (y *system) ResetPassword(_ context.Context, hash []byte, password string, at time.Time) (string, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.passwordResets {
		if bytes.Equal(r.hash, hash) && r.expires.After(at) {
			s.users[id].PasswordHash = password
			delete(s.passwordResets, id)
			for h, sess := range s.sessions {
				if sess.userID == id {
					delete(s.sessions, h)
				}
			}
			for cid, ci := range s.chatIdentities {
				if ci.UserID == id {
					delete(s.chatIdentities, cid)
				}
			}
			for pid, cp := range s.chatPairings {
				if cp.UserID == id {
					delete(s.chatPairings, pid)
				}
			}
			return id, nil
		}
	}
	return "", core.ErrNotFound
}
func cloneInvitation(i *core.Invitation) *core.Invitation {
	v := *i
	v.TokenHash = append([]byte(nil), i.TokenHash...)
	v.Role = core.NormalizeRole(v.Role)
	v.AccessScope = core.NormalizeAccessScope(v.AccessScope)
	if len(i.ProjectGrants) > 0 {
		v.ProjectGrants = append([]core.ProjectGrant(nil), i.ProjectGrants...)
	}
	return &v
}
func (o *orgStore) CreateInvitation(_ context.Context, i *core.Invitation) error {
	defer o.lock()()
	if o.s.orgs[o.org] == nil {
		return core.ErrNotFound
	}
	for _, v := range o.s.invitations {
		if v.ID == i.ID || (v.OrgID == o.org && v.Email == i.Email && v.Status == "pending") {
			return core.ErrConflict
		}
	}
	if o.s.invitations == nil {
		o.s.invitations = map[string]*core.Invitation{}
	}
	i.OrgID = o.org
	i.Role = core.NormalizeRole(i.Role)
	i.AccessScope = core.NormalizeAccessScope(i.AccessScope)
	i.Status = "pending"
	o.s.invitations[i.ID] = cloneInvitation(i)
	return nil
}
func (o *orgStore) Invitations(_ context.Context) ([]core.Invitation, error) {
	defer o.lock()()
	out := []core.Invitation{}
	for _, i := range o.s.invitations {
		if i.OrgID == o.org && i.Status == "pending" {
			out = append(out, *cloneInvitation(i))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}
func (o *orgStore) Invitation(_ context.Context, id string) (*core.Invitation, error) {
	defer o.lock()()
	i := o.s.invitations[id]
	if i == nil || i.OrgID != o.org {
		return nil, core.ErrNotFound
	}
	return cloneInvitation(i), nil
}
func (o *orgStore) InvitationByToken(_ context.Context, hash []byte, at time.Time) (*core.Invitation, error) {
	defer o.lock()()
	for _, i := range o.s.invitations {
		if i.OrgID == o.org && i.Status == "pending" && i.ExpiresAt.After(at) && bytes.Equal(i.TokenHash, hash) {
			return cloneInvitation(i), nil
		}
	}
	return nil, core.ErrNotFound
}
func (o *orgStore) RotateInvitation(_ context.Context, id string, hash []byte, expires time.Time) error {
	defer o.lock()()
	i := o.s.invitations[id]
	if i == nil || i.OrgID != o.org || i.Status != "pending" {
		return core.ErrNotFound
	}
	i.TokenHash = append([]byte(nil), hash...)
	i.ExpiresAt = expires
	return nil
}
func (o *orgStore) FinishInvitation(_ context.Context, id, status string) error {
	defer o.lock()()
	if status != "accepted" && status != "revoked" {
		return core.ErrInvalid
	}
	i := o.s.invitations[id]
	if i == nil || i.OrgID != o.org || i.Status != "pending" {
		return core.ErrNotFound
	}
	i.Status = status
	return nil
}
