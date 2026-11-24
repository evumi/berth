package api

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/objectstorage"
)

// Capabilities is the project capabilities manager (*capabilities.Manager). Nil: those routes
// answer 503.
type Capabilities interface {
	Get(ctx context.Context, orgID, projectID string) (*capabilities.View, error)
	Set(ctx context.Context, orgID, projectID, name string, enabled bool, confirm, by string) (*capabilities.View, *capabilities.Change, error)
	KVList(ctx context.Context, orgID, projectID, envID, region, prefix, cursor string, limit int) (*capabilities.KVPage, error)
	KVGet(ctx context.Context, orgID, projectID, envID, region, key string) (*capabilities.KVValue, error)
	KVPut(ctx context.Context, orgID, projectID, envID, region, key string, value []byte, ttlSeconds int) error
	KVDelete(ctx context.Context, orgID, projectID, envID, region, key string) error
	SetMembers(ctx context.Context, orgID, projectID, region string, members int, by string) (int, error)
	SetRegions(ctx context.Context, orgID, projectID string, check capabilities.RegionCheck, by string) (prev, next []string, err error)
	SetMode(ctx context.Context, orgID, projectID string, in capabilities.ModeInput, by string) (*capabilities.ModeChange, error)
}

func (s *server) capabilityRoutes(r chi.Router) {
	member := s.mw.RequireRole(core.RoleMember)
	r.With(s.mw.RequireRole(core.RoleOwner)).Post("/projects/{project}/capabilities/{name}/reset-preview", s.resetPreviewData)
	r.With(s.mw.RequireRole(core.RoleOwner)).Put("/projects/{project}/capabilities/valkey/members", s.putValkeyMembers)
	r.With(s.mw.RequireRole(core.RoleOwner)).Put("/projects/{project}/capabilities/valkey/regions", s.putValkeyRegions)
	r.With(s.mw.RequireRole(core.RoleOwner)).Put("/projects/{project}/capabilities/valkey/mode", s.putValkeyMode)
	r.Get("/projects/{project}/capabilities", s.getCapabilities)
	r.With(member).Put("/projects/{project}/capabilities/{name}", s.putCapability)
	kv := "/projects/{project}/environments/{env}/kv"
	r.Get(kv, s.listKV)
	r.With(member).Get(kv+"/{key}", s.getKV)
	r.With(member).Put(kv+"/{key}", s.putKV)
	r.With(member).Delete(kv+"/{key}", s.deleteKV)
}

// scope loads {project} and, when the route has one, {env} of this org and project, so ids of
// another org or project are 404 before anything else is looked at.
func (s *server) scope(w http.ResponseWriter, r *http.Request) bool {
	if !s.caps(w, r) {
		return false
	}
	os := s.org(r)
	p, err := os.Project(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return false
	}
	if id := chi.URLParam(r, "env"); id != "" {
		e, err := capabilityscope.Resolve(r.Context(), os, p.ID, id)
		if err == nil && (e.ProjectID != p.ID || e.Status == core.EnvDeleted) {
			err = notFound("environment")
		}
		if err != nil {
			s.writeError(w, r, err)
			return false
		}
	}
	return true
}

func (s *server) caps(w http.ResponseWriter, r *http.Request) bool {
	if s.d.Capabilities == nil {
		s.writeError(w, r, unavailable("project capabilities"))
		return false
	}
	return true
}

