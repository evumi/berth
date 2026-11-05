package api

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/templates"
)

const handImage = "ghcr.io/evumi/evumi:0.2.12-object-storage"

// handEvumi stores Evumi installed by hand as two image services, like a project made before
// the template: no DuckDB configuration, no integration mark, analytics on its own volumes.
func handEvumi(t *testing.T, h *harness, w *world, vars map[string]map[string]string, mut func(app, an *core.Service)) (app, an *core.Service) {
	t.Helper()
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	app = &core.Service{ID: "svc_hand_app", ProjectID: w.project, Slug: "evumi", Name: "evumi", Port: 8787,
		Source:  core.Source{Type: core.SourceImage, Image: handImage},
		Volumes: []core.Volume{{Name: "control", MountPath: "/data/control"}}, Replicas: 1, Strategy: core.StrategyRecreate, Stateful: true}
	an = &core.Service{ID: "svc_hand_analytics", ProjectID: w.project, Slug: "analytics", Name: "analytics", Port: 8788,
		Source: core.Source{Type: core.SourceImage, Image: handImage}, Command: duckdb.AnalyticsCommand,
		Volumes:  []core.Volume{{Name: "analytics-data", MountPath: "/data/analytics"}, {Name: "analytics-imports", MountPath: "/data/imports"}},
		Replicas: 1, Strategy: core.StrategyBlueGreen}
	if mut != nil {
		mut(app, an)
	}
	for _, s := range []*core.Service{app, an} {
		s.OrgID = w.orgA
		if err := os.CreateService(ctx, s); err != nil {
			t.Fatal(err)
		}
		goLive(t, h, w, s.ID, s.Source.Image, "")
	}
	for svc, kv := range vars {
		for k, v := range kv {
			variable := &core.Variable{ID: "var_" + strings.ToLower(k) + "_" + svc, OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, ServiceID: svc, Key: k}
			if svc == "" {
				variable.ID = "var_" + strings.ToLower(k)
			}
			if err := h.box.EncryptVariable(ctx, variable, []byte(v)); err != nil {
				t.Fatal(err)
			}
			if err := os.SetVariable(ctx, variable); err != nil {
				t.Fatal(err)
			}
		}
	}
	return app, an
}

func localVars() map[string]map[string]string {
	return map[string]map[string]string{
		"svc_hand_app":       {"ANALYTICS_URL": "http://analytics:8788"},
		"svc_hand_analytics": {"ANALYTICS_DATA_DIR": "/data/analytics"},
	}
}

