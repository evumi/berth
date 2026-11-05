package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/templates"
)

const (
	upgradeAppImage       = "ghcr.io/evumi/evumi@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	upgradeAnalyticsImage = "ghcr.io/evumi/evumi@sha256:4444444444444444444444444444444444444444444444444444444444444444"
	upgradeSecret         = "s3-secret-value-never-returned"
)

func reviewEvumiRelease(t *testing.T) {
	t.Helper()
	prevT, prevD := templates.EvumiMultiNodeReleases, duckdb.ReviewedLeaseImages
	templates.EvumiMultiNodeReleases = []templates.EvumiRelease{{Version: "0.3.0", App: upgradeAppImage, Analytics: upgradeAnalyticsImage}}
	duckdb.ReviewedLeaseImages = []string{upgradeAnalyticsImage}
	t.Cleanup(func() { templates.EvumiMultiNodeReleases, duckdb.ReviewedLeaseImages = prevT, prevD })
}

// evumiProject stores an installed single-node Evumi (app and analytics live on their volumes).
func evumiProject(t *testing.T, h *harness, w *world) (app, analytics *core.Service) {
	t.Helper()
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	app = &core.Service{ID: "svc_evumi_app", ProjectID: w.project, Slug: "app", Name: "app", Port: 8787, Integration: "evumi",
		Source:   core.Source{Type: core.SourceImage, Image: "ghcr.io/evumi/evumi@sha256:5dc4266800b73c5f8622591b82c5e80ebb673fa782c8a7a7969527381b07d302", ComposeService: "app"},
		Volumes:  []core.Volume{{Name: "evumi-control", MountPath: "/data/control"}, {Name: "evumi-imports", MountPath: "/data/imports"}},
		Replicas: 1, Strategy: core.StrategyBlueGreen, VolumeOverlap: true, Health: core.HealthCheck{Path: "/_evumi/ready"}, StopGrace: 60}
	analytics = &core.Service{ID: "svc_evumi_analytics", ProjectID: w.project, Slug: "analytics", Name: "analytics", Port: 8788,
		Source:  core.Source{Type: core.SourceImage, Image: "ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b", ComposeService: "analytics"},
		Command: duckdb.AnalyticsCommand, DuckDB: &core.DuckDB{Handoff: "evumi-v1", Storage: core.DuckDBStorageLocal, MountPath: "/data/analytics"},
		Volumes:  []core.Volume{{Name: "evumi-analytics", MountPath: "/data/analytics"}},
		Replicas: 1, Strategy: core.StrategyBlueGreen, VolumeOverlap: true, Health: core.HealthCheck{Path: "/_evumi/ready"}, StopGrace: 60}
	redis := &core.Service{ID: "svc_evumi_redis", ProjectID: w.project, Slug: "evumi-redis", Name: "evumi-redis", Port: 6379,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "redis"}, Replicas: 2, Strategy: core.StrategyRolling}
	for _, s := range []*core.Service{app, analytics, redis} {
		s.OrgID = w.orgA
		if err := os.CreateService(ctx, s); err != nil {
			t.Fatal(err)
		}
		goLive(t, h, w, s.ID, s.Source.Image, "")
	}
	return app, analytics
}

var upgradeDepSeq int

