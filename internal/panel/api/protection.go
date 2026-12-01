package api

import (
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
)

// ShareSigner signs share links (*gate.Gate). Nil: share links answer 503.
type ShareSigner interface {
	ShareURL(l *core.ShareLink) (string, error)
}

type protectionPatch struct {
	Previews    *bool `json:"previews"`
	Production  *bool `json:"production"`
	ForwardUser *bool `json:"forward_user"`
}

type toolbarPatch struct {
	Previews   *bool `json:"previews"`
	Production *bool `json:"production"`
}

// applyProtection merges the partial protection and toolbar objects of PATCH /projects/{id}.
// It reports whether anything changed (routes must then be pushed to the edges).
func applyProtection(p *core.Project, prot *protectionPatch, tb *toolbarPatch) bool {
	before := p.Protection
	beforeTB := p.Toolbar
	set := func(dst *bool, v *bool) {
		if v != nil {
			*dst = *v
		}
	}
	if prot != nil {
		set(&p.Protection.Previews, prot.Previews)
		set(&p.Protection.Production, prot.Production)
		set(&p.Protection.ForwardUser, prot.ForwardUser)
	}
	if tb != nil {
		set(&p.Toolbar.Previews, tb.Previews)
		set(&p.Toolbar.Production, tb.Production)
	}
	return before != p.Protection || beforeTB != p.Toolbar
}

// Share links (ARCHITECTURE "Preview protection and toolbar").

const (
	defaultShareTTLHours = 24
	maxShareTTLHours     = 168
	// Ended (expired or revoked) links stay listed this long.
	shareListGrace = 7 * 24 * time.Hour
)

type shareLinkView struct {
	core.ShareLink
}

type createShareReq struct {
	TTLHours *int `json:"ttl_hours"`
}

func (s *server) createShareLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	env, err := os.Environment(ctx, chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req createShareReq
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	ttl := defaultShareTTLHours
	if req.TTLHours != nil {
		ttl = *req.TTLHours
	}
	if ttl < 1 || ttl > maxShareTTLHours {
		s.writeError(w, r, invalid("ttl_hours", "ttl_hours must be between 1 and 168"))
		return
	}
	if s.d.Shares == nil {
		s.writeError(w, r, unavailable("share links"))
		return
	}
	if env.Status == core.EnvDeleted {
		s.writeError(w, r, notFound("environment"))
		return
	}
	p, err := os.Project(ctx, env.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !p.Protected(env.Kind) {
		s.writeError(w, r, conflict("this environment is not protected; anyone can open it already"))
		return
	}
	host, err := s.envHost(r, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	now := s.now()
	u := s.user(r)
	l := &core.ShareLink{EnvironmentID: env.ID, Host: host, CreatedBy: u.ID, CreatedAt: now,
		ExpiresAt: now.Add(time.Duration(ttl) * time.Hour)}
	if err := os.CreateShareLink(ctx, l); err != nil {
		s.writeError(w, r, err)
		return
	}
	link, err := s.d.Shares.ShareURL(l)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	l.CreatedByEmail = u.Email
	s.audit(r, os, "share_link.create", "environment:"+env.ID, map[string]any{"share_link": l.ID, "ttl_hours": ttl, "host": host})
	writeJSON(w, http.StatusCreated, map[string]any{"share_link": shareLinkView{*l}, "url": link})
}

// envHost picks the hostname a share link opens: the environment's first generated hostname,
// else its first domain.
func (s *server) envHost(r *http.Request, env *core.Environment) (string, error) {
	ctx := r.Context()
	os := s.org(r)
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return "", err
	}
	var all []core.Domain
	for _, sv := range svcs {
		if !sv.Public {
			continue
		}
		ds, err := os.Domains(ctx, sv.ID, env.ID)
		if err != nil {
			return "", err
		}
		all = append(all, ds...)
	}
	sort.SliceStable(all, func(a, b int) bool {
		if all[a].Generated != all[b].Generated {
			return all[a].Generated
		}
		return all[a].CreatedAt.Before(all[b].CreatedAt)
	})
	if len(all) == 0 {
		return "", conflict("this environment has no hostname yet")
	}
	return all[0].Hostname, nil
}

func (s *server) listShareLinks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	env, err := os.Environment(ctx, chi.URLParam(r, "env"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	ls, err := os.ShareLinks(ctx, env.ID, s.now().Add(-shareListGrace))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	emails := map[string]string{}
	if _, us, err := os.Members(ctx); err == nil {
		for _, u := range us {
			emails[u.ID] = u.Email
		}
	}
	out := make([]shareLinkView, 0, len(ls))
	for _, l := range ls {
		l.CreatedByEmail = emails[l.CreatedBy]
		out = append(out, shareLinkView{l})
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) revokeShareLink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	l, err := os.ShareLink(ctx, chi.URLParam(r, "share"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := os.Environment(ctx, l.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	if l.RevokedAt != nil {
		noContent(w)
		return
	}
	if err := os.RevokeShareLink(ctx, l.ID, s.now()); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "share_link.revoke", "environment:"+l.EnvironmentID, map[string]any{"share_link": l.ID})
	// Edges learn the revocation with the route push; when it did not reach every edge the
	// link may still open the environment there, so say so instead of a silent 204.
	if warn := s.routesChanged(ctx); warn != "" {
		writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "routes_warning": warn})
		return
	}
	noContent(w)
}
