package deploy

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// forwarderRedisSetup is a replicated Redis in native forwarder mode: platform-issuer external
// access and live members, no proxy instance at all.
func forwarderRedisSetup(t *testing.T, e *tenv, orgID, slug, svcID, dnsLabel, nodeID string) *core.Service {
	t.Helper()
	ctx := context.Background()
	svc := newPlatformOrg(t, e, orgID, slug, svcID, dnsLabel, "redis")
	if err := e.st.Org(orgID).SetExternalAccess(ctx, &store.ExternalAccess{OrgID: orgID, ServiceID: svc.ID, Enabled: true, TLS: true, TLSIssuer: platformTLSIssuer, NodeID: nodeID, Port: 26380}); err != nil {
		t.Fatal(err)
	}
	for i, n := range []string{"node1", "node2"} {
		if err := e.st.Org(orgID).CreateInstance(ctx, &core.Instance{
			ID: fmt.Sprintf("ins_%s_m%d", orgID, i), OrgID: orgID, ServiceID: svc.ID, EnvironmentID: "env_" + orgID,
			NodeID: n, ContainerID: fmt.Sprintf("ctr-%s-m%d", orgID, i), State: core.InstanceHealthy, Member: i,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func setNodeIPs(t *testing.T, e *tenv, ips map[string]string) {
	t.Helper()
	ctx := context.Background()
	for id, ip := range ips {
		n, err := e.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		n.PublicIP = ip
		if err := e.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
}

// Issue #84 (comment): a Redis in forwarder mode has no proxy instance, so it used to be
// missing from DBRecordsWanted and certs.reconcileDBRecords deleted its specific A record.
func TestDBRecordsWantedForwarderRedis(t *testing.T) {
	e := newTestEnv(t, 2)
	defer e.stop()
	ctx := context.Background()
	svc := forwarderRedisSetup(t, e, "org8", "eta", "svc_rd8", "cache8", "node1")
	setNodeIPs(t, e, map[string]string{"node1": "203.0.113.21", "node2": "203.0.113.22"})
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert("", nil, core.ErrNotFound))
	const host = "eta-cache8.db.example.com"

	want, err := e.o.DBRecordsWanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want[host] != "203.0.113.21" {
		t.Fatalf("forwarder-mode Redis lost its DNS record: %v", want)
	}
	if !e.o.DBCertificateNeeded(ctx) {
		t.Fatal("the wildcard certificate is not requested for a forwarder-mode Redis")
	}

	// The database's node moves (pin changed): DNS follows it.
	ext, err := e.st.Org("org8").ExternalAccess(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	ext.NodeID = "node2"
	if err := e.st.Org("org8").SetExternalAccess(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if want, err = e.o.DBRecordsWanted(ctx); err != nil || want[host] != "203.0.113.22" {
		t.Fatalf("after the node move: %v, %v", want, err)
	}

	// Only disabling external access removes the record.
	ext.Enabled = false
	if err := e.st.Org("org8").SetExternalAccess(ctx, ext); err != nil {
		t.Fatal(err)
	}
	if want, err = e.o.DBRecordsWanted(ctx); err != nil || len(want) != 0 {
		t.Fatalf("disabled access still wants DNS: %v, %v", want, err)
	}
	if e.o.DBCertificateNeeded(ctx) {
		t.Fatal("certificate still needed with access disabled")
	}
}

// A member alone says nothing about a proxied database's listener: Postgres without a live
// proxy stays out of the wanted set (unchanged behavior).
func TestDBRecordsWantedMemberOnlyPostgresStaysOut(t *testing.T) {
	e := newTestEnv(t, 1)
	defer e.stop()
	ctx := context.Background()
	svc := newPlatformOrg(t, e, "org9", "theta", "svc_pg9", "pg9", "postgres")
	if err := e.st.Org("org9").SetExternalAccess(ctx, &store.ExternalAccess{OrgID: "org9", ServiceID: svc.ID, Enabled: true, TLS: true, TLSIssuer: platformTLSIssuer, NodeID: "node1", Port: 25432}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Org("org9").CreateInstance(ctx, &core.Instance{ID: "ins_m", OrgID: "org9", ServiceID: svc.ID, NodeID: "node1", ContainerID: "c", State: core.InstanceHealthy, Member: 0}); err != nil {
		t.Fatal(err)
	}
	setNodeIPs(t, e, map[string]string{"node1": "203.0.113.31"})
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert("", nil, core.ErrNotFound))
	if want, err := e.o.DBRecordsWanted(ctx); err != nil || len(want) != 0 {
		t.Fatalf("member-only Postgres wanted: %v, %v", want, err)
	}
}

type ewTrigger struct {
	Router
	n atomic.Int64
}

func (r *ewTrigger) TriggerEastWest() { r.n.Add(1) }

// The renewal path shares the enumeration: a forwarder Redis is rotated through its row (no
// proxy to call) and the node's east-west set is asked for.
func TestOnDBCertificateForwarderRedis(t *testing.T) {
	e := newTestEnv(t, 2)
	e.stop()
	ctx := context.Background()
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.secrets = box
	var trig *ewTrigger
	e.wrap = func(_ *tenv, a Agents, r Router) (Agents, Router) {
		trig = &ewTrigger{Router: r}
		return a, trig
	}
	e.start()
	defer e.stop()
	svc := forwarderRedisSetup(t, e, "org10", "iota", "svc_rd10", "cache10", "node1")
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{"iota-cache10.db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e.o.SetExternalTLSDependencies(filesCapability(true), nil, "example.com", fakeDBCert(string(certPEM), keyPEM, nil))
	if err := e.o.OnDBCertificate(ctx, core.Certificate{CertPEM: certPEM, Purpose: "db-external"}); err != nil {
		t.Fatal(err)
	}
	if n := len(e.agents.cmds("dbcontrol")); n != 0 {
		t.Fatalf("%d dbcontrol commands sent for a database without a proxy", n)
	}
	ext, err := e.st.Org("org10").ExternalAccess(ctx, svc.ID)
	if err != nil || ext.TLSCertPEM != string(certPEM) {
		t.Fatalf("certificate not persisted: %v", err)
	}
	if key, err := dbexternal.OpenKey(box, "org10", ext); err != nil || string(key) != string(keyPEM) {
		t.Fatalf("key not persisted: %v", err)
	}
	if trig.n.Load() == 0 {
		t.Fatal("the east-west set was not requested after the certificate changed")
	}
}
