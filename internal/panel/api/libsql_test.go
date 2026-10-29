package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// jwtPrefix is how every token Berth mints starts ({"alg":"EdDSA",...} in base64url).
const jwtPrefix = "eyJhbGciOiJFZERTQSIs"

func TestLibSQLDatabaseAPI(t *testing.T) {
	h, w, ag := p2Harness(t)
	c := w.owner
	ctx := context.Background()
	o := "/orgs/" + w.orgA
	base := o + "/projects/" + w.project + "/services"

	c.must(422, "POST", base, map[string]any{"name": "x", "source": map[string]any{"type": "database", "database_kind": "libsql", "database_version": "1.0"}}, nil)
	var db databaseView
	c.must(201, "POST", base, map[string]any{"name": "lite", "public": true, "port": 80,
		"source": map[string]any{"type": "database", "database_kind": "libsql", "image": "evil/image:1"}, "link_to": []string{w.svc}}, &db)
	if db.Public || db.Port != 8080 || db.Source.Image != "ghcr.io/tursodatabase/libsql-server:v0.24.33" || db.Source.DatabaseVersion != "0.24" ||
		db.Health.Path != "/health" || db.URLKey != "LIBSQL_URL" || strings.Join(db.LinkKeys, ",") != "LIBSQL_URL,LIBSQL_AUTH_TOKEN" ||
		len(db.Volumes) != 1 || db.Volumes[0].MountPath != "/var/lib/sqld" || db.Resources.MemoryMB != 256 {
		t.Fatalf("database %+v", db)
	}
	// A patch cannot turn the health check off or make it public.
	var patched core.Service
	c.must(200, "PATCH", o+"/services/"+db.ID, map[string]any{"public": true, "health": map[string]any{"path": ""}}, &patched)
	if patched.Public || patched.Health.Path != "/health" {
		t.Fatalf("patched %+v", patched.Health)
	}

	// Variables: keys only. The token, public key and URL exist, nothing decrypted.
	r := c.must(200, "GET", o+"/environments/"+w.prod+"/variables", nil, nil)
	for _, k := range []string{`"key":"LIBSQL_URL"`, `"key":"LIBSQL_AUTH_TOKEN"`, `"key":"SQLD_AUTH_JWT_KEY"`, `"key":"SQLD_NODE"`} {
		if !strings.Contains(string(r.body), k) {
			t.Fatalf("missing %s in %s", k, r.body)
		}
	}
	if strings.Contains(string(r.body), jwtPrefix) || strings.Contains(string(r.body), "http://lite") {
		t.Fatalf("a value leaked: %s", r.body)
	}
	if strings.Contains(string(h.rawDB()), jwtPrefix) {
		t.Fatal("a token is stored in plain text")
	}
	// The sealed private key is there, bound to this org; the public key matches the server's.
	os := h.db.Org(w.orgA)
	k, err := os.DatabaseKey(ctx, db.ID, w.prod)
	if err != nil {
		t.Fatal(err)
	}
	vals, _, err := h.box.Resolve(ctx, os, w.prod, db.ID)
	if err != nil {
		t.Fatal(err)
	}
	if vals["SQLD_AUTH_JWT_KEY"] != k.PublicKey {
		t.Fatal("stored key does not match the server variable")
	}
	if _, err := databases.VerifyToken(k.PublicKey, vals["LIBSQL_AUTH_TOKEN"]); err != nil {
		t.Fatal(err)
	}
	if _, err := h.box.OpenOrgSecret(ctx, "org_other", databases.KeyPurpose, db.ID+"/"+w.prod, k.KeyCipher, k.KeyNonce); err == nil {
		t.Fatal("sealed key opened for another org")
	}
	app, _, _ := h.box.Resolve(ctx, os, w.prod, w.svc)
	if app["LIBSQL_URL"] != "http://"+testServiceHostname(t, h, w.orgA, db.ID, w.prod)+":8080" || app["LIBSQL_AUTH_TOKEN"] != vals["LIBSQL_AUTH_TOKEN"] {
		t.Fatalf("linked app got %q", app["LIBSQL_URL"])
	}

	// Connection info: the token variable, a URL without credentials.
	var cv connectionView
	r = c.must(200, "GET", o+"/services/"+db.ID+"/connection", nil, &cv)
	in := cv.Internal
	if in.Host != testServiceHostname(t, h, w.orgA, db.ID, w.prod) || in.Port != 8080 || in.User != "" || in.Database != "" || in.PasswordVariable != "LIBSQL_AUTH_TOKEN" ||
		in.URLTemplate != "http://"+testServiceHostname(t, h, w.orgA, db.ID, w.prod)+":8080" || in.URLVariable != "LIBSQL_URL" || strings.Join(in.LinkVariables, ",") != "LIBSQL_URL,LIBSQL_AUTH_TOKEN" {
		t.Fatalf("internal %+v", in)
	}
	if strings.Contains(string(r.body), jwtPrefix) {
		t.Fatal("connection info carries a token")
	}
	h.s.d.PublicIP = "198.51.100.20"
	var er extResp
	c.must(200, "PUT", o+"/services/"+db.ID+"/external-access", map[string]any{"enabled": true, "port": 25080, "allow_cidrs": []string{"203.0.113.0/24"}}, &er)
	if ext := er.Connection.External; !ext.Enabled || ext.Port != 25080 || ext.URLTemplate != "http://198.51.100.20:25080" {
		t.Fatalf("external %+v", ext)
	}

	// Backup: the agent gets a short-lived read-only token, never the stored full one.
	tgt := map[string]any{"endpoint": "https://s3.example.com", "bucket": "acme-backups", "access_key": "AKIA", "secret_key": "s3-very-secret-key-1234"}
	c.must(200, "PUT", o+"/backup-target", tgt, nil)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual"}
	must(t, os.CreateDeployment(ctx, dep))
	must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, NodeID: "nod_1", ContainerID: "ctr_lite", State: core.InstanceHealthy}))
	c.must(201, "POST", o+"/services/"+db.ID+"/backups", nil, nil)
	h.s.d.P2.Backups.Wait()
	if len(ag.cmds) != 1 || ag.cmds[0].GetKind() != "libsql" || !strings.HasSuffix(ag.cmds[0].GetObjectKey(), ".sql.gz") {
		t.Fatalf("agent command %v", ag.cmds)
	}
	tok := ag.cmds[0].GetDbEnv()["BERTH_DB_TOKEN"]
	claims, err := databases.VerifyToken(k.PublicKey, tok)
	if err != nil || claims["a"] != "ro" || claims["exp"] == nil || tok == vals["LIBSQL_AUTH_TOKEN"] || len(ag.cmds[0].GetDbEnv()) != 1 {
		t.Fatalf("backup token claims %v err %v", claims, err)
	}

	// Another org's owner sees nothing of it.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	b.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+db.ID+"/connection", nil, nil)
	b.must(404, "POST", "/orgs/"+orgB.ID+"/services/"+db.ID+"/backups", nil, nil)
	if _, err := h.db.Org(orgB.ID).DatabaseKey(ctx, db.ID, w.prod); err == nil {
		t.Fatal("cross-org key read")
	}
}

