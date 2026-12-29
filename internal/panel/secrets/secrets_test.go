package secrets

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func TestLoadOrCreateKEK(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "master.key")
	k1, err := LoadOrCreateKEK(path)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	if len(k1) != 32 || st.Mode().Perm() != 0o600 {
		t.Fatalf("len %d perm %v", len(k1), st.Mode().Perm())
	}
	k2, err := LoadOrCreateKEK(path)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatalf("reload: %v", err)
	}
	for _, perm := range []os.FileMode{0o644, 0o640, 0o604, 0o660} {
		os.Chmod(path, perm)
		if _, err := LoadOrCreateKEK(path); err == nil || !strings.Contains(err.Error(), "permissions") {
			t.Errorf("perm %#o accepted: %v", perm, err)
		}
	}
	os.Chmod(path, 0o400)
	if _, err := LoadOrCreateKEK(path); err != nil {
		t.Errorf("0400 rejected: %v", err)
	}
	short := filepath.Join(dir, "short.key")
	os.WriteFile(short, []byte("abc"), 0o600)
	if _, err := LoadOrCreateKEK(short); err == nil {
		t.Error("short key accepted")
	}
}

func TestLast4(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"a", ""},
		{"abc", ""},
		{"abcd", ""},
		{"abcdefgh", ""},
		{"abcdefghijk", ""},                      // 11: nothing
		{"abcdefghijkl", "kl"},                   // 12: last 2
		{"abcdefghijklmnopqrs", "rs"},            // 19
		{"abcdefghijklmnopqrst", "qrst"},         // 20: last 4
		{"postgres://user:pass@host/db", "t/db"}, // 28
		{"日本語のパスワード", ""},                        // 9 runes
		{"日本語のとても長いパスワードです", "です"},        // 16 runes
		{"日本語のとても長いパスワードですよね本当に", "ね本当に"}, // 21 runes
	}
	for _, tc := range tests {
		if got := Last4(tc.in); got != tc.want {
			t.Errorf("Last4(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

type env struct {
	db   *sqlite.DB
	box  *Box
	kek  []byte
	a, b graphIDs
}

type graphIDs struct {
	org, project, prod, svc, svc2 string
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	kek, err := LoadOrCreateKEK(filepath.Join(t.TempDir(), "master.key"))
	must(t, err)
	box, err := New(kek, db.System())
	must(t, err)
	mk := func(name string) graphIDs {
		u := &core.User{Email: name + "@x.io"}
		must(t, db.System().CreateUser(ctx, u))
		o := &core.Org{ID: "org_" + strings.Repeat(name[:1], 20), Slug: name, Name: name}
		key, err := box.NewOrgKey(o.ID)
		must(t, err)
		must(t, db.System().CreateOrg(ctx, o, u.ID, key))
		os := db.Org(o.ID)
		p := &core.Project{Slug: "p", Name: "p"}
		e, err := os.CreateProject(ctx, p)
		must(t, err)
		s := &core.Service{ProjectID: p.ID, Slug: "web", Name: "web"}
		s.Defaults()
		must(t, os.CreateService(ctx, s))
		s2 := &core.Service{ProjectID: p.ID, Slug: "worker", Name: "worker"}
		s2.Defaults()
		must(t, os.CreateService(ctx, s2))
		return graphIDs{o.ID, p.ID, e.ID, s.ID, s2.ID}
	}
	return &env{db: db, box: box, kek: kek, a: mk("alpha"), b: mk("bravo")}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) set(t *testing.T, g graphIDs, serviceID, key, value string, build bool) *core.Variable {
	t.Helper()
	ctx := context.Background()
	v := &core.Variable{OrgID: g.org, ProjectID: g.project, EnvironmentID: g.prod, ServiceID: serviceID, Key: key, BuildTime: build}
	must(t, e.box.EncryptVariable(ctx, v, []byte(value)))
	must(t, e.db.Org(g.org).SetVariable(ctx, v))
	return v
}

func TestResolvePublicLogSettings(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	for key, value := range map[string]string{
		"PORT": "8080", "REDIS_PORT": "6379", "NODE_ENV": "production", "LOG_LEVEL": "info",
		"PASSWORD": "637912", "TOKEN": "private-token", "SOME_VALUE": "not-a-port",
	} {
		e.set(t, e.a, "", key, value, true)
	}
	for _, build := range []bool{false, true} {
		resolve := e.box.Resolve
		if build {
			resolve = e.box.ResolveBuild
		}
		env, red, err := resolve(ctx, e.db.Org(e.a.org), e.a.prod, e.a.svc)
		must(t, err)
		if env["PORT"] != "8080" || env["PASSWORD"] != "637912" {
			t.Fatal("redaction policy changed injected values")
		}
		if want := []string{"private-token", "not-a-port", "637912"}; !reflect.DeepEqual(red, want) {
			t.Fatalf("build=%v redact=%v want=%v", build, red, want)
		}
	}
}

// Ordinary configuration is not a redaction pattern; the same value held by a variable that is
// not public still is.
func TestResolveOrdinaryConfigNotRedacted(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	for key, value := range map[string]string{
		"APP_DATA_DIR": "/home/node/.app", "DEBUG": "true", "WORKERS": "4",
		"BACKUP_DIR": "/backups", "NOTE": "/backups", "API_KEY": "/Zm9vYmFy+bGFyZ2U=", "TOKEN": "private-token",
	} {
		e.set(t, e.a, "", key, value, false)
	}
	_, red, err := e.box.Resolve(ctx, e.db.Org(e.a.org), e.a.prod, e.a.svc)
	must(t, err)
	got := map[string]bool{}
	for _, v := range red {
		got[v] = true
	}
	for _, want := range []string{"/backups", "/Zm9vYmFy+bGFyZ2U=", "private-token"} {
		if !got[want] {
			t.Errorf("%q must be redacted: %v", want, red)
		}
	}
	for _, not := range []string{"/home/node/.app", "true", "4"} {
		if got[not] {
			t.Errorf("%q must not be a redaction pattern: %v", not, red)
		}
	}
}

func TestResolve(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	e.set(t, a, "", "DATABASE_URL", "postgres://shared-secret", true)
	e.set(t, a, "", "LOG_LEVEL", "info", false)
	e.set(t, a, a.svc, "DATABASE_URL", "postgres://web-only-secret", false)
	e.set(t, a, a.svc2, "QUEUE", "worker-queue-secret", true)
	e.set(t, a, "", "EMPTY", "", false)

	os := e.db.Org(a.org)
	tests := []struct {
		name     string
		svc      string
		build    bool
		want     map[string]string
		wantRedc []string
	}{
		{"web run", a.svc, false,
			map[string]string{"DATABASE_URL": "postgres://web-only-secret", "LOG_LEVEL": "info", "EMPTY": ""},
			[]string{"postgres://web-only-secret"}},
		{"worker run", a.svc2, false,
			map[string]string{"DATABASE_URL": "postgres://shared-secret", "LOG_LEVEL": "info", "QUEUE": "worker-queue-secret", "EMPTY": ""},
			[]string{"postgres://shared-secret", "worker-queue-secret"}},
		{"web build", a.svc, true,
			map[string]string{"DATABASE_URL": "postgres://shared-secret"},
			[]string{"postgres://shared-secret"}},
		{"worker build", a.svc2, true,
			map[string]string{"DATABASE_URL": "postgres://shared-secret", "QUEUE": "worker-queue-secret"},
			[]string{"postgres://shared-secret", "worker-queue-secret"}},
		{"env only", "", false,
			map[string]string{"DATABASE_URL": "postgres://shared-secret", "LOG_LEVEL": "info", "EMPTY": ""},
			[]string{"postgres://shared-secret"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resolve := e.box.Resolve
			if tc.build {
				resolve = e.box.ResolveBuild
			}
			got, red, err := resolve(ctx, os, a.prod, tc.svc)
			must(t, err)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("env = %v, want %v", got, tc.want)
			}
			if !reflect.DeepEqual(red, tc.wantRedc) {
				t.Fatalf("redact = %v, want %v", red, tc.wantRedc)
			}
		})
	}
	// Another org's env or service through this org's store is not found.
	if _, _, err := e.box.Resolve(ctx, os, e.b.prod, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign env: %v", err)
	}
	if _, _, err := e.box.Resolve(ctx, os, a.prod, e.b.svc); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign service: %v", err)
	}
}

func TestAADAndOrgKeyBinding(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a, b := e.a, e.b
	const secret = "s3cr3t-value-do-not-leak"
	v := e.set(t, a, "", "API_KEY", secret, false)

	pt, err := e.box.DecryptVariable(ctx, v)
	must(t, err)
	if string(pt) != secret || v.Last4 != "leak" {
		t.Fatalf("roundtrip %q last4 %q", pt, v.Last4)
	}

	swaps := map[string]func(c *core.Variable){
		"key":         func(c *core.Variable) { c.Key = "OTHER" },
		"service":     func(c *core.Variable) { c.ServiceID = a.svc },
		"environment": func(c *core.Variable) { c.EnvironmentID = "env_other" },
		"project":     func(c *core.Variable) { c.ProjectID = "prj_other" },
		// Same ciphertext moved into org B: B's DEK and AAD both differ.
		"org": func(c *core.Variable) { c.OrgID, c.ProjectID, c.EnvironmentID = b.org, b.project, b.prod },
		"tamper": func(c *core.Variable) {
			c.Ciphertext = append([]byte(nil), c.Ciphertext...)
			c.Ciphertext[0] ^= 1
		},
	}
	for name, mut := range swaps {
		t.Run(name, func(t *testing.T) {
			c := *v
			mut(&c)
			_, err := e.box.DecryptVariable(ctx, &c)
			if !errors.Is(err, ErrDecrypt) {
				t.Fatalf("want ErrDecrypt, got %v", err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatal("error contains plaintext")
			}
		})
	}

	// Org A's wrapped DEK stored under org B does not unwrap (AAD = org id).
	ka, _ := e.db.System().OrgKey(ctx, a.org)
	fake := &swappedKeys{real: e.db.System(), orgID: b.org, key: &core.OrgKey{OrgID: b.org, WrappedDEK: ka.WrappedDEK}}
	box2, _ := New(e.kek, fake)
	cv := *v
	cv.OrgID = b.org
	if _, err := box2.DecryptVariable(ctx, &cv); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong org key: %v", err)
	}

	// A different KEK cannot unwrap the DEK.
	other, _ := New(bytes.Repeat([]byte{7}, 32), e.db.System())
	if _, err := other.DecryptVariable(ctx, v); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong KEK: %v", err)
	}
}