func deploymentCount(t *testing.T, h *harness, w *world, svcID string) int {
	t.Helper()
	ds, err := h.db.Org(w.orgA).Deployments(context.Background(), svcID, w.prod, 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(ds)
}

// TestEvumiAdoptHandInstalled: the hand-installed project is recognized, adopted by an owner
// onto its existing volume and exact path, and nothing is deployed or added.
func TestEvumiAdoptHandInstalled(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	app, an := handEvumi(t, h, w, localVars(), nil)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/evumi/adoption"
	before := deploymentCount(t, h, w, an.ID)

	var a templates.EvumiAdoption
	w.owner.must(200, "GET", path, nil, &a)
	if a.State != templates.AdoptPending || a.Protocol != "single" || a.Storage != core.DuckDBStorageLocal ||
		a.MountPath != "/data/analytics" || a.Volume != "analytics-data" || a.AppID != app.ID || a.AnalyticsID != an.ID {
		t.Fatalf("detected %+v", a)
	}
	for _, c := range []string{templates.ChangeMarkApp, templates.ChangeDuckDB, templates.ChangeRecreate} {
		if !slices.Contains(a.Changes, c) {
			t.Fatalf("changes %v lack %s", a.Changes, c)
		}
	}
	body := map[string]any{"app_service_id": a.AppID, "analytics_service_id": a.AnalyticsID, "changes": a.Changes}

	member := h.login("member@example.com", "member password")
	member.must(200, "GET", path, nil, nil)
	member.must(403, "POST", path, body, nil)
	// Another org's id with this project is not found, never forbidden.
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other adoption org"}, &other)
	w.owner.must(404, "GET", "/orgs/"+other.ID+"/projects/"+w.project+"/evumi/adoption", nil, nil)
	w.owner.must(404, "POST", "/orgs/"+other.ID+"/projects/"+w.project+"/evumi/adoption", body, nil)
	// A review of other changes runs nothing.
	w.owner.must(409, "POST", path, map[string]any{"app_service_id": a.AppID, "analytics_service_id": a.AnalyticsID, "changes": []string{"configure_duckdb"}}, nil)

	w.owner.must(200, "POST", path, body, &a)
	if a.State != templates.AdoptIdentified {
		t.Fatalf("after adoption %+v", a)
	}
	got, _ := h.db.Org(w.orgA).Service(ctx, an.ID)
	if d := got.DuckDB; d == nil || d.MountPath != "/data/analytics" || d.Storage != core.DuckDBStorageLocal || d.Handoff != "" {
		t.Fatalf("analytics duckdb %+v", got.DuckDB)
	}
	if len(got.Volumes) != 2 || got.Volumes[0].Name != "analytics-data" || got.Replicas != 1 || got.Strategy != core.StrategyRecreate || got.VolumeOverlap {
		t.Fatalf("analytics %+v", got)
	}
	if ga, _ := h.db.Org(w.orgA).Service(ctx, app.ID); ga.Integration != "evumi" {
		t.Fatal("app not marked")
	}
	if n := deploymentCount(t, h, w, an.ID); n != before {
		t.Fatalf("adoption deployed: %d -> %d", before, n)
	}
	// Repeating is refused, and changes nothing.
	w.owner.must(409, "POST", path, body, nil)
	// The upgrade now sees the installation.
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/template/upgrade", nil, nil)
}

func TestEvumiAdoptS3(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	vars := localVars()
	for k, v := range map[string]string{"DUCKDB_STORAGE": "s3", "DUCKDB_S3_BUCKET": "evumi-data", "DUCKDB_S3_ENDPOINT": "acct.r2.cloudflarestorage.com",
		"DUCKDB_S3_PREFIX": "evumi/production", duckdb.AccessKeyIDKey: "key-id-value", duckdb.SecretAccessKeyKey: "secret-value-never-shown"} {
		vars["svc_hand_analytics"][k] = v
	}
	_, an := handEvumi(t, h, w, vars, nil)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/evumi/adoption"
	r := w.owner.must(200, "GET", path, nil, nil)
	for _, secret := range []string{"evumi-data", "acct.r2", "secret-value", "key-id-value"} {
		if strings.Contains(string(r.body), secret) {
			t.Fatalf("response holds a value: %s", r.body)
		}
	}
	var a templates.EvumiAdoption
	w.owner.must(200, "GET", path, nil, &a)
	if a.State != templates.AdoptPending || a.Storage != core.DuckDBStorageR2 {
		t.Fatalf("detected %+v", a)
	}
	w.owner.must(200, "POST", path, map[string]any{"app_service_id": a.AppID, "analytics_service_id": a.AnalyticsID, "changes": a.Changes}, nil)
	got, _ := h.db.Org(w.orgA).Service(context.Background(), an.ID)
	if d := got.DuckDB; d == nil || d.R2 == nil || d.R2.Prefix != "evumi" || d.R2.Bucket != "evumi-data" {
		t.Fatalf("duckdb %+v", got.DuckDB)
	}
}

// Anything ambiguous, or that Berth would change, blocks adoption with its reason and writes
// nothing.
func TestEvumiAdoptBlocked(t *testing.T) {
	for name, tc := range map[string]struct {
		vars func(map[string]map[string]string)
		mut  func(app, an *core.Service)
		want string
	}{
		"data inside the container": {vars: func(v map[string]map[string]string) { delete(v["svc_hand_analytics"], "ANALYTICS_DATA_DIR") }, want: templates.ReasonDataDirUnset},
		"below a volume": {vars: func(v map[string]map[string]string) {
			v["svc_hand_analytics"]["ANALYTICS_DATA_DIR"] = "/data/analytics/db"
		}, want: templates.ReasonDataDirSubdir},
		"on no volume": {vars: func(v map[string]map[string]string) { v["svc_hand_analytics"]["ANALYTICS_DATA_DIR"] = "/srv/analytics" }, want: templates.ReasonNotOnVolume},
		"other prefix layout": {vars: func(v map[string]map[string]string) {
			for k, x := range map[string]string{"DUCKDB_STORAGE": "s3", "DUCKDB_S3_BUCKET": "b-data", "DUCKDB_S3_ENDPOINT": "e.example.com", "DUCKDB_S3_PREFIX": "evumi", duckdb.AccessKeyIDKey: "a", duckdb.SecretAccessKeyKey: "b"} {
				v["svc_hand_analytics"][k] = x
			}
		}, want: templates.ReasonS3Prefix},
		"unknown storage": {vars: func(v map[string]map[string]string) { v["svc_hand_analytics"]["DUCKDB_STORAGE"] = "object-local" }, want: templates.ReasonStorageUnknown},
		"app elsewhere":   {vars: func(v map[string]map[string]string) { v["svc_hand_app"]["ANALYTICS_URL"] = "http://other:8788" }, want: templates.ReasonAppNotLinked},
		"handoff without overlap": {vars: func(v map[string]map[string]string) {
			v[""] = map[string]string{"EVUMI_HANDOFF": "1", "EVUMI_HANDOFF_COMPATIBILITY": "evumi-0.2.10", "EVUMI_HANDOFF_BOOTSTRAP": "0", "INTERNAL_API_SECRET": strings.Repeat("s", 40)}
		}, want: templates.ReasonHandoffRules},
		"lease":         {vars: func(v map[string]map[string]string) { v["svc_hand_analytics"]["EVUMI_OWNERSHIP"] = "redis" }, want: templates.ReasonLease},
		"two analytics": {mut: func(app, an *core.Service) { app.Command = duckdb.AnalyticsCommand }, want: templates.ReasonAnalyticsAmbiguous},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			w := setupWorld(t, h)
			vars := localVars()
			if tc.vars != nil {
				tc.vars(vars)
			}
			_, an := handEvumi(t, h, w, vars, tc.mut)
			path := "/orgs/" + w.orgA + "/projects/" + w.project + "/evumi/adoption"
			var a templates.EvumiAdoption
			w.owner.must(200, "GET", path, nil, &a)
			if a.State != templates.AdoptBlocked || !slices.ContainsFunc(a.Reasons, func(r templates.AdoptionReason) bool { return r.Code == tc.want }) {
				t.Fatalf("got %+v, want reason %s", a, tc.want)
			}
			w.owner.must(409, "POST", path, map[string]any{"app_service_id": a.AppID, "analytics_service_id": a.AnalyticsID, "changes": a.Changes}, nil)
			if got, _ := h.db.Org(w.orgA).Service(context.Background(), an.ID); got.DuckDB != nil {
				t.Fatal("blocked adoption wrote a configuration")
			}
		})
	}
}

