package agentsrv

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

type harness struct {
	t    *testing.T
	srv  *Server
	st   *memstore.Store
	addr string
}

func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	st := memstore.New()
	cfg.DataDir = t.TempDir()
	if cfg.PanelURL == "" {
		cfg.PanelURL = "https://panel.example.com"
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.AdvertiseAddr = lis.Addr().String()
	srv, err := NewServer(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, lis); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return &harness{t: t, srv: srv, st: st, addr: lis.Addr().String()}
}

// pinned is how the agent dials before it has a client cert: verify the chain ends in the CA
// whose fingerprint came with the install command.
func pinned(fp string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) < 2 || Fingerprint(raw[len(raw)-1]) != fp {
				return errors.New("CA fingerprint mismatch")
			}
			ca, err := x509.ParseCertificate(raw[len(raw)-1])
			if err != nil {
				return err
			}
			leaf, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			return leaf.CheckSignatureFrom(ca)
		},
	}
}

func (h *harness) dial(tc *tls.Config) *grpc.ClientConn {
	h.t.Helper()
	cc, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(credentials.NewTLS(tc)))
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { cc.Close() })
	return cc
}

func csr(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "node:evil"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, der
}

type enrolled struct {
	id   string
	cert tls.Certificate
}

func (h *harness) enroll(token string) (*enrolled, error) {
	key, der := csr(h.t)
	cc := h.dial(pinned(h.srv.Fingerprint()))
	res, err := agentpb.NewEnrollServiceClient(cc).Enroll(context.Background(), &agentpb.EnrollRequest{JoinToken: token, CsrDer: der, Hostname: "box-1"})
	if err != nil {
		return nil, err
	}
	return &enrolled{id: res.NodeId, cert: tls.Certificate{Certificate: [][]byte{res.CertDer}, PrivateKey: key}}, nil
}

func (h *harness) mtls(cert tls.Certificate) *tls.Config {
	return &tls.Config{RootCAs: h.srv.CA().Pool(), Certificates: []tls.Certificate{cert}, ServerName: "127.0.0.1"}
}

type fakeAgent struct {
	stream agentpb.AgentService_ConnectClient
	cancel context.CancelFunc
}

func (h *harness) connect(e *enrolled, hello *agentpb.Hello) (*fakeAgent, error) {
	cc := h.dial(h.mtls(e.cert))
	ctx, cancel := context.WithCancel(context.Background())
	st, err := agentpb.NewAgentServiceClient(cc).Connect(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	if hello == nil {
		hello = &agentpb.Hello{NodeId: e.id, Version: "test", BackendIp: "127.0.0.1", CpuMilli: 2000, MemoryMb: 4096, Ingress: true}
	}
	if err := st.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: hello}}); err != nil {
		cancel()
		return nil, err
	}
	return &fakeAgent{stream: st, cancel: cancel}, nil
}

// await waits until the stream fails (server rejected or closed it); the HelloAck an accepted
// stream gets first, and any command after it, are skipped.
func (a *fakeAgent) await() error {
	for {
		if _, err := a.stream.Recv(); err != nil {
			return err
		}
	}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestCAPersistence(t *testing.T) {
	dir := t.TempDir()
	ca1, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	ca2, err := LoadOrCreateCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ca1.Fingerprint() != ca2.Fingerprint() {
		t.Fatal("CA changed across loads")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "ca.key")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("ca.key mode %v", fi.Mode().Perm())
	}
	if ca1.Cert().NotAfter.Sub(time.Now()) < 9*365*24*time.Hour || ca1.Cert().PublicKeyAlgorithm != x509.ECDSA {
		t.Fatal("CA must be ECDSA with ~10 years validity")
	}
	s1, _ := ca1.ServerCert([]string{"panel.local", "127.0.0.1"})
	s2, _ := ca2.ServerCert([]string{"127.0.0.1", "PANEL.local"})
	if s1.Leaf.SerialNumber.Cmp(s2.Leaf.SerialNumber) != 0 {
		t.Fatal("server cert reissued for the same SANs")
	}
	s3, _ := ca2.ServerCert([]string{"other.local"})
	if s3.Leaf.SerialNumber.Cmp(s1.Leaf.SerialNumber) == 0 || s3.Leaf.DNSNames[0] != "other.local" {
		t.Fatal("server cert not reissued for new SANs")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "server.key")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("server.key mode %v", fi.Mode().Perm())
	}
}

