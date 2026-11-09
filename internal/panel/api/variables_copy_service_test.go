package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestCopyVariablesBetweenServices(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	path := "/orgs/" + w.orgA + "/environments/" + w.prod + "/variables"
	sourceSecret := secretA + "-source-override"
	w.owner.must(200, "PUT", path, map[string]any{"items": []map[string]any{
		{"key": "STRIPE_KEY", "value": sourceSecret, "service_id": w.svc},
		{"key": "STRIPE_KEY", "value": "previous-target", "service_id": w.svc2},
	}}, nil)
	request := map[string]any{"from_environment": w.prod, "from_service_id": w.svc, "to_service_id": w.svc2, "keys": []string{"STRIPE_KEY", "DATABASE_URL", "MISSING"}}
	for range 2 {
		response := w.owner.do("POST", path+"/copy", request)
		if response.status != 200 {
			t.Fatalf("copy failed: %d", response.status)
		}
		if strings.Contains(string(response.body), sourceSecret) || strings.Contains(string(response.body), secretB) || strings.Contains(string(response.body), `"value"`) {
			t.Fatal("copy exposed plaintext")
		}
	}
	got, _, err := h.box.Resolve(context.Background(), h.db.Org(w.orgA), w.prod, w.svc2)
	if err != nil || got["STRIPE_KEY"] != sourceSecret || got["DATABASE_URL"] != secretB {
		t.Fatalf("target variables were not re-encrypted correctly: %v", err)
	}
	shared, _, err := h.box.Resolve(context.Background(), h.db.Org(w.orgA), w.prod, "")
	if err != nil || shared["STRIPE_KEY"] != secretA {
		t.Fatalf("copy modified the shared source: %v", err)
	}
	rows, err := h.db.Org(w.orgA).Variables(context.Background(), w.prod)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, v := range rows {
		if v.ServiceID == w.svc2 && (v.Key == "STRIPE_KEY" || v.Key == "DATABASE_URL") {
			count++
			if v.Key == "DATABASE_URL" && !v.BuildTime {
				t.Fatal("build scope was lost")
			}
		}
	}
	if count != 2 {
		t.Fatalf("retry created duplicate variables: %d", count)
	}
}

func TestServiceVariableCopyValidatesScopes(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	var otherOrg core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other", "slug": "otherorg"}, &otherOrg)
	var other struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+otherOrg.ID+"/projects", map[string]string{"name": "Other"}, &other)
	var foreign core.Service
	w.owner.must(201, "POST", "/orgs/"+otherOrg.ID+"/projects/"+other.Project.ID+"/services", map[string]any{"name": "Foreign", "source": map[string]string{"type": "image", "image": "nginx"}}, &foreign)
	var sameOrgProject struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Elsewhere"}, &sameOrgProject)
	otherProjectService := &core.Service{ID: "svc_elsewhere", ProjectID: sameOrgProject.Project.ID, Name: "Elsewhere"}
	if err := h.db.Org(w.orgA).CreateService(ctx, otherProjectService); err != nil {
		t.Fatal(err)
	}
	platform := &core.Service{ID: "svc_hidden", ProjectID: w.project, Name: "Hidden", Platform: core.PlatformValkey}
	if err := h.db.Org(w.orgA).CreateService(ctx, platform); err != nil {
		t.Fatal(err)
	}
	path := "/orgs/" + w.orgA + "/environments/" + w.prod + "/variables/copy"
	for _, service := range []string{foreign.ID, otherProjectService.ID, platform.ID} {
		for _, source := range []bool{false, true} {
			from, to := w.svc, service
			if source {
				from, to = service, w.svc2
			}
			w.owner.must(404, "POST", path, map[string]any{"from_environment": w.prod, "from_service_id": from, "to_service_id": to, "keys": []string{"STRIPE_KEY"}}, nil)
		}
	}
	w.owner.must(422, "POST", path, map[string]any{"from_environment": w.prod, "from_service_id": w.svc, "keys": []string{"STRIPE_KEY"}}, nil)
	w.owner.must(422, "POST", path, map[string]any{"from_environment": w.prod, "from_service_id": w.svc, "to_service_id": w.svc, "keys": []string{"STRIPE_KEY"}}, nil)
	got, _, err := h.box.Resolve(ctx, h.db.Org(w.orgA), w.prod, w.svc2)
	if err != nil || got["DATABASE_URL"] != "" {
		t.Fatalf("invalid copy modified target: %v", err)
	}
}
