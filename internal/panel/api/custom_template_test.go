package api

import (
	"context"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/evumi/berth/internal/panel/store"
)

const customTemplateDoc = `id: try-me
name: Try me
icon: package
category: development
description: {en: e, zh: z}
compose: |
  services:
    web:
      image: nginx:1.27
      ports: ["8080"]
      environment:
        ADMIN_PASSWORD_HASH: ${ADMIN_PASSWORD_HASH}
variables:
  - key: ADMIN_PASSWORD
    description: {en: e, zh: z}
    generate: password
  - key: ADMIN_PASSWORD_HASH
    description: {en: e, zh: z}
    generate: bcrypt
    from: ADMIN_PASSWORD
`

func TestInstallCustomTemplate(t *testing.T) {
	h, w, _ := p2Harness(t)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/custom-template"

	// Platform admins only: an org member (even one who may create services) is refused.
	member := h.login("member@example.com", "member password")
	member.must(403, "POST", path, map[string]any{"template": customTemplateDoc}, nil)
	// A project that does not exist, and a project of another org (one the caller can see in its
	// own org), are not found, never forbidden, and nothing is installed there.
	w.owner.must(404, "POST", "/orgs/"+w.orgA+"/projects/prj_nope/custom-template", map[string]any{"template": customTemplateDoc}, nil)
	var orgB struct {
		ID string `json:"id"`
	}
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other Org"}, &orgB)
	var projB struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "Theirs"}, &projB)
	w.owner.must(404, "POST", "/orgs/"+w.orgA+"/projects/"+projB.Project.ID+"/custom-template", map[string]any{"template": customTemplateDoc}, nil)
	var otherSvcs list[map[string]any]
	w.owner.must(200, "GET", "/orgs/"+orgB.ID+"/projects/"+projB.Project.ID+"/services", nil, &otherSvcs)
	if len(otherSvcs.Items) != 0 {
		t.Fatalf("a custom template reached another org's project: %+v", otherSvcs.Items)
	}

	// Validation errors are the loader's own messages, and nothing is created.
	r := w.owner.do("POST", path, map[string]any{"template": strings.Replace(customTemplateDoc, "from: ADMIN_PASSWORD\n", "", 1)})
	if r.status != 422 || !strings.Contains(string(r.body), "needs from") {
		t.Fatalf("missing from: %d %s", r.status, r.body)
	}
	r = w.owner.do("POST", path, map[string]any{"template": customTemplateDoc + "surprise: 1\n"})
	if r.status != 422 || !strings.Contains(string(r.body), "surprise") {
		t.Fatalf("unknown field: %d %s", r.status, r.body)
	}
	w.owner.must(422, "POST", path, map[string]any{"template": ""}, nil)
	w.owner.must(422, "POST", path, map[string]any{"template": customTemplateDoc, "variables": map[string]string{"NOPE": "1"}}, nil)
	// The body is bounded.
	if r := w.owner.do("POST", path, map[string]any{"template": customTemplateDoc + "#" + strings.Repeat("x", 300<<10)}); r.status != 413 {
		t.Fatalf("oversized body: %d", r.status)
	}

	var dry importResult
	w.owner.must(200, "POST", path+"?dry_run=true", map[string]any{"template": customTemplateDoc, "variables": map[string]string{"ADMIN_PASSWORD": "hunter2"}}, &dry)
	if len(dry.Planned) != 1 || len(dry.Services) != 0 {
		t.Fatalf("dry run %+v", dry)
	}
	var list list[map[string]any]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", nil, &list)
	for _, s := range list.Items {
		if s["name"] == "web" {
			t.Fatal("dry run created a service")
		}
	}

	var res importResult
	body := w.owner.must(201, "POST", path, map[string]any{"template": customTemplateDoc, "variables": map[string]string{"ADMIN_PASSWORD": "hunter2"}}, &res)
	if len(res.Services) != 1 || strings.Contains(string(body.body), "$2") {
		t.Fatalf("install %s", body.body)
	}
	// The hash the service ends up with verifies against the password.
	vars, err := h.db.Org(w.orgA).Variables(context.Background(), w.prod)
	if err != nil {
		t.Fatal(err)
	}
	checked := false
	for _, v := range vars {
		if v.ServiceID == res.Services[0].ID && v.Key == "ADMIN_PASSWORD_HASH" {
			plain, err := h.box.DecryptVariable(context.Background(), &v)
			if err != nil {
				t.Fatal(err)
			}
			if err := bcrypt.CompareHashAndPassword(plain, []byte("hunter2")); err != nil {
				t.Fatalf("stored hash does not verify: %v", err)
			}
			checked = true
		}
	}
	if !checked {
		t.Fatal("hash variable not stored")
	}
	// An audit record, without values.
	l, err := h.db.Org(w.orgA).AuditLog(context.Background(), 20, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range l {
		if e.Action == "service.create" && strings.Contains(e.Meta, "custom_template") {
			found = true
			if strings.Contains(e.Meta, "hunter2") || strings.Contains(e.Meta, "$2") {
				t.Fatalf("audit leaks a value: %s", e.Meta)
			}
		}
	}
	if !found {
		t.Fatal("no audit record")
	}
}

