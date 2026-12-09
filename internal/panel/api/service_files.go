package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// serviceFileBodySize bounds a put: 64 KiB of content, JSON-escaped.
const serviceFileBodySize = 512 << 10

// serviceFileSecrets is what the file handlers need from *secrets.Box.
type serviceFileSecrets interface {
	EncryptServiceFile(ctx context.Context, f *core.ServiceFile, content []byte) error
}

// serviceFileView is the only shape a config file leaves the server in: never the content, but
// no digest of it either: a hash of a small file is an offline guess oracle. A client detects a
// change by updated_at.
type serviceFileView struct {
	ID            string    `json:"id"`
	EnvironmentID string    `json:"environment_id"`
	ServiceID     string    `json:"service_id"`
	Path          string    `json:"path"`
	Mode          int       `json:"mode"`
	UID           int       `json:"uid"`
	GID           int       `json:"gid"`
	Size          int       `json:"size"`
	UpdatedAt     time.Time `json:"updated_at"`
	UpdatedBy     string    `json:"updated_by"`
}

func viewServiceFile(f *core.ServiceFile) serviceFileView {
	return serviceFileView{ID: f.ID, EnvironmentID: f.EnvironmentID, ServiceID: f.ServiceID, Path: f.Path, Mode: f.Mode, UID: f.UID, GID: f.GID,
		Size: f.Size, UpdatedAt: f.UpdatedAt, UpdatedBy: f.UpdatedBy}
}

// serviceFileScope loads the environment and service of a files route; both must be this
// org's and the same project's, so another org's ID is "not found".
func (s *server) serviceFileScope(r *http.Request) (*core.Environment, *core.Service, error) {
	os := s.org(r)
	env, err := os.Environment(r.Context(), chi.URLParam(r, "env"))
	if err != nil {
		return nil, nil, err
	}
	svc, err := os.Service(r.Context(), chi.URLParam(r, "service"))
	if err != nil {
		return nil, nil, err
	}
	if svc.ProjectID != env.ProjectID || svc.Deleting {
		return nil, nil, notFound("service")
	}
	return env, svc, nil
}

func (s *server) listServiceFiles(w http.ResponseWriter, r *http.Request) {
	env, svc, err := s.serviceFileScope(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	files, err := s.org(r).ServiceFiles(r.Context(), env.ID, svc.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]serviceFileView, len(files))
	for i := range files {
		out[i] = viewServiceFile(&files[i])
	}
	writeJSON(w, http.StatusOK, items(out))
}

type putServiceFileReq struct {
	Path    string  `json:"path"`
	Content *string `json:"content"`
	Mode    *int    `json:"mode"`
	UID     int     `json:"uid"`
	GID     int     `json:"gid"`
}

// putServiceFile creates or replaces one file by path. The change takes effect at the next
// deployment, like a variable.
func (s *server) putServiceFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	box, ok := s.d.Secrets.(serviceFileSecrets)
	if !ok {
		s.writeError(w, r, unavailable("secrets"))
		return
	}
	os := s.org(r)
	env, svc, err := s.serviceFileScope(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	// A database that runs as cluster members (every Postgres, MySQL, Redis and MongoDB, with or
	// without replicas, and a Valkey or D2 with several) starts from its own member spec, which
	// carries no config files: refuse instead of storing files nothing ever writes.
	if databases.Replicated(svc) {
		s.writeError(w, r, invalid("service", "config files are not supported on this database: it starts as cluster members, which are never given config files"))
		return
	}
	if svc.Kind == core.ServiceKindStatic {
		s.writeError(w, r, invalid("service", "config files are not supported on static site services"))
		return
	}
	if svc.Source.Type == core.SourceWorker {
		s.writeError(w, r, invalid("service", "config files are not supported on Worker services"))
		return
	}
	var req putServiceFileReq
	if err := decode(w, r, &req, serviceFileBodySize); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Content == nil {
		s.writeError(w, r, invalid("content", "content is required"))
		return
	}
	mode := core.DefaultServiceFileMode
	if req.Mode != nil {
		mode = *req.Mode
	}
	if err := core.ValidateServiceFile(req.Path, mode, req.UID, req.GID, len(*req.Content)); err != nil {
		s.writeError(w, r, invalid("path", err.Error()))
		return
	}
	if err := core.CheckServiceFileVolumes(req.Path, svc.Volumes); err != nil {
		s.writeError(w, r, invalid("path", err.Error()))
		return
	}
	f := &core.ServiceFile{OrgID: os.OrgID(), ProjectID: env.ProjectID, EnvironmentID: env.ID, ServiceID: svc.ID, Path: req.Path,
		Mode: mode, UID: req.UID, GID: req.GID, UpdatedBy: s.user(r).ID, UpdatedAt: s.now()}
	if err := box.EncryptServiceFile(ctx, f, []byte(*req.Content)); err != nil {
		s.writeError(w, r, err)
		return
	}
	// Serialize writes per org so concurrent puts cannot race past the 16-file / 256-KiB /
	// parent-child path invariants (under PostgreSQL READ COMMITTED) or a concurrent patchService
	// adding an overlapping volume.
	unlock := lockQuota(os.OrgID())
	cur, err := os.Service(ctx, svc.ID)
	if err == nil {
		if cur.ProjectID != env.ProjectID || cur.Deleting {
			err = notFound("service")
		} else if cur.Kind == core.ServiceKindStatic {
			err = invalid("service", "config files are not supported on static site services")
		} else if cur.Source.Type == core.SourceWorker {
			err = invalid("service", "config files are not supported on Worker services")
		} else if verr := core.CheckServiceFileVolumes(req.Path, cur.Volumes); verr != nil {
			err = invalid("path", verr.Error())
		} else {
			err = os.SetServiceFile(ctx, f)
		}
	}
	unlock()
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "service_file.set", "service_file:"+f.ID, map[string]any{"path": f.Path, "environment_id": env.ID, "service_id": svc.ID, "size": f.Size})
	writeJSON(w, http.StatusOK, viewServiceFile(f))
}

// checkServiceFileVolumeOverlap refuses a volume list change when any saved config file of svc
// in any non-deleted environment overlaps one of the new volume mount paths.
func checkServiceFileVolumeOverlap(ctx context.Context, os store.OrgStore, svc *core.Service) error {
	envs, err := os.Environments(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	for _, e := range envs {
		if e.Status == core.EnvDeleted {
			continue
		}
		files, err := os.ServiceFiles(ctx, e.ID, svc.ID)
		if err != nil {
			return err
		}
		for _, f := range files {
			if verr := core.CheckServiceFileVolumes(f.Path, svc.Volumes); verr != nil {
				return invalid("volumes", fmt.Sprintf("config file %s in environment %s: %v", f.Path, e.Name, verr))
			}
		}
	}
	return nil
}

func (s *server) deleteServiceFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	env, svc, err := s.serviceFileScope(r)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.checkEnvWrite(r, env); err != nil {
		s.writeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "file")
	f, err := os.ServiceFile(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if f.EnvironmentID != env.ID || f.ServiceID != svc.ID {
		s.writeError(w, r, notFound("service file"))
		return
	}
	if err := os.DeleteServiceFile(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "service_file.delete", "service_file:"+id, map[string]any{"path": f.Path, "environment_id": env.ID, "service_id": svc.ID})
	noContent(w)
}
