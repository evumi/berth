package api

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

func TestDatabaseCatalogAPI(t *testing.T) {
	_, w, _ := p2Harness(t)
	var cat struct {
		Engines []struct {
			Kind           string              `json:"kind"`
			DefaultVersion string              `json:"default_version"`
			Versions       []databases.Version `json:"versions"`
			Features       catalogFeatures     `json:"features"`
		} `json:"engines"`
		Storage catalogStorage `json:"storage"`
	}
	w.owner.must(200, "GET", "/database-catalog", nil, &cat)
	got := map[string][]string{}
	for _, e := range cat.Engines {
		for _, v := range e.Versions {
			got[e.Kind] = append(got[e.Kind], v.ID)
		}
		if e.Kind == "postgres" && (e.DefaultVersion != "17" || e.Features.Proxy != "pgbouncer" || !e.Features.Replication || !e.Features.ExternalTLS) {
			t.Fatalf("postgres %+v", e)
		}
	}
	if strings.Join(got["postgres"], ",") != "18,17,16,15" || strings.Join(got["redis"], ",") != "8,7,valkey-9,valkey-8" || len(got["libsql"]) != 1 {
		t.Fatalf("versions %v", got)
	}
	if cat.Storage.Enforced || cat.Storage.Driver != "local" {
		t.Fatalf("storage %+v", cat.Storage)
	}
}

func TestDatabaseVersionsThroughAPI(t *testing.T) {
	_, w, _ := p2Harness(t)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var db databaseView
	w.owner.must(201, "POST", base, map[string]any{"name": "pg18", "volume_size_gb": 20,
		"source": map[string]any{"type": "database", "database_kind": "postgres", "database_version": "18"}}, &db)
	if db.Source.DatabaseVersion != "18" || db.Source.Image != "postgres:18.6-alpine" || len(db.Volumes) != 1 ||
		db.Volumes[0].MountPath != "/var/lib/postgresql" || db.Volumes[0].SizeGB != 20 {
		t.Fatalf("database %+v", db)
	}
	svc := "/orgs/" + w.orgA + "/services/" + db.ID
	r := w.owner.must(422, "PATCH", svc, map[string]any{"source": map[string]any{"type": "database", "database_kind": "postgres", "database_version": "17"}}, nil)
	if !strings.Contains(string(r.body), `"field":"source.database_version"`) || !strings.Contains(string(r.body), "restore a backup") {
		t.Fatalf("major change: %s", r.body)
	}
	// Unrelated edits keep the version, image and threshold.
	var patched core.Service
	w.owner.must(200, "PATCH", svc, map[string]any{"resources": map[string]any{"memory_mb": 768}}, &patched)
	if patched.Source.DatabaseVersion != "18" || patched.Volumes[0].SizeGB != 20 || patched.Resources.MemoryMB != 768 {
		t.Fatalf("patched %+v", patched)
	}
	w.owner.must(422, "PATCH", svc, map[string]any{"volumes": []map[string]any{{"name": "data", "mount_path": "/var/lib/postgresql", "size_gb": 5}}}, nil)
	w.owner.must(422, "POST", base, map[string]any{"name": "big", "volume_size_gb": databases.MaxVolumeGB + 1,
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, nil)
	w.owner.must(422, "POST", base, map[string]any{"name": "old", "source": map[string]any{"type": "database", "database_kind": "mysql", "database_version": "5.7"}}, nil)
	// End of life upstream: not offered for new databases (existing ones keep running it).
	r = w.owner.must(422, "POST", base, map[string]any{"name": "eol", "source": map[string]any{"type": "database", "database_kind": "mysql", "database_version": "8.0"}}, nil)
	if !strings.Contains(string(r.body), "end of life") {
		t.Fatalf("eol: %s", r.body)
	}
	// Thresholds are a database volume feature only.
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"volumes": []map[string]any{{"name": "files", "mount_path": "/files", "size_gb": 5}}}, nil)
}

