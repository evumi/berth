package api

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

func TestLegacyPlaintextHoldsStayClosing(t *testing.T) {
	a := &store.ExternalAccess{Enabled: true, TLS: true, Port: 25432, NodeID: "node1"}
	holds := []store.ExternalHold{
		{InstanceID: "legacy", NodeID: "node1", Port: 25432, ContainerPort: 5432},
		{InstanceID: "tls", NodeID: "node1", Port: 25432, ContainerPort: 6432},
	}
	got := closingHolds(holds, a, 6432)
	if len(got) != 1 || got[0].InstanceID != "legacy" {
		t.Fatalf("legacy port can be reopened: %+v", got)
	}
	if got := closingHolds(holds, a, 0); len(got) != 2 {
		t.Fatalf("unsupported engine kept publication: %+v", got)
	}
}

func TestExternalTLSAPIAndCADownload(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.PublicIP = "203.0.113.41"
	c := w.owner
	base := "/orgs/" + w.orgA
	// A worker the database may land on: the certificate prepared before placement covers it.
	must(t, h.db.System().UpsertNode(context.Background(), &core.Node{ID: "nod_w1", Name: "w-1", Status: core.NodeOnline, Worker: true, PublicIP: "198.51.100.77"}))
	var db databaseView
	c.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{"name": "tls-db", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	route := base + "/services/" + db.ID
	var er extResp
	// Prepare encryption and a restrictive allowlist while publication is disabled.
	c.must(200, "PUT", route+"/external-access", map[string]any{"enabled": false, "allow_cidrs": []string{"203.0.113.10"}}, &er)
	if x := er.Connection.External; !x.TLS || !x.TLSSupported || !x.TLSRequired || x.TLSExpiresAt == nil || x.Enabled {
		t.Fatalf("TLS metadata %+v", x)
	}
	if x := er.Connection.External; strings.Join(x.TLSHosts, ",") != "203.0.113.41,198.51.100.77" {
		t.Fatalf("certificate hosts before placement %v", x.TLSHosts)
	}
	os := h.db.Org(w.orgA)
	a, err := os.ExternalAccess(context.Background(), db.ID)
	must(t, err)
	if strings.Contains(string(a.TLSKeySealed), "PRIVATE KEY") || len(a.TLSKeySealed) <= 12 {
		t.Fatal("key not sealed")
	}
	key, err := dbexternal.OpenKey(h.box, w.orgA, a)
	must(t, err)
	if !strings.Contains(string(key), "PRIVATE KEY") {
		t.Fatal("key could not be opened")
	}
	clear(key)
	certResponse := c.must(200, "GET", route+"/external-access/ca.pem", nil, nil)
	if strings.Contains(string(certResponse.body), "PRIVATE KEY") {
		t.Fatal("private key in CA response")
	}
	block, _ := pem.Decode(certResponse.body)
	if block == nil {
		t.Fatal("no certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	must(t, err)
	must(t, cert.VerifyHostname("203.0.113.41"))
	must(t, cert.VerifyHostname("198.51.100.77"))
	// External access is TLS-only: it cannot be turned off.
	c.must(422, "PUT", route+"/external-access", map[string]any{"enabled": true, "tls": false}, nil)
	// Keep the allowlist when clients omit it.
	c.must(200, "PUT", route+"/external-access", map[string]any{"enabled": true}, &er)
	if !er.Connection.External.TLS || !strings.Contains(er.Connection.External.URLTemplate, "sslmode=verify-full") {
		t.Fatalf("TLS URL %+v", er)
	}
	if got := er.Connection.External.AllowCIDRs; len(got) != 1 || got[0] != "203.0.113.10/32" {
		t.Fatalf("omitted allow_cidrs opened the port: %v", got)
	}
	// An explicit empty list still opens it to every address.
	c.must(200, "PUT", route+"/external-access", map[string]any{"enabled": true, "allow_cidrs": []string{}}, &er)
	if got := er.Connection.External.AllowCIDRs; len(got) != 0 {
		t.Fatalf("explicit empty allow_cidrs kept %v", got)
	}
	// Org-scoped lookup precedes reading public certificate material.
	var orgB core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": "Other TLS org"}, &orgB)
	c.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+db.ID+"/external-access/ca.pem", nil, nil)
	entries, err := os.AuditLog(context.Background(), 50, store.AuditCursor{})
	must(t, err)
	seen := false
	for _, e := range entries {
		if e.Action == "database.external_ca_downloaded" {
			seen = true
		}
		if strings.Contains(e.Meta, "PRIVATE KEY") {
			t.Fatal("key in audit")
		}
	}
	if !seen {
		t.Fatal("CA download not audited")
	}
}

// A container from before TLS-only access that still publishes a plaintext port is reported as
// a legacy plaintext port (and a closing one) until the TLS proxy has replaced it.
func TestConnectionReportsLegacyPlaintextPorts(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.PublicIP = "203.0.113.41"
	c := w.owner
	ctx := context.Background()
	base := "/orgs/" + w.orgA
	var db databaseView
	c.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{"name": "legacy-db", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	sys, os := h.db.System(), h.db.Org(w.orgA)
	node := &core.Node{ID: "nod_db1", Name: "db-1", Status: core.NodeOnline, Worker: true, PublicIP: "198.51.100.20", ExternalAllowlist: true}
	must(t, sys.UpsertNode(ctx, node))
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	inst := &core.Instance{DeploymentID: dep.ID, NodeID: node.ID, ContainerID: "ctr_db", State: core.InstanceHealthy}
	must(t, os.CreateInstance(ctx, inst))
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: db.ID, Enabled: true, TLS: true, Port: 25432, RequestedPort: 25432, NodeID: node.ID}))
	must(t, os.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: inst.ID, NodeID: node.ID, Port: 25432, ContainerPort: 6432}))
	must(t, os.HoldExternalPort(ctx, &store.ExternalHold{InstanceID: inst.ID, NodeID: node.ID, Port: 25431, ContainerPort: 5432}))
	var v connectionView
	c.must(200, "GET", base+"/services/"+db.ID+"/connection", nil, &v)
	x := v.External
	if x.State != extStateClosing || len(x.ClosingPorts) != 1 || x.ClosingPorts[0] != 25431 {
		t.Fatalf("closing %+v", x)
	}
	if len(x.LegacyPlaintextPorts) != 1 || x.LegacyPlaintextPorts[0] != 25431 {
		t.Fatalf("legacy plaintext ports %v", x.LegacyPlaintextPorts)
	}
}
