package api

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/staticbundle"
	"github.com/go-chi/chi/v5"
)

func (s *server) snapshotFor(r *http.Request, d *core.Deployment) (*core.StaticBundle, error) {
	if d == nil || d.StaticBundleID == "" {
		return nil, core.ErrNotFound
	}
	b, err := s.org(r).StaticBundle(r.Context(), d.StaticBundleID)
	if err != nil {
		return nil, err
	}
	if b.ServiceID != d.ServiceID || b.EnvironmentID != d.EnvironmentID || b.SHA256 != d.StaticBundleSHA256 {
		return nil, core.ErrNotFound
	}
	if s.d.StaticStore == nil {
		return nil, unavailable("static site storage")
	}
	return b, nil
}

func (s *server) patchSnapshot(w http.ResponseWriter, r *http.Request, in *staticPublish, live *core.Deployment, dest string, opts staticbundle.PackOptions) (*staticbundle.PackResult, error) {
	b, err := s.snapshotFor(r, live)
	if err != nil {
		return nil, err
	}
	files, err := decodeArtifactFiles(in.Upsert)
	if err != nil {
		return nil, err
	}
	var pack *staticbundle.PackResult
	err = s.inspectStatic(r.Context(), w, b, func(name string) error {
		original, err := staticbundle.Open(name)
		if err != nil {
			return err
		}
		defer original.Close()
		pack, err = original.Patch(dest, files, in.Delete, opts)
		if err != nil {
			return err
		}
		changes := staticbundle.Compare(original.Manifest().Files, pack.Manifest.Files)
		in.diff = &changes
		return nil
	})
	return pack, err
}

func writePatchLog(log *strings.Builder, d staticbundle.Diff) string {
	summary := fmt.Sprintf("+%d added / ~%d modified / -%d deleted", len(d.Added), len(d.Modified), len(d.Removed))
	fmt.Fprintf(log, "==> Patch\n%s\n", summary)
	// Leave room in the retained 1 MiB log for staging and live events.
	for _, group := range [][]staticbundle.Change{d.Added, d.Modified, d.Removed} {
		for _, c := range group {
			var line string
			switch {
			case c.BeforeSize == nil:
				line = fmt.Sprintf("+ %q (%d bytes)\n", c.Path, *c.AfterSize)
			case c.AfterSize == nil:
				line = fmt.Sprintf("- %q (%d bytes)\n", c.Path, *c.BeforeSize)
			default:
				line = fmt.Sprintf("~ %q (%d -> %d bytes)\n", c.Path, *c.BeforeSize, *c.AfterSize)
			}
			if log.Len()+len(line) > 512<<10 {
				log.WriteString("Remaining paths omitted. Use static diff for the full list.\n")
				return summary
			}
			log.WriteString(line)
		}
	}
	return summary
}

func (s *server) staticDiff(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	svc := chi.URLParam(r, "service")
	scoped := s.org(r)
	if _, err := scoped.Service(r.Context(), svc); err != nil {
		s.writeError(w, r, err)
		return
	}
	read := func(param string) (map[string]staticbundle.FileMeta, error) {
		id := r.URL.Query().Get(param)
		if id == "" {
			return nil, invalid(param, "deployment ID required")
		}
		d, err := scoped.Deployment(r.Context(), id)
		if err != nil {
			return nil, err
		}
		if d.ServiceID != svc {
			return nil, core.ErrNotFound
		}
		b, err := s.snapshotFor(r, d)
		if err != nil {
			return nil, err
		}
		if ok, wait := s.staticReads.allowAll(s.now(), "org:"+b.OrgID, "user:"+s.user(r).ID); !ok {
			return nil, rateLimited(w, wait, "too many static file requests")
		}
		snap, err := s.manifestFor(w, r, b, id)
		if err != nil {
			return nil, err
		}
		files := make(map[string]staticbundle.FileMeta, len(snap.Files))
		for _, f := range snap.Files {
			files[f.Path] = f.FileMeta
		}
		return files, nil
	}
	a, err := read("from")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	b, err := read("to")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, staticbundle.Compare(a, b))
}