func TestDatabaseCustomImageReusesRegistryCredentials(t *testing.T) {
	h, w, _ := p2Harness(t)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	const pullSecret = "db-pull-secret-never-returned"
	var cred core.RegistryCredential
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/registry-credentials", map[string]string{
		"name": "GHCR", "server": "ghcr.io", "username": "bot", "password": pullSecret}, &cred)
	body := func(image, credential string) map[string]any {
		return map[string]any{"name": "postgis", "source": map[string]any{"type": "database", "database_kind": "postgres", "database_version": "16",
			"database_custom_image": true, "image": image, "registry_credential_id": credential}}
	}
	member := h.login("member@example.com", "member password")
	member.must(403, "POST", base, body("ghcr.io/acme/postgis:16-3.5", cred.ID), nil)
	w.owner.must(422, "POST", base, body("registry.example.com/acme/postgis:16", cred.ID), nil) // credential for another host
	w.owner.must(422, "POST", base, body("-bad", ""), nil)
	w.owner.must(422, "POST", base, body("berth/acme/pg:1", ""), nil) // reserved for images Berth builds
	w.owner.must(404, "POST", base, body("ghcr.io/acme/postgis:16-3.5", "rcr_missing"), nil)

	// Another org's credential is not found, never usable.
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other Registry"}, &other)
	var foreign core.RegistryCredential
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/registry-credentials", map[string]string{
		"name": "GHCR", "server": "ghcr.io", "username": "bot", "password": "other-org-secret"}, &foreign)
	w.owner.must(404, "POST", base, body("ghcr.io/acme/postgis:16-3.5", foreign.ID), nil)

	var db databaseView
	r := w.owner.must(201, "POST", base, body("ghcr.io/acme/postgis:16-3.5", cred.ID), &db)
	if !db.Source.DatabaseCustomImage || db.Source.Image != "ghcr.io/acme/postgis:16-3.5" || db.Source.RegistryCredentialID != cred.ID ||
		db.Volumes[0].MountPath != "/var/lib/postgresql/data" || db.Port != 5432 {
		t.Fatalf("custom database %+v", db.Source)
	}
	if strings.Contains(string(r.body), pullSecret) || strings.Contains(string(h.rawDB()), pullSecret) {
		t.Fatal("pull secret returned or stored in plain text")
	}
	// Members may still edit the database; only the credential is owner-only.
	member.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+db.ID, map[string]any{"resources": map[string]any{"memory_mb": 640}}, nil)
	member.must(403, "PATCH", "/orgs/"+w.orgA+"/services/"+db.ID, map[string]any{"source": map[string]any{"registry_credential_id": ""}}, nil)
	// Back to the pinned image of the same version is allowed (an owner drops the credential).
	var pinned core.Service
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+db.ID, map[string]any{"source": map[string]any{"database_custom_image": false, "registry_credential_id": ""}}, &pinned)
	if pinned.Source.Image != "postgres:16.15-alpine" || pinned.Source.RegistryCredentialID != "" || pinned.Source.DatabaseCustomImage {
		t.Fatalf("pinned %+v", pinned.Source)
	}
}

type storageAgent struct {
	mu    sync.Mutex
	asked []string
	sizes map[string]int64
}

func (a *storageAgent) Send(_ context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := m.GetVolumeUsage()
	if q == nil {
		return &agentpb.CommandResult{Error: "unexpected command"}, nil
	}
	out := map[string]int64{}
	for _, n := range q.GetVolumes() {
		a.asked = append(a.asked, node+"/"+n)
		if s, ok := a.sizes[n]; ok {
			out[n] = s
		}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeUsage{VolumeUsage: &agentpb.VolumeUsageResult{SizeBytes: out, MeasuredAtUnix: 1700000000}}}, nil
}

func TestDatabaseStorageAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var db databaseView
	w.owner.must(201, "POST", base, map[string]any{"name": "cache", "volume_size_gb": 2, "replicas": 1,
		"source": map[string]any{"type": "database", "database_kind": "redis", "database_version": "valkey-9"}}, &db)
	path := "/orgs/" + w.orgA + "/services/" + db.ID + "/storage"
	var v storageView
	w.owner.must(200, "GET", path, nil, &v)
	if !v.Persistent || v.Enforced || v.SizeGB != 2 || v.MountPath != "/data" || len(v.Volumes) != 0 || v.Backups.ScheduleHour != -1 || v.Backups.TargetConfigured || v.EnvironmentID != w.prod {
		t.Fatalf("before the first deploy: %+v", v)
	}
	// Once the volume has a node, its usage is measured there.
	if err := h.db.Org(w.orgA).SetVolumeNode(ctx, db.ID, w.prod, "nod_1"); err != nil {
		t.Fatal(err)
	}
	vol := "berth-" + strings.ToLower(w.orgA) + "-" + strings.ToLower(db.ID) + "-" + strings.ToLower(w.prod) + "-data"
	ag := &storageAgent{sizes: map[string]int64{vol: 1800 << 20}}
	h.s.d.DatabaseAgent = ag
	w.owner.must(200, "GET", path, nil, &v)
	if len(v.Volumes) != 1 || v.Volumes[0].Volume != vol || v.Volumes[0].NodeID != "nod_1" || v.Volumes[0].UsedBytes == nil ||
		*v.Volumes[0].UsedBytes != 1800<<20 || v.Volumes[0].State != "warning" {
		t.Fatalf("measured: %+v", v.Volumes)
	}
	member := h.login("member@example.com", "member password")
	member.must(422, "PUT", path, map[string]int{"size_gb": 1}, nil) // only grows
	member.must(422, "PUT", path, map[string]int{"size_gb": 0}, nil)
	member.must(200, "PUT", path, map[string]int{"size_gb": 10}, &v)
	if v.SizeGB != 10 || v.Volumes[0].State != "ok" {
		t.Fatalf("after growing: %+v", v)
	}
	svc, err := h.db.Org(w.orgA).Service(ctx, db.ID)
	if err != nil || databases.DataVolumeSize(svc) != 10 {
		t.Fatalf("stored %+v %v", svc, err)
	}
	// An unknown size (older agent, offline node) is reported as such, not as zero.
	ag.sizes = map[string]int64{}
	w.owner.must(200, "GET", path, nil, &v)
	if v.Volumes[0].UsedBytes != nil || v.Volumes[0].State != "unknown" {
		t.Fatalf("unmeasured %+v", v.Volumes[0])
	}
	w.owner.must(422, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/storage", nil, nil) // not a database

	// The same size again changes and audits nothing.
	auditCount := func() int {
		var l list[map[string]any]
		w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit?limit=200", nil, &l)
		n := 0
		for _, e := range l.Items {
			if e["action"] == "service.volume_size" {
				n++
			}
		}
		return n
	}
	before := auditCount()
	member.must(200, "PUT", path, map[string]int{"size_gb": 10}, &v)
	if v.SizeGB != 10 || auditCount() != before {
		t.Fatalf("a same-size PUT was recorded: %d -> %d", before, auditCount())
	}
	// Viewers read, never write.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	member.must(200, "GET", path, nil, nil)
	member.must(403, "PUT", path, map[string]int{"size_gb": 50}, nil)

	// Cross-tenant: another org's id is not found, whichever org path it is asked through.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	b.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+db.ID+"/storage", nil, nil)
	b.must(404, "PUT", "/orgs/"+orgB.ID+"/services/"+db.ID+"/storage", map[string]int{"size_gb": 100}, nil)
	b.must(404, "GET", path, nil, nil)
	// Another org's environment id through this org's database: not found, nothing written.
	var projB struct {
		Env core.Environment `json:"production_environment"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	w.owner.must(404, "GET", path+"?environment="+projB.Env.ID, nil, nil)
	w.owner.must(404, "PUT", path+"?environment="+projB.Env.ID, map[string]int{"size_gb": 100}, nil)
	if svc, _ := h.db.Org(w.orgA).Service(ctx, db.ID); databases.DataVolumeSize(svc) != 10 {
		t.Fatal("another org changed the threshold")
	}
	for _, a := range ag.asked {
		if !strings.HasPrefix(a, "nod_1/berth-"+strings.ToLower(w.orgA)+"-") {
			t.Fatalf("measured a volume outside the org: %s", a)
		}
	}
}

func TestSingleLabelCredentialNeverMatchesADockerHubImage(t *testing.T) {
	h, w, _ := p2Harness(t)
	w.owner.must(422, "POST", "/orgs/"+w.orgA+"/registry-credentials", map[string]string{
		"name": "acme", "server": "acme", "username": "bot", "password": "pw"}, nil)
	// One saved before the API refused single labels.
	cred := &core.RegistryCredential{ID: "rcr_acme", Name: "acme", Server: "acme", Username: "bot"}
	if err := h.db.Org(w.orgA).CreateRegistryCredential(context.Background(), cred, store.SealedSecret{Cipher: []byte("x"), Nonce: []byte("n")}); err != nil {
		t.Fatal(err)
	}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	w.owner.must(422, "POST", base, map[string]any{"name": "pg", "source": map[string]any{"type": "database", "database_kind": "postgres",
		"database_custom_image": true, "image": "acme/postgres:17", "registry_credential_id": cred.ID}}, nil)
	w.owner.must(422, "POST", base, map[string]any{"name": "app", "source": map[string]any{"type": "image", "image": "acme/app:1", "registry_credential_id": cred.ID}}, nil)
}
