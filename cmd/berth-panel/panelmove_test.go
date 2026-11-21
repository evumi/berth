package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// testPanel is the part of a running panel a move is about: the data directory's lock, its
// database and epoch, the agent listener, and the reactions run() wires (the retirement watch,
// retiring itself when a node proves a newer panel).
type testPanel struct {
	t       *testing.T
	dir     string
	addr    string
	srv     *agentsrv.Server
	epoch   uint64
	stop    func()
	stopped chan struct{}
}

func startTestPanel(t *testing.T, dir string) *testPanel {
	t.Helper()
	if r, _ := disaster.Retired(dir); r != nil {
		t.Fatalf("run() serves a retired directory as retired and never gets here: %+v", r)
	}
	unlock, err := disaster.Lock(dir)
	if err != nil {
		t.Fatalf("lock %s: %v", dir, err)
	}
	dbPath := filepath.Join(dir, "berth.db")
	// A restart or restore reuses an existing database; only a new directory gets the template.
	if _, statErr := os.Stat(dbPath); os.IsNotExist(statErr) {
		freshTestDB(t, dbPath)
	}
	db, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Open(filepath.Join(dir, "master.key"), db.System()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &testPanel{t: t, dir: dir, stopped: make(chan struct{})}
	if p.epoch, err = disaster.Epoch(ctx, db.System()); err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.addr = lis.Addr().String()
	p.srv, err = agentsrv.NewServer(agentsrv.Config{
		DataDir: dir, Epoch: p.epoch, AdvertiseAddr: p.addr, PanelURL: "https://panel.example.com",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnSuperseded: func(newer uint64) {
			_ = disaster.Retire(dir, disaster.Retirement{At: time.Now().UTC(), NewerEpoch: newer, Reason: "a node follows a newer panel"})
			cancel()
		},
	}, db)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() { _ = p.srv.Serve(ctx, lis); close(served) }()
	go watchRetirement(ctx, dir, 20*time.Millisecond, func(*disaster.Retirement) { cancel() })
	var once sync.Once
	go func() {
		<-ctx.Done()
		<-served
		_ = db.Close()
		unlock()
		close(p.stopped)
	}()
	p.stop = func() { once.Do(cancel); <-p.stopped }
	t.Cleanup(p.stop)
	return p
}

type testNode struct {
	id   string
	cert tls.Certificate
	seen *agentpb.PanelEpoch // what the agent keeps in panel-epoch.json
}

func (p *testPanel) client(tc *tls.Config) *grpc.ClientConn {
	cc, err := grpc.NewClient(p.addr, grpc.WithTransportCredentials(credentials.NewTLS(tc)))
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { cc.Close() })
	return cc
}

func (p *testPanel) enroll() *testNode {
	p.t.Helper()
	token, _, _, err := p.srv.CreateJoinToken(context.Background(), false, "usr_admin")
	if err != nil {
		p.t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		p.t.Fatal(err)
	}
	// The join command pins the CA; this test's trust in it is not what is being checked.
	res, err := agentpb.NewEnrollServiceClient(p.client(&tls.Config{InsecureSkipVerify: true})).Enroll(context.Background(),
		&agentpb.EnrollRequest{JoinToken: token, CsrDer: der, Hostname: "box-1"})
	if err != nil {
		p.t.Fatal(err)
	}
	return &testNode{id: res.NodeId, cert: tls.Certificate{Certificate: [][]byte{res.CertDer}, PrivateKey: key}}
}

// connect is one agent connection: Hello with the epoch the node follows, then either the
// panel's HelloAck (whose epoch the node keeps when it is newer) or the panel's refusal.
func (p *testPanel) connect(n *testNode) (*agentpb.HelloAck, error) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tc := &tls.Config{RootCAs: p.srv.CA().Pool(), Certificates: []tls.Certificate{n.cert}, ServerName: "127.0.0.1"}
	st, err := agentpb.NewAgentServiceClient(p.client(tc)).Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := st.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: &agentpb.Hello{NodeId: n.id, Version: "test", PanelEpoch: n.seen}}}); err != nil {
		return nil, err
	}
	for {
		m, err := st.Recv()
		if err != nil {
			return nil, err
		}
		if ack := m.GetHelloAck(); ack != nil {
			if ack.GetPanelEpoch().GetEpoch() > n.seen.GetEpoch() {
				n.seen = ack.GetPanelEpoch()
			}
			return ack, nil
		}
	}
}

func mkdir(dir string) error { return os.MkdirAll(dir, 0o700) }

func command(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if handled, err := recoveryCommand(args, &out); !handled || err != nil {
		t.Fatalf("berth-panel %s: handled=%v err=%v\n%s", strings.Join(args, " "), handled, err, out.String())
	}
	return out.String()
}