func (s *server) getCapabilities(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	v, err := s.d.Capabilities.Get(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type putCapabilityReq struct {
	Enabled *bool  `json:"enabled"`
	Confirm string `json:"confirm"`
}

func (s *server) putCapability(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	var req putCapabilityReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Enabled == nil {
		s.writeError(w, r, invalid("enabled", "enabled is required"))
		return
	}
	os := s.org(r)
	projectID := chi.URLParam(r, "project")
	if chi.URLParam(r, "name") == core.CapabilityStorage {
		if s.d.ObjectStorage == nil {
			s.writeError(w, r, unavailable("object storage"))
			return
		}
		var err error
		if *req.Enabled {
			_, err = s.d.ObjectStorage.Enable(r.Context(), os.OrgID(), projectID, "", objectstorage.EnableInput{}, s.user(r).ID)
		} else {
			_, err = s.d.ObjectStorage.Disable(r.Context(), os.OrgID(), projectID, "")
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		v, err := s.d.Capabilities.Get(r.Context(), os.OrgID(), projectID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.audit(r, os, "project.capability", "project:"+projectID, map[string]any{"name": core.CapabilityStorage, "enabled": *req.Enabled})
		writeJSON(w, http.StatusOK, v)
		return
	}
	v, ch, err := s.d.Capabilities.Set(r.Context(), os.OrgID(), projectID, chi.URLParam(r, "name"), *req.Enabled, req.Confirm, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	meta := map[string]any{"name": ch.Name, "enabled": ch.Enabled}
	if ch.Valkey != "" {
		meta["valkey"] = ch.Valkey
	}
	s.audit(r, os, "project.capability", "project:"+projectID, meta)
	writeJSON(w, http.StatusOK, v)
}

type putValkeyMembersReq struct {
	Members *int `json:"members"`
	// Region picks the cell of a regional KV store ("": the home cell).
	Region string `json:"region"`
}

// putValkeyMembers sets how many members the project's Valkey runs (1, 3 or 5). Several
// members spread it over nodes, with automatic promotion when the primary's node goes offline.
func (s *server) putValkeyMembers(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	var req putValkeyMembersReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Members == nil {
		s.writeError(w, r, invalid("members", "members is required"))
		return
	}
	os := s.org(r)
	projectID := chi.URLParam(r, "project")
	if !core.ValidRegion(req.Region) {
		s.writeError(w, r, invalid("region", "region is not a valid region name"))
		return
	}
	prev, err := s.d.Capabilities.SetMembers(r.Context(), os.OrgID(), projectID, req.Region, *req.Members, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if prev != *req.Members {
		meta := map[string]any{"members": *req.Members, "previous": prev}
		if req.Region != "" {
			meta["region"] = req.Region
		}
		s.audit(r, os, "capability.valkey_members", "project:"+projectID, meta)
	}
	v, err := s.d.Capabilities.Get(r.Context(), os.OrgID(), projectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type putValkeyModeReq struct {
	Mode           core.ValkeyMode `json:"mode"`
	Regions        []string        `json:"regions"`
	MembersPerCell int             `json:"members_per_cell"`
	Confirm        string          `json:"confirm"`
}

// putValkeyMode switches the project's Valkey between one Valkey (single) and one per region
// (regional). Cells are created asynchronously; the project's current Valkey is the home cell.
// Dropping a region or going back to single deletes the data of the cells that go (confirm).
func (s *server) putValkeyMode(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	var req putValkeyModeReq
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Mode == "" {
		s.writeError(w, r, invalid("mode", "mode is required (single or regional)"))
		return
	}
	os := s.org(r)
	projectID := chi.URLParam(r, "project")
	ch, err := s.d.Capabilities.SetMode(r.Context(), os.OrgID(), projectID,
		capabilities.ModeInput{Mode: req.Mode, Regions: req.Regions, MembersPerCell: req.MembersPerCell, Confirm: req.Confirm}, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(ch.Added) > 0 || len(ch.Removed) > 0 || ch.Mode != ch.Previous {
		s.audit(r, os, "capability.valkey_mode", "project:"+projectID, map[string]any{"mode": ch.Mode, "previous": ch.Previous,
			"home_region": ch.HomeRegion, "regions": ch.Regions, "added": ch.Added, "removed": ch.Removed})
	}
	v, err := s.d.Capabilities.Get(r.Context(), os.OrgID(), projectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// regionParam is ?region= of the KV browser: the Valkey cell to browse ("": the home cell).
func regionParam(w http.ResponseWriter, r *http.Request, s *server) (string, bool) {
	region := r.URL.Query().Get("region")
	if !core.ValidRegion(region) {
		s.writeError(w, r, invalid("region", "region is not a valid region name"))
		return "", false
	}
	return region, true
}

// kvKey is the key after .../kv/ in the decoded path: a key with slashes is sent with them
// percent-encoded (%2F), which routes as one segment.
func kvKey(r *http.Request) string {
	p := r.URL.Path
	_, after, ok := strings.Cut(p, "/environments/")
	if !ok {
		return ""
	}
	rest := after
	_, after0, ok0 := strings.Cut(rest, "/kv/")
	if !ok0 {
		return ""
	}
	return after0
}

func (s *server) listKV(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	limit, err := queryInt(r, "limit", 100, 1, 1000)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	region, ok := regionParam(w, r, s)
	if !ok {
		return
	}
	q := r.URL.Query()
	page, err := s.d.Capabilities.KVList(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "env"), region, q.Get("prefix"), q.Get("cursor"), limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *server) getKV(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	region, ok := regionParam(w, r, s)
	if !ok {
		return
	}
	v, err := s.d.Capabilities.KVGet(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "env"), region, kvKey(r))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

type putKVReq struct {
	Value      *string `json:"value"`
	Encoding   string  `json:"encoding"`
	TTLSeconds int     `json:"ttl_seconds"`
}

// putKVBody bounds PUT: a 1 MiB value in base64 and JSON escaping.
const putKVBody = 3 << 20

func (s *server) putKV(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	var req putKVReq
	if err := decode(w, r, &req, putKVBody); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Value == nil {
		s.writeError(w, r, invalid("value", "value is required"))
		return
	}
	var val []byte
	switch req.Encoding {
	case "", "utf8":
		if !utf8.ValidString(*req.Value) {
			s.writeError(w, r, invalid("value", "value is not UTF-8; send it with encoding base64"))
			return
		}
		val = []byte(*req.Value)
	case "base64":
		b, err := base64.StdEncoding.DecodeString(*req.Value)
		if err != nil {
			s.writeError(w, r, invalid("value", "value is not valid base64"))
			return
		}
		val = b
	default:
		s.writeError(w, r, invalid("encoding", "encoding must be utf8 or base64"))
		return
	}
	if req.TTLSeconds < 0 || req.TTLSeconds > 10*365*24*3600 {
		s.writeError(w, r, invalid("ttl_seconds", "ttl_seconds must be 0 (no expiry) or a number of seconds up to 10 years"))
		return
	}
	region, ok := regionParam(w, r, s)
	if !ok {
		return
	}
	key := kvKey(r)
	os := s.org(r)
	projectID, envID := chi.URLParam(r, "project"), chi.URLParam(r, "env")
	if err := s.d.Capabilities.KVPut(r.Context(), os.OrgID(), projectID, envID, region, key, val, req.TTLSeconds); err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.d.Capabilities.KVGet(r.Context(), os.OrgID(), projectID, envID, region, key)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) deleteKV(w http.ResponseWriter, r *http.Request) {
	if !s.scope(w, r) {
		return
	}
	region, ok := regionParam(w, r, s)
	if !ok {
		return
	}
	if err := s.d.Capabilities.KVDelete(r.Context(), s.org(r).OrgID(), chi.URLParam(r, "project"), chi.URLParam(r, "env"), region, kvKey(r)); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}
