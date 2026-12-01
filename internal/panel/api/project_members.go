package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
)

type projectMemberView struct {
	User           core.User        `json:"user"`
	Role           core.Role        `json:"role"`
	OrgRole        core.Role        `json:"org_role"`
	AccessScope    core.AccessScope `json:"access_scope"`
	EffectiveRole  core.Role        `json:"effective_role"`
	CreatedBy      string           `json:"created_by,omitempty"`
	UpdatedAt      any              `json:"updated_at,omitempty"`
}

func validProjectRole(role core.Role) (core.Role, error) {
	r := core.NormalizeRole(role)
	if !core.ValidProjectRole(r) {
		return "", invalid("role", "project role must be admin, eng, qa or viewer")
	}
	return r, nil
}

func (s *server) listProjectMembers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	projectID := chi.URLParam(r, "project")
	pms, users, err := os.ProjectMembers(ctx, projectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	orgMems, _, err := s.d.Store.Org(os.OrgID()).Members(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	memByUser := make(map[string]core.Membership, len(orgMems))
	for _, m := range orgMems {
		memByUser[m.UserID] = m
	}
	out := make([]projectMemberView, 0, len(pms))
	for i, pm := range pms {
		om := memByUser[pm.UserID]
		eff, _ := core.EffectiveProjectRole(om.Role, om.AccessScope, pm.Role, true)
		out = append(out, projectMemberView{
			User:          users[i],
			Role:          pm.Role,
			OrgRole:       om.Role,
			AccessScope:   om.AccessScope,
			EffectiveRole: eff,
			CreatedBy:     pm.CreatedBy,
			UpdatedAt:     pm.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) putProjectMember(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	projectID := chi.URLParam(r, "project")
	var req struct {
		UserID string    `json:"user_id"`
		Email  string    `json:"email"`
		Role   core.Role `json:"role"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if pathUser := chi.URLParam(r, "user"); pathUser != "" {
		req.UserID = pathUser
	}
	role, err := validProjectRole(req.Role)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var target *core.User
	switch {
	case strings.TrimSpace(req.UserID) != "":
		target, err = s.d.Store.System().UserByID(ctx, strings.TrimSpace(req.UserID))
	case strings.TrimSpace(req.Email) != "":
		email, verr := validEmail("email", req.Email)
		if verr != nil {
			s.writeError(w, r, verr)
			return
		}
		target, err = s.d.Store.System().UserByEmail(ctx, email)
	default:
		s.writeError(w, r, invalid("user_id", "user_id or email is required"))
		return
	}
	if errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, notFound("member"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	om, err := s.d.Store.System().Membership(ctx, os.OrgID(), target.ID)
	if errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, notFound("member"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if core.NormalizeRole(om.Role) == core.RoleOwner {
		s.writeError(w, r, invalid("user_id", "organization owners already have full access to every project and cannot have project-level overrides"))
		return
	}
	now := s.now()
	pm := &core.ProjectMembership{
		OrgID:     os.OrgID(),
		ProjectID: projectID,
		UserID:    target.ID,
		Role:      role,
		CreatedBy: s.user(r).ID,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := os.PutProjectMembership(ctx, pm); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(os.OrgID(), target.ID)
	s.audit(r, os, "project_member.set", "project:"+projectID, map[string]any{"user_id": target.ID, "role": role})
	eff, _ := core.EffectiveProjectRole(om.Role, om.AccessScope, pm.Role, true)
	writeJSON(w, http.StatusOK, projectMemberView{
		User:          *target,
		Role:          pm.Role,
		OrgRole:       om.Role,
		AccessScope:   om.AccessScope,
		EffectiveRole: eff,
		CreatedBy:     pm.CreatedBy,
		UpdatedAt:     pm.UpdatedAt,
	})
}

func (s *server) deleteProjectMember(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	projectID := chi.URLParam(r, "project")
	userID := chi.URLParam(r, "user")
	if err := os.DeleteProjectMembership(ctx, projectID, userID); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(os.OrgID(), userID)
	s.audit(r, os, "project_member.remove", "project:"+projectID, map[string]any{"user_id": userID})
	noContent(w)
}