func TestEnrollAndConnect(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()

	token, cmd, exp, err := h.srv.CreateJoinToken(ctx, true, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("curl -fsSL https://panel.example.com/install.sh | sh -s -- --panel %s --token %s --ca-sha256 %s --ingress", h.addr, token, h.srv.Fingerprint())
	if cmd != want || time.Until(exp) < 23*time.Hour {
		t.Fatalf("command = %q, exp = %v", cmd, exp)
	}

	if _, err := h.enroll("bogus"); err == nil {
		t.Fatal("bogus token accepted")
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.enroll(token); err == nil {
		t.Fatal("token reused")
	}
	leaf, _ := x509.ParseCertificate(e.cert.Certificate[0])
	if leaf.Subject.CommonName != "node:"+e.id {
		t.Fatalf("CN = %q (CSR subject must be ignored)", leaf.Subject.CommonName)
	}
	if d := leaf.NotAfter.Sub(time.Now()); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("validity %v", d)
	}
	n, err := h.st.System().Node(ctx, e.id)
	if err != nil || !n.Ingress || !n.Worker || n.Name != "box-1" || n.Status != core.NodePending {
		t.Fatalf("node row = %+v, %v", n, err)
	}

	hellos := make(chan string, 4)
	h.srv.SetHooks(Hooks{OnHello: func(_ context.Context, n core.Node, _ *agentpb.Hello) { hellos <- n.ID }})
	a, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-hellos:
		if id != e.id {
			t.Fatal(id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no hello hook")
	}
	n, _ = h.st.System().Node(ctx, e.id)
	if n.Status != core.NodeOnline || n.MemoryMB != 4096 || n.Version != "test" {
		t.Fatalf("node after hello = %+v", n)
	}
	if !h.srv.Registry().Connected(e.id) {
		t.Fatal("not registered")
	}
	a.cancel()
	waitFor(t, "offline", func() bool {
		n, _ := h.st.System().Node(ctx, e.id)
		return n.Status == core.NodeOffline && !h.srv.Registry().Connected(e.id)
	})
}

func TestConnectRejects(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}

	// A certificate signed by the CA for a node that does not exist.
	key, der := csr(t)
	ghost, _ := h.srv.CA().SignNode(der, "node_ghost")
	ghostCert := tls.Certificate{Certificate: [][]byte{ghost.Raw}, PrivateKey: key}

	// A CA-signed certificate whose CN is not a node CN.
	ca := h.srv.CA()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: "admin"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	k2, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	adminDER, _ := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &k2.PublicKey, ca.key)
	adminCert := tls.Certificate{Certificate: [][]byte{adminDER}, PrivateKey: k2}

	// A certificate for the real node id but from another CA.
	other, _ := LoadOrCreateCA(t.TempDir())
	k3, der3 := csr(t)
	forged, _ := other.SignNode(der3, e.id)
	forgedCert := tls.Certificate{Certificate: [][]byte{forged.Raw}, PrivateKey: k3}

	for name, cert := range map[string]tls.Certificate{"unknown node": ghostCert, "wrong CN": adminCert, "foreign CA": forgedCert} {
		t.Run(name, func(t *testing.T) {
			a, err := h.connect(&enrolled{id: e.id, cert: cert}, nil)
			if err == nil {
				err = a.await()
			}
			if err == nil {
				t.Fatal("connection accepted")
			}
		})
	}

	t.Run("no client cert", func(t *testing.T) {
		cc := h.dial(&tls.Config{RootCAs: h.srv.CA().Pool(), ServerName: "127.0.0.1"})
		st, err := agentpb.NewAgentServiceClient(cc).Connect(ctx)
		if err == nil {
			_ = st.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: &agentpb.Hello{}}})
			_, err = st.Recv()
		}
		if err == nil || !strings.Contains(err.Error(), "client certificate required") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("hello for another node", func(t *testing.T) {
		a, err := h.connect(e, &agentpb.Hello{NodeId: "node_other"})
		if err == nil {
			err = a.await()
		}
		if err == nil {
			t.Fatal("accepted")
		}
	})

	t.Run("valid then removed", func(t *testing.T) {
		a, err := h.connect(e, nil)
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
		removed := make(chan string, 1)
		h.srv.SetHooks(Hooks{OnNodeRemoved: func(_ context.Context, id string) { removed <- id }})
		if err := h.srv.RemoveNode(ctx, e.id); err != nil {
			t.Fatal(err)
		}
		if <-removed != e.id {
			t.Fatal("hook not called")
		}
		if err := a.await(); err == nil {
			t.Fatal("stream of removed node still open")
		}
		if _, err := h.st.System().Node(ctx, e.id); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("node row still present: %v", err)
		}
		a2, err := h.connect(e, nil)
		if err == nil {
			err = a2.await()
		}
		if err == nil {
			t.Fatal("removed node reconnected")
		}
	})
}

