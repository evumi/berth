package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/templates"
)

type appFetcher struct {
	err   error
	calls int
}

func (f *appFetcher) Fetch(_ context.Context, _, _, _, _ string) (*templates.Snapshot, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &templates.Snapshot{Commit: strings.Repeat("c", 40), Files: map[string]string{
		"package.json":         `{"name":"blog","scripts":{"build":"vite build","db:migrate":"bun run migrate.ts"}}`,
		"bun.lock":             "{}",
		"berth.json":           `{"worker":{"framework":"tanstack-start"},"predeploy":["bun","run","db:migrate"]}`,
		"src/routes/index.tsx": "export {}",
	}}, nil
}

func TestTemplateCopiesAnEditableApp(t *testing.T) {
	h, w, _ := p2Harness(t)
	fetcher := &appFetcher{}
	h.s.d.TemplateFetcher = fetcher
	c := w.owner
	install := "/orgs/" + w.orgA + "/projects/" + w.project + "/templates/blog"
	vars := map[string]any{"variables": map[string]string{"ADMIN_EMAILS": "me@example.com", "RESEND_API_KEY": "re_x", "EMAIL_FROM": "blog@example.com"}}

	var dry importResult
	c.must(200, "POST", install+"?dry_run=1", vars, &dry)
	if fetcher.calls != 0 {
		t.Fatal("a dry run must not fetch the template")
	}

	var res importResult
	c.must(201, "POST", install, vars, &res)
	if res.Environment == nil || res.Environment.Kind != core.EnvProduction || res.Preview != nil || res.Commit != strings.Repeat("c", 40) || !res.D2 {
		t.Fatalf("install result %+v", res)
	}
	if res.Deployment == nil || res.Deployment.EnvironmentID != res.Environment.ID {
		t.Fatalf("the app must deploy to production: %+v", res.Deployment)
	}
	root := "/orgs/" + w.orgA + "/projects/" + w.project + "/worker"
	var doc workerView
	c.must(200, "GET", root, nil, &doc)
	if doc.Mode != store.WorkerModeApp || len(doc.Files) != 4 || doc.Service.Source.RepoURL != "" || doc.Service.Stateful || len(doc.Service.Volumes) != 0 {
		t.Fatalf("app document %+v", doc.WorkerDocument)
	}
	if res.Deployment.CommitSHA != doc.Revision {
		t.Fatalf("deployment pins %s, document is %s", res.Deployment.CommitSHA, doc.Revision)
	}
	for _, e := range doc.Service.Environments {
		if e.Name == "preview" {
			t.Fatalf("no manual preview should be created, got %+v", e)
		}
	}

	// The copy is the source now: edit any file, add one, save.
	files := append([]store.WorkerFile{}, doc.Files...)
	for i := range files {
		if files[i].Path == "src/routes/index.tsx" {
			files[i].Content = "export const edited = true"
		}
	}
	files = append(files, store.WorkerFile{Path: "drizzle/0001_tags.sql", Content: "CREATE TABLE tags (id integer);"})
	old := doc.Revision
	c.must(200, "PUT", root, workerWrite{Revision: old, Files: files, Dependencies: map[string]string{}, Database: doc.Database}, &doc)
	if doc.Revision == old || doc.Mode != store.WorkerModeApp || len(doc.Files) != 5 {
		t.Fatalf("saved app %+v", doc.WorkerDocument)
	}
	c.must(422, "PUT", root, workerWrite{Revision: doc.Revision, Files: files, Dependencies: map[string]string{"zod": "3.0.0"}, Database: doc.Database}, nil)
	c.must(422, "PUT", root, workerWrite{Revision: doc.Revision, Files: append(files, store.WorkerFile{Path: "node_modules/x.js", Content: "x"}), Dependencies: map[string]string{}, Database: doc.Database}, nil)
	var dep core.Deployment
	c.must(201, "POST", root+"/deploy", map[string]string{"environment_id": res.Environment.ID}, &dep)
	if dep.CommitSHA != doc.Revision {
		t.Fatalf("publish pins %s, want %s", dep.CommitSHA, doc.Revision)
	}

	// Saving without berth.json is allowed; publishing it is not.
	var kept []store.WorkerFile
	for _, f := range doc.Files {
		if f.Path != "berth.json" {
			kept = append(kept, f)
		}
	}
	c.must(200, "PUT", root, workerWrite{Revision: doc.Revision, Files: kept, Dependencies: map[string]string{}, Database: doc.Database}, &doc)
	c.must(422, "POST", root+"/deploy", map[string]string{"environment_id": res.Environment.ID}, nil)
}

func TestTemplateFetchFailureIs502(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.TemplateFetcher = &appFetcher{err: &templates.FetchError{Msg: "GitHub answered 404 when fetching the template source"}}
	vars := map[string]any{"variables": map[string]string{"ADMIN_EMAILS": "me@example.com", "RESEND_API_KEY": "re_x", "EMAIL_FROM": "blog@example.com"}}
	r := w.owner.must(502, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/blog", vars, nil)
	if !strings.Contains(string(r.body), "template_fetch_failed") {
		t.Fatalf("body %s", r.body)
	}
	w.owner.must(404, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/worker", nil, nil)
}
