package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// audit records an entry; failures are logged and do not fail the request, because the action
// already happened.
func (s *server) audit(r *http.Request, os store.OrgStore, action, target string, meta map[string]any) {
	actor := ""
	if u := s.user(r); u != nil {
		actor = u.ID
	}
	if err := audit.Record(r.Context(), os, actor, action, target, meta); err != nil {
		s.log.ErrorContext(r.Context(), "audit", "action", action, "err", err)
	}
}

func (s *server) getOrg(w http.ResponseWriter, r *http.Request) {
	o, err := s.org(r).Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, o)
}

type patchOrgReq struct {
	Slug        json.RawMessage `json:"slug"` // explicitly reject immutable namespace writes
	Name        *string         `json:"name"`
	MaxServices *int            `json:"max_services"`
	MaxMemoryMB *int            `json:"max_memory_mb"`
	MaxCPUMilli *int            `json:"max_cpu_milli"`
	MaxPreviews *int            `json:"max_previews"`
	MaxStaticMB *int            `json:"max_static_mb"`
	// TerminalForMembers lets members open terminals (owner).
	TerminalForMembers *bool `json:"terminal_for_members"`
}

// patchOrg: owners may rename; quota fields additionally need a platform admin, otherwise an
// org owner could lift their own limits. Only the fields in the request are written
// (store.OrgUpdate), so two concurrent PATCHes of different fields cannot undo each other.
// The audit entry lists each changed field with its old and new value.
func (s *server) patchOrg(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	var req patchOrgReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	var u store.OrgUpdate
	if req.Slug != nil {
		s.writeError(w, r, invalid("slug", "organization slug cannot be changed after creation"))
		return
	}
	if req.Name != nil {
		name, err := validName("name", *req.Name, 100)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		u.Name = &name
	}
	u.TerminalForMembers = req.TerminalForMembers
	quotas := []struct {
		field string
		in    *int
		dst   **int
		max   int
	}{
		{"max_services", req.MaxServices, &u.MaxServices, 10000},
		{"max_memory_mb", req.MaxMemoryMB, &u.MaxMemoryMB, 1 << 24},
		{"max_cpu_milli", req.MaxCPUMilli, &u.MaxCPUMilli, 1 << 24},
		{"max_previews", req.MaxPreviews, &u.MaxPreviews, 10000},
		{"max_static_mb", req.MaxStaticMB, &u.MaxStaticMB, 1 << 20},
	}
	for _, q := range quotas {
		if q.in == nil {
			continue
		}
		if !s.isPlatformAdmin(ctx, s.user(r).ID) {
			s.writeError(w, r, forbidden("only a platform admin can change quotas"))
			return
		}
		if *q.in < 0 || *q.in > q.max {
			s.writeError(w, r, invalid(q.field, q.field+" must be between 0 and "+itoa(q.max)+" (0 = platform default)"))
			return
		}
		*q.dst = q.in
	}
	old, err := os.Get(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.UpdateOrg(ctx, u); err != nil {
		s.writeError(w, r, err)
		return
	}
	o, err := os.Get(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	changes := orgChanges(old, u)
	if _, ok := changes["terminal_for_members"]; ok {
		// Members' open terminals end now if the setting went off (they re-check).
		s.termReg.recheck(os.OrgID(), "")
	}
	s.audit(r, os, "org.update", "org:"+o.ID, map[string]any{"changes": changes})
	writeJSON(w, http.StatusOK, o)
}

// fieldChange is one changed org field in the org.update audit entry.
type fieldChange struct {
	Old any `json:"old"`
	New any `json:"new"`
}

// orgChanges lists the fields u changes relative to old. Org fields hold no secrets.
func orgChanges(old *core.Org, u store.OrgUpdate) map[string]fieldChange {
	out := map[string]fieldChange{}
	if u.Name != nil && *u.Name != old.Name {
		out["name"] = fieldChange{old.Name, *u.Name}
	}
	if u.TerminalForMembers != nil && *u.TerminalForMembers != old.TerminalForMembers {
		out["terminal_for_members"] = fieldChange{old.TerminalForMembers, *u.TerminalForMembers}
	}
	for _, f := range []struct {
		name string
		old  int
		new  *int
	}{
		{"max_services", old.MaxServices, u.MaxServices},
		{"max_memory_mb", old.MaxMemoryMB, u.MaxMemoryMB},
		{"max_cpu_milli", old.MaxCPUMilli, u.MaxCPUMilli},
		{"max_previews", old.MaxPreviews, u.MaxPreviews},
		{"max_static_mb", old.MaxStaticMB, u.MaxStaticMB},
	} {
		if f.new != nil && *f.new != f.old {
			out[f.name] = fieldChange{f.old, *f.new}
		}
	}
	return out
}

type memberView struct {
	User core.User `json:"user"`
	Role core.Role `json:"role"`
}

func (s *server) listMembers(w http.ResponseWriter, r *http.Request) {
	ms, us, err := s.org(r).Members(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]memberView, len(ms))
	for i := range ms {
		out[i] = memberView{User: us[i], Role: ms[i].Role}
	}
	writeJSON(w, http.StatusOK, items(out))
}

type memberReq struct {
	Email string    `json:"email"`
	Role  core.Role `json:"role"`
}

func validRole(role core.Role) error {
	switch role {
	case core.RoleOwner, core.RoleMember, core.RoleViewer:
		return nil
	}
	return invalid("role", "role must be owner, member or viewer")
}

func (s *server) addMember(w http.ResponseWriter, r *http.Request) {
	if !s.allowAccountAdmin(w, r) {
		return
	}
	os := s.org(r)
	var req memberReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	email, err := validEmail("email", req.Email)
	if err == nil {
		err = validRole(req.Role)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	u, err := s.d.Store.System().UserByEmail(r.Context(), email)
	if errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, notFound("user"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.AddMember(r.Context(), u.ID, req.Role); err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("user is already a member")
		}
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "member.add", "user:"+u.ID, map[string]any{"role": req.Role})
	writeJSON(w, http.StatusCreated, memberView{User: *u, Role: req.Role})
}

func (s *server) patchMember(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	userID := chi.URLParam(r, "user")
	var req struct {
		Role core.Role `json:"role"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := validRole(req.Role); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := os.SetMemberRole(r.Context(), userID, req.Role); err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("the last owner cannot be demoted")
		}
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(os.OrgID(), userID) // a demoted member's terminals end now
	s.audit(r, os, "member.role", "user:"+userID, map[string]any{"role": req.Role})
	u, err := s.d.Store.System().UserByID(r.Context(), userID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, memberView{User: *u, Role: req.Role})
}

func (s *server) deleteMember(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	userID := chi.URLParam(r, "user")
	if err := os.RemoveMember(r.Context(), userID); err != nil {
		if errors.Is(err, core.ErrConflict) {
			err = conflict("the last owner cannot be removed")
		}
		s.writeError(w, r, err)
		return
	}
	s.termReg.recheck(os.OrgID(), userID) // a removed member's terminals end now
	s.audit(r, os, "member.remove", "user:"+userID, nil)
	noContent(w)
}

func (s *server) auditLog(w http.ResponseWriter, r *http.Request) {
	var before store.AuditCursor
	if v := r.URL.Query().Get("before"); v != "" {
		c, err := parseAuditCursor(v)
		if err != nil {
			s.writeError(w, r, invalid("before", "before must be the next cursor of the previous page (or an RFC 3339 time)"))
			return
		}
		before = c
	}
	limit, err := queryInt(r, "limit", 50, 1, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	es, err := s.org(r).AuditLog(r.Context(), limit, before)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := items(es)
	if len(es) == limit {
		out.Next = auditCursor(es[len(es)-1])
	}
	writeJSON(w, http.StatusOK, out)
}

// Audit cursors are opaque to clients: "a1." + base64url("<unix nanos>.<entry id>"). A bare
// time cursor would skip entries that share the last entry's timestamp.
const auditCursorPrefix = "a1."

func auditCursor(e core.AuditEntry) string {
	return auditCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(e.At.UnixNano(), 10)+"."+e.ID))
}

// parseAuditCursor accepts a cursor from `next`, or an RFC 3339 time (the pre-cursor
// `before=` parameter: entries strictly older than it).
func parseAuditCursor(v string) (store.AuditCursor, error) {
	enc, ok := strings.CutPrefix(v, auditCursorPrefix)
	if !ok {
		t, err := time.Parse(time.RFC3339Nano, v)
		return store.AuditCursor{At: t}, err
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return store.AuditCursor{}, err
	}
	ns, id, ok := strings.Cut(string(raw), ".")
	n, err := strconv.ParseInt(ns, 10, 64)
	if !ok || err != nil || n <= 0 || !ids.Valid(ids.Audit, id) {
		return store.AuditCursor{}, errors.New("malformed cursor")
	}
	return store.AuditCursor{At: time.Unix(0, n).UTC(), ID: id}, nil
}

// membership returns the caller's membership (set by middleware).
func membership(r *http.Request) *core.Membership { return auth.MembershipFrom(r.Context()) }