type swappedKeys struct {
	real  KeySource
	orgID string
	key   *core.OrgKey
}

func (s *swappedKeys) OrgKey(ctx context.Context, orgID string) (*core.OrgKey, error) {
	if orgID == s.orgID {
		return s.key, nil
	}
	return s.real.OrgKey(ctx, orgID)
}

func TestReencrypt(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	src := e.set(t, a, "", "TOKEN", "copy-me-please", false)
	os := e.db.Org(a.org)
	prev := &core.Environment{ProjectID: a.project, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1}
	must(t, os.CreateEnvironment(ctx, prev))
	dst := &core.Variable{OrgID: a.org, ProjectID: a.project, EnvironmentID: prev.ID, Key: "TOKEN"}
	must(t, e.box.Reencrypt(ctx, src, dst))
	must(t, os.SetVariable(ctx, dst))
	got, _, err := e.box.Resolve(ctx, os, prev.ID, "")
	must(t, err)
	if got["TOKEN"] != "copy-me-please" || dst.Last4 != src.Last4 || bytes.Equal(dst.Ciphertext, src.Ciphertext) {
		t.Fatalf("reencrypt: %v", got)
	}
}

func TestCertKey(t *testing.T) {
	box, err := New(bytes.Repeat([]byte{1}, 32), nil)
	must(t, err)
	ct, nonce, err := box.SealCertKey("crt_1", []byte("-----BEGIN PRIVATE KEY-----"))
	must(t, err)
	pt, err := box.OpenCertKey("crt_1", ct, nonce)
	if err != nil || string(pt) != "-----BEGIN PRIVATE KEY-----" {
		t.Fatalf("open: %v", err)
	}
	if _, err := box.OpenCertKey("crt_2", ct, nonce); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("swapped cert id: %v", err)
	}
	if _, _, err := box.SealCertKey("", nil); err == nil {
		t.Fatal("empty id accepted")
	}
}