func TestRenew(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, _ := h.enroll(token)
	key, der := csr(t)
	res, err := agentpb.NewAgentServiceClient(h.dial(h.mtls(e.cert))).Renew(ctx, &agentpb.RenewRequest{CsrDer: der})
	if err != nil {
		t.Fatal(err)
	}
	renewed := &enrolled{id: e.id, cert: tls.Certificate{Certificate: [][]byte{res.CertDer}, PrivateKey: key}}
	for _, c := range []*enrolled{renewed, e} { // the previous cert stays valid once
		a, err := h.connect(c, nil)
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
		a.cancel()
		waitFor(t, "disconnected", func() bool { return !h.srv.Registry().Connected(e.id) })
	}
	// A second renewal drops the original certificate.
	_, der2 := csr(t)
	if _, err := agentpb.NewAgentServiceClient(h.dial(h.mtls(renewed.cert))).Renew(ctx, &agentpb.RenewRequest{CsrDer: der2}); err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, nil)
	if err == nil {
		err = a.await()
	}
	if err == nil {
		t.Fatal("twice-superseded certificate accepted")
	}
}

// agentLoop answers commands like a real agent would.
func agentLoop(a *fakeAgent, handle func(*agentpb.PanelMessage) []*agentpb.AgentMessage) {
	go func() {
		for {
			m, err := a.stream.Recv()
			if err != nil {
				return
			}
			for _, out := range handle(m) {
				if a.stream.Send(out) != nil {
					return
				}
			}
		}
	}()
}

func ok(id string) *agentpb.AgentMessage {
	return &agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: &agentpb.CommandResult{RequestId: id, Ok: true}}}
}

func TestSendStreamsAndReconnect(t *testing.T) {
	h := newHarness(t, Config{ReconnectGrace: 3 * time.Second})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, _ := h.enroll(token)
	a, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	agentLoop(a, func(m *agentpb.PanelMessage) []*agentpb.AgentMessage {
		if m.GetPing() != nil {
			return []*agentpb.AgentMessage{
				{Msg: &agentpb.AgentMessage_Log{Log: &agentpb.LogChunk{StreamId: m.RequestId, Data: []byte("hi\n")}}},
				ok(m.RequestId),
			}
		}
		return nil
	})
	reg := h.srv.Registry()
	waitFor(t, "connected", func() bool { return reg.Connected(e.id) })

	msg := &agentpb.PanelMessage{RequestId: NewRequestID(), Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}}
	logs, unsub := reg.Subscribe(msg.RequestId)
	defer unsub()
	res, err := reg.Send(ctx, e.id, msg)
	if err != nil || !res.Ok || res.RequestId != msg.RequestId {
		t.Fatalf("res = %v, err = %v", res, err)
	}
	select {
	case l := <-logs:
		if string(l.Data) != "hi\n" {
			t.Fatal(string(l.Data))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no log chunk")
	}

	// Timeout from ctx.
	tctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := reg.Send(tctx, e.id, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{}}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline, got %v", err)
	}

	// The agent drops the stream on receiving a command and replies after reconnecting.
	var seen sync.Map
	a.cancel()
	waitFor(t, "disconnected", func() bool { return !reg.Connected(e.id) })
	done := make(chan error, 1)
	var got *agentpb.CommandResult
	cmd := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{ContainerId: "c1"}}}
	go func() {
		var err error
		got, err = reg.Send(ctx, e.id, cmd)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	a2, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	agentLoop(a2, func(m *agentpb.PanelMessage) []*agentpb.AgentMessage {
		seen.Store(m.RequestId, true)
		return []*agentpb.AgentMessage{ok(m.RequestId)}
	})
	if err := <-done; err != nil || got.RequestId != cmd.RequestId {
		t.Fatalf("send across reconnect: %v %v", got, err)
	}

	// Offline node beyond the grace period.
	a2.cancel()
	waitFor(t, "disconnected", func() bool { return !reg.Connected(e.id) })
	start := time.Now()
	if _, err := reg.Send(ctx, e.id, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}}); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("want offline, got %v", err)
	}
	if time.Since(start) < 2*time.Second {
		t.Fatal("did not wait for the grace period")
	}
}

