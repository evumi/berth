package api

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestPortableImportExternalFormats(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)

	// 1. Coolify dry-run + apply import.
	coolifyDoc := `{
		"name": "Coolify Storefront",
		"git_repository": "https://github.com/acme/storefront.git",
		"git_branch": "main",
		"ports_exposes": "3000",
		"fqdn": "https://shop.example.com",
		"environment_variables": [
			{"key": "STRIPE_SECRET", "value": "sk_live_never_echoed"}
		]
	}`
	var dryPlan importResultView
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{
		"source_format": "auto",
		"document_text": coolifyDoc,
	}, &dryPlan)
	if !dryPlan.DryRun || dryPlan.SourceFormat != "coolify" || dryPlan.Summary.Create == 0 {
		t.Fatalf("unexpected coolify dry plan: %+v", dryPlan)
	}
	if len(dryPlan.Warnings) == 0 {
		t.Fatal("expected warning about stripped plaintext env var value")
	}

	// Apply Coolify import.
	var applied importResultView
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/import", map[string]any{
		"source_format": "coolify",
		"document_text": coolifyDoc,
	}, &applied)
	if applied.DryRun || applied.SourceFormat != "coolify" {
		t.Fatalf("unexpected applied result: %+v", applied)
	}

	// 2. Dokploy import with Docker image service.
	dokployDoc := `{
		"name": "Dokploy API",
		"applications": [{
			"name": "Billing",
			"appName": "billing",
			"sourceType": "docker",
			"dockerImage": "ghcr.io/acme/billing:1.0",
			"env": "API_TOKEN=secretval\n"
		}]
	}`
	var dokApplied importResultView
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/import", map[string]any{
		"source_format": "dokploy",
		"document_text": dokployDoc,
	}, &dokApplied)
	if dokApplied.SourceFormat != "dokploy" || dokApplied.Summary.Create < 2 {
		t.Fatalf("unexpected dokploy apply: %+v", dokApplied)
	}

	// 3. Invalid source_format rejected with 422.
	if r := w.owner.do("POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{
		"source_format": "unknown_paas",
		"document_text": "{}",
	}); r.status != 422 {
		t.Fatalf("invalid source_format status = %d, want 422", r.status)
	}

	// Verify projects exist in org A.
	var projsResp struct {
		Items []core.Project `json:"items"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects", nil, &projsResp)
	foundCoolify, foundDokploy := false, false
	for _, p := range projsResp.Items {
		if p.Slug == "coolify-storefront" {
			foundCoolify = true
		}
		if p.Slug == "dokploy-api" {
			foundDokploy = true
		}
	}
	if !foundCoolify || !foundDokploy {
		t.Fatalf("expected migrated projects in org A, got %+v", projsResp.Items)
	}
}
