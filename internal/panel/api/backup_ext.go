package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	backupDownloadsPerMinute    = 10
	backupKeyRotationsPerMinute = 5
)

// backupExtRoutes registers backup encryption, volume backup settings, one-click restore, and
// secure backup download endpoints inside /orgs/{org}.
func (s *server) backupExtRoutes(r chi.Router) {
	owner := s.mw.RequireRole(core.RoleOwner)

	r.With(owner).Post("/backup-target/encryption", s.setBackupEncryption)

	r.Get("/projects/{project}/backup-settings", s.getProjectBackupSettings)
	r.Get("/services/{service}/backup-settings", s.getServiceBackupSettings)
	r.With(s.requireArch).Put("/services/{service}/backup-settings", s.putServiceBackupSettings)

	r.With(owner).Post("/services/{service}/backups/{backup}/restore", s.restoreBackup)
	r.Get("/services/{service}/backups/{backup}/restores", s.listBackupRestores)
	r.Get("/services/{service}/backups/{backup}/restores/{restore}", s.getBackupRestore)

	r.With(owner).Post("/services/{service}/backups/{backup}/download", s.prepareBackupDownload)
	r.With(owner).Get("/services/{service}/backups/{backup}/download/{token}", s.streamBackupDownload)
}

// The first database has no service settings yet. Project members only need
// to know whether a target exists, even when they cannot read the target.
func (s *server) getProjectBackupSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org := s.org(r)
	if _, err := org.Project(ctx, chi.URLParam(r, "project")); err != nil {
		s.writeError(w, r, err)
		return
	}
	_, err := org.BackupTarget(ctx)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"target_configured": err == nil})
}

// backupableService loads svc through the org-scoped store first (hard rule 2) and verifies
// that it supports backups (database or ordinary service with named volumes).
func (s *server) backupableService(r *http.Request) (*core.Service, error) {
	svc, err := s.org(r).Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		return nil, err
	}
	if !backups.IsBackupable(svc) {
		if svc.SharesVolumes() {
			return nil, invalid("", "this service's volumes are shared from another service and are backed up with it; back up that service")
		}
		return nil, invalid("", "only database services or services with named volumes support backups")
	}
	return svc, nil
}

func (s *server) backupTargetView(r *http.Request, os store.OrgStore, t *store.BackupTarget) backups.View {
	var key *store.OrgBackupKey
	if k, err := os.LatestOrgBackupKey(r.Context()); err == nil {
		key = k
	}
	return backups.ViewWithKey(t, key)
}

