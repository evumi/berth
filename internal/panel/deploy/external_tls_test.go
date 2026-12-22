package deploy

import (
	"context"
	"crypto/tls"
	"slices"
	"strconv"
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

type filesCapability bool

func (c filesCapability) SupportsContainerFiles(string) bool { return bool(c) }

func TestExternalTLSRefusesStalePolicy(t *testing.T) {
	for _, change := range []string{"disable", "cidrs"} {
		t.Run(change, func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.stop()
			svc := dbService(e, "svc_pg")
			box, err := secrets.New(make([]byte, 32), nil)
			if err != nil {
				t.Fatal(err)
			}
			e.o.secrets = box
			e.o.SetExternalTLSDependencies(filesCapability(true), nil, "", nil)
			before := &store.ExternalAccess{ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1", AllowCIDRs: []string{"203.0.113.1/32"}}
			e.setExternal(before)
			latest := *before
			if change == "disable" {
				latest.Enabled = false
			} else {
				latest.AllowCIDRs = []string{"198.51.100.1/32"}
			}
			latest.UpdatedBy = "newer-api-request"
			e.setExternal(&latest)
			r := &run{o: e.o, os: e.st.Org(e.org), dep: &core.Deployment{OrgID: e.org}, svc: svc, red: NewRedactor(nil), ext: before}
			_, err = r.externalTLS(context.Background(), core.Node{ID: "node1", PublicAddress: "db.example.com"}, []*agentpb.ExternalPort{{HostPort: 25432, ContainerPort: 5432}})
			if err == nil || !strings.Contains(err.Error(), "changed during TLS preparation") {
				t.Fatalf("stale run accepted: %v", err)
			}
			got := e.external(svc.ID)
			if got.Enabled != latest.Enabled || strings.Join(got.AllowCIDRs, ",") != strings.Join(latest.AllowCIDRs, ",") || got.UpdatedBy != latest.UpdatedBy || got.TLSCertPEM != "" {
				t.Fatalf("newer policy overwritten: %+v", got)
			}
		})
	}
}

func TestStartNodeRejectionPersistsFailedInstance(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	ctx := context.Background()
	svc := e.service("svc_app", nil)
	dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: e.env, Status: core.DeployStarting}
	os := e.st.Org(e.org)
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	node, err := e.st.System().Node(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	node.OfflineState = core.NodeOfflineMoving
	if err := e.st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	r := &run{o: e.o, os: os, dep: dep, svc: svc, env: &core.Environment{ID: e.env}, red: NewRedactor(nil)}
	inst, err := r.startInstance(ctx, *node, nil, instanceSpec{})
	if err == nil {
		t.Fatal("moving node accepted start")
	}
	got, err := os.Instance(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.InstanceFailed {
		t.Fatalf("persisted rejected instance state=%s", got.State)
	}
	if len(e.agents.cmds("run")) != 0 {
		t.Fatal("dispatched rejected start")
	}
}

// Each proxy gets exactly the files its script looks for to start the TLS-only listener,
// owned by the image's user.
func TestTLSProxyFiles(t *testing.T) {
	cert, key, err := dbexternal.IssueCert([]string{"db.example.com"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		kind, keyFile, certFile string
		uid                     int32
	}{
		{"postgres", "server.key", "server.crt", 70},
		{"mysql", "proxysql-key.pem", "proxysql-cert.pem", 0},
		{"redis", "server.pem", "server.pem", 99},
	} {
		t.Run(c.kind, func(t *testing.T) {
			fs, err := tlsProxyFiles(c.kind, cert, key)
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]*agentpb.ContainerFile{}
			for _, f := range fs {
				found[strings.TrimPrefix(f.Path, databases.ExternalTLSDir)] = f
				if !strings.HasPrefix(f.Path, databases.ExternalTLSDir) || f.Uid != c.uid || f.Gid != c.uid {
					t.Fatalf("file %s uid %d", f.Path, f.Uid)
				}
			}
			kf, cf := found[c.keyFile], found[c.certFile]
			if kf == nil || cf == nil || kf.Mode != 0o600 {
				t.Fatalf("files %v", found)
			}
			if _, err := tls.X509KeyPair(cf.Content, kf.Content); err != nil {
				t.Fatal(err)
			}
			script := strings.Join(databases.ProxyCommand(c.kind), " ")
			if !strings.Contains(script, databases.ExternalTLSDir+c.keyFile) || !strings.Contains(script, ":"+strconv.Itoa(databases.ExternalTLSPort(c.kind))) &&
				!strings.Contains(script, "listen_port = "+strconv.Itoa(databases.ExternalTLSPort(c.kind))) {
				t.Fatalf("%s proxy script does not start the TLS listener from %s", c.kind, c.keyFile)
			}
		})
	}
	if _, err := tlsProxyFiles("mongodb", cert, key); err == nil {
		t.Fatal("mongodb accepted")
	}
}

func TestExternalTLSCapabilityAndMaterial(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	svc := dbService(e, "svc_pg")
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the preparation boundary without running the deployment worker.
	r := &run{o: e.o, os: e.st.Org(e.org), dep: &core.Deployment{OrgID: e.org}, svc: svc, env: &core.Environment{Kind: core.EnvProduction}, red: NewRedactor(nil)}
	r.o.secrets = box
	r.ext = &store.ExternalAccess{ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1"}
	e.setExternal(r.ext)
	node := core.Node{ID: "node1", PublicAddress: "db.example.com"}
	ports := []*agentpb.ExternalPort{{HostPort: 25432, ContainerPort: 5432}}
	r.o.SetExternalTLSDependencies(filesCapability(false), nil, "", nil)
	if _, err := r.externalTLS(context.Background(), node, ports); err == nil || !strings.Contains(err.Error(), "supporting container files") {
		t.Fatalf("old agent accepted: %v", err)
	}
	r.o.SetExternalTLSDependencies(filesCapability(true), nil, "", nil)
	fs, err := r.externalTLS(context.Background(), node, ports)
	if err != nil {
		t.Fatal(err)
	}
	if ports[0].ContainerPort != 6432 {
		t.Fatalf("published port %d is not the TLS-only listener", ports[0].ContainerPort)
	}
	if len(fs) == 0 || strings.Contains(string(r.ext.TLSKeySealed), "PRIVATE KEY") {
		t.Fatal("TLS material not sealed")
	}
}

// A libSQL row saved before external access became TLS-only is never published in plaintext;
// the database still deploys.
func TestExternalAccessWithoutTLSListenerNotPublished(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_lite", func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 8080, false, true
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql", Image: "ghcr.io/tursodatabase/libsql-server:v0.24.33"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/var/lib/sqld"}}
	})
	e.setExternal(&store.ExternalAccess{ServiceID: "svc_lite", Enabled: true, Port: 25080, RequestedPort: 25080, NodeID: "node1"})
	d := e.queue("svc_lite", nil)
	e.wait(d.ID, core.DeployLive)
	for _, s := range e.agents.cmds("run") {
		if len(s.msg.GetRun().GetExternalPorts()) != 0 {
			t.Fatalf("published without TLS: %v", s.msg.GetRun().GetExternalPorts())
		}
	}
	if !strings.Contains(e.events(d.ID), "External access was not published") {
		t.Fatalf("events:\n%s", e.events(d.ID))
	}
}