// Adding DuckDB to a deployed service through the settings must not move it to another
// database: Evumi goes through adoption, a new volume is refused, and so is a variable Berth
// would change. One that keeps the data where it is passes.
func TestDuckDBAddedAfterDeploy(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	_, an := handEvumi(t, h, w, localVars(), nil)
	o := "/orgs/" + w.orgA + "/services/"
	if r := w.owner.do("PATCH", o+an.ID, map[string]any{"duckdb": map[string]any{"mount_path": "/data/analytics"}}); r.status != 422 || !strings.Contains(string(r.body), "adopt") {
		t.Fatalf("evumi: %d %s", r.status, r.body)
	}

	ctx := context.Background()
	os := h.db.Org(w.orgA)
	svc := &core.Service{ID: "svc_duck_app", OrgID: w.orgA, ProjectID: w.project, Slug: "duckapp", Name: "duckapp", Port: 8080,
		Source: core.Source{Type: core.SourceImage, Image: "example/duck:1"}, Volumes: []core.Volume{{Name: "db", MountPath: "/srv/db"}}, Replicas: 1, Strategy: core.StrategyRecreate, Stateful: true}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	goLive(t, h, w, svc.ID, svc.Source.Image, "")
	if r := w.owner.do("PATCH", o+svc.ID, map[string]any{"duckdb": map[string]any{}}); r.status != 422 || !strings.Contains(string(r.body), "new volume") {
		t.Fatalf("default mount: %d %s", r.status, r.body)
	}
	if r := w.owner.do("PATCH", o+svc.ID, map[string]any{"duckdb": map[string]any{"mount_path": "/srv/db"}}); r.status != 422 || !strings.Contains(string(r.body), duckdb.DataDirKey) {
		t.Fatalf("unknown data dir: %d %s", r.status, r.body)
	}
	v := &core.Variable{ID: "var_duck_dir", OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, ServiceID: svc.ID, Key: duckdb.DataDirKey}
	if err := h.box.EncryptVariable(ctx, v, []byte("/srv/db")); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVariable(ctx, v); err != nil {
		t.Fatal(err)
	}
	w.owner.must(200, "PATCH", o+svc.ID, map[string]any{"duckdb": map[string]any{"mount_path": "/srv/db"}}, nil)
}

