package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log/slog"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T) *testCA {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "berth test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return &testCA{cert: cert, key: key}
}

func (ca *testCA) issue(t *testing.T, tmpl *x509.Certificate, pub any) []byte {
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, pub, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func (ca *testCA) serverTLS(t *testing.T) *tls.Config {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der := ca.issue(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "panel"},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("10.9.9.9")}, // deliberately not 127.0.0.1
	}, &key.PublicKey)
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der, ca.cert.Raw}, PrivateKey: key}},
		ClientAuth:   tls.VerifyClientCertIfGiven, // Enroll has no client cert
		ClientCAs:    pool,
	}
}

// fakePanel implements EnrollService and AgentService.
type fakePanel struct {
	agentpb.UnimplementedEnrollServiceServer
	agentpb.UnimplementedAgentServiceServer
	t        *testing.T
	ca       *testCA
	lifetime [2]time.Duration // enroll cert: NotBefore offset, NotAfter offset

	mu       sync.Mutex
	renewals int
	hellos   chan *agentpb.Hello
	sessions chan *panelSession
}

type panelSession struct {
	stream  agentpb.AgentService_ConnectServer
	in      chan *agentpb.AgentMessage
	closeMe chan struct{}
	ended   chan error // what Recv returned when the agent's side of the stream ended
}

func (p *fakePanel) sign(csrDER []byte, nodeID string, nb, na time.Duration) ([]byte, error) {
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil || csr.CheckSignature() != nil {
		return nil, status.Error(codes.InvalidArgument, "bad csr")
	}
	return p.ca.issue(p.t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "node:" + nodeID},
		NotBefore:   time.Now().Add(nb),
		NotAfter:    time.Now().Add(na),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, csr.PublicKey), nil
}

func (p *fakePanel) Enroll(_ context.Context, req *agentpb.EnrollRequest) (*agentpb.EnrollResponse, error) {
	if req.GetJoinToken() != "join-123" {
		return nil, status.Error(codes.PermissionDenied, "bad token")
	}
	der, err := p.sign(req.GetCsrDer(), "n1", p.lifetime[0], p.lifetime[1])
	if err != nil {
		return nil, err
	}
	return &agentpb.EnrollResponse{NodeId: "n1", CertDer: der, CaDer: p.ca.cert.Raw, Ingress: true}, nil
}

func clientNode(ctx context.Context) (string, error) {
	pr, ok := peer.FromContext(ctx)
	if !ok {
		return "", errors.New("no peer")
	}
	ti, ok := pr.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ti.State.VerifiedChains) == 0 {
		return "", status.Error(codes.Unauthenticated, "client certificate required")
	}
	return strings.TrimPrefix(ti.State.VerifiedChains[0][0].Subject.CommonName, "node:"), nil
}

func (p *fakePanel) Renew(ctx context.Context, req *agentpb.RenewRequest) (*agentpb.RenewResponse, error) {
	node, err := clientNode(ctx)
	if err != nil {
		return nil, err
	}
	der, err := p.sign(req.GetCsrDer(), node, -time.Minute, 30*24*time.Hour)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.renewals++
	p.mu.Unlock()
	return &agentpb.RenewResponse{CertDer: der}, nil
}

func (p *fakePanel) Connect(stream agentpb.AgentService_ConnectServer) error {
	node, err := clientNode(stream.Context())
	if err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	h := first.GetHello()
	if h == nil || h.GetNodeId() != node {
		return status.Error(codes.InvalidArgument, "first message must be Hello for this node")
	}
	p.hellos <- h
	s := &panelSession{stream: stream, in: make(chan *agentpb.AgentMessage, 1000), closeMe: make(chan struct{}), ended: make(chan error, 1)}
	p.sessions <- s
	errc := make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				s.ended <- err
				errc <- err
				return
			}
			s.in <- m
		}
	}()
	select {
	case <-s.closeMe:
		return status.Error(codes.Unavailable, "panel restarting")
	case err := <-errc:
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
}