// The whole move of a panel to another machine, with the mistakes that used to leave two
// panels writing: the old machine's panel is still running when its final backup is taken, it
// is started again afterwards, and its retirement is undone by hand after the new panel was
// promoted. At every point at most one panel adopts nodes.
func TestPanelMoveLeavesOneWriter(t *testing.T) {
	oldDir := filepath.Join(t.TempDir(), "old")
	keyFile := filepath.Join(t.TempDir(), "recovery.key")
	command(t, "recovery-key", "--key-file", keyFile)
	if err := mkdir(oldDir); err != nil {
		t.Fatal(err)
	}

	old := startTestPanel(t, oldDir)
	if old.epoch != 1 {
		t.Fatalf("a panel that was never restored: epoch %d", old.epoch)
	}
	// One process per data directory, however the second one is started.
	if _, err := disaster.Lock(oldDir); !errors.Is(err, disaster.ErrLocked) {
		t.Fatalf("a second panel on the same data directory: %v", err)
	}
	node := old.enroll()
	if ack, err := old.connect(node); err != nil || ack.GetPanelEpoch().GetEpoch() != 1 || node.seen.GetEpoch() != 1 {
		t.Fatalf("node on the old panel: %+v %v", ack, err)
	}

	// The final backup is taken while the old panel runs: it is retired first, stops, and only
	// then is the snapshot made, so nothing is written after it.
	archive := filepath.Join(t.TempDir(), "final.bdr")
	command(t, "backup", "--final", "--data-dir", oldDir, "--key-file", keyFile, "--output", archive)
	select {
	case <-old.stopped:
	default:
		t.Fatal("the final backup was made while the old panel was still running")
	}
	if r, _ := disaster.Retired(oldDir); r == nil {
		t.Fatal("the old data directory is not retired: a reboot of the old machine starts the panel again")
	}
	// A second final backup of a retired directory is refused, and so is retiring into nothing.
	var out bytes.Buffer
	if _, err := recoveryCommand([]string{"backup", "--final", "--data-dir", oldDir, "--key-file", keyFile, "--output", filepath.Join(t.TempDir(), "again.bdr")}, &out); err == nil {
		t.Fatal("a retired directory gave a second final backup")
	}

	// The new machine: restore, start. A new epoch; the node's certificate is still trusted.
	newDir := filepath.Join(t.TempDir(), "new")
	command(t, "restore", "--input", archive, "--output", newDir, "--key-file", keyFile)
	if r, _ := disaster.Retired(newDir); r != nil {
		t.Fatal("the restored directory is retired")
	}
	next := startTestPanel(t, newDir)
	if next.epoch != 2 {
		t.Fatalf("restored panel epoch %d, want 2", next.epoch)
	}
	if ack, err := next.connect(node); err != nil || ack.GetPanelEpoch().GetEpoch() != 2 || node.seen.GetEpoch() != 2 {
		t.Fatalf("node on the new panel: %+v %v", ack, err)
	}
	if !agentsrv.VerifyEpoch(next.srv.CA().Cert(), node.seen) {
		t.Fatal("the node holds no proof of the new epoch")
	}

	// The worst case: someone undoes the retirement on the old machine and starts its panel.
	command(t, "retire", "--undo", "--data-dir", oldDir)
	zombie := startTestPanel(t, oldDir)
	if zombie.epoch != 1 {
		t.Fatalf("old data epoch %d", zombie.epoch)
	}
	if _, err := zombie.connect(node); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("the replaced panel adopted a node of the new one: %v", err)
	}
	select {
	case <-zombie.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the replaced panel kept running after a node proved it was replaced")
	}
	r, _ := disaster.Retired(oldDir)
	if r == nil || r.NewerEpoch != 2 {
		t.Fatalf("the replaced panel did not retire itself: %+v", r)
	}
	// The new panel is untouched and still the node's panel.
	if ack, err := next.connect(node); err != nil || ack.GetPanelEpoch().GetEpoch() != 2 {
		t.Fatalf("node back on the new panel: %+v %v", ack, err)
	}
}

// A move that is given up before the new panel starts: the retirement is undone and the old
// panel serves again, with the same epoch and its nodes.
func TestPanelMoveGivenUpBeforePromotion(t *testing.T) {
	oldDir := filepath.Join(t.TempDir(), "old")
	keyFile := filepath.Join(t.TempDir(), "recovery.key")
	command(t, "recovery-key", "--key-file", keyFile)
	if err := mkdir(oldDir); err != nil {
		t.Fatal(err)
	}
	old := startTestPanel(t, oldDir)
	node := old.enroll()
	if _, err := old.connect(node); err != nil {
		t.Fatal(err)
	}
	command(t, "backup", "--final", "--data-dir", oldDir, "--key-file", keyFile, "--output", filepath.Join(t.TempDir(), "final.bdr"))
	<-old.stopped
	command(t, "retire", "--undo", "--data-dir", oldDir)
	back := startTestPanel(t, oldDir)
	if ack, err := back.connect(node); err != nil || ack.GetPanelEpoch().GetEpoch() != 1 {
		t.Fatalf("the old panel after the move was given up: %+v %v", ack, err)
	}
}

// A final backup that cannot be made leaves the panel as it was: not retired.
func TestFinalBackupFailureDoesNotRetire(t *testing.T) {
	oldDir := filepath.Join(t.TempDir(), "old")
	keyFile := filepath.Join(t.TempDir(), "recovery.key")
	command(t, "recovery-key", "--key-file", keyFile)
	if err := mkdir(oldDir); err != nil {
		t.Fatal(err)
	}
	old := startTestPanel(t, oldDir)
	old.stop()
	var out bytes.Buffer
	// The output's directory does not exist.
	_, err := recoveryCommand([]string{"backup", "--final", "--data-dir", oldDir, "--key-file", keyFile, "--output", filepath.Join(t.TempDir(), "missing", "final.bdr")}, &out)
	if err == nil || !strings.Contains(err.Error(), "not retired") {
		t.Fatalf("%v", err)
	}
	if r, _ := disaster.Retired(oldDir); r != nil {
		t.Fatal("a failed final backup left the panel retired")
	}
	startTestPanel(t, oldDir)
}