func TestHeartbeatsAndMetrics(t *testing.T) {
	h := newHarness(t, Config{HeartbeatTimeout: 400 * time.Millisecond})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, _ := h.enroll(token)
	_ = h.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "ins_1", NodeID: e.id, State: core.InstanceHealthy})
	// Another tenant's instance on another node: this node's reports for it are dropped.
	_ = h.st.Org("org2").CreateInstance(ctx, &core.Instance{ID: "ins_other", NodeID: "node_elsewhere", State: core.InstanceHealthy})
	a, err := h.connect(e, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg := h.srv.Registry()
	waitFor(t, "connected", func() bool { return reg.Connected(e.id) })
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	for i, cpu := range []int32{100, 300} {
		if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
			AtUnix: base.Add(time.Duration(i*10) * time.Second).Unix(), MemoryUsedMb: 1000,
			Containers: []*agentpb.ContainerStats{
				{InstanceId: "ins_1", CpuMilli: cpu, MemoryMb: 64, NetRxBytes: int64(10 * (i + 1))},
				{InstanceId: "ins_unknown", CpuMilli: 1},
				{InstanceId: "ins_other", CpuMilli: 999, MemoryMb: 999},
			},
		}}}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "heartbeat", func() bool { used, ok := reg.MemoryUsedMB(e.id); return ok && used == 1000 })
	// Heartbeat state is published before metrics; wait until both samples are aggregated.
	waitFor(t, "both heartbeat metric samples", func() bool {
		reg.metrics.mu.Lock()
		defer reg.metrics.mu.Unlock()
		a := reg.metrics.aggs[aggKey{instance: "ins_1", minute: base.Unix() / 60, node: e.id}]
		return a != nil && a.n == 2
	})
	if err := reg.metrics.flush(ctx, base.Add(2*time.Minute), false); err != nil {
		t.Fatal(err)
	}
	pts := h.st.AllMetrics()
	if len(pts) != 1 || pts[0].CPUMilli != 200 || pts[0].NetRxBytes != 20 || pts[0].OrgID != "org1" || pts[0].NodeID != e.id || !pts[0].At.Equal(base) {
		t.Fatalf("points = %+v", pts)
	}

	// Silence: the panel drops the stream and marks the node offline.
	if err := a.await(); err == nil {
		t.Fatal("stream not closed")
	}
	n, _ := h.st.System().Node(ctx, e.id)
	waitFor(t, "offline", func() bool {
		n, _ = h.st.System().Node(ctx, e.id)
		return n.Status == core.NodeOffline
	})
}

func TestHelloShortDNSCapabilityIsNotInferredFromVersion(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, true, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	for _, supported := range []bool{true, false} {
		a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "v99.0.0", ShortEnvironmentDns: supported, ShortServiceDns: supported})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "DNS capability", func() bool {
			n, err := h.st.System().Node(ctx, e.id)
			return err == nil && n.Status == core.NodeOnline && n.ShortEnvironmentDNS == supported && n.ShortServiceDNS == supported
		})
		a.cancel()
		waitFor(t, "agent disconnect", func() bool { return !h.srv.Registry().Connected(e.id) })
	}
}

