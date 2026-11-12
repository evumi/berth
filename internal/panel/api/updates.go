package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/updates"
)

// Updates is the self-update manager (*updates.Manager, ARCHITECTURE §19). Every route is for
// platform admins only; the manager audits the writes in the platform org.
type Updates interface {
	Status(ctx context.Context) updates.Status
	Check(ctx context.Context) updates.Status
	UpdateSettings(ctx context.Context, p updates.SettingsPatch, actor string) (updates.Status, error)
	StartUpgrade(ctx context.Context, version string, allowUnsigned bool, actor string) error
	StartAgents(ctx context.Context, nodeIDs []string, actor string) error
}

func (s *server) updatesOr503(w http.ResponseWriter, r *http.Request) bool {
	if s.d.Updates == nil {
		s.writeError(w, r, unavailable("self-update"))
		return false
	}
	return true
}

// updateError turns the manager's refusals into API errors (messages are safe to show and
// never contain the token).
func updateError(err error) error {
	if ce, ok := errors.AsType[*updates.CheckError](err); ok {
		return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable, Message: ce.Msg}
	}
	if ue, ok := errors.AsType[*updates.Error](err); ok {
		switch {
		case errors.Is(ue.Kind, core.ErrConflict):
			return conflict(ue.Msg)
		case errors.Is(ue.Kind, core.ErrInvalid):
			return invalid(ue.Field, ue.Msg)
		}
	}
	return err
}

func (s *server) getUpdates(w http.ResponseWriter, r *http.Request) {
	if !s.updatesOr503(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.d.Updates.Status(r.Context()))
}

func (s *server) checkUpdates(w http.ResponseWriter, r *http.Request) {
	if !s.updatesOr503(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.d.Updates.Check(r.Context()))
}

func (s *server) patchUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req updates.SettingsPatch
	if err := requireJSON(r); err != nil {
		s.writeError(w, r, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, defaultBodyLimit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		s.writeError(w, r, invalid("", "invalid update settings body"))
		return
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		s.writeError(w, r, invalid("", "unexpected data after JSON body"))
		return
	}
	if !s.updatesOr503(w, r) {
		return
	}
	st, err := s.d.Updates.UpdateSettings(r.Context(), req, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, updateError(err))
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) postUpgrade(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version       string `json:"version"`
		AllowUnsigned bool   `json:"allow_unsigned"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Version == "" {
		s.writeError(w, r, invalid("version", "version is required"))
		return
	}
	if !s.updatesOr503(w, r) {
		return
	}
	if err := s.d.Updates.StartUpgrade(r.Context(), req.Version, req.AllowUnsigned, s.user(r).ID); err != nil {
		s.writeError(w, r, updateError(err))
		return
	}
	writeJSON(w, http.StatusAccepted, s.d.Updates.Status(r.Context()))
}

func (s *server) postUpdateAgents(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeIDs []string `json:"node_ids"`
	}
	if err := decodeOptional(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.updatesOr503(w, r) {
		return
	}
	if err := s.d.Updates.StartAgents(r.Context(), req.NodeIDs, s.user(r).ID); err != nil {
		s.writeError(w, r, updateError(err))
		return
	}
	writeJSON(w, http.StatusAccepted, s.d.Updates.Status(r.Context()))
}