// goLive marks the deployment id (or a new one) live with image.
func goLive(t *testing.T, h *harness, w *world, svcID, image, id string) {
	t.Helper()
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	if id == "" {
		upgradeDepSeq++
		id = "dep_upgrade_" + itoa(upgradeDepSeq)
		if err := os.CreateDeployment(ctx, &core.Deployment{ID: id, ProjectID: w.project, ServiceID: svcID, EnvironmentID: w.prod,
			Status: core.DeployLive, Image: image, Trigger: "manual", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.SetDeploymentImage(ctx, id, image, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, id, core.DeployQueued, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
}

type upgradeResp struct {
	Upgrade struct {
		Next             string                  `json:"next"`
		Steps            []templates.UpgradeStep `json:"steps"`
		MissingVariables []string                `json:"missing_variables"`
		AnalyticsStorage string                  `json:"analytics_storage"`
	} `json:"upgrade"`
	Change upgradeChange `json:"change"`
}

func (u upgradeResp) step(id string) templates.UpgradeStep {
	for _, s := range u.Upgrade.Steps {
		if s.ID == id {
			return s
		}
	}
	return templates.UpgradeStep{}
}

func TestEvumiTemplateUpgrade(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	app, analytics := evumiProject(t, h, w)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/template/upgrade"

	// Without a reviewed release every step is blocked and nothing runs.
	var st struct {
		Next  string                  `json:"next"`
		Steps []templates.UpgradeStep `json:"steps"`
	}
	c.must(200, "GET", path, nil, &st)
	if st.Next != "" || st.Steps[0].Reason != templates.ReasonNoRelease {
		t.Fatalf("unreviewed: %+v", st)
	}
	if r := c.do("POST", path, map[string]any{"step": "variables"}); r.status != 409 {
		t.Fatalf("ran without a release: %d %s", r.status, r.body)
	}

	reviewEvumiRelease(t)
	// An existing setting is kept and cannot be replaced through the upgrade.
	region := &core.Variable{ID: "var_region", OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, Key: "EVUMI_S3_REGION"}
	if err := h.box.EncryptVariable(ctx, region, []byte("weur")); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVariable(ctx, region); err != nil {
		t.Fatal(err)
	}
	var u upgradeResp
	// Redis to three members is optional: the required steps never wait for it, and it runs
	// out of order whenever asked.
	c.must(200, "GET", path, nil, &u.Upgrade)
	if rs := u.step(templates.StepRedis); u.Upgrade.Next != templates.StepVariables || rs.State != templates.StepNext || !rs.Optional {
		t.Fatalf("plan %+v", u.Upgrade)
	}
	c.must(200, "POST", path, map[string]any{"step": templates.StepRedis}, &u)
	if grown, _ := os.Service(ctx, "svc_evumi_redis"); grown.Replicas != templates.RedisMembers || u.Change.DeploymentID == "" || u.Change.Replicas != templates.RedisMembers {
		t.Fatalf("redis %+v change %+v", grown, u.Change)
	}
	if u.step(templates.StepRedis).Reason != templates.ReasonDeploying || u.Upgrade.Next != templates.StepVariables {
		t.Fatalf("a Redis deployment held up the required steps: %+v", u.Upgrade)
	}
	if r := c.do("POST", path, map[string]any{"step": templates.StepRedis}); r.status != 409 {
		t.Fatalf("redis ran twice while deploying: %d %s", r.status, r.body)
	}
	goLive(t, h, w, "svc_evumi_redis", "", u.Change.DeploymentID)
	c.must(200, "GET", path, nil, &u.Upgrade)
	if u.Upgrade.Next != templates.StepVariables || len(u.Upgrade.MissingVariables) != 6 || u.step(templates.StepAppSeed).State != templates.StepPending {
		t.Fatalf("plan %+v", u.Upgrade)
	}
	if r := c.do("POST", path, map[string]any{"step": templates.StepAppSeed}); r.status != 409 {
		t.Fatalf("stale step ran: %d %s", r.status, r.body)
	}
	s3 := map[string]string{"EVUMI_S3_BUCKET": "evumi-multi", "EVUMI_S3_ENDPOINT": "vaults3.internal:9000", "EVUMI_S3_ACCESS_KEY_ID": "access-key-id-value", "EVUMI_S3_SECRET_ACCESS_KEY": upgradeSecret}
	if r := c.do("POST", path, map[string]any{"step": "variables", "variables": map[string]string{"EVUMI_S3_REGION": "auto"}}); r.status != 422 {
		t.Fatalf("replaced an existing setting: %d %s", r.status, r.body)
	}
	if r := c.do("POST", path, map[string]any{"step": "variables", "variables": map[string]string{"EVUMI_S3_BUCKET": "Bad_Bucket", "EVUMI_S3_ENDPOINT": "x.com", "EVUMI_S3_ACCESS_KEY_ID": "a", "EVUMI_S3_SECRET_ACCESS_KEY": "b"}}); r.status != 422 {
		t.Fatalf("bad bucket accepted: %d %s", r.status, r.body)
	}
	before, _ := os.Variables(ctx, w.prod)
	r := c.must(200, "POST", path, map[string]any{"step": "variables", "dry_run": true, "variables": s3}, &u)
	if after, _ := os.Variables(ctx, w.prod); len(after) != len(before) || len(u.Change.AddVariables) != 6 {
		t.Fatalf("dry run wrote variables or planned %v", u.Change.AddVariables)
	}
	if strings.Contains(string(r.body), upgradeSecret) {
		t.Fatal("a value left the server")
	}
	r = c.must(200, "POST", path, map[string]any{"step": "variables", "variables": s3}, &u)
	if strings.Contains(string(r.body), upgradeSecret) || u.Upgrade.Next != templates.StepAppSeed {
		t.Fatalf("after variables: %s", r.body)
	}
	vars, _ := os.Variables(ctx, w.prod)
	got := map[string]string{}
	for i := range vars {
		if vars[i].ServiceID == "" {
			pt, err := h.box.DecryptVariable(ctx, &vars[i])
			if err != nil {
				t.Fatal(err)
			}
			got[vars[i].Key] = string(pt)
		}
	}
	if got["EVUMI_OWNERSHIP"] != "redis" || got["EVUMI_S3_PREFIX"] != "evumi" || got["EVUMI_S3_REGION"] != "weur" || got["EVUMI_S3_SECRET_ACCESS_KEY"] != upgradeSecret {
		t.Fatalf("stored %v", got)
	}

	// The seed keeps the volumes and recreates once.
	c.must(200, "POST", path, map[string]any{"step": templates.StepAppSeed}, &u)
	seeded, _ := os.Service(ctx, app.ID)
	if seeded.Source.Image != upgradeAppImage || seeded.Strategy != core.StrategyRecreate || len(seeded.Volumes) != 2 || u.Change.DeploymentID == "" {
		t.Fatalf("seed %+v", seeded)
	}
	if u.step(templates.StepAppSeed).Reason != templates.ReasonDeploying || u.step(templates.StepAppSpread).State != templates.StepPending || u.Upgrade.Next != "" {
		t.Fatalf("spread offered before the seed is live: %+v", u.Upgrade)
	}
	goLive(t, h, w, app.ID, upgradeAppImage, u.Change.DeploymentID)

	c.must(200, "POST", path, map[string]any{"step": templates.StepAppSpread}, &u)
	spread, _ := os.Service(ctx, app.ID)
	if len(spread.Volumes) != 0 || spread.Stateful || spread.Replicas != 2 || spread.Strategy != core.StrategyBlueGreen || len(u.Change.RemoveVolumes) != 2 {
		t.Fatalf("spread %+v", spread)
	}
	// A failed deployment leaves its step to run again; it is not done.
	if err := os.UpdateDeploymentStatus(ctx, u.Change.DeploymentID, core.DeployQueued, core.DeployFailed, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	c.must(200, "GET", path, nil, &u.Upgrade)
	if s := u.step(templates.StepAppSpread); u.Upgrade.Next != templates.StepAppSpread || s.Reason != templates.ReasonFailed {
		t.Fatalf("failed spread %+v next %q", s, u.Upgrade.Next)
	}
	c.must(200, "POST", path, map[string]any{"step": templates.StepAppSpread}, &u)
	if r := c.do("POST", path, map[string]any{"step": templates.StepAppSpread}); r.status != 409 {
		t.Fatalf("spread ran twice while deploying: %d %s", r.status, r.body)
	}
	goLive(t, h, w, app.ID, upgradeAppImage, u.Change.DeploymentID)

	// DuckDB on a volume moves only with the owner's confirmation of where it was migrated.
	c.must(200, "GET", path, nil, &u.Upgrade)
	if s := u.step(templates.StepAnalytics); u.Upgrade.Next != templates.StepAnalytics || s.Reason != templates.ReasonMigrate {
		t.Fatalf("analytics step %+v", s)
	}
	if r := c.do("POST", path, map[string]any{"step": templates.StepAnalytics}); r.status != 422 {
		t.Fatalf("moved DuckDB without confirmation: %d %s", r.status, r.body)
	}
	if r := c.do("POST", path, map[string]any{"step": templates.StepAnalytics, "analytics": map[string]any{"bucket": "evumi-multi", "endpoint": "vaults3.internal:9000", "prefix": "evumi-duckdb/production", "confirm_migrated": true}}); r.status != 422 {
		t.Fatalf("accepted a prefix Berth would extend again: %d %s", r.status, r.body)
	}
	own := &core.Variable{ID: "var_own_key", OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, ServiceID: analytics.ID, Key: duckdb.AccessKeyIDKey}
	if err := h.box.EncryptVariable(ctx, own, []byte("analytics-own-key")); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVariable(ctx, own); err != nil {
		t.Fatal(err)
	}
	target := map[string]any{"bucket": "evumi-multi", "endpoint": "vaults3.internal:9000", "prefix": "evumi-duckdb", "confirm_migrated": true}
	if r := c.do("POST", path, map[string]any{"step": templates.StepAnalytics, "dry_run": true, "analytics": target}); r.status != 409 {
		t.Fatalf("would replace analytics' own key: %d %s", r.status, r.body)
	}
	if err := os.DeleteVariable(ctx, own.ID); err != nil {
		t.Fatal(err)
	}
	c.must(200, "POST", path, map[string]any{"step": templates.StepAnalytics, "analytics": target}, &u)
	moved, _ := os.Service(ctx, analytics.ID)
	if moved.DuckDB.Handoff != duckdb.LeaseHandoff || moved.DuckDB.Storage != core.DuckDBStorageR2 || moved.DuckDB.R2.Prefix != "evumi-duckdb" ||
		len(moved.Volumes) != 0 || moved.Replicas != 2 || moved.Source.Image != upgradeAnalyticsImage {
		t.Fatalf("analytics %+v duckdb %+v", moved, moved.DuckDB)
	}
	vars, _ = os.Variables(ctx, w.prod)
	for i := range vars {
		if vars[i].ServiceID == analytics.ID && vars[i].Key == duckdb.SecretAccessKeyKey {
			pt, _ := h.box.DecryptVariable(ctx, &vars[i])
			if string(pt) != upgradeSecret {
				t.Fatal("DuckDB credentials not copied from the project settings")
			}
			got[duckdb.SecretAccessKeyKey] = "ok"
		}
	}
	if got[duckdb.SecretAccessKeyKey] != "ok" {
		t.Fatal("no DuckDB credentials for analytics")
	}
	goLive(t, h, w, analytics.ID, upgradeAnalyticsImage, u.Change.DeploymentID)
	c.must(200, "GET", path, nil, &u.Upgrade)
	if u.Upgrade.Next != "" || u.step(templates.StepAnalytics).State != templates.StepDone {
		t.Fatalf("not finished: %+v", u.Upgrade)
	}
}

func TestEvumiTemplateUpgradeAccess(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	evumiProject(t, h, w)
	reviewEvumiRelease(t)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/template/upgrade"

	member := h.login("member@example.com", "member password")
	member.must(200, "GET", path, nil, nil)
	if r := member.do("POST", path, map[string]any{"step": "variables", "dry_run": true}); r.status != 403 {
		t.Fatalf("member ran a step: %d", r.status)
	}
	// Another org's id with this project is not found, never forbidden.
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other upgrade org"}, &other)
	for _, m := range []string{"GET", "POST"} {
		if r := w.owner.do(m, "/orgs/"+other.ID+"/projects/"+w.project+"/template/upgrade", map[string]any{"step": "variables", "dry_run": true}); r.status != 404 {
			t.Fatalf("%s across orgs: %d %s", m, r.status, r.body)
		}
	}
	// A project without Evumi has nothing to upgrade.
	var plain core.Project
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Plain"}, &plain)
	if r := w.owner.do("GET", "/orgs/"+w.orgA+"/projects/"+plain.ID+"/template/upgrade", nil); r.status != 404 {
		t.Fatalf("plain project: %d", r.status)
	}
}