// prodShape is the hand-installed production installation: Evumi 0.2.21 by tag, analytics on
// evumi-v1 file handoff (bluegreen with volume overlap, not stateful) on local DuckDB, the
// handoff settings project-wide without EVUMI_HANDOFF_BOOTSTRAP (Evumi reads unset as 0).
func prodShape(t *testing.T, h *harness, w *world, vars func(map[string]map[string]string), mut func(app, an *core.Service)) (app, an *core.Service) {
	v := localVars()
	v[""] = map[string]string{"EVUMI_HANDOFF": "1", "EVUMI_HANDOFF_COMPATIBILITY": "evumi-0.2.21", "INTERNAL_API_SECRET": strings.Repeat("s", 40)}
	if vars != nil {
		vars(v)
	}
	return handEvumi(t, h, w, v, func(app, an *core.Service) {
		app.Source.Image, an.Source.Image = "ghcr.io/evumi/evumi:0.2.21", "ghcr.io/evumi/evumi:0.2.21"
		app.Replicas = 2
		an.VolumeOverlap, an.Stateful, an.Health.Path, an.StopGrace = true, false, "/health", 30
		if mut != nil {
			mut(app, an)
		}
	})
}

func TestEvumiAdoptProductionShape(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	app, an := prodShape(t, h, w, nil, nil)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/evumi/adoption"
	before := deploymentCount(t, h, w, an.ID)

	var a templates.EvumiAdoption
	r := w.owner.must(200, "GET", path, nil, &a)
	if strings.Contains(string(r.body), strings.Repeat("s", 40)) || strings.Contains(string(r.body), "evumi-0.2.21") {
		t.Fatalf("response holds a value: %s", r.body)
	}
	want := []string{templates.ChangeMarkApp, templates.ChangePinImage, templates.ChangeReadyHealth, templates.ChangeStopGrace, templates.ChangeBootstrap, templates.ChangeDuckDB}
	if a.State != templates.AdoptPending || a.Protocol != "evumi-v1" || a.Volume != "analytics-data" || !slices.Equal(a.Changes, want) {
		t.Fatalf("detected %+v", a)
	}
	w.owner.must(200, "POST", path, map[string]any{"app_service_id": a.AppID, "analytics_service_id": a.AnalyticsID, "changes": a.Changes}, &a)
	if a.State != templates.AdoptIdentified {
		t.Fatalf("after adoption %+v", a)
	}
	got, _ := h.db.Org(w.orgA).Service(ctx, an.ID)
	if d := got.DuckDB; d == nil || d.Handoff != "evumi-v1" || d.MountPath != "/data/analytics" || d.Storage != core.DuckDBStorageLocal {
		t.Fatalf("duckdb %+v", got.DuckDB)
	}
	// The overlap handoff stays as it runs; only what evumi-v1 needs from the next deployment changes.
	if got.Source.Image != duckdb.ReleaseDigests["ghcr.io/evumi/evumi:0.2.21"] || !got.VolumeOverlap || got.Stateful || got.Strategy != core.StrategyBlueGreen ||
		got.Replicas != 1 || len(got.Volumes) != 2 || got.Health.Path != "/_evumi/ready" || got.StopGrace != 60 {
		t.Fatalf("analytics %+v", got)
	}
	if ga, _ := h.db.Org(w.orgA).Service(ctx, app.ID); ga.Integration != "evumi" || ga.Replicas != 2 || ga.Source.Image != app.Source.Image {
		t.Fatalf("app %+v", ga)
	}
	vars, _ := h.db.Org(w.orgA).Variables(ctx, w.prod)
	if i := slices.IndexFunc(vars, func(v core.Variable) bool { return v.Key == "EVUMI_HANDOFF_BOOTSTRAP" }); i < 0 || vars[i].ServiceID != "" {
		t.Fatal("bootstrap not added project-wide")
	} else if pt, _ := h.box.DecryptVariable(ctx, &vars[i]); string(pt) != "0" {
		t.Fatal("bootstrap is not 0")
	}
	if n := deploymentCount(t, h, w, an.ID); n != before {
		t.Fatalf("adoption deployed: %d -> %d", before, n)
	}
	// The live deployment ran the tag; the pinned digest is the same image.
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/template/upgrade", nil, nil)
}