func (s *panelSession) waitResult(t *testing.T, id string) *agentpb.CommandResult {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m := <-s.in:
			if r := m.GetResult(); r != nil && r.GetRequestId() == id {
				return r
			}
		case <-timeout:
			t.Fatalf("no result for %s", id)
		}
	}
}

func (s *panelSession) waitHeartbeat(t *testing.T) *agentpb.Heartbeat {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m := <-s.in:
			if hb := m.GetHeartbeat(); hb != nil {
				return hb
			}
		case <-timeout:
			t.Fatal("no heartbeat")
		}
	}
}

// unusedLocalAddr returns a loopback address that refuses connections.
func unusedLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func startPanel(t *testing.T, p *fakePanel) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(p.ca.serverTLS(t))))
	agentpb.RegisterEnrollServiceServer(srv, p)
	agentpb.RegisterAgentServiceServer(srv, p)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	return ln.Addr().String()
}

func TestEnrollPinning(t *testing.T) {
	ca := newTestCA(t)
	p := &fakePanel{t: t, ca: ca, lifetime: [2]time.Duration{-time.Minute, 30 * 24 * time.Hour}}
	addr := startPanel(t, p)
	ctx := context.Background()
	dir := t.TempDir()

	wrong := strings.Repeat("ab", 32)
	if err := Enroll(ctx, addr, "join-123", wrong, dir, "h1"); err == nil {
		t.Fatal("enrolled with a wrong fingerprint")
	}
	if _, err := os.Stat(filepath.Join(dir, IdentityFile)); !os.IsNotExist(err) {
		t.Fatal("node.json written after failed enroll")
	}
	fp := fingerprint(ca.cert.Raw)
	if err := Enroll(ctx, addr, "bad-token", fp, dir, "h1"); err == nil {
		t.Fatal("enrolled with a bad token")
	}
	// colon-separated upper-case form is accepted
	var colon []string
	for i := 0; i < len(fp); i += 2 {
		colon = append(colon, strings.ToUpper(fp[i:i+2]))
	}
	if err := Enroll(ctx, addr, "join-123", "sha256:"+strings.Join(colon, ":"), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, IdentityFile))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("node.json: %v %v", st, err)
	}
	id, err := LoadIdentity(dir)
	if err != nil || id.NodeID != "n1" || !id.Ingress {
		t.Fatalf("identity %+v %v", id, err)
	}
	if err := Enroll(ctx, addr, "join-123", fp, dir, "h1"); !errors.Is(err, ErrAlreadyEnrolled) {
		t.Fatalf("re-enroll: %v", err)
	}
}