// A start the node fence refuses reserves nothing: no external-port hold and no certificate.
func TestStartNodeRejectionLeavesNoExternalHold(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	ctx := context.Background()
	svc := dbService(e, "svc_pg")
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.o.secrets = box
	os := e.st.Org(e.org)
	dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: e.env, OrgID: e.org, Status: core.DeployStarting}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	ext := &store.ExternalAccess{ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, RequestedPort: 25432, NodeID: "node1"}
	e.setExternal(ext)
	node, err := e.st.System().Node(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	node.OfflineState = core.NodeOfflineMoving
	if err := e.st.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	r := &run{o: e.o, os: os, dep: dep, svc: svc, env: &core.Environment{ID: e.env, Kind: core.EnvProduction}, red: NewRedactor(nil), ext: ext}
	if _, err := r.startInstance(ctx, *node, nil, instanceSpec{external: true}); err == nil {
		t.Fatal("moving node accepted start")
	}
	holds, err := os.ExternalHolds(ctx, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(holds) != 0 {
		t.Fatalf("refused start left holds %+v", holds)
	}
	if got := e.external(svc.ID); got.TLSCertPEM != "" {
		t.Fatal("refused start issued a certificate")
	}
}

// A certificate prepared before placement covers the node the database lands on, so placing
// it keeps the certificate clients pinned; a host it does not cover reissues it, and the
// deployment log says so.
func TestPlacementKeepsPreparedCertificateAndReportsReissue(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	ctx := context.Background()
	svc := dbService(e, "svc_pg")
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.o.secrets = box
	os := e.st.Org(e.org)
	dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: e.env, OrgID: e.org, Status: core.DeployStarting}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ext := &store.ExternalAccess{ServiceID: svc.ID, Enabled: true, TLS: true, Port: 25432, NodeID: "node1"}
	if err := dbexternal.EnsureCertificate(box, e.org, ext, []string{"203.0.113.41", "db.example.com"}, now); err != nil {
		t.Fatal(err)
	}
	e.setExternal(ext)
	prepared := ext.TLSCertPEM
	ports := func() []*agentpb.ExternalPort { return []*agentpb.ExternalPort{{HostPort: 25432, ContainerPort: 5432}} }
	r := &run{o: e.o, os: os, dep: dep, svc: svc, env: &core.Environment{ID: e.env, Kind: core.EnvProduction}, red: NewRedactor(nil), ext: ext}
	if _, err := r.externalTLS(ctx, core.Node{ID: "node1", PublicAddress: "db.example.com"}, ports()); err != nil {
		t.Fatal(err)
	}
	if r.ext.TLSCertPEM != prepared {
		t.Fatal("placement on a covered host replaced the prepared certificate")
	}
	if strings.Contains(e.events(dep.ID), "reissued") {
		t.Fatal("an unchanged certificate was reported as reissued")
	}
	r2 := &run{o: e.o, os: os, dep: dep, svc: svc, env: &core.Environment{ID: e.env, Kind: core.EnvProduction}, red: NewRedactor(nil), ext: r.ext}
	if _, err := r2.externalTLS(ctx, core.Node{ID: "node1", PublicAddress: "other.example.com"}, ports()); err != nil {
		t.Fatal(err)
	}
	if r2.ext.TLSCertPEM == prepared || !slices.Equal(r2.ext.TLSHosts, []string{"other.example.com"}) {
		t.Fatalf("certificate for an uncovered host not reissued: hosts %v", r2.ext.TLSHosts)
	}
	if !strings.Contains(e.events(dep.ID), "reissued for other.example.com") {
		t.Fatalf("reissue not reported:\n%s", e.events(dep.ID))
	}
}