// TestLibSQLReveal: the reveal returns the token and URLs without credentials, never the server
// key variables or the signing key.
func TestLibSQLReveal(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.Credentials = h.box
	c := w.owner
	ctx := context.Background()
	o := "/orgs/" + w.orgA
	var db databaseView
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "lite",
		"source": map[string]any{"type": "database", "database_kind": "libsql"}}, &db)
	vals, _, err := h.box.Resolve(ctx, h.db.Org(w.orgA), w.prod, db.ID)
	must(t, err)
	c.must(200, "PUT", o+"/services/"+db.ID+"/external-access", map[string]any{"enabled": true, "port": 25080}, nil)
	h.s.d.PublicIP = "198.51.100.20"
	var v revealView
	r := c.must(200, "POST", o+"/services/"+db.ID+"/connection/reveal", nil, &v)
	if v.Password != vals["LIBSQL_AUTH_TOKEN"] || !strings.HasPrefix(v.Password, jwtPrefix) || v.User != "" || v.Database != "" ||
		v.InternalURL != "http://"+testServiceHostname(t, h, w.orgA, db.ID, w.prod)+":8080" || v.ExternalURL != "http://198.51.100.20:25080" {
		t.Fatalf("reveal %+v", v)
	}
	if strings.Contains(string(r.body), vals["SQLD_AUTH_JWT_KEY"]) {
		t.Fatal("reveal returned the server key variable")
	}
	got, err := h.box.RevealDatabaseCredentials(ctx, h.db.Org(w.orgA), w.prod, db.ID)
	must(t, err)
	if len(got) != 1 || got["LIBSQL_AUTH_TOKEN"] == "" {
		t.Fatalf("revealed keys %v", got)
	}
}