func (s *server) setBackupEncryption(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	var req struct {
		Passphrase string `json:"passphrase"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	if _, err := os.BackupTarget(r.Context()); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			s.writeError(w, r, p2Error(backups.ErrNoTarget))
			return
		}
		s.writeError(w, r, err)
		return
	}
	if ok, wait := s.backupKeyRotations.allowAll(s.now(), "user:"+s.user(r).ID, "org:"+os.OrgID()); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many backup encryption key rotations; wait before retrying"))
		return
	}
	key, err := s.d.P2.Backups.SetEncryptionPassphrase(r.Context(), os.OrgID(), s.user(r).ID, req.Passphrase)
	req.Passphrase = ""
	if err != nil {
		s.writeError(w, r, p2Error(err))
		return
	}
	s.audit(r, os, "backup_encryption.set", "org:"+os.OrgID(), map[string]any{"key_version": key.KeyVersion})
	v, err := s.d.P2.Backups.TargetView(r.Context(), os.OrgID())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) getServiceBackupSettings(w http.ResponseWriter, r *http.Request) {
	svc, err := s.backupableService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	v, err := s.d.P2.Backups.GetServiceBackupSettings(r.Context(), s.org(r).OrgID(), svc.ID, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) putServiceBackupSettings(w http.ResponseWriter, r *http.Request) {
	svc, err := s.backupableService(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	var req backups.ServiceBackupSettingsInput
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	os := s.org(r)
	st, err := s.d.P2.Backups.PutServiceBackupSettings(r.Context(), os.OrgID(), svc.ID, req)
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	s.audit(r, os, "backup.settings", "service:"+svc.ID, map[string]any{
		"consistency_mode": st.ConsistencyMode,
		"exclude_globs":    len(st.ExcludeGlobs),
	})
	v, err := s.d.P2.Backups.GetServiceBackupSettings(r.Context(), os.OrgID(), svc.ID, r.URL.Query().Get("environment"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) restoreBackup(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	backupID := chi.URLParam(r, "backup")
	bak, err := os.Backup(r.Context(), backupID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if bak.ServiceID != svc.ID {
		s.writeError(w, r, notFound("backup"))
		return
	}

	var req struct {
		// Database restore fields
		Name    string `json:"name"`
		Version string `json:"version"`
		// Volume restore fields
		Confirm        string `json:"confirm"`
		Mode           string `json:"mode"`
		NewServiceName string `json:"new_service_name"`
		// Shared
		TargetNodeID string `json:"target_node_id"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}

	var v *backups.BackupRestoreView
	if databases.IsDatabase(svc) {
		v, err = s.d.P2.Backups.RestoreDatabase(r.Context(), os.OrgID(), svc.ID, bak.ID, backups.DBRestoreInput{
			Name:         req.Name,
			Version:      req.Version,
			TargetNodeID: req.TargetNodeID,
			By:           s.user(r).ID,
		})
	} else {
		newName := req.NewServiceName
		if newName == "" {
			newName = req.Name
		}
		v, err = s.d.P2.Backups.RestoreVolume(r.Context(), os.OrgID(), svc.ID, bak.ID, backups.VolumeRestoreInput{
			Confirm:        req.Confirm,
			Mode:           req.Mode,
			TargetNodeID:   req.TargetNodeID,
			NewServiceName: newName,
			By:             s.user(r).ID,
		})
	}
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	s.audit(r, os, "backup.restore", "service:"+svc.ID, map[string]any{
		"backup_id":         bak.ID,
		"restore_id":        v.ID,
		"kind":              v.Kind,
		"target_service_id": v.TargetServiceID,
		"target_node_id":    v.TargetNodeID,
		"new_generation":    v.NewGeneration,
	})
	writeJSON(w, http.StatusAccepted, v)
}

func (s *server) listBackupRestores(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, 200)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	list, err := s.d.P2.Backups.ListBackupRestores(r.Context(), os.OrgID(), svc.ID, chi.URLParam(r, "backup"), limit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, items(list))
}

func (s *server) getBackupRestore(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	v, err := s.d.P2.Backups.GetBackupRestore(r.Context(), os.OrgID(), svc.ID, chi.URLParam(r, "backup"), chi.URLParam(r, "restore"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) prepareBackupDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	backupID := chi.URLParam(r, "backup")
	bak, err := os.Backup(r.Context(), backupID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if bak.ServiceID != svc.ID {
		s.writeError(w, r, notFound("backup"))
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	var req backups.DownloadInput
	if r.ContentLength != 0 {
		if err := decode(w, r, &req, defaultBodyLimit); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if ok, wait := s.backupDownloads.allowAll(s.now(), "user:"+s.user(r).ID, "backup:"+os.OrgID()+"|"+bak.ID); !ok {
		s.writeError(w, r, rateLimited(w, wait, "too many backup downloads; wait before retrying"))
		return
	}
	resp, err := s.d.P2.Backups.PrepareDownload(r.Context(), os.OrgID(), svc.ID, bak.ID, s.user(r).ID, req)
	if err != nil {
		s.writeError(w, r, s.pitrError(err))
		return
	}
	// Audit without URL or one-time download token.
	s.audit(r, os, "backup.download", "service:"+svc.ID, map[string]any{
		"backup_id": bak.ID,
		"format":    resp.Format,
		"volume":    req.Volume,
		"encrypted": resp.Encrypted,
	})
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) streamBackupDownload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")

	os := s.org(r)
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.P2.Backups == nil {
		s.writeError(w, r, unavailable("backups"))
		return
	}
	backupID := chi.URLParam(r, "backup")
	token := chi.URLParam(r, "token")
	started := false
	err = s.d.P2.Backups.StreamDecryptedDownload(r.Context(), os.OrgID(), svc.ID, backupID, token, s.user(r).ID, func(filename string) io.Writer {
		started = true
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		return w
	})
	if err != nil {
		if !started {
			s.writeError(w, r, s.pitrError(err))
			return
		}
		s.log.Warn("backup decrypted stream interrupted", "org", os.OrgID(), "service", svc.ID, "backup", backupID, "err", err)
		panic(http.ErrAbortHandler)
	}
}
