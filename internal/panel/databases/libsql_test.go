package databases

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

func TestLibSQLCredentials(t *testing.T) {
	c := Generate("libsql")
	if c.key == nil || c.User != "" || c.Database != "" {
		t.Fatalf("credentials %+v", c)
	}
	sv := ServiceVariables("libsql", c)
	if sv["SQLD_NODE"] != "standalone" || sv[LibSQLTokenKey] != c.Password || len(sv) != 3 {
		t.Fatalf("service variables %v", sv)
	}
	claims, err := VerifyToken(sv["SQLD_AUTH_JWT_KEY"], c.Password)
	if err != nil {
		t.Fatal(err)
	}
	if claims["a"] != "rw" || claims["exp"] != nil || claims["iat"] == nil {
		t.Fatalf("claims %v", claims)
	}
	// Another key pair's public key does not verify the token.
	if _, err := VerifyToken(publicKeyOf(Generate("libsql").key), c.Password); err == nil {
		t.Fatal("token verified with a foreign key")
	}
	// Tampered claims break the signature.
	parts := strings.Split(c.Password, ".")
	parts[1] = b64.EncodeToString([]byte(`{"a":"rw","id":"x"}`))
	if _, err := VerifyToken(sv["SQLD_AUTH_JWT_KEY"], strings.Join(parts, ".")); err == nil {
		t.Fatal("tampered token verified")
	}
	assertNoPrivateKey(t, c.key, sv)
	if u := URL("libsql", "my-db", c); u != "http://my-db:8080" {
		t.Fatalf("url %q", u)
	}
	lv := LinkVariables("libsql", "", "my-db", c)
	if lv[LibSQLURLKey] != "http://my-db:8080" || lv[LibSQLTokenKey] != c.Password || len(lv) != 2 {
		t.Fatalf("link variables %v", lv)
	}
	if got := strings.Join(LinkKeys("libsql", ""), ","); got != "LIBSQL_URL,LIBSQL_AUTH_TOKEN" {
		t.Fatal(got)
	}
	if got := strings.Join(LinkKeys("postgres", ""), ","); got != "POSTGRES_URL,POSTGRES_READ_URL" {
		t.Fatal(got)
	}
	if u := URLTemplate("libsql", "2001:db8::1", 20001); u != "http://[2001:db8::1]:20001" {
		t.Fatalf("template %q", u)
	}
	if conn := ConnectionOf("libsql"); conn.PasswordVariable != LibSQLTokenKey || conn.User != "" {
		t.Fatalf("connection %+v", conn)
	}
	if got := CredentialKeys("libsql"); len(got) != 1 || got[0] != LibSQLTokenKey {
		t.Fatalf("credential keys %v", got)
	}
	back, ok := CredentialsFromEnv("libsql", sv)
	if !ok || back.Password != c.Password || back.key != nil {
		t.Fatalf("from env %+v", back)
	}
	// Without a key there is nothing safe to give the server: no variables at all, rather
	// than a server without SQLD_AUTH_JWT_KEY (which would accept every client).
	if ServiceVariables("libsql", back) != nil {
		t.Fatal("service variables without a key")
	}
}

