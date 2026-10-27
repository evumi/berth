package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/workerbundle"
	"github.com/go-chi/chi/v5"
)

type workerWrite struct {
	Revision     string             `json:"revision"`
	Files        []store.WorkerFile `json:"files"`
	Dependencies map[string]string  `json:"dependencies"`
	Database     string             `json:"database"`
}
type workerView struct {
	*store.WorkerDocument
	Service serviceView `json:"service"`
}

func workerSnapshot(req workerWrite) (*store.WorkerDocument, error) {
	if req.Database == "" {
		req.Database = "sqlite"
	}
	files := map[string]string{}
	for _, f := range req.Files {
		if _, ok := files[f.Path]; ok {
			return nil, invalid("files", "duplicate file path")
		}
		files[f.Path] = f.Content
	}
	if _, err := workerbundle.Validate(workerbundle.Source{Files: files, Dependencies: req.Dependencies, Database: req.Database}); err != nil {
		return nil, invalid("files", err.Error())
	}
	sort.Slice(req.Files, func(i, j int) bool { return req.Files[i].Path < req.Files[j].Path })
	if req.Dependencies == nil {
		req.Dependencies = map[string]string{}
	}
	req.Revision = ""
	raw, _ := json.Marshal(req)
	sum := sha256.Sum256(raw)
	return &store.WorkerDocument{Revision: hex.EncodeToString(sum[:]), Files: req.Files, Dependencies: req.Dependencies, Database: req.Database}, nil
}
func starterWorker(database string) workerWrite {
	req := workerWrite{Database: database, Dependencies: map[string]string{}, Files: []store.WorkerFile{
		{Path: "functions/index.ts", Content: "import type { FunctionContext } from '@evumi/berth/worker';\nimport { greeting } from '@/lib/greeting';\n\nexport function GET(ctx: FunctionContext) {\n  return { message: greeting(ctx.query.get('name') ?? 'world') };\n}\n"},
		{Path: "lib/greeting.ts", Content: "export const greeting = (name: string) => `Hello, ${name}!`;\n"},
		{Path: "__interceptor__.ts", Content: "import type { FunctionContext, Next, WorkerRuntime } from '@evumi/berth/worker';\n\nexport function onStart(runtime: WorkerRuntime) {\n  runtime.state.set('requests', 0);\n}\n\nexport default async function (ctx: FunctionContext, next: Next) {\n  ctx.runtime.state.set('requests', Number(ctx.runtime.state.get('requests') ?? 0) + 1);\n  const response = await next(ctx);\n  const headers = new Headers(response.headers);\n  headers.set('X-Request-Id', crypto.randomUUID());\n  return new Response(response.body, { status: response.status, statusText: response.statusText, headers });\n}\n"},
	}}
	dbSource := "import { openBunDocumentStore } from '@evumi/berth/documents/bun';\n\nexport const db = await openBunDocumentStore(Bun.env.BERTH_SQLITE_PATH ?? '/data/worker.sqlite');\n"
	if database == "libsql" {
		req.Dependencies["@libsql/client"] = "0.17.4"
		dbSource = "import { openLibSQLDocumentStore } from '@evumi/berth/documents/libsql';\n\nexport const db = await openLibSQLDocumentStore({\n  url: Bun.env.LIBSQL_URL!,\n  authToken: Bun.env.LIBSQL_AUTH_TOKEN,\n});\n"
	}
	req.Files = append(req.Files, store.WorkerFile{Path: "lib/db.ts", Content: dbSource})
	return req
}
func workerService(svc *core.Service, database string) {
	svc.Source = core.Source{Type: core.SourceWorker}
	svc.Port = 3000
	svc.Public = true
	svc.Replicas = 1
	svc.Command = nil
	svc.VolumeOverlap = false
	svc.Strategy = core.StrategyRecreate
	svc.Stateful = true
	// A stable named volume is reserved even for remote mode, so versions cannot accidentally
	// inherit another environment's data and later changes never remove an existing volume.
	svc.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	svc.Health.Path = "/__berth/health"
}
func (s *server) workerView(ctx context.Context, os store.OrgStore, d *store.WorkerDocument) (workerView, error) {
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return workerView{}, err
	}
	view := workerView{WorkerDocument: d, Service: serviceView{Service: *svc, Environments: []envStatus{}}}
	envs, err := os.Environments(ctx, d.ProjectID)
	if err != nil {
		return view, err
	}
	for _, env := range envs {
		if env.Status == core.EnvDeleted {
			continue
		}
		e, err := s.envSummary(ctx, os, svc, &env)
		if err != nil {
			return view, err
		}
		view.Service.Environments = append(view.Service.Environments, e)
	}
	return view, nil
}
func (s *server) getWorker(w http.ResponseWriter, r *http.Request) {
	os := s.org(r)
	d, err := os.WorkerDocument(r.Context(), chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.workerView(r.Context(), os, d)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, v)
}
func (s *server) createWorker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	p, err := os.Project(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Database string `json:"database"`
	}
	if err = decode(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	d, err := workerSnapshot(starterWorker(req.Database))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	d.ProjectID = p.ID
	unlock := lockQuota(os.OrgID())
	defer unlock()
	if _, err = os.WorkerDocument(ctx, p.ID); err == nil {
		s.writeError(w, r, conflict("this project already has a Worker"))
		return
	} else if !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	svc := core.Service{ProjectID: p.ID, Name: "Worker", Slug: "worker", Resources: core.Resources{CPUMilli: 250, MemoryMB: 128}}
	workerService(&svc, d.Database)
	svc.Defaults()
	if err = s.checkQuota(ctx, os, &svc, true); err != nil {
		s.writeError(w, r, err)
		return
	}
	envs, err := os.Environments(ctx, p.ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var reusePreview bool
	usedNames := map[string]bool{}
	for _, env := range envs {
		usedNames[env.Name] = true
		if env.Name == "preview" && env.Kind == core.EnvPreview && env.PRNumber == 0 && env.PRRepoID == 0 && env.Status == core.EnvActive {
			reusePreview = true
		}
	}
	previewName := "preview"
	if !reusePreview {
		for n := 2; usedNames[previewName]; n++ {
			previewName = fmt.Sprintf("preview-%d", n)
		}
		if err = s.quotaChecker().CheckPreview(ctx, os); err != nil {
			s.writeError(w, r, quotaError(err))
			return
		}
	}
	err = s.d.Store.Tx(ctx, func(st store.Store) error {
		tx := st.Org(os.OrgID())
		if err := tx.CreateService(ctx, &svc); err != nil {
			return err
		}
		d.ServiceID = svc.ID
		if err := tx.PutWorkerDocument(ctx, d, ""); err != nil {
			return err
		}
		if reusePreview {
			return nil
		}
		return tx.CreateEnvironment(ctx, &core.Environment{ProjectID: p.ID, Kind: core.EnvPreview, Name: previewName, Status: core.EnvActive, LastActive: s.now()})
	})
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "worker.create", "project:"+p.ID, map[string]any{"service_id": svc.ID})
	v, err := s.workerView(ctx, os, d)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}
