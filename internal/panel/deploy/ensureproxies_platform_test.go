package deploy

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// externalTLSFingerprintWant is unit-tested directly first (the exact comparison ensureProxies
// uses), then TestEnsureProxiesPlatformHotReload exercises it through a real deployment.

func TestExternalTLSFingerprintWant(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	ctx := context.Background()
	stored, _, err := dbexternal.IssueCert([]string{"stored.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fresh, freshKey, err := dbexternal.IssueCert([]string{"fresh.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("self-signed always compares the stored certificate", func(t *testing.T) {
		e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert(string(fresh), freshKey, nil))
		r := &run{o: e.o, ext: &store.ExternalAccess{TLSCertPEM: string(stored)}}
		if got, want := r.externalTLSFingerprintWant(ctx), tlsFingerprint(true, string(stored)); got != want {
			t.Fatalf("self-signed used the live platform certificate instead of its own: got %s want %s", got, want)
		}
	})

	t.Run("platform compares the current shared certificate, not the stored copy", func(t *testing.T) {
		// The row still has the old certificate (a rotate that hot-reloaded the proxy but
		// crashed before persisting, dbcert.go); the *current* platform certificate has moved
		// on. ensureProxies must compare against the current one, or a stuck row and a stuck
		// proxy would agree with each other forever.
		e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert(string(fresh), freshKey, nil))
		r := &run{o: e.o, ext: &store.ExternalAccess{TLSIssuer: platformTLSIssuer, TLSCertPEM: string(stored)}}
		if got, want := r.externalTLSFingerprintWant(ctx), tlsFingerprint(true, string(fresh)); got != want {
			t.Fatalf("platform issuer did not use the live certificate: got %s want %s", got, want)
		}
	})

	t.Run("platform falls back to the stored certificate when the live one cannot be read", func(t *testing.T) {
		e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert("", nil, core.ErrNotFound))
		r := &run{o: e.o, ext: &store.ExternalAccess{TLSIssuer: platformTLSIssuer, TLSCertPEM: string(stored)}}
		if got, want := r.externalTLSFingerprintWant(ctx), tlsFingerprint(true, string(stored)); got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	})
}

// TestEnsureProxiesPlatformHotReload drives a real deployment of a platform-issuer database,
// then exercises ensureProxies through a second deployment: a successful hot reload
// (OnDBCertificate) must not replace the proxy; one that never reached it (the certificate moved
// on with nothing to hot-reload it) must.
func TestEnsureProxiesPlatformHotReload(t *testing.T) {
	e := newTestEnv(t, 1)
	defer e.stop()
	ctx := context.Background()

	// Re-point this env's default org/project/environment at a fresh org with a slug: memstore
	// does not generate one (unlike store/sqlite), and platformDBHost needs it. tenv's helpers
	// (e.service, e.setExternal, e.queue, ...) all read e.org/e.proj/e.env dynamically, so this
	// is enough to run the rest of the test as if "orgp" were the env's own org.
	if err := e.st.System().CreateOrg(ctx, &core.Org{ID: "orgp", Slug: "acme"}, "usrp", nil); err != nil {
		t.Fatal(err)
	}
	envp, err := e.st.Org("orgp").CreateProject(ctx, &core.Project{ID: "projp"})
	if err != nil {
		t.Fatal(err)
	}
	e.org, e.proj, e.env = "orgp", "projp", envp.ID

	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.secrets = box
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"acme-mydb.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var current atomic.Pointer[DBCertificateSource]
	renew := func(s DBCertificateSource) { current.Store(&s) }
	renew(fakeDBCert(string(certPEM), keyPEM, nil))
	e.configure(func(o *Orchestrator) {
		o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", func(ctx context.Context) (string, []byte, error) { return (*current.Load())(ctx) })
	})

	svc := e.service("svc_pgp", func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 5432, false, true
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17.11-alpine"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/postgresql/data"}}
		s.DNSLabel = "mydb"
	})
	e.setExternal(&store.ExternalAccess{ServiceID: svc.ID, Enabled: true, Port: 25432, RequestedPort: 25432, TLSIssuer: platformTLSIssuer})

	d1 := e.queue(svc.ID, nil)
	e.wait(d1.ID, core.DeployLive)
	proxy1 := "ctr-" + externalRun(e).msg.GetRun().GetInstanceId()
	externalRunsBefore := externalRunCount(e)

	// A certificate renewal that successfully hot-reloads this proxy and persists.
	if err := e.o.OnDBCertificate(ctx, core.Certificate{CertPEM: certPEM, Purpose: "db-external"}); err != nil {
		t.Fatal(err)
	}
	ext, err := e.st.Org("orgp").ExternalAccess(ctx, svc.ID)
	if err != nil || ext.TLSCertPEM != string(certPEM) {
		t.Fatalf("hot reload did not persist: %v %q", err, ext.TLSCertPEM)
	}

	// Every deployment replaces the database member's own container regardless (normal version
	// churn); only the proxy's replacement, or lack of it, is what this test is about, so the
	// assertions below count RunContainers that publish external ports, not every RunContainer.
	d2 := e.queue(svc.ID, func(d *core.Deployment) { d.Trigger = "config" })
	e.wait(d2.ID, core.DeployLive)
	if got := externalRunCount(e); got != externalRunsBefore {
		t.Fatalf("a hot-reloaded proxy was replaced anyway: %d external-port run commands before the second deploy, %d after", externalRunsBefore, got)
	}
	if got := "ctr-" + externalRun(e).msg.GetRun().GetInstanceId(); got != proxy1 {
		t.Fatalf("proxy container changed despite a matching fingerprint: %s -> %s", proxy1, got)
	}

	// The platform certificate renews again, but nothing hot-reloads this proxy (no
	// OnDBCertificate call this time): ensureProxies must now see the mismatch and replace it.
	certPEM2, keyPEM2, err := dbexternal.IssueCert([]string{"acme-mydb.db.example.com"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	renew(fakeDBCert(string(certPEM2), keyPEM2, nil))
	externalRunsBefore = externalRunCount(e)
	d3 := e.queue(svc.ID, func(d *core.Deployment) { d.Trigger = "config" })
	e.wait(d3.ID, core.DeployLive)
	if got := externalRunCount(e); got == externalRunsBefore {
		t.Fatal("a proxy whose certificate moved on without a hot reload was not replaced")
	}
	if got := "ctr-" + externalRun(e).msg.GetRun().GetInstanceId(); got == proxy1 {
		t.Fatal("the stale proxy container was kept")
	}
}

// externalRunCount is how many RunContainers published external ports so far (the proxy, never
// the database member itself): the signal this test uses for "was the proxy replaced".
func externalRunCount(e *tenv) int {
	n := 0
	for _, s := range e.agents.cmds("run") {
		if len(s.msg.GetRun().GetExternalPorts()) > 0 {
			n++
		}
	}
	return n
}