func TestUserSecret(t *testing.T) {
	box, err := New(bytes.Repeat([]byte{1}, 32), nil)
	must(t, err)
	ct, nonce, err := box.SealUserSecret("usr_1", "totp", []byte("shared-secret"))
	must(t, err)
	if bytes.Contains(ct, []byte("shared-secret")) {
		t.Fatal("ciphertext holds the plaintext")
	}
	pt, err := box.OpenUserSecret("usr_1", "totp", ct, nonce)
	if err != nil || string(pt) != "shared-secret" {
		t.Fatalf("open: %v", err)
	}
	if _, err := box.OpenUserSecret("usr_2", "totp", ct, nonce); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("another user: %v", err)
	}
	if _, err := box.OpenUserSecret("usr_1", "other", ct, nonce); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("another purpose: %v", err)
	}
	// A certificate key sealed under a look-alike id never opens as a user secret.
	cct, cn, _ := box.SealCertKey("totp|usr_1", []byte("x"))
	if _, err := box.OpenUserSecret("usr_1", "totp", cct, cn); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("cert ciphertext: %v", err)
	}
	if _, _, err := box.SealUserSecret("", "totp", nil); err == nil {
		t.Fatal("empty user accepted")
	}
}

func TestRevealDatabaseCredentials(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	os := e.db.Org(a.org)
	db := &core.Service{ProjectID: a.project, Slug: "main-db", Name: "main-db",
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	db.Defaults()
	must(t, os.CreateService(ctx, db))
	e.set(t, a, db.ID, "POSTGRES_USER", "app", false)
	e.set(t, a, db.ID, "POSTGRES_PASSWORD", "pg-secret-value-1234567890", false)
	e.set(t, a, db.ID, "POSTGRES_DB", "app", false)
	e.set(t, a, db.ID, "OTHER_SECRET", "not-a-credential", false)          // the database's own, not a credential
	e.set(t, a, "", "POSTGRES_PASSWORD", "env-wide-not-the-db-one", false) // env-wide: not read
	e.set(t, a, a.svc, "POSTGRES_PASSWORD", "app-copy", false)             // another service: not read

	got, err := e.box.RevealDatabaseCredentials(ctx, os, a.prod, db.ID)
	must(t, err)
	want := map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": "pg-secret-value-1234567890", "POSTGRES_DB": "app"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("revealed %v", got)
	}
	// Not a database: refused, nothing decrypted.
	if _, err := e.box.RevealDatabaseCredentials(ctx, os, a.prod, a.svc); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("app service: %v", err)
	}
	// Another org's environment or service through this org's store is not found.
	if _, err := e.box.RevealDatabaseCredentials(ctx, os, e.b.prod, db.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign env: %v", err)
	}
	if _, err := e.box.RevealDatabaseCredentials(ctx, e.db.Org(e.b.org), e.b.prod, db.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign service: %v", err)
	}
}

