package deploy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/evumi/berth/internal/agent"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// The production collaborators satisfy the orchestrator's interfaces.
var (
	_ Agents             = (*agentsrv.Registry)(nil)
	_ Placer             = (*scheduler.Scheduler)(nil)
	_ ArchPlacer         = (*scheduler.Scheduler)(nil)
	_ Router             = (*routing.Refresher)(nil)
	_ SecretResolver     = (*secrets.Box)(nil)
	_ routing.CertKeys   = (*secrets.Box)(nil)
	_ certs.Keys         = (*secrets.Box)(nil)
	_ scheduler.Usage    = (*agentsrv.Registry)(nil)
	_ core.NodeAdmin     = (*agentsrv.Server)(nil)
	_ core.CertRequester = (*certs.Manager)(nil)
)

// wireAgent is a minimal agent speaking the real protocol over mTLS.
type wireAgent struct {
	mu     sync.Mutex
	stream agentpb.AgentService_ConnectClient
	routes []*agentpb.ApplyRoutes
	runs   []*agentpb.RunContainer
	port   int
}

func (a *wireAgent) send(m *agentpb.AgentMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_ = a.stream.Send(m)
}

func (a *wireAgent) result(id string, r *agentpb.CommandResult) {
	r.RequestId, r.Ok = id, true
	a.send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: r}})
}

func (a *wireAgent) loop() {
	for {
		m, err := a.stream.Recv()
		if err != nil {
			return
		}
		id := m.GetRequestId()
		switch c := m.Cmd.(type) {
		case *agentpb.PanelMessage_Run:
			a.mu.Lock()
			a.port++
			a.runs = append(a.runs, c.Run)
			addr := fmt.Sprintf("127.0.0.1:%d", 41000+a.port)
			a.mu.Unlock()
			a.result(id, &agentpb.CommandResult{Result: &agentpb.CommandResult_Run{Run: &agentpb.RunContainerResult{ContainerId: "c-" + c.Run.InstanceId, BackendAddr: addr}}})
		case *agentpb.PanelMessage_Health:
			a.result(id, &agentpb.CommandResult{Result: &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: true}}})
		case *agentpb.PanelMessage_Routes:
			a.mu.Lock()
			a.routes = append(a.routes, c.Routes)
			a.mu.Unlock()
			a.result(id, &agentpb.CommandResult{Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: c.Routes.Version, Confirmed: true}}})
		case *agentpb.PanelMessage_Logs:
			a.send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{StreamId: id, InstanceId: c.Logs.InstanceId, Data: []byte("listening on :8080\n"), Eof: true}}})
			a.result(id, &agentpb.CommandResult{})
		default:
			a.result(id, &agentpb.CommandResult{})
		}
	}
}

func TestWiringOverGRPC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()

	// Store and secrets, as cmd/berth-panel builds them.
	db, err := sqlite.Open(testDBPathAt(t, filepath.Join(dir, "berth.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.New(bytes.Repeat([]byte{3}, 32), db.System())
	if err != nil {
		t.Fatal(err)
	}

	// Agent server.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := agentsrv.NewServer(agentsrv.Config{DataDir: dir, PanelURL: "https://panel.example.org", AdvertiseAddr: lis.Addr().String()}, db)
	if err != nil {
		t.Fatal(err)
	}
	reg := srv.Registry()

	// Scheduler, routes, orchestrator.
	sched := scheduler.New(db.System(), reg)
	sched.SetExclude(srv.Excluded)
	router := routing.NewRefresher(db, reg, sched, box, routing.Options{PanelHost: "panel.example.org"}, nil)
	o, err := New(Config{DataDir: dir, PollInterval: 50 * time.Millisecond}, Deps{
		Store: db, Agents: reg, Placer: sched, Router: router, Secrets: box,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetHooks(agentsrv.Hooks{OnHello: o.OnHello, OnEvent: o.OnEvent, OnNodeRemoved: o.NodeRemoved})

	served := make(chan struct{})
	go func() { _ = srv.Serve(ctx, lis); close(served) }()
	ran := make(chan struct{})
	go func() { _ = o.Run(ctx); close(ran) }()
	defer func() { cancel(); <-ran; <-served }()

	// A node joins the way the install command does it.
	token, _, _, err := srv.CreateJoinToken(ctx, true, "usr_1")
	if err != nil {
		t.Fatal(err)
	}
	adir := t.TempDir()
	if err := agent.Enroll(ctx, lis.Addr().String(), token, srv.Fingerprint(), adir, "node-a"); err != nil {
		t.Fatal(err)
	}
	id, _ := agent.LoadIdentity(adir)
	cert, _ := tls.X509KeyPair([]byte(id.CertPEM), []byte(id.KeyPEM))
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(id.CAPEM))
	cc, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs: pool, Certificates: []tls.Certificate{cert}, ServerName: "127.0.0.1",
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	stream, err := agentpb.NewAgentServiceClient(cc).Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wa := &wireAgent{stream: stream}
	wa.send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: &agentpb.Hello{
		NodeId: id.NodeID, Version: "test", BackendIp: "127.0.0.1", Ingress: true, MemoryMb: 4096, CpuMilli: 4000, Isolation: true,
	}}})
	go wa.loop()

	// Tenant data through the real store.
	if err := db.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "a@example.org", Name: "A", PasswordHash: "x"}); err != nil {
		t.Fatal(err)
	}
	key, _ := box.NewOrgKey("org_1")
	_ = db.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", key)
	os := db.Org("org_1")
	env, _ := os.CreateProject(ctx, &core.Project{ID: "prj_1", Slug: "shop", Name: "Shop"})
	_ = os.CreateService(ctx, &core.Service{ID: "svc_1", ProjectID: "prj_1", Slug: "web", Name: "web", Port: 8080, Public: true,
		Replicas: 1, Source: core.Source{Type: core.SourceImage, Image: "nginx:1.27"}})
	_ = os.CreateDomain(ctx, &core.Domain{ServiceID: "svc_1", EnvironmentID: env.ID, Hostname: "web.acme.example.org", Generated: true})
	d := &core.Deployment{ServiceID: "svc_1", EnvironmentID: env.ID, ProjectID: "prj_1", Trigger: "manual"}
	if err := os.CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	o.Kick()

	deadline := time.Now().Add(15 * time.Second)
	for {
		got, _ := os.Deployment(ctx, d.ID)
		if got.Status == core.DeployLive {
			break
		}
		if got.Status.Terminal() || time.Now().After(deadline) {
			evs, _ := os.DeployEvents(ctx, d.ID)
			t.Fatalf("deployment %s (%s): %+v", got.Status, got.Error, evs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	wa.mu.Lock()
	nRoutes := len(wa.routes)
	last := wa.routes[nRoutes-1]
	run := wa.runs[0]
	wa.mu.Unlock()
	if !strings.Contains(string(last.TraefikYaml), "web.acme.example.org") || !strings.Contains(string(last.TraefikYaml), "127.0.0.1:41001") {
		t.Fatalf("routes on the wire:\n%s", last.TraefikYaml)
	}
	if run.Env["BERTH_SERVICE"] != "web" || run.Network != "berth-"+strings.ToLower(env.ID) {
		t.Fatalf("run = %v", run)
	}

	lines, err := o.ServiceLogs(ctx, "org_1", "svc_1", env.ID, core.LogOptions{Tail: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for l := range lines {
		got = append(got, l.Line)
	}
	if len(got) != 1 || got[0] != "listening on :8080" {
		t.Fatalf("logs = %v", got)
	}
}