// Hard rule 3: the dry run never returns a generated or supplied variable value; the plan shows
// ${KEY} references in the command, entrypoint and environment instead.
func TestCustomTemplateDryRunHidesValues(t *testing.T) {
	_, w, _ := p2Harness(t)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/custom-template?dry_run=true"
	doc := strings.Replace(customTemplateDoc, "      ports:", "      entrypoint: [\"/run\", \"--token=${API_TOKEN}\"]\n      command: [\"serve\", \"--password\", \"${ADMIN_PASSWORD}\", \"--hash\", \"${ADMIN_PASSWORD_HASH}\"]\n      ports:", 1)
	doc = strings.Replace(doc, "        ADMIN_PASSWORD_HASH: ${ADMIN_PASSWORD_HASH}\n", "        ADMIN_PASSWORD_HASH: ${ADMIN_PASSWORD_HASH}\n        TOKEN: ${API_TOKEN}\n", 1)
	doc += "  - key: API_TOKEN\n    description: {en: e, zh: z}\n    generate: secret\n"
	var dry importResult
	r := w.owner.must(200, "POST", path, map[string]any{"template": doc, "variables": map[string]string{"ADMIN_PASSWORD": "correct horse battery"}}, &dry)
	body := string(r.body)
	if strings.Contains(body, "correct horse battery") || strings.Contains(body, "$2a$") || strings.Contains(body, "$2b$") {
		t.Fatalf("dry run returned a variable value: %s", body)
	}
	if len(dry.Planned) != 1 {
		t.Fatalf("planned %s", body)
	}
	svc := dry.Planned[0].Service
	if strings.Join(svc.Command, " ") != "serve --password ${ADMIN_PASSWORD} --hash ${ADMIN_PASSWORD_HASH}" || strings.Join(svc.Entrypoint, " ") != "/run --token=${API_TOKEN}" {
		t.Fatalf("command %v entrypoint %v", svc.Command, svc.Entrypoint)
	}
}

// A template's database image is applied like the API's database_custom_image (item 58): the
// created database runs the image, and a reference the loader refuses never installs.
func TestCustomTemplateDatabaseImage(t *testing.T) {
	_, w, _ := p2Harness(t)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/custom-template"
	const image = "pgvector/pgvector:0.8.0-pg17@sha256:0000000000000000000000000000000000000000000000000000000000000001"
	doc := func(img string) string {
		return `id: vec-app
name: Vec app
icon: package
description: {en: e, zh: z}
compose: |
  services:
    web:
      image: nginx:1.27
      ports: ["8080"]
      environment:
        DATABASE_URL: ${DATABASE_URL}
databases:
  - {name: vecdb, kind: postgres, env_prefix: DATABASE, image: "` + img + `", link_to: [web]}
`
	}
	w.owner.must(422, "POST", path, map[string]any{"template": doc("pgvector/pgvector:0.8.0-pg17")}, nil) // no digest
	w.owner.must(422, "POST", path, map[string]any{"template": doc("not an image")}, nil)
	w.owner.must(201, "POST", path, map[string]any{"template": doc(image)}, nil)
	var svcs list[struct {
		Name   string `json:"name"`
		Source struct {
			Image   string `json:"image"`
			Custom  bool   `json:"database_custom_image"`
			Version string `json:"database_version"`
		} `json:"source"`
	}]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", nil, &svcs)
	for _, s := range svcs.Items {
		if s.Name == "vecdb" {
			if s.Source.Image != image || !s.Source.Custom || s.Source.Version == "" {
				t.Fatalf("database source = %+v", s.Source)
			}
			return
		}
	}
	t.Fatalf("database not created: %+v", svcs.Items)
}