func (s *server) putWorker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	cur, err := os.WorkerDocument(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req workerWrite
	if err = decode(w, r, &req, 8<<20); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Database == "" {
		req.Database = cur.Database
	}
	if req.Database != cur.Database {
		s.writeError(w, r, invalid("database", "database mode is fixed at project creation; migrate data explicitly before creating a different Worker"))
		return
	}
	d, err := workerSnapshot(req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	d.ProjectID, d.ServiceID = cur.ProjectID, cur.ServiceID
	if err = os.PutWorkerDocument(ctx, d, req.Revision); err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, os, "worker.save", "project:"+d.ProjectID, map[string]any{"revision": d.Revision})
	d, err = os.WorkerDocument(ctx, d.ProjectID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v, err := s.workerView(ctx, os, d)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, v)
}
func (s *server) workerVersions(w http.ResponseWriter, r *http.Request) {
	vs, err := s.org(r).WorkerVersions(r.Context(), chi.URLParam(r, "project"), 30)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, 200, items(vs))
}
func (s *server) getWorkerRevision(w http.ResponseWriter, r *http.Request) {
	doc, err := s.org(r).WorkerRevision(r.Context(), chi.URLParam(r, "project"), chi.URLParam(r, "revision"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}
func (s *server) deployWorker(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	os := s.org(r)
	doc, err := os.WorkerDocument(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		EnvironmentID      string `json:"environment_id"`
		Revision           string `json:"revision"`
		SourceDeploymentID string `json:"source_deployment_id"`
	}
	if err = decode(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Revision != "" {
		doc, err = os.WorkerRevision(ctx, doc.ProjectID, req.Revision)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	svc, err := os.Service(ctx, doc.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.envForService(ctx, os, svc, req.EnvironmentID)
	if err == nil {
		err = deployableEnv(env)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Deploys == nil {
		s.writeError(w, r, unavailable("deployment orchestrator"))
		return
	}
	d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, CommitSHA: doc.Revision, Trigger: "manual", CreatedBy: s.user(r).ID}
	if req.SourceDeploymentID != "" {
		src, e := os.Deployment(ctx, req.SourceDeploymentID)
		if e != nil {
			s.writeError(w, r, e)
			return
		}
		if src.ServiceID != svc.ID {
			s.writeError(w, r, core.ErrNotFound)
			return
		}
		sourceEnv, e := os.Environment(ctx, src.EnvironmentID)
		if e != nil {
			s.writeError(w, r, e)
			return
		}
		live, e := os.LiveDeployment(ctx, svc.ID, src.EnvironmentID)
		if sourceEnv.Kind != core.EnvPreview || env.Kind != core.EnvProduction || e != nil || live.ID != src.ID || src.Image == "" || src.CommitSHA != doc.Revision || src.Status != core.DeployLive {
			s.writeError(w, r, conflict("promote a ready live preview of the selected revision to production"))
			return
		}
		d.Image, d.RollbackOf, d.Trigger = src.Image, src.ID, "promote"
	}
	created, err := s.ensureGeneratedDomain(ctx, os, svc, env)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err = s.enqueue(r, os, d); err != nil {
		s.writeError(w, r, err)
		return
	}
	if created {
		s.routesChanged(ctx)
	}
	s.audit(r, os, "worker.deploy", "deployment:"+d.ID, map[string]any{"revision": doc.Revision, "environment_id": env.ID})
	writeJSON(w, http.StatusCreated, d)
}
func (s *server) invokeWorker(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	os := s.org(r)
	doc, err := os.WorkerDocument(ctx, chi.URLParam(r, "project"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		EnvironmentID string            `json:"environment_id"`
		Method        string            `json:"method"`
		Path          string            `json:"path"`
		Headers       map[string]string `json:"headers"`
		Body          string            `json:"body"`
	}
	if err = decode(w, r, &req, 2<<20); err != nil {
		s.writeError(w, r, err)
		return
	}
	switch req.Method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
	default:
		s.writeError(w, r, invalid("method", "unsupported HTTP method"))
		return
	}
	u, e := url.ParseRequestURI(req.Path)
	if e != nil || !strings.HasPrefix(req.Path, "/") || strings.HasPrefix(req.Path, "//") || u.Host != "" || u.Scheme != "" || u.Fragment != "" || strings.HasPrefix(u.Path, "/__berth") || len(req.Body) > 1<<20 || len(req.Headers) > 64 {
		s.writeError(w, r, invalid("path", "use a function path in this project (body limit 1 MiB)"))
		return
	}
	svc, err := os.Service(ctx, doc.ServiceID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	env, err := s.envForService(ctx, os, svc, req.EnvironmentID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var inst *core.Instance
	live, err := os.LiveDeployment(ctx, svc.ID, env.ID)
	if err == nil {
		instances, e := os.Instances(ctx, live.ID)
		if e != nil {
			s.writeError(w, r, e)
			return
		}
		for i := range instances {
			if instances[i].State == core.InstanceHealthy && instances[i].ContainerID != "" && instances[i].BackendAddr != "" {
				inst = &instances[i]
				break
			}
		}
	} else if !errors.Is(err, core.ErrNotFound) {
		s.writeError(w, r, err)
		return
	}
	if inst == nil || s.d.DatabaseAgent == nil {
		s.writeError(w, r, unavailable("running Worker instance"))
		return
	}
	res, err := s.d.DatabaseAgent.Send(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_InvokeWorkerHttp{InvokeWorkerHttp: &agentpb.InvokeHTTP{ExpectedContainerId: inst.ContainerID, BackendAddr: inst.BackendAddr, Method: req.Method, Path: req.Path, Headers: req.Headers, Body: []byte(req.Body), TimeoutMs: 30000}}})
	if err != nil || !res.GetOk() || res.GetInvokeHttp() == nil || res.GetInvokeHttp().GetContainerId() != inst.ContainerID {
		s.writeError(w, r, unavailable("Worker invocation; check instance and node agent"))
		return
	}
	out := res.GetInvokeHttp()
	w.Header().Set("Cache-Control", "no-store")
	s.audit(r, os, "worker.invoke", "service:"+svc.ID, map[string]any{"environment_id": env.ID, "method": req.Method})
	writeJSON(w, 200, map[string]any{"status": out.Status, "duration_ms": out.DurationMs, "body": string(out.BodySnippet), "error": out.Error, "headers": out.Headers, "truncated": len(out.BodySnippet) >= 4096})
}