func TestMintTokenExpiry(t *testing.T) {
	c := Generate("libsql")
	now := time.Unix(1_800_000_000, 0)
	claims, err := VerifyToken(publicKeyOf(c.key), MintToken(c.key, "ro", now, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if claims["a"] != "ro" || claims["iat"].(float64) != float64(now.Unix()) || claims["exp"].(float64) != float64(now.Add(time.Hour).Unix()) {
		t.Fatalf("claims %v", claims)
	}
}

// assertNoPrivateKey fails when any value carries the private key or its seed, in any of the
// encodings a careless change might use.
func assertNoPrivateKey(t *testing.T, key ed25519.PrivateKey, vals map[string]string) {
	t.Helper()
	forms := []string{string(key.Seed()), hex.EncodeToString(key.Seed()), base64.StdEncoding.EncodeToString(key.Seed()),
		b64.EncodeToString(key.Seed()), base64.StdEncoding.EncodeToString(key), b64.EncodeToString(key), hex.EncodeToString(key)}
	for k, v := range vals {
		for _, f := range forms {
			if strings.Contains(v, f) || strings.Contains(v, strings.TrimRight(f, "=")) {
				t.Fatalf("variable %s carries the private key", k)
			}
		}
	}
}

func TestLibSQLCreateLinkAndKeys(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newEnvDB(t, "libsql", f.app.ID)
	if db.Health.Path != "/health" || db.Port != 8080 || db.Source.Image != "ghcr.io/tursodatabase/libsql-server:v0.24.33" {
		t.Fatalf("normalized %+v", db)
	}
	keys := map[string]ed25519.PrivateKey{}
	for _, env := range []*core.Environment{f.prod, f.preview} {
		dv := vars(t, f.os, env.ID, db.ID)
		priv, row, err := f.m.signingKey(ctx, f.os, db.ID, env.ID)
		if err != nil {
			t.Fatalf("%s: %v", env.Name, err)
		}
		keys[env.ID] = priv
		if row.PublicKey != dv["SQLD_AUTH_JWT_KEY"] {
			t.Fatalf("%s: stored key does not match the server's", env.Name)
		}
		if _, err := VerifyToken(dv["SQLD_AUTH_JWT_KEY"], dv[LibSQLTokenKey]); err != nil {
			t.Fatalf("%s: token: %v", env.Name, err)
		}
		av := vars(t, f.os, env.ID, f.app.ID)
		if av[LibSQLURLKey] != "http://"+core.ServiceHostname(db.ID, env.ID)+":8080" || av[LibSQLTokenKey] != dv[LibSQLTokenKey] {
			t.Fatalf("%s: app variables %v", env.Name, av)
		}
		// Neither the database's nor the app's variables carry the private key.
		assertNoPrivateKey(t, priv, dv)
		assertNoPrivateKey(t, priv, av)
		// The sealed blob is bound to this service and environment.
		if _, err := f.m.Secrets.OpenOrgSecret(ctx, f.org, KeyPurpose, keyID(db.ID, "env_other"), row.KeyCipher, row.KeyNonce); err == nil {
			t.Fatal("sealed key opened under another id")
		}
	}
	if keys[f.prod.ID].Equal(keys[f.preview.ID]) {
		t.Fatal("preview shares the production key")
	}
	if strings.Contains(vars(t, f.os, f.preview.ID, f.app.ID)[LibSQLTokenKey], vars(t, f.os, f.prod.ID, db.ID)[LibSQLTokenKey]) {
		t.Fatal("preview got the production token")
	}

	// Backups get a fresh read-only token with an expiry, signed by the stored key.
	env, err := f.m.BackupCredentials(ctx, f.os, db, f.prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := VerifyToken(vars(t, f.os, f.prod.ID, db.ID)["SQLD_AUTH_JWT_KEY"], env["BERTH_DB_TOKEN"])
	if err != nil || claims["a"] != "ro" || claims["exp"] == nil || len(env) != 1 {
		t.Fatalf("backup env %v claims %v err %v", env, claims, err)
	}

	// Restores get a short-lived read-write token with an expiry so /v2/pipeline replay succeeds.
	renv, err := f.m.RestoreCredentials(ctx, f.os, db, f.prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	rclaims, err := VerifyToken(vars(t, f.os, f.prod.ID, db.ID)["SQLD_AUTH_JWT_KEY"], renv["BERTH_DB_TOKEN"])
	if err != nil || rclaims["a"] != "rw" || rclaims["exp"] == nil || len(renv) != 1 {
		t.Fatalf("restore env %v claims %v err %v", renv, rclaims, err)
	}
}

func TestLibSQLRepairAndPreviewProvisioning(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newEnvDB(t, "libsql")
	before := vars(t, f.os, f.prod.ID, db.ID)
	// Deleting the public key variable would leave sqld open to everyone; the next deploy
	// puts it back from the stored key (and keeps the token).
	all, _ := f.os.Variables(ctx, f.prod.ID)
	for _, v := range all {
		if v.ServiceID == db.ID && (v.Key == "SQLD_AUTH_JWT_KEY" || v.Key == "SQLD_NODE") {
			if err := f.os.DeleteVariable(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := f.m.PrepareDeploy(ctx, f.os, db, f.prod); err != nil {
		t.Fatal(err)
	}
	after := vars(t, f.os, f.prod.ID, db.ID)
	if after["SQLD_AUTH_JWT_KEY"] != before["SQLD_AUTH_JWT_KEY"] || after["SQLD_NODE"] != "standalone" || after[LibSQLTokenKey] != before[LibSQLTokenKey] {
		t.Fatalf("repair: before %v after %v", before, after)
	}

	// A preview created later gets its own key pair on first deploy, and a service linked
	// afterwards gets both variables there.
	pr2 := &core.Environment{ID: ids.New(ids.Environment), ProjectID: f.project.ID, Kind: core.EnvPreview, Name: "pr-2"}
	if err := f.os.CreateEnvironment(ctx, pr2); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Link(ctx, f.org, db.ID, f.app.ID, ""); err != nil {
		t.Fatal(err)
	}
	d2, a2 := vars(t, f.os, pr2.ID, db.ID), vars(t, f.os, pr2.ID, f.app.ID)
	if d2["SQLD_AUTH_JWT_KEY"] == "" || d2["SQLD_AUTH_JWT_KEY"] == before["SQLD_AUTH_JWT_KEY"] || a2[LibSQLTokenKey] != d2[LibSQLTokenKey] {
		t.Fatalf("pr-2 db %v app %v", d2, a2)
	}
	// An app that lost only the token variable gets it back on deploy; the URL is kept.
	all, _ = f.os.Variables(ctx, pr2.ID)
	for _, v := range all {
		if v.ServiceID == f.app.ID && v.Key == LibSQLTokenKey {
			_ = f.os.DeleteVariable(ctx, v.ID)
		}
	}
	if err := f.m.PrepareDeploy(ctx, f.os, f.app, pr2); err != nil {
		t.Fatal(err)
	}
	if got := vars(t, f.os, pr2.ID, f.app.ID); got[LibSQLTokenKey] != d2[LibSQLTokenKey] || got[LibSQLURLKey] != "http://"+core.ServiceHostname(db.ID, pr2.ID)+":8080" {
		t.Fatalf("app after prepare %v", got)
	}
}

func TestLibSQLMissingKeyFailsClosed(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	// A libSQL database whose environment has a token but neither the public key variable nor
	// a stored key: nothing to restore from, so the deploy is refused instead of starting a
	// server that accepts every client.
	db := &core.Service{ID: ids.New(ids.Service), ProjectID: f.project.ID, Name: "lite", Slug: "lite", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
	db.Defaults()
	if err := Normalize(db); err != nil {
		t.Fatal(err)
	}
	if err := f.os.CreateService(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := f.m.setVars(ctx, f.os, f.prod, db.ID, map[string]string{LibSQLTokenKey: "tok.en.x"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.m.PrepareDeploy(ctx, f.os, db, f.prod); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("want invalid, got %v", err)
	}
	// Backups fall back to the stored token when there is no key.
	env, err := f.m.BackupCredentials(ctx, f.os, db, f.prod.ID)
	if err != nil || env["BERTH_DB_TOKEN"] != "tok.en.x" {
		t.Fatalf("fallback backup env %v %v", env, err)
	}
}

func TestSharedD2RetriesFailedProvisioningWithoutReplacingLiveDatabase(t *testing.T) {
	for _, status := range []core.DeployStatus{core.DeployFailed, core.DeployCancelled, core.DeployQueued, core.DeployLive} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			f := setup(t)
			db := &core.Service{ID: ids.New(ids.Service), ProjectID: f.project.ID, Name: "d2", Slug: "d2", Platform: core.PlatformD2, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
			db.Defaults()
			if err := f.m.Create(ctx, f.ms, f.org, db, CreateOptions{LinkTo: []string{f.app.ID}}); err != nil {
				t.Fatal(err)
			}
			scope, err := f.os.Environment(ctx, "env_resources_"+f.project.ID)
			if err != nil {
				t.Fatal(err)
			}
			first := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: db.ID, EnvironmentID: scope.ID, Status: status, Image: "libsql:first", CreatedAt: time.Now().Add(-time.Hour)}
			if err := f.os.CreateDeployment(ctx, first); err != nil {
				t.Fatal(err)
			}
			want := 1
			if status == core.DeployFailed || status == core.DeployCancelled {
				want = 2
			}
			if status == core.DeployLive {
				// A failed newer deployment does not make a serving database disappear.
				if err := f.os.CreateDeployment(ctx, &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: db.ID, EnvironmentID: scope.ID, Status: core.DeployFailed, CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				want = 2
			}
			for range 2 {
				if err := f.m.PrepareDeploy(ctx, f.os, f.app, f.preview); err != nil {
					t.Fatal(err)
				}
			}
			deps, err := f.os.Deployments(ctx, db.ID, scope.ID, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(deps) != want {
				t.Fatalf("got %d deployments, want %d", len(deps), want)
			}
			if status == core.DeployFailed || status == core.DeployCancelled {
				if deps[0].Status != core.DeployQueued {
					t.Fatalf("retry not queued: %+v", deps[0])
				}
			}
		})
	}
}

func TestQueryTokenAccessAndExpiry(t *testing.T) {
	f := setup(t)
	db := f.newDB(t, "libsql")
	ctx := context.Background()
	for _, write := range []bool{false, true} {
		token, err := f.m.QueryToken(ctx, f.os, db, f.prod.ID, write)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := VerifyToken(vars(t, f.os, f.prod.ID, db.ID)["SQLD_AUTH_JWT_KEY"], token)
		if err != nil {
			t.Fatal(err)
		}
		want := "ro"
		if write {
			want = "rw"
		}
		if claims["a"] != want || claims["exp"].(float64)-claims["iat"].(float64) != 60 {
			t.Fatal("query token scope or expiry lost")
		}
	}
	if _, err := f.m.QueryToken(ctx, f.os, db, "foreign", false); err == nil {
		t.Fatal("foreign environment minted a token")
	}
}