func TestPreviewBuildCapabilityHelloAndReconnect(t *testing.T) {
	h := newHarness(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	reg := h.srv.Registry()
	for _, supported := range []bool{true, false} {
		a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "v99.0.0", PreviewBuildIsolation: supported})
		if err != nil {
			t.Fatal(err)
		}
		agentLoop(a, func(m *agentpb.PanelMessage) []*agentpb.AgentMessage { return []*agentpb.AgentMessage{ok(m.RequestId)} })
		waitFor(t, "capability from current Hello", func() bool { return reg.Connected(e.id) && reg.PreviewBuildIsolation(e.id) == supported })
		for _, preview := range []bool{false, true} {
			_, err := reg.Send(ctx, e.id, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{Preview: preview}}})
			if preview && !supported {
				if err == nil || !strings.Contains(err.Error(), "upgrade") {
					t.Fatalf("legacy dispatch: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		}
		a.cancel()
		waitFor(t, "disconnect", func() bool { return !reg.Connected(e.id) })
		if reg.PreviewBuildIsolation(e.id) {
			t.Fatal("disconnected capability retained")
		}
	}
}

func TestDBForwarderCapabilityAndLegacyResolvers(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	reg := h.srv.Registry()
	for _, supported := range []bool{true, false} {
		a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "v99.0.0", DbForwarder: supported})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "capability from current Hello", func() bool {
			return reg.Connected(e.id) && reg.SupportsDBForwarder(e.id) == supported
		})
		// Before the connection's first heartbeat the legacy state is unknown.
		if _, known := reg.LegacyResolvers(e.id); known {
			t.Fatal("legacy resolvers known before a heartbeat")
		}
		for _, envs := range [][]*agentpb.LegacyResolverEnv{
			{{EnvId: "env_a", InstanceIds: []string{"ins_1"}, Containers: 2}},
			nil, // the latest heartbeat wins: no legacy containers any more
		} {
			if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
				AtUnix: time.Now().Unix(), LegacyResolvers: envs}}}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "legacy resolvers", func() bool {
				got, known := reg.LegacyResolvers(e.id)
				if !known || len(got) != len(envs) {
					return false
				}
				return len(envs) == 0 || (got[0].GetEnvId() == "env_a" && got[0].GetContainers() == 2)
			})
		}
		// The agent could not list its containers: unknown, not "none".
		if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
			AtUnix: time.Now().Unix(), LegacyResolversUnknown: true}}}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "legacy resolvers unknown", func() bool { _, known := reg.LegacyResolvers(e.id); return !known })
		a.cancel()
		waitFor(t, "disconnect", func() bool { return !reg.Connected(e.id) })
		if reg.SupportsDBForwarder(e.id) {
			t.Fatal("disconnected capability retained")
		}
		if _, known := reg.LegacyResolvers(e.id); known {
			t.Fatal("disconnected legacy state retained")
		}
	}
}

func TestDataplaneDownWarning(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	reg := h.srv.Registry()
	a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "v99.0.0", DbForwarder: true, DbForwarderExternalTls: true,
		Dataplane: &agentpb.DataplaneStatus{Up: true, Version: "v99.0.0", Pid: 42}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "capability", func() bool { return reg.SupportsDBForwarderExternalTLS(e.id) })
	if reg.DataplaneDown(e.id) {
		t.Fatal("down while up")
	}
	warned := func(want bool) func() bool {
		return func() bool {
			n, err := h.st.System().Node(ctx, e.id)
			if err != nil {
				return false
			}
			has := slices.ContainsFunc(n.Warnings, func(w string) bool {
				return strings.HasPrefix(w, WarnDataplaneDown) && strings.Contains(w, "connection refused")
			})
			return has == want && reg.DataplaneDown(e.id) == want
		}
	}
	send := func(dp *agentpb.DataplaneStatus) {
		if err := a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
			AtUnix: time.Now().Unix(), Dataplane: dp}}}); err != nil {
			t.Fatal(err)
		}
	}
	send(&agentpb.DataplaneStatus{Up: false, Error: "dial unix: connection refused", DownSinceUnix: time.Now().Unix()})
	waitFor(t, "warning", warned(true))
	send(&agentpb.DataplaneStatus{Up: true, Pid: 43})
	waitFor(t, "warning cleared", warned(false))
}

// Hello.db_read_routes reaches the registry: the panel sends proxy_read and the Redis read
// route only to agents that advertise it.
func TestHelloAdvertisesReadRoutes(t *testing.T) {
	h := newHarness(t, Config{})
	token, _, _, _ := h.srv.CreateJoinToken(context.Background(), false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	reg := h.srv.Registry()
	if _, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "v99.0.0", DbReadRoutes: true, DbWriteRoute: true, DbSelect: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "capability", func() bool { return reg.SupportsDBReadRoutes(e.id) })
	if !reg.SupportsDBWriteRoute(e.id) || reg.SupportsDBWriteRoute("node_unknown") {
		t.Fatal("Hello.db_write_route did not reach the registry")
	}
	if !reg.SupportsDBSelect(e.id) || reg.SupportsDBSelect("node_unknown") {
		t.Fatal("Hello.db_select did not reach the registry")
	}
	if reg.SupportsDBReadRoutes("node_unknown") {
		t.Fatal("an unknown node supports read routes")
	}
}

// Hello.regional_cells reaches the registry: only agents that advertise it are sent per-node
// regional KV and queue backends.
func TestHelloAdvertisesRegionalCells(t *testing.T) {
	h := newHarness(t, Config{})
	token, _, _, _ := h.srv.CreateJoinToken(context.Background(), false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	reg := h.srv.Registry()
	if _, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "v99.0.0", RegionalCells: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "capability", func() bool { return reg.SupportsRegionalCells(e.id) })
	if reg.SupportsRegionalCells("node_unknown") {
		t.Fatal("an unknown node supports regional cells")
	}
}
