package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

func TestCAChainFile(t *testing.T) {
	leaf := "-----BEGIN CERTIFICATE-----\nbGVhZg==\n-----END CERTIFICATE-----\n"
	mid := "-----BEGIN CERTIFICATE-----\naW50ZXJtZWRpYXRl\n-----END CERTIFICATE-----\n"
	if got := caChainFile([]byte(leaf)); string(got) != leaf {
		t.Fatalf("single certificate: ca.pem = %q, want the same certificate (self-signed behavior)", got)
	}
	if got := caChainFile([]byte(leaf + mid)); string(got) != mid {
		t.Fatalf("full chain: ca.pem = %q, want only the intermediate", got)
	}
	if got := caChainFile(nil); len(got) != 0 {
		t.Fatalf("empty input: ca.pem = %q", got)
	}
}

// newPlatformOrg sets up an org with a slug (platformDBHost needs one) and a database service
// with a DNS label, independent of e.org/e.proj: memstore does not generate either, so both
// must be set directly here.
func newPlatformOrg(t *testing.T, e *tenv, orgID, slug, svcID, dnsLabel, kind string) *core.Service {
	t.Helper()
	ctx := context.Background()
	if err := e.st.System().CreateOrg(ctx, &core.Org{ID: orgID, Slug: slug}, "usr_"+orgID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Org(orgID).CreateProject(ctx, &core.Project{ID: "prj_" + orgID}); err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{
		ID: svcID, ProjectID: "prj_" + orgID, Slug: strings.TrimPrefix(svcID, "svc_"), Port: 5432, Public: false, Stateful: true,
		Source:   core.Source{Type: core.SourceDatabase, DatabaseKind: kind, Image: "postgres:17.11-alpine"},
		Volumes:  []core.Volume{{Name: "data", MountPath: "/var/lib/postgresql/data"}},
		DNSLabel: dnsLabel,
	}
	if err := e.st.Org(orgID).CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	return svc
}

// fakeDBCert returns a fresh copy of keyPEM on every call: the production code (externalTLS,
// reconcileDBProxies) clears the slice it gets back once it is done with it, like any private
// key; a shared backing array would let that scrub reach back into the test's own copy.
func fakeDBCert(certPEM string, keyPEM []byte, err error) DBCertificateSource {
	return func(context.Context) (string, []byte, error) { return certPEM, append([]byte(nil), keyPEM...), err }
}

func TestExternalTLSPlatformIssuer(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	ctx := context.Background()
	svc := newPlatformOrg(t, e, "org2", "acme", "svc_pg2", "mydb", "postgres")
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.o.secrets = box
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"acme-mydb.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	node := core.Node{ID: "node1", PublicAddress: "db.example.com"}
	ports := []*agentpb.ExternalPort{{HostPort: 25432, ContainerPort: 5432}}

	t.Run("success", func(t *testing.T) {
		e.o.SetExternalTLSDependencies(filesCapability(true), func(core.Node) string { return "198.51.100.1" }, "example.com", fakeDBCert(string(certPEM), keyPEM, nil))
		ext := &store.ExternalAccess{OrgID: "org2", ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1", TLSIssuer: platformTLSIssuer}
		if err := e.st.Org("org2").SetExternalAccess(ctx, ext); err != nil {
			t.Fatal(err)
		}
		r := &run{o: e.o, os: e.st.Org("org2"), dep: &core.Deployment{OrgID: "org2"}, svc: svc, red: NewRedactor(nil), ext: ext}
		files, err := r.externalTLS(ctx, node, ports)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 2 {
			t.Fatalf("postgres files = %+v", files)
		}
		if r.ext.TLSCertPEM != string(certPEM) {
			t.Fatalf("TLSCertPEM = %q, want the platform certificate", r.ext.TLSCertPEM)
		}
		if len(r.ext.TLSHosts) != 1 || r.ext.TLSHosts[0] != "acme-mydb.db.example.com" {
			t.Fatalf("TLSHosts = %v", r.ext.TLSHosts)
		}
		key, err := dbexternal.OpenKey(box, "org2", r.ext)
		if err != nil || string(key) != string(keyPEM) {
			t.Fatalf("sealed key round trip: %v %q", err, key)
		}
	})

	t.Run("certificate pending", func(t *testing.T) {
		e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert("", nil, core.ErrNotFound))
		ext := &store.ExternalAccess{OrgID: "org2", ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1", TLSIssuer: platformTLSIssuer}
		if err := e.st.Org("org2").SetExternalAccess(ctx, ext); err != nil {
			t.Fatal(err)
		}
		r := &run{o: e.o, os: e.st.Org("org2"), dep: &core.Deployment{OrgID: "org2"}, svc: svc, red: NewRedactor(nil), ext: ext}
		if _, err := r.externalTLS(ctx, node, ports); err == nil || err.Error() != ErrDBCertificatePending {
			t.Fatalf("err = %v, want %q", err, ErrDBCertificatePending)
		}
	})

	t.Run("ACME disabled", func(t *testing.T) {
		e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", nil)
		ext := &store.ExternalAccess{OrgID: "org2", ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1", TLSIssuer: platformTLSIssuer}
		if err := e.st.Org("org2").SetExternalAccess(ctx, ext); err != nil {
			t.Fatal(err)
		}
		r := &run{o: e.o, os: e.st.Org("org2"), dep: &core.Deployment{OrgID: "org2"}, svc: svc, red: NewRedactor(nil), ext: ext}
		if _, err := r.externalTLS(ctx, node, ports); err == nil || !strings.Contains(err.Error(), "no-acme") {
			t.Fatalf("err = %v, want the ACME-disabled error", err)
		}
	})

	t.Run("no base domain", func(t *testing.T) {
		e.o.SetExternalTLSDependencies(filesCapability(true), nil, "", fakeDBCert(string(certPEM), keyPEM, nil))
		ext := &store.ExternalAccess{OrgID: "org2", ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1", TLSIssuer: platformTLSIssuer}
		if err := e.st.Org("org2").SetExternalAccess(ctx, ext); err != nil {
			t.Fatal(err)
		}
		r := &run{o: e.o, os: e.st.Org("org2"), dep: &core.Deployment{OrgID: "org2"}, svc: svc, red: NewRedactor(nil), ext: ext}
		if _, err := r.externalTLS(ctx, node, ports); err == nil || !strings.Contains(err.Error(), "base domain") {
			t.Fatalf("err = %v, want the missing-base-domain error", err)
		}
	})
}

func TestExternalCertStalePlatformIgnoresHostCoverage(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"acme-mydb.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	ext := &store.ExternalAccess{OrgID: "org1", ServiceID: "svc_pg", TLSIssuer: platformTLSIssuer, TLSCertPEM: string(certPEM)}
	if err := dbexternal.SealKey(box, "org1", ext, keyPEM); err != nil {
		t.Fatal(err)
	}
	r := &run{o: e.o, dep: &core.Deployment{OrgID: "org1"}, ext: ext}
	// A node whose public address is nothing like the certificate's wildcard name: a self-signed
	// certificate would be stale here (host not covered); a platform certificate is not, because
	// NeedsReissue's host loop is skipped for it.
	if r.externalCertStale(core.Node{ID: "node9", PublicAddress: "totally-unrelated.example.net"}) {
		t.Fatal("a platform certificate was treated as stale for a mismatched node address")
	}
	// Expiry still applies.
	expired, _, err := dbexternal.IssueCert([]string{"acme-mydb.db.example.com"}, time.Now().Add(-900*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ext.TLSCertPEM = string(expired)
	if !r.externalCertStale(core.Node{ID: "node9"}) {
		t.Fatal("an expired platform certificate was not treated as stale")
	}
	// A missing key is always stale, whatever the issuer.
	ext.TLSCertPEM, ext.TLSKeySealed = string(certPEM), nil
	if !r.externalCertStale(core.Node{ID: "node9"}) {
		t.Fatal("a missing key was not treated as stale")
	}
}

// ---------- hooks: DBCertificateNeeded, OnDBCertificate, DBRecordsWanted ----------

func TestDBCertificateNeeded(t *testing.T) {
	e := newTestEnv(t, 1)
	defer e.stop()
	ctx := context.Background()
	if e.o.DBCertificateNeeded(ctx) {
		t.Fatal("needed with nothing platform-issuer configured")
	}
	svc := newPlatformOrg(t, e, "org3", "beta", "svc_pg3", "mydb3", "postgres")
	if err := e.st.Org("org3").SetExternalAccess(ctx, &store.ExternalAccess{OrgID: "org3", ServiceID: svc.ID, Enabled: true, TLSIssuer: platformTLSIssuer, NodeID: "node1"}); err != nil {
		t.Fatal(err)
	}
	if e.o.DBCertificateNeeded(ctx) {
		t.Fatal("needed without a live proxy instance (discovery derives from AllLiveInstances)")
	}
	if err := e.st.Org("org3").CreateInstance(ctx, &core.Instance{
		ID: "ins_proxy3", OrgID: "org3", ServiceID: svc.ID, NodeID: "node1", ContainerID: "ctr-proxy3",
		State: core.InstanceHealthy, Member: -1, // databases.ProxyMember
	}); err != nil {
		t.Fatal(err)
	}
	if !e.o.DBCertificateNeeded(ctx) {
		t.Fatal("not needed with a live platform-issuer proxy")
	}
}

// platformProxySetup creates an org, a database service, a platform-issuer ExternalAccess and a
// live proxy instance on node1: the minimum platformExternalAccesses can discover.
func platformProxySetup(t *testing.T, e *tenv, orgID, slug, svcID, dnsLabel, kind string) (*core.Service, *core.Instance) {
	t.Helper()
	ctx := context.Background()
	svc := newPlatformOrg(t, e, orgID, slug, svcID, dnsLabel, kind)
	if err := e.st.Org(orgID).SetExternalAccess(ctx, &store.ExternalAccess{OrgID: orgID, ServiceID: svc.ID, Enabled: true, TLS: true, TLSIssuer: platformTLSIssuer, NodeID: "node1", Port: 25432}); err != nil {
		t.Fatal(err)
	}
	inst := &core.Instance{ID: "ins_proxy_" + orgID, OrgID: orgID, ServiceID: svc.ID, EnvironmentID: "env_" + orgID, NodeID: "node1", ContainerID: "ctr-proxy-" + orgID, State: core.InstanceHealthy, Member: -1}
	if err := e.st.Org(orgID).CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	return svc, inst
}

func TestOnDBCertificateRotatesAndPersists(t *testing.T) {
	e := newTestEnv(t, 1)
	defer e.stop()
	ctx := context.Background()
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.o.secrets = box
	svc, inst := platformProxySetup(t, e, "org4", "gamma", "svc_pg4", "mydb4", "postgres")
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"gamma-mydb4.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert(string(certPEM), keyPEM, nil))

	if err := e.o.OnDBCertificate(ctx, core.Certificate{CertPEM: certPEM, Purpose: "db-external"}); err != nil {
		t.Fatal(err)
	}

	rotated := e.agents.cmds("dbcontrol")
	var found bool
	for _, s := range rotated {
		dc := s.msg.GetDatabaseControl()
		if dc.GetOp() == "external_tls_rotate" && dc.GetContainerId() == inst.ContainerID {
			found = true
			if dc.GetOrgId() != "org4" || dc.GetServiceId() != svc.ID || dc.GetKind() != "postgres" {
				t.Fatalf("rotate sent with the wrong scope: %+v", dc)
			}
		}
	}
	if !found {
		t.Fatalf("no external_tls_rotate sent to node1's proxy; sent: %+v", rotated)
	}
	ext, err := e.st.Org("org4").ExternalAccess(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ext.TLSCertPEM != string(certPEM) {
		t.Fatalf("TLSCertPEM not persisted after a successful rotate: %q", ext.TLSCertPEM)
	}
	key, err := dbexternal.OpenKey(box, "org4", ext)
	if err != nil || string(key) != string(keyPEM) {
		t.Fatalf("key not persisted after a successful rotate: %v", err)
	}
}

// A renewal cycle (OnDBCertificate) that rotated every proxy successfully must leave the retry
// loop with nothing to do: reconcileDBProxiesFiltered's "already current" check must skip a
// service whose row already carries the certificate, and retryDBCertBackoff (dbCertRetryLoop's
// body) must skip every service outright when nothing is in dbCertBackoff. Before this fix,
// dbCertRetryLoop called the unfiltered reconcile every tick, so it re-rotated and rewrote the
// key of every platform-issuer proxy once a minute forever.
func TestRetryDBCertBackoffSkipsAlreadyCurrentCertificate(t *testing.T) {
	e := newTestEnv(t, 1)
	defer e.stop()
	ctx := context.Background()
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.o.secrets = box
	svc, _ := platformProxySetup(t, e, "org4b", "gammab", "svc_pg4b", "mydb4b", "postgres")
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"gammab-mydb4b.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert(string(certPEM), keyPEM, nil))

	if err := e.o.OnDBCertificate(ctx, core.Certificate{CertPEM: certPEM, Purpose: "db-external"}); err != nil {
		t.Fatal(err)
	}
	before, err := e.st.Org("org4b").ExternalAccess(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.TLSCertPEM != string(certPEM) {
		t.Fatalf("setup: certificate not persisted after the first rotate: %q", before.TLSCertPEM)
	}
	cmdsBefore := len(e.agents.cmds("dbcontrol"))

	// Running the retry loop's body again, with the certificate unchanged and nothing in
	// backoff, must send no further rotate and write nothing.
	e.o.retryDBCertBackoff(ctx)

	if got := len(e.agents.cmds("dbcontrol")); got != cmdsBefore {
		t.Fatalf("retryDBCertBackoff sent a rotate with nothing in backoff: %d -> %d dbcontrol calls", cmdsBefore, got)
	}
	after, err := e.st.Org("org4b").ExternalAccess(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("retryDBCertBackoff rewrote the external access row: UpdatedAt %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}

	// Exercise the "already current" check itself, not just the empty-backoff shortcut: put a
	// (synthetic) backoff record on the key even though the row already carries the current
	// certificate, as if an earlier attempt had failed for an unrelated reason and a later one
	// then succeeded through some other path. retryDBCertBackoff must still send no rotate, and
	// must clear the now-stale backoff record instead of waiting out its window.
	key := "org4b|" + svc.ID
	e.o.dbCertMu.Lock()
	e.o.dbCertBackoff[key] = dbCertBackoffState{fails: 1, next: e.o.cfg.Now().Add(-time.Second)}
	e.o.dbCertMu.Unlock()

	e.o.retryDBCertBackoff(ctx)

	if got := len(e.agents.cmds("dbcontrol")); got != cmdsBefore {
		t.Fatalf("retryDBCertBackoff rotated a service whose certificate was already current: %d -> %d dbcontrol calls", cmdsBefore, got)
	}
	e.o.dbCertMu.Lock()
	_, stillBackedOff := e.o.dbCertBackoff[key]
	e.o.dbCertMu.Unlock()
	if stillBackedOff {
		t.Fatal("a stale backoff record on an already-current service was not cleared")
	}
}

func TestOnDBCertificateBackoffOnFailure(t *testing.T) {
	e := newTestEnv(t, 1)
	defer e.stop()
	ctx := context.Background()
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.o.secrets = box
	svc, _ := platformProxySetup(t, e, "org5", "delta", "svc_pg5", "mydb5", "postgres")
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"delta-mydb5.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert(string(certPEM), keyPEM, nil))

	rotateFailed := errors.New("agent refused the rotate")
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if dc := m.GetDatabaseControl(); dc != nil && dc.GetOp() == "external_tls_rotate" {
			return nil, rotateFailed, true
		}
		return nil, nil, false
	})

	if err := e.o.OnDBCertificate(ctx, core.Certificate{CertPEM: certPEM, Purpose: "db-external"}); err != nil {
		t.Fatal(err)
	}
	ext, err := e.st.Org("org5").ExternalAccess(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ext.TLSCertPEM != "" {
		t.Fatalf("a failed rotate must not persist the new certificate: %q", ext.TLSCertPEM)
	}
	key := "org5|" + svc.ID
	e.o.dbCertMu.Lock()
	bs, inBackoff := e.o.dbCertBackoff[key]
	e.o.dbCertMu.Unlock()
	if !inBackoff || bs.fails != 1 || !bs.next.After(e.o.cfg.Now()) {
		t.Fatalf("not backed off after a failed rotate: %+v (in backoff: %v)", bs, inBackoff)
	}
	// Reconciling again right away is a no-op (still in backoff): no second rotate attempt.
	before := len(e.agents.cmds("dbcontrol"))
	e.o.reconcileDBProxies(ctx)
	if got := len(e.agents.cmds("dbcontrol")); got != before {
		t.Fatalf("retried before the backoff window elapsed: %d -> %d dbcontrol calls", before, got)
	}
	// Once the backoff window has passed and the agent no longer fails it, reconcile succeeds
	// and clears the backoff.
	e.agents.setHook(nil)
	e.o.dbCertMu.Lock()
	e.o.dbCertBackoff[key] = dbCertBackoffState{fails: 1, next: e.o.cfg.Now().Add(-time.Second)}
	e.o.dbCertMu.Unlock()
	e.o.reconcileDBProxies(ctx)
	e.o.dbCertMu.Lock()
	_, stillBackedOff := e.o.dbCertBackoff[key]
	e.o.dbCertMu.Unlock()
	if stillBackedOff {
		t.Fatal("backoff not cleared after a successful retry")
	}
	ext, err = e.st.Org("org5").ExternalAccess(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ext.TLSCertPEM != string(certPEM) {
		t.Fatalf("certificate not persisted after the retry succeeded: %q", ext.TLSCertPEM)
	}
}

func TestDBRecordsWanted(t *testing.T) {
	e := newTestEnv(t, 1)
	defer e.stop()
	ctx := context.Background()
	if got, err := e.o.DBRecordsWanted(ctx); err != nil || len(got) != 0 {
		t.Fatalf("nothing configured: got %v, err %v", got, err)
	}
	svc, _ := platformProxySetup(t, e, "org6", "epsilon", "svc_pg6", "mydb6", "postgres")
	n1, err := e.st.System().Node(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	n1.PublicIP = "203.0.113.1"
	if err := e.st.System().UpsertNode(ctx, n1); err != nil {
		t.Fatal(err)
	}
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert("", nil, core.ErrNotFound))
	want, err := e.o.DBRecordsWanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ip := want["epsilon-mydb6.db.example.com"]; ip != "203.0.113.1" {
		t.Fatalf("records = %v, want epsilon-mydb6.db.example.com -> node1's public IP", want)
	}

	// A node whose public address is a hostname (not an IP): no A record is guessed for it.
	// PublicAddress is admin-owned (SetNodePublicAddress), not UpsertNode.
	if err := e.st.System().SetNodePublicAddress(ctx, "node1", "db.example.net"); err != nil {
		t.Fatal(err)
	}
	want, err = e.o.DBRecordsWanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := want["epsilon-mydb6.db.example.com"]; ok {
		t.Fatalf("a hostname public address must not produce a guessed A record: %v", want)
	}

	// No base domain configured: nothing is ever wanted.
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "", fakeDBCert("", nil, core.ErrNotFound))
	if got, err := e.o.DBRecordsWanted(ctx); err != nil || len(got) != 0 {
		t.Fatalf("no base domain: got %v, err %v", got, err)
	}
	_ = svc
}

// A clustered database's external port is published only on the node ExternalAccess is pinned
// to (ext.NodeID) - the other members' proxies do not listen on it at all. DBRecordsWanted must
// resolve the IP for ext.NodeID, not for whichever proxy instance happens to sort first
// (AllLiveInstances orders by instance ID, which has nothing to do with which node is pinned).
func TestDBRecordsWantedUsesPinnedNode(t *testing.T) {
	e := newTestEnv(t, 3)
	defer e.stop()
	ctx := context.Background()

	svc := newPlatformOrg(t, e, "org7", "zeta", "svc_pg7", "mydb7", "postgres")
	// Pinned to node2 ("B"); node1 and node3 are the other two cluster members, each also
	// running a proxy instance for the same service.
	if err := e.st.Org("org7").SetExternalAccess(ctx, &store.ExternalAccess{
		OrgID: "org7", ServiceID: svc.ID, Enabled: true, TLS: true, TLSIssuer: platformTLSIssuer, NodeID: "node2", Port: 25432,
	}); err != nil {
		t.Fatal(err)
	}
	// Instance IDs are chosen so that sorting by ID (AllLiveInstances' order) puts node1's
	// instance first and node2's (the pinned one) second - if the code ever again picks
	// proxies[0] instead of ext.NodeID, it would resolve node1's IP instead of node2's.
	for _, inst := range []*core.Instance{
		{ID: "ins_a_node1", OrgID: "org7", ServiceID: svc.ID, NodeID: "node1", ContainerID: "ctr-a", State: core.InstanceHealthy, Member: databases.ProxyMember},
		{ID: "ins_b_node2", OrgID: "org7", ServiceID: svc.ID, NodeID: "node2", ContainerID: "ctr-b", State: core.InstanceHealthy, Member: databases.ProxyMember},
		{ID: "ins_c_node3", OrgID: "org7", ServiceID: svc.ID, NodeID: "node3", ContainerID: "ctr-c", State: core.InstanceHealthy, Member: databases.ProxyMember},
	} {
		if err := e.st.Org("org7").CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	for id, ip := range map[string]string{"node1": "203.0.113.11", "node2": "203.0.113.12", "node3": "203.0.113.13"} {
		n, err := e.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		n.PublicIP = ip
		if err := e.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert("", nil, core.ErrNotFound))

	want, err := e.o.DBRecordsWanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ip := want["zeta-mydb7.db.example.com"]; ip != "203.0.113.12" {
		t.Fatalf("records = %v, want zeta-mydb7.db.example.com -> node2's (the pinned node) public IP, not node1's or node3's", want)
	}
}
