package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/nodecleanup"
)

// SystemStorage serves System settings → Storage (*nodecleanup.Manager).
type SystemStorage interface {
	Storage(ctx context.Context, fresh bool) (*nodecleanup.StorageView, error)
	StorageCleanup(ctx context.Context, req nodecleanup.CleanupRequest) (*nodecleanup.CleanupView, error)
	StorageDeleteVolume(ctx context.Context, node, name, confirm string, dryRun bool) (*nodecleanup.VolumeResult, error)
}

// storageService is a ServiceUsage row with the names the viewing admin may see: only
// organizations they belong to get org and service names, read through the org-scoped store.
type storageService struct {
	nodecleanup.ServiceUsage
	Visible     bool   `json:"visible"`
	Deleted     bool   `json:"deleted"`
	OrgName     string `json:"org_name,omitempty"`
	ServiceName string `json:"service_name,omitempty"`
	ProjectID   string `json:"project_id,omitempty"`
}

type storageResponse struct {
	*nodecleanup.StorageView
	Services []storageService `json:"services"`
}

func (s *server) storageAvailable(w http.ResponseWriter, r *http.Request) bool {
	if s.d.SystemStorage == nil {
		s.writeError(w, r, unavailable("storage"))
		return false
	}
	return true
}

func (s *server) getSystemStorage(w http.ResponseWriter, r *http.Request) {
	if !s.storageAvailable(w, r) {
		return
	}
	ctx := r.Context()
	v, err := s.d.SystemStorage.Storage(ctx, r.URL.Query().Get("fresh") == "1")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	orgs, _, err := s.d.Store.System().OrgsForUser(ctx, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	names := map[string]string{}
	for _, o := range orgs {
		names[o.ID] = o.Name
	}
	// Batch-load org services once per visible org to eliminate N+1 Service lookups.
	svcsByOrg := map[string]map[string]core.Service{}
	for _, su := range v.Services {
		if _, ok := names[su.OrgID]; !ok {
			continue
		}
		if _, loaded := svcsByOrg[su.OrgID]; loaded {
			continue
		}
		svcs, err := s.d.Store.Org(su.OrgID).OrgServices(ctx)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		m := make(map[string]core.Service, len(svcs))
		for _, svc := range svcs {
			if svc.Platform == "" || svc.Platform == core.PlatformD2 {
				m[svc.ID] = svc
			}
		}
		svcsByOrg[su.OrgID] = m
	}
	out := storageResponse{StorageView: v, Services: make([]storageService, 0, len(v.Services))}
	for _, su := range v.Services {
		row := storageService{ServiceUsage: su}
		if name, ok := names[su.OrgID]; ok {
			row.Visible, row.OrgName = true, name
			if svc, ok := svcsByOrg[su.OrgID][su.ServiceID]; ok {
				row.ServiceName, row.ProjectID = svc.Name, svc.ProjectID
			} else {
				row.Deleted = true
			}
		}
		out.Services = append(out.Services, row)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// decodeCleanup reads a cleanup body strictly: an unknown or misspelled field (say
// "dryRun") is a 422, never a silently different request.
func decodeCleanup(w http.ResponseWriter, r *http.Request) (nodecleanup.CleanupRequest, error) {
	var raw json.RawMessage
	var req nodecleanup.CleanupRequest
	if err := decode(w, r, &raw, defaultBodyLimit); err != nil {
		return req, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		// Name the field only: decoder text echoes the body.
		if f, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			if f, err := strconv.Unquote(f); err == nil && len(f) <= 64 {
				return req, invalid(f, "unknown field")
			}
			return req, invalid("", "unknown field")
		}
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && len(te.Field) <= 64 {
			return req, invalid(te.Field, "invalid value")
		}
		return req, invalid("", "invalid cleanup request")
	}
	return req, nil
}

// auditOutcome writes the outcome record of a dispatched action. Deferred, so a panic in
// between is recorded as such (and re-raised) rather than leaving only the intent.
func (s *server) auditOutcome(r *http.Request, action string, meta func() map[string]any) {
	if p := recover(); p != nil {
		m := meta()
		m["error"] = "panic"
		s.auditPlatform(r, action, m)
		panic(p)
	}
	s.auditPlatform(r, action, meta())
}

// systemStorageCleanup: /cleanup/preview (dryRun) only reports; /cleanup frees space. Which
// one runs is decided by the path, never by the body.
func (s *server) systemStorageCleanup(dryRun bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.storageAvailable(w, r) {
			return
		}
		req, err := decodeCleanup(w, r)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		req.DryRun = dryRun
		if err := req.Validate(); err != nil {
			s.writeError(w, r, err)
			return
		}
		meta := map[string]any{"node_id": req.NodeID, "images": req.Images, "build_cache": req.BuildCache,
			"logs": req.Logs, "temp_dirs": req.TempDirs, "org_id": req.OrgID, "service_id": req.ServiceID}
		// The intent is recorded before dispatch and the outcome after it, both on a context
		// the client cannot cancel: a dropped connection or a lost agent answer still leaves a
		// record of what was asked.
		ar := r.WithContext(context.WithoutCancel(r.Context()))
		var v *nodecleanup.CleanupView
		if !dryRun {
			s.auditPlatform(ar, "platform.storage.cleanup.requested", meta)
			defer s.auditOutcome(ar, "platform.storage.cleanup", func() map[string]any {
				out := maps.Clone(meta)
				switch {
				case err != nil:
					out["error"] = mapError(err).Message
				case v != nil:
					out["freed_bytes"] = v.TotalBytes
					failed := 0
					for _, n := range v.Results {
						if n.Status != "ok" {
							failed++
						}
					}
					out["failed_nodes"] = failed
				}
				return out
			})
		}
		v, err = s.d.SystemStorage.StorageCleanup(r.Context(), req)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}

func (s *server) systemStorageVolume(dryRun bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.storageAvailable(w, r) {
			return
		}
		var req struct {
			Confirm string `json:"confirm"`
		}
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
		node, name := chi.URLParam(r, "node"), chi.URLParam(r, "name")
		ar := r.WithContext(context.WithoutCancel(r.Context()))
		var v *nodecleanup.VolumeResult
		var err error
		if !dryRun && req.Confirm == name {
			s.auditPlatform(ar, "platform.storage.volume_delete.requested", map[string]any{"node_id": node, "name": name})
			defer s.auditOutcome(ar, "platform.storage.volume_delete", func() map[string]any {
				meta := map[string]any{"node_id": node, "name": name}
				switch {
				case err != nil:
					meta["error"] = mapError(err).Message
				case v != nil && v.SizeBytes < 0:
					meta["size_bytes"], meta["size_unknown"] = 0, true
				case v != nil:
					meta["size_bytes"] = v.SizeBytes
				}
				return meta
			})
		}
		v, err = s.d.SystemStorage.StorageDeleteVolume(r.Context(), node, name, req.Confirm, dryRun)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
}