// ResolveSettings decrypts the storage settings only (service over env-wide), never a secret,
// and another org's service is not found.
func TestResolveSettings(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	e.set(t, a, "", "DUCKDB_DATA_DIR", "/data/shared", false)
	e.set(t, a, a.svc, "DUCKDB_DATA_DIR", "/data/analytics", false)
	e.set(t, a, a.svc, "ANALYTICS_DATA_DIR", "/an/app/setting", false)
	e.set(t, a, a.svc, "DUCKDB_S3_SECRET_ACCESS_KEY", "never-decrypted", false)
	e.set(t, a, "", "INTERNAL_API_SECRET", "never-decrypted-either", false)
	e.set(t, a, a.svc2, "DUCKDB_STORAGE", "s3", false)
	got, err := e.box.ResolveSettings(ctx, e.db.Org(a.org), a.prod, a.svc)
	must(t, err)
	if want := map[string]string{"DUCKDB_DATA_DIR": "/data/analytics"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if _, err := e.box.ResolveSettings(ctx, e.db.Org(a.org), a.prod, e.b.svc); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org's service: %v", err)
	}
}

// Dotted and dashed names are valid variables for the container but not build secret or build
// env names (the builder refuses them), so a build never receives them.
func TestResolveBuildSkipsNonIdentifierKeys(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	for _, key := range []string{"discovery.type", "my-key", "PLAIN"} {
		e.set(t, e.a, "", key, "v-"+key, true)
	}
	env, _, err := e.box.Resolve(ctx, e.db.Org(e.a.org), e.a.prod, e.a.svc)
	must(t, err)
	if env["discovery.type"] != "v-discovery.type" || env["my-key"] != "v-my-key" {
		t.Fatalf("runtime env lost a dotted key: %v", env)
	}
	build, _, err := e.box.ResolveBuild(ctx, e.db.Org(e.a.org), e.a.prod, e.a.svc)
	must(t, err)
	if len(build) != 1 || build["PLAIN"] != "v-PLAIN" {
		t.Fatalf("build env = %v, want only PLAIN", build)
	}
}

type slowKeys struct {
	real    KeySource
	started chan struct{}
}

func (s *slowKeys) OrgKey(ctx context.Context, org string) (*core.OrgKey, error) {
	select {
	case s.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(150 * time.Millisecond):
	}
	return s.real.OrgKey(ctx, org)
}

type oneKey struct{ k *core.OrgKey }

func (o oneKey) OrgKey(context.Context, string) (*core.OrgKey, error) { return o.k, nil }

// A request that is cancelled while it loads the org key must not fail an unrelated one.
func TestOrgKeyLoadSurvivesACancelledCaller(t *testing.T) {
	kek := bytes.Repeat([]byte{3}, 32)
	b0, _ := New(kek, nil)
	k, err := b0.NewOrgKey("org_a")
	if err != nil {
		t.Fatal(err)
	}
	src := &slowKeys{real: oneKey{k}, started: make(chan struct{}, 1)}
	b, _ := New(kek, src)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := b.dek(ctx, "org_a"); first <- err }()
	<-src.started
	res := make(chan error, 1)
	go func() { _, err := b.dek(context.Background(), "org_a"); res <- err }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: %v", err)
	}
	if err := <-res; err != nil {
		t.Fatalf("the other caller failed: %v", err)
	}
}