// An agent that stops closes its side of the control stream and waits for the panel to end it.
// A cancelled stream reaches the panel as a reset, which it cannot tell from a connection that
// dropped: every restart and update would be recorded as a link drop.
func TestStoppingAgentClosesItsStream(t *testing.T) {
	ca := newTestCA(t)
	p := &fakePanel{
		t: t, ca: ca, lifetime: [2]time.Duration{-time.Minute, 30 * 24 * time.Hour},
		hellos: make(chan *agentpb.Hello, 10), sessions: make(chan *panelSession, 10),
	}
	addr := startPanel(t, p)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := Enroll(ctx, addr, "join-123", fingerprint(ca.cert.Raw), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			PanelAddr: addr, DataDir: dir, Version: "test",
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			HeartbeatInterval: 50 * time.Millisecond,
			ReconnectMin:      20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond,
		}, Deps{Runtime: &fakeRuntime{events: make(chan *agentpb.ContainerEvent, 1)}, Builder: fakeBuilder{}, MeshExec: noTailscale{}})
	}()
	var s *panelSession
	select {
	case s = <-p.sessions:
	case err := <-done:
		t.Fatalf("Run returned: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no session")
	}
	// The panel has the session as soon as Hello arrives, while the agent may still be setting
	// the stream up: stopping it then resets the stream by design. A heartbeat proves it is up.
	s.waitHeartbeat(t)
	stopped := time.Now()
	cancel()
	select {
	case err := <-s.ended:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("the panel saw the stream end with %v, want io.EOF (a half-close)", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream did not end")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	// The panel answered at once: the agent did not sit out the whole wait.
	if d := time.Since(stopped); d > goodbyeWait {
		t.Fatalf("stopping took %s", d)
	}
}

func TestEndToEnd(t *testing.T) {
	ca := newTestCA(t)
	// the enrolled cert has less than 1/3 of its lifetime left, so Run renews it right away
	p := &fakePanel{
		t: t, ca: ca, lifetime: [2]time.Duration{-25 * 24 * time.Hour, 5 * 24 * time.Hour},
		hellos: make(chan *agentpb.Hello, 10), sessions: make(chan *panelSession, 10),
	}
	addr := startPanel(t, p)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := Enroll(ctx, addr, "join-123", fingerprint(ca.cert.Raw), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	before, _ := LoadIdentity(dir)

	rt := &fakeJobs{fakeRuntime: &fakeRuntime{runDelay: 50 * time.Millisecond, events: make(chan *agentpb.ContainerEvent, 1)}}
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			PanelAddr: addr, DataDir: dir, Version: "test",
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			HeartbeatInterval: 50 * time.Millisecond,
			ReconnectMin:      20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond,
		}, Deps{Runtime: rt, Builder: fakeBuilder{}, MeshExec: noTailscale{}})
	}()

	var hello *agentpb.Hello
	select {
	case hello = <-p.hellos:
	case err := <-done:
		t.Fatalf("Run returned: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no Hello")
	}
	if hello.GetNodeId() != "n1" || hello.GetVersion() != "test" || hello.GetDockerVersion() != "29.0.0-fake" ||
		hello.GetContainerEngine() != "docker" || hello.GetEngineVersion() != "29.0.0-fake" ||
		!hello.GetRunsc() || !hello.GetIngress() || hello.GetBackendIp() != "127.0.0.1" || hello.GetCpuMilli() != 4000 ||
		hello.GetMemoryMb() != 8192 || len(hello.GetContainers()) != 1 ||
		len(hello.GetJobs()) != 1 || hello.GetJobs()[0].GetRunId() != "run_a" {
		t.Fatalf("hello %+v", hello)
	}
	if !hello.GetPanelEndpointsSupported() || len(hello.GetPanelEndpoints()) != 0 { // nothing pushed yet
		t.Fatalf("hello panel endpoints %v supported=%v", hello.GetPanelEndpoints(), hello.GetPanelEndpointsSupported())
	}
	s := <-p.sessions

	// RunContainer -> result; the same request id again is answered from the cache
	run := &agentpb.PanelMessage{RequestId: "req-1", Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{InstanceId: "i1", Image: "img", Name: "berth-a-i1"}}}
	if err := s.stream.Send(run); err != nil {
		t.Fatal(err)
	}
	r := s.waitResult(t, "req-1")
	if !r.GetOk() || r.GetRun().GetBackendAddr() != "127.0.0.1:31000" || r.GetRun().GetContainerId() != "c-i1" {
		t.Fatalf("result %+v", r)
	}
	if err := s.stream.Send(run); err != nil {
		t.Fatal(err)
	}
	if r2 := s.waitResult(t, "req-1"); r2.GetRun().GetContainerId() != "c-i1" || rt.runs.Load() != 1 {
		t.Fatalf("duplicate executed again: runs=%d", rt.runs.Load())
	}

	hb := s.waitHeartbeat(t)
	if len(hb.GetContainers()) != 1 || hb.GetContainers()[0].GetCpuMilli() != 12 || hb.GetAtUnix() == 0 {
		t.Fatalf("heartbeat %+v", hb)
	}

	rt.events <- &agentpb.ContainerEvent{InstanceId: "i1", Action: "die", ExitCode: 2}
	deadline := time.After(5 * time.Second)
	for gotEvent := false; !gotEvent; {
		select {
		case m := <-s.in:
			gotEvent = m.GetEvent().GetAction() == "die"
		case <-deadline:
			t.Fatal("event not forwarded")
		}
	}

	// the certificate was renewed and persisted
	var renewals int
	for i := 0; i < 500 && renewals == 0; i++ {
		p.mu.Lock()
		renewals = p.renewals
		p.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	after, _ := LoadIdentity(dir)
	for i := 0; i < 500 && after.CertPEM == before.CertPEM; i++ {
		time.Sleep(10 * time.Millisecond) // node.json is saved right after the RPC returns
		after, _ = LoadIdentity(dir)
	}
	if renewals != 1 || after.CertPEM == before.CertPEM || after.KeyPEM == before.KeyPEM {
		t.Fatalf("renewals=%d, cert changed=%v", renewals, after.CertPEM != before.CertPEM)
	}

	// the panel pushes a new address list ahead of its own address; the closed first entry must
	// fall through to the real panel on the reconnect
	closed := unusedLocalAddr(t)
	push := &agentpb.PanelMessage{RequestId: "ep-1", Cmd: &agentpb.PanelMessage_PanelEndpoints{
		PanelEndpoints: &agentpb.SetPanelEndpoints{Addrs: []string{closed, addr}},
	}}
	if err := s.stream.Send(push); err != nil {
		t.Fatal(err)
	}
	if r := s.waitResult(t, "ep-1"); !r.GetOk() {
		t.Fatalf("set endpoints: %+v", r)
	}
	if stored, err := openPanelEndpoints(dir, addr); err != nil {
		t.Fatal(err)
	} else if got, _, _ := stored.dialList(false); !slices.Equal(got, []string{closed, addr}) {
		t.Fatalf("stored endpoints %q", got)
	}

	// the panel drops the stream: the agent reconnects, says Hello again, and the cached result
	// for req-1 is still served on the new stream
	close(s.closeMe)
	select {
	case hello = <-p.hellos:
	case <-time.After(10 * time.Second):
		t.Fatal("no reconnect")
	}
	if !slices.Equal(hello.GetPanelEndpoints(), []string{closed, addr}) {
		t.Fatalf("reconnect hello panel endpoints %v", hello.GetPanelEndpoints())
	}
	s2 := <-p.sessions
	if err := s2.stream.Send(run); err != nil {
		t.Fatal(err)
	}
	if r := s2.waitResult(t, "req-1"); !r.GetOk() || rt.runs.Load() != 1 {
		t.Fatalf("after reconnect %+v runs=%d", r, rt.runs.Load())
	}

	// the traefik dynamic dir exists from startup
	if _, err := os.Stat(filepath.Join(dir, "traefik", "dynamic", "certs")); err != nil {
		t.Fatal(err)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestRunNotEnrolled(t *testing.T) {
	err := Run(context.Background(), Config{PanelAddr: "127.0.0.1:1", DataDir: t.TempDir()}, Deps{Runtime: &fakeRuntime{}, MeshExec: noTailscale{}})
	if !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("err %v", err)
	}
}

func TestNeedsRenew(t *testing.T) {
	now := time.Now()
	c := &x509.Certificate{NotBefore: now.Add(-20 * 24 * time.Hour), NotAfter: now.Add(10*24*time.Hour + time.Hour)}
	if needsRenew(c, now) {
		t.Fatal("renewed with more than 1/3 left")
	}
	c.NotAfter = now.Add(9 * 24 * time.Hour)
	if !needsRenew(c, now) {
		t.Fatal("not renewed with less than 1/3 left")
	}
}
