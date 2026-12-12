package api

import (
	"cmp"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/staticbundle"
	"github.com/go-chi/chi/v5"
)

func workspacePath(raw string) (string, error) {
	const home = "/home/user"
	if raw == home || raw == "." || raw == home+"/" {
		return home, nil
	}
	raw = strings.TrimSuffix(strings.TrimPrefix(raw, home+"/"), "/")
	rel, err := staticbundle.CleanPath(raw)
	if err != nil {
		return "", invalid("path", "select a file or folder under /home/user")
	}
	return home + "/" + rel, nil
}

func (s *server) publishSandboxStatic(w http.ResponseWriter, r *http.Request) {
	if err := s.bearerNeeds(r, oauth.ScopeDeploy); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Sandboxes == nil {
		s.writeError(w, r, unavailable("sandboxes"))
		return
	}
	ctx := r.Context()
	scoped := s.org(r)
	box, err := s.d.Sandboxes.Get(ctx, scoped.OrgID(), chi.URLParam(r, "sandbox"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if box.OrgID != scoped.OrgID() {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	if box.ProjectID != "" {
		if _, err := scoped.Project(ctx, box.ProjectID); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	if box.Status != core.SandboxRunning {
		s.writeError(w, r, conflict("start the sandbox before publishing"))
		return
	}
	if s.d.ExportArtifact == nil {
		s.writeError(w, r, unavailable("sandbox artifact export"))
		return
	}
	var req struct {
		Path      string `json:"path"`
		Project   string `json:"project_id"`
		Service   string `json:"service_id"`
		Name      string `json:"name"`
		Env       string `json:"env"`
		Message   string `json:"message"`
		TTL       *int64 `json:"ttl_seconds"`
		AutoEvumi *bool  `json:"auto_evumi"`
		Viewer    *bool  `json:"auto_viewer"`
		Listing   *bool  `json:"directory_listing"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	file, err := workspacePath(req.Path)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var svc *core.Service
	if req.Service != "" {
		svc, err = scoped.Service(ctx, req.Service)
		if err == nil && req.Project != "" && svc.ProjectID != req.Project {
			err = core.ErrNotFound
		}
	} else {
		project := cmp.Or(req.Project, box.ProjectID)
		if project == "" {
			s.writeError(w, r, invalid("project_id", "choose a project for this artifact"))
			return
		}
		name := req.Name
		if name == "" {
			name = trimSlug(cmp.Or(slugify(path.Base(file)), "artifact"), maxSlug-6) + "-" + ids.Random(5)
		}
		svc, err = s.newArtifactService(r, project, name, nil)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if !core.CanEditArchitecture(s.effectiveRole(r, svc.ProjectID)) {
		s.writeError(w, r, forbidden("requires engineer access in the destination project"))
		return
	}
	if req.Env != "" {
		envs, err := scoped.Environments(ctx, svc.ProjectID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		for _, env := range envs {
			if env.Name == req.Env {
				req.Env = env.ID
				break
			}
		}
	}
	if !s.allowSandboxFileOp(w, r) {
		return
	}
	s.publishArtifact(w, r, svc, staticPublish{create: req.Service == "", sandbox: box, sandboxPath: file, Environment: req.Env, Message: cmp.Or(req.Message, "Publish from sandbox"), TTL: req.TTL, AutoEvumi: req.AutoEvumi, Viewer: req.Viewer, Listing: req.Listing}, false)
}

func (s *server) packSandbox(ctx context.Context, box *core.Sandbox, file, dest string, opts staticbundle.PackOptions) (*staticbundle.PackResult, error) {
	var pack *staticbundle.PackResult
	err := s.d.ExportArtifact(ctx, box, file, func(src io.Reader, archive bool) error {
		if archive {
			gz, err := gzip.NewReader(src)
			if err != nil {
				return err
			}
			defer gz.Close()
			opts.StripSingleRoot, opts.PromoteSingleHTML = false, false
			pack, err = staticbundle.PackTar(gz, dest, opts)
			return err
		}
		data, err := io.ReadAll(io.LimitReader(src, staticbundle.MaxFileBytes+1))
		if err != nil {
			return err
		}
		pack, err = staticbundle.PackMemoryFiles([]staticbundle.MemoryFile{{Path: path.Base(file), Data: data}}, dest, opts)
		return err
	})
	if err != nil || pack == nil {
		return nil, invalid("path", "could not publish this sandbox path; check the files, limits and node version")
	}
	return pack, nil
}
