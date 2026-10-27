package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/updates"
)

// Updates is the self-update manager (*updates.Manager, ARCHITECTURE §19). Every route is for
// platform admins only; the manager audits the writes in the platform org.
type Updates interface {
	Status(ctx context.Context) updates.Status
	Check(ctx context.Context) updates.Status
	AppInstallations(ctx context.Context) (updates.AppInstallations, error)
	UpdateSettings(ctx context.Context, p updates.SettingsPatch, actor string) (updates.Status, error)
	SetToken(ctx context.Context, token, actor string) (updates.Status, error)
	ClearToken(ctx context.Context, actor string) (updates.Status, error)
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
	var ce *updates.CheckError
	if errors.As(err, &ce) {
		return &Error{Status: http.StatusServiceUnavailable, Code: codeUnavailable, Message: ce.Msg}
	}
	var ue *updates.Error
	if errors.As(err, &ue) {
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

func (s *server) getUpdateInstallations(w http.ResponseWriter, r *http.Request) {
	if !s.updatesOr503(w, r) {
		return
	}
	choices, err := s.d.Updates.AppInstallations(r.Context())
	if err != nil {
		s.writeError(w, r, updateError(err))
		return
	}
	writeJSON(w, http.StatusOK, choices)
}

func (s *server) checkUpdates(w http.ResponseWriter, r *http.Request) {
	if !s.updatesOr503(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.d.Updates.Check(r.Context()))
}

func (s *server) patchUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var req updates.SettingsPatch
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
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

func (s *server) putUpdateToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if !s.updatesOr503(w, r) {
		return
	}
	st, err := s.d.Updates.SetToken(r.Context(), req.Token, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, updateError(err))
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) deleteUpdateToken(w http.ResponseWriter, r *http.Request) {
	if !s.updatesOr503(w, r) {
		return
	}
	st, err := s.d.Updates.ClearToken(r.Context(), s.user(r).ID)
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