func TestEvumiAdoptProductionBlocked(t *testing.T) {
	for name, tc := range map[string]struct {
		vars func(map[string]map[string]string)
		mut  func(app, an *core.Service)
		want string
		key  string
	}{
		"short secret":      {vars: func(v map[string]map[string]string) { v[""]["INTERNAL_API_SECRET"] = "short" }, want: templates.ReasonHandoffSettings, key: "INTERNAL_API_SECRET"},
		"bad compatibility": {vars: func(v map[string]map[string]string) { v[""]["EVUMI_HANDOFF_COMPATIBILITY"] = "evumi 0.2.21" }, want: templates.ReasonHandoffSettings, key: "EVUMI_HANDOFF_COMPATIBILITY"},
		"bad bootstrap":     {vars: func(v map[string]map[string]string) { v[""]["EVUMI_HANDOFF_BOOTSTRAP"] = "yes" }, want: templates.ReasonHandoffSettings, key: "EVUMI_HANDOFF_BOOTSTRAP"},
		"analytics override": {vars: func(v map[string]map[string]string) {
			v["svc_hand_analytics"]["EVUMI_HANDOFF_COMPATIBILITY"] = "evumi-0.2.21"
		}, want: templates.ReasonHandoffScope, key: "EVUMI_HANDOFF_COMPATIBILITY"},
		// The app would call analytics with another secret.
		"app secret override": {vars: func(v map[string]map[string]string) {
			v["svc_hand_app"]["INTERNAL_API_SECRET"] = strings.Repeat("o", 40)
		}, want: templates.ReasonHandoffScope, key: "INTERNAL_API_SECRET"},
		"handoff on analytics only": {vars: func(v map[string]map[string]string) {
			delete(v[""], "EVUMI_HANDOFF")
			v["svc_hand_analytics"]["EVUMI_HANDOFF"] = "1"
		}, want: templates.ReasonHandoffScope, key: "EVUMI_HANDOFF"},
		"unreviewed release": {mut: func(app, an *core.Service) { an.Source.Image = "ghcr.io/evumi/evumi:0.2.19" }, want: templates.ReasonHandoffImage, key: "image"},
		"two replicas":       {mut: func(app, an *core.Service) { an.Replicas = 2 }, want: templates.ReasonHandoffRules},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			w := setupWorld(t, h)
			_, an := prodShape(t, h, w, tc.vars, tc.mut)
			path := "/orgs/" + w.orgA + "/projects/" + w.project + "/evumi/adoption"
			var a templates.EvumiAdoption
			w.owner.must(200, "GET", path, nil, &a)
			if a.State != templates.AdoptBlocked || !slices.ContainsFunc(a.Reasons, func(r templates.AdoptionReason) bool { return r.Code == tc.want && (tc.key == "" || r.Key == tc.key) }) {
				t.Fatalf("got %+v, want %s %s", a, tc.want, tc.key)
			}
			w.owner.must(409, "POST", path, map[string]any{"app_service_id": a.AppID, "analytics_service_id": a.AnalyticsID, "changes": a.Changes}, nil)
			got, _ := h.db.Org(w.orgA).Service(context.Background(), an.ID)
			vars, _ := h.db.Org(w.orgA).Variables(context.Background(), w.prod)
			if got.DuckDB != nil || slices.ContainsFunc(vars, func(v core.Variable) bool {
				return v.Key == "EVUMI_HANDOFF_BOOTSTRAP" && v.ServiceID == "" && tc.key != "EVUMI_HANDOFF_BOOTSTRAP"
			}) {
				t.Fatal("blocked adoption wrote something")
			}
		})
	}
}
