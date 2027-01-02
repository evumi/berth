package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/waf"
	"github.com/go-chi/chi/v5"
)

// Attack detection (docs/WAF.md "Attack detection", docs/API.md): the policy travels in the WAF
// settings; here are the record of what the nodes detected and the release of a ban.

// wafDetector is the WAF manager's part of attack detection.
type wafDetector interface {
	DetectionNodes(context.Context) ([]waf.DetectionNode, error)
	ScanGroups(org, project string) []core.WAFScanGroup
	DetectionUnsupported(context.Context) ([]string, error)
	KickDetections()
	ReleaseBan(ctx context.Context, os store.OrgStore, id, by string) (*core.WAFDetection, []string, error)
}

func (s *server) detector() (wafDetector, error) {
	if d, ok := s.d.WAF.(wafDetector); ok {
		return d, nil
	}
	return nil, unavailable("attack detection")
}

// applyDetection fills and checks the detection policies of a settings update. Only an owner may
// let one project's traffic ban a client from the whole organization.
func applyDetection(cur core.WAFSettings, next *core.WAFSettings, role core.Role) error {
	for _, p := range []struct {
		old  core.WAFEnvironment
		next *core.WAFEnvironment
	}{{cur.Production, &next.Production}, {cur.Previews, &next.Previews}} {
		if err := p.next.NormalizeWAFDetection(); err != nil {
			return invalid("settings", err.Error())
		}
		if !p.next.Detection.Normalized().FitsProfile() {
			return invalid("detection", "the detection settings are too large; shorten exempt_paths or allow_ips")
		}
		if p.next.Detection.Normalized().BanScope == core.WAFBanOrganization && p.old.Detection.Normalized().BanScope != core.WAFBanOrganization && role != core.RoleOwner {
			return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "detection.ban_scope only owners can make bans cover the whole organization", Field: "detection.ban_scope"}
		}
	}
	return nil
}

// engineUnchanged: detection and the browser check do not need the WAF engine, so they can be set
// while the platform WAF is off.
func engineUnchanged(a, b core.WAFSettings) bool {
	for _, e := range []*core.WAFEnvironment{&a.Production, &a.Previews, &b.Production, &b.Previews} {
		e.Detection, e.AttackMode = nil, nil
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func (s *server) detectionWarning(ctx context.Context, v core.WAFSettings) string {
	if v.Production.Detection.Normalized().Mode == core.WAFDetectOff && v.Previews.Detection.Normalized().Mode == core.WAFDetectOff {
		return ""
	}
	d, err := s.detector()
	if err != nil {
		return ""
	}
	nodes, err := d.DetectionUnsupported(ctx)
	if err != nil || len(nodes) == 0 {
		return ""
	}
	return "Attack detection is not running on " + strconv.Itoa(len(nodes)) + " ingress node(s) whose agent is too old: nothing is detected or banned there. Upgrade the agent."
}

type detectionView struct {
	core.WAFDetection
	// Foreign: an organization-wide ban that started in another project.
	Foreign bool `json:"foreign,omitempty"`
}

// viewDetection hides where a ban from another project started: its reader may not be a member
// there.
func viewDetection(d core.WAFDetection, project string) detectionView {
	if d.ProjectID == project {
		return detectionView{WAFDetection: d}
	}
	d.ProjectID, d.EnvironmentID, d.ServiceID, d.Host, d.ReleasedBy = "", "", "", "", ""
	d.Nodes, d.Signals = []string{}, []core.WAFDetectionSignal{}
	d.Requests, d.Score = 0, 0
	return detectionView{WAFDetection: d, Foreign: true}
}

func (s *server) getWAFDetections(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	det, err := s.detector()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	q := r.URL.Query()
	f := core.WAFDetectionFilter{ProjectID: chi.URLParam(r, "project"), EnvironmentID: q.Get("env"), Level: q.Get("level"), Before: q.Get("before"), Limit: 50}
	if v := q.Get("limit"); v != "" {
		if f.Limit, err = strconv.Atoi(v); err != nil || f.Limit < 1 || f.Limit > 200 {
			s.writeError(w, r, invalid("limit", "must be 1–200"))
			return
		}
	}
	if f.Level != "" && core.WAFLevelRank(f.Level) == 0 {
		s.writeError(w, r, invalid("level", "must be observe, limit or ban"))
		return
	}
	if q.Get("active") == "1" {
		f.ActiveAt = s.now()
	}
	items, err := s.org(r).WAFDetections(r.Context(), f)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	nodes, err := det.DetectionNodes(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := map[string]any{"nodes": nodes, "groups": det.ScanGroups(s.org(r).OrgID(), f.ProjectID)}
	views := make([]detectionView, 0, len(items))
	for _, d := range items {
		views = append(views, viewDetection(d, f.ProjectID))
	}
	out["items"] = views
	if len(items) == f.Limit {
		out["next_before"] = items[len(items)-1].ID
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) releaseWAFDetection(w http.ResponseWriter, r *http.Request) {
	if !s.wafAvailable(w, r) {
		return
	}
	det, err := s.detector()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	os, project, id := s.org(r), chi.URLParam(r, "project"), chi.URLParam(r, "detection")
	d, err := os.WAFDetection(r.Context(), id)
	if err == nil && d.ProjectID != project && d.Scope != core.WAFBanOrganization {
		err = core.ErrNotFound
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if d.Scope == core.WAFBanOrganization && membership(r).Role != core.RoleOwner {
		s.writeError(w, r, &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can release a ban that covers the whole organization"})
		return
	}
	by := ""
	if u := s.user(r); u != nil {
		by = u.ID
	}
	d, pending, err := det.ReleaseBan(r.Context(), os, id, by)
	if errors.Is(err, core.ErrConflict) {
		err = conflict("this ban is no longer in force")
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "project.waf.detection_release", "project:"+project, map[string]any{"detection": d.ID, "client": d.Client, "scope": d.Scope, "strike": d.Strike, "pending_nodes": len(pending)})
	writeJSON(w, http.StatusOK, struct {
		detectionView
		// PendingNodes still hold the ban: until they reconnect, or until it ends.
		PendingNodes []string `json:"pending_nodes,omitempty"`
	}{viewDetection(*d, project), pending})
}