func (s *server) copySnapshot(w http.ResponseWriter, r *http.Request, d *core.Deployment, dest string) (*staticbundle.PackResult, error) {
	b, err := s.snapshotFor(r, d)
	if err != nil {
		return nil, err
	}
	var pack *staticbundle.PackResult
	err = s.inspectStatic(r.Context(), w, b, func(name string) error {
		m, err := staticbundle.ReadManifest(name)
		if err != nil {
			return err
		}
		src, err := os.Open(name)
		if err != nil {
			return err
		}
		defer src.Close()
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, src)
		closeErr := out.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		pack = &staticbundle.PackResult{Manifest: m, SizeBytes: b.SizeBytes, FileCount: m.FileCount, SHA256: b.SHA256, RulesJSON: []byte(d.StaticRulesJSON)}
		return nil
	})
	return pack, err
}

func (s *server) newArtifactService(r *http.Request, project, name string, sc *core.StaticConfig) (*core.Service, error) {
	scoped := s.org(r)
	if _, err := scoped.Project(r.Context(), project); err != nil {
		return nil, err
	}
	if !core.CanEditArchitecture(s.effectiveRole(r, project)) {
		return nil, forbidden("requires engineer access in the destination project")
	}
	if err := s.bearerNeeds(r, oauth.ScopeServicesWrite); err != nil {
		return nil, err
	}
	org, err := scoped.Get(r.Context())
	if err != nil {
		return nil, err
	}
	svc := &core.Service{ID: ids.NewService(org.Slug), OrgID: scoped.OrgID(), ProjectID: project, Name: name, Slug: slugify(name), CreatedAt: s.now(), Public: true, Kind: core.ServiceKindStatic, Source: core.Source{Type: core.SourceStatic}, Static: sc}
	svc.Defaults()
	if err := s.normalize(svc); err != nil {
		return nil, err
	}
	if err := s.validateArtifact(r.Context(), scoped, svc); err != nil {
		return nil, err
	}
	if err := s.checkDemoService(r, svc); err != nil {
		return nil, err
	}
	return svc, nil
}

func (s *server) forkStatic(w http.ResponseWriter, r *http.Request) {
	if err := s.bearerNeeds(r, oauth.ScopeDeploy); err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Project     string `json:"project_id"`
		Name        string `json:"name"`
		Deployment  string `json:"deployment_id"`
		Environment string `json:"environment_id"`
		Message     string `json:"message"`
		AutoEvumi   *bool  `json:"auto_evumi"`
		TTL         *int64 `json:"ttl_seconds"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx := r.Context()
	scoped := s.org(r)
	src, err := scoped.Service(ctx, chi.URLParam(r, "service"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if src.Kind != core.ServiceKindStatic {
		s.writeError(w, r, invalid("service", "only static sites can be forked"))
		return
	}
	var dep *core.Deployment
	if req.Deployment != "" {
		dep, err = scoped.Deployment(ctx, req.Deployment)
	} else {
		var env *core.Environment
		env, err = resolveStaticUploadEnv(ctx, s, scoped, src, req.Environment)
		if err == nil {
			dep, err = scoped.LiveDeployment(ctx, src.ID, env.ID)
		}
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if dep == nil || dep.ServiceID != src.ID || dep.StaticBundleID == "" || req.Environment != "" && dep.EnvironmentID != req.Environment {
		s.writeError(w, r, core.ErrNotFound)
		return
	}
	// Copy presentation and routing rules, never project storage, writable
	// state, service proxies, build commands or credentials.
	sc := core.DefaultStaticConfig()
	if cfg := src.Static; cfg != nil {
		sc.ArtifactKind, sc.Title, sc.Description, sc.Tags = cfg.ArtifactKind, cfg.Title, cfg.Description, cfg.Tags
		sc.SPAFallback, sc.CleanURLs, sc.NotFoundPage = cfg.SPAFallback, cfg.CleanURLs, cfg.NotFoundPage
		sc.AutoViewer, sc.DirectoryListing = cfg.AutoViewer, cfg.DirectoryListing
		sc.Redirects, sc.Headers = cfg.Redirects, cfg.Headers
	}
	svc, err := s.newArtifactService(r, cmp.Or(req.Project, src.ProjectID), req.Name, sc)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	svc.Public = src.Public
	s.publishArtifact(w, r, svc, staticPublish{create: true, fork: dep, AutoEvumi: req.AutoEvumi, TTL: req.TTL, Message: cmp.Or(req.Message, "Remix "+src.Name)}, false)
}
