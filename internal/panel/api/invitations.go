package api

import (
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/mailtmpl"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/go-chi/chi/v5"
)

func (s *server) listInvitations(w http.ResponseWriter, r *http.Request) {
	invites, err := s.org(r).Invitations(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	for i := range invites {
		if !invites[i].ExpiresAt.After(s.now()) {
			invites[i].Status = "expired"
		}
	}
	writeJSON(w, 200, map[string]any{"items": invites, "email_enabled": s.d.Mail.Configured(r.Context())})
}
func (s *server) createInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAdmin(w, r) {
		return
	}
	var in struct {
		Email         string              `json:"email"`
		Role          core.Role           `json:"role"`
		AccessScope   core.AccessScope    `json:"access_scope"`
		ProjectGrants []core.ProjectGrant `json:"project_grants"`
		SendEmail     bool                `json:"send_email"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	email, err := validEmail("email", in.Email)
	var role core.Role
	var scope core.AccessScope
	var grants []core.ProjectGrant
	if err == nil {
		role, err = validRole(in.Role)
	}
	if err == nil {
		scope, grants, err = validScopeAndGrants(role, in.AccessScope, in.ProjectGrants)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	token, hash := auth.NewToken()
	invite := &core.Invitation{
		ID:            "inv_" + ids.Random(20),
		OrgID:         s.org(r).OrgID(),
		Email:         email,
		Role:          role,
		AccessScope:   scope,
		ProjectGrants: grants,
		TokenHash:     hash,
		Status:        "pending",
		CreatedAt:     s.now(),
		ExpiresAt:     s.now().Add(7 * 24 * time.Hour),
	}
	err = s.d.Store.Tx(r.Context(), func(st store.Store) error {
		os := st.Org(invite.OrgID)
		for _, g := range grants {
			if _, err := os.Project(r.Context(), g.ProjectID); err != nil {
				return err
			}
		}
		_, users, err := os.Members(r.Context())
		if err != nil {
			return err
		}
		for _, u := range users {
			if u.Email == email {
				return conflict("user is already a member")
			}
		}
		return os.CreateInvitation(r.Context(), invite)
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.invitationResult(w, r, invite, token, in.SendEmail, "invitation.create")
}
func (s *server) invitationResult(w http.ResponseWriter, r *http.Request, i *core.Invitation, token string, send bool, action string) {
	link := s.accountLink("/invite", url.Values{"org": {i.OrgID}, "token": {token}})
	delivery := s.deliverAccountLink(r, i.Email, func() (string, mailtmpl.Message) {
		inviter := oneLine(s.user(r).Name)
		if inviter == "" {
			inviter = oneLine(s.user(r).Email)
		}
		org := "Berth"
		if o, err := s.org(r).Get(r.Context()); err == nil && oneLine(o.Name) != "" {
			org = oneLine(o.Name)
		}
		return invitationSubject(inviter, org), invitationMailFor(inviter, org, i.Role, i.AccessScope, link)
	}, link, send)
	s.audit(r, s.org(r), action, "invitation:"+i.ID, map[string]any{"role": i.Role, "delivery": delivery})
	writeJSON(w, 201, map[string]any{"invitation": i, "url": link, "expires_at": i.ExpiresAt, "delivery": delivery})
}
func (s *server) renewInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAdmin(w, r) {
		return
	}
	var in struct {
		SendEmail bool `json:"send_email"`
	}
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	i, err := s.org(r).Invitation(r.Context(), chi.URLParam(r, "invitation"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	token, hash := auth.NewToken()
	i.ExpiresAt = s.now().Add(7 * 24 * time.Hour)
	if err := s.org(r).RotateInvitation(r.Context(), i.ID, hash, i.ExpiresAt); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.invitationResult(w, r, i, token, in.SendEmail, "invitation.renew")
}
func (s *server) revokeInvitation(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "invitation")
	if err := s.org(r).FinishInvitation(r.Context(), id, "revoked"); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, s.org(r), "invitation.revoke", "invitation:"+id, nil)
	noContent(w)
}

type invitationInput struct {
	Org      string `json:"org"`
	Token    string `json:"token"`
	Name     string `json:"name"`
	Password string `json:"password"`
	// An existing account with two-factor sign-in also sends a code (acceptInvitation).
	secondFactor
}

func (s *server) readInvitation(w http.ResponseWriter, r *http.Request) (invitationInput, *core.Invitation, error) {
	var in invitationInput
	if err := decode(w, r, &in, defaultBodyLimit); err != nil {
		return in, nil, err
	}
	if len(in.Org) > 100 || len(in.Token) != 43 {
		return in, nil, notFound("invitation")
	}
	i, err := s.d.Store.Org(in.Org).InvitationByToken(r.Context(), auth.HashToken(in.Token), s.now())
	return in, i, err
}
func (s *server) inspectInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAction(w, r, "invite-inspect") {
		return
	}
	_, i, err := s.readInvitation(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	org, err := s.d.Store.Org(i.OrgID).Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	_, err = s.d.Store.System().UserByEmail(r.Context(), i.Email)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"email": i.Email, "role": i.Role, "access_scope": core.NormalizeAccessScope(i.AccessScope), "project_grants": i.ProjectGrants, "org_name": org.Name, "existing_user": err == nil, "expires_at": i.ExpiresAt})
}
func (s *server) acceptInvitation(w http.ResponseWriter, r *http.Request) {
	if s.demoEnabled() {
		s.writeError(w, r, forbidden("invitations are disabled in demo mode"))
		return
	}
	if !s.allowAccountAction(w, r, "invite-accept") {
		return
	}
	in, i, err := s.readInvitation(w, r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(in.Password) > auth.MaxPasswordLen {
		s.writeError(w, r, errBadLogin)
		return
	}
	u, err := s.d.Store.System().UserByEmail(r.Context(), i.Email)
	existing := err == nil
	usedRecovery := false
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	if existing {
		// Possessing an invitation must never reset an existing account's password or bypass login.
		ok, e := auth.VerifyPasswordContext(r.Context(), u.PasswordHash, in.Password)
		if errors.Is(e, auth.ErrHashCanceled) {
			s.writeError(w, r, e)
			return
		}
		if e != nil || !ok {
			s.writeError(w, r, errBadLogin)
			return
		}
		// Accepting signs the user in, so an account with two-factor needs its code here too.
		// Nothing is spent before the invitation is consumed: a failure leaves it usable.
		if t, e := s.twoFactorEnrollment(r.Context(), u.ID); e != nil {
			s.writeError(w, r, e)
			return
		} else if t != nil {
			if in.empty() {
				s.writeError(w, r, errTwoFactorRequired)
				return
			}
			if !s.allowSecondFactor(w, r, u, true) {
				return
			}
			kind, e := s.checkSecondFactor(r.Context(), u, in.secondFactor)
			if e != nil {
				if errors.Is(e, core.ErrNotFound) {
					e = errBadLogin
				}
				s.writeError(w, r, e)
				return
			}
			usedRecovery = kind == "recovery_code"
		}
	} else {
		name, e := validName("name", in.Name, 100)
		if e == nil {
			e = validPassword(in.Password)
		}
		if e != nil {
			s.writeError(w, r, e)
			return
		}
		hash, e := auth.HashPasswordContext(r.Context(), in.Password)
		if e != nil {
			s.writeError(w, r, e)
			return
		}
		u = &core.User{ID: ids.New(ids.User), Email: i.Email, Name: name, PasswordHash: hash, CreatedAt: s.now()}
	}
	err = s.d.Store.Tx(r.Context(), func(st store.Store) error {
		os := st.Org(i.OrgID)
		live, err := os.InvitationByToken(r.Context(), auth.HashToken(in.Token), s.now())
		if err != nil {
			return err
		}
		if existing {
			current, err := st.System().UserByID(r.Context(), u.ID)
			if err != nil {
				return err
			}
			if current.PasswordHash != u.PasswordHash {
				return errBadLogin
			}
		} else if err := st.System().CreateUser(r.Context(), u); err != nil {
			return err
		}
		if _, err := st.System().Membership(r.Context(), live.OrgID, u.ID); errors.Is(err, core.ErrNotFound) {
			if err := os.AddMemberWithScope(r.Context(), u.ID, live.Role, live.AccessScope); err != nil {
				return err
			}
			now := s.now()
			for _, g := range live.ProjectGrants {
				pm := &core.ProjectMembership{
					OrgID:     live.OrgID,
					ProjectID: g.ProjectID,
					UserID:    u.ID,
					Role:      g.Role,
					CreatedAt: now,
					UpdatedAt: now,
				}
				if err := os.PutProjectMembership(r.Context(), pm); err != nil && !errors.Is(err, core.ErrNotFound) {
					return err
				}
			}
		} else if err != nil {
			return err
		}
		// An existing membership keeps its role; an old invite must not elevate a demoted user.
		return os.FinishInvitation(r.Context(), live.ID, "accepted")
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ar := r.WithContext(auth.WithUser(r.Context(), u))
	s.audit(ar, s.d.Store.Org(i.OrgID), "invitation.accept", "invitation:"+i.ID, nil)
	if usedRecovery {
		s.recoveryCodeUsed(ar, u)
	}
	if err := s.startSession(w, r, u); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"org_id": i.OrgID, "user": u})
}
