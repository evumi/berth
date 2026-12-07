package sandboxdata

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/sandboxtoken"
)

type fakeBackend struct {
	files map[string][]byte
}

func (f *fakeBackend) Exec(_ context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error {
	emit(&agentpb.SandboxExecOutput{Stream: "stdout", Data: []byte("out:" + req.GetCmd())})
	emit(&agentpb.SandboxExecOutput{Eof: true, ExitCode: 0})
	return nil
}

func (f *fakeBackend) FileOp(_ context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error) {
	switch req.GetOp() {
	case "write":
		f.files[req.GetPath()] = append([]byte(nil), req.GetData()...)
		return &agentpb.SandboxFileResult{Size: int64(len(req.GetData()))}, nil
	case "read":
		b := f.files[req.GetPath()]
		return &agentpb.SandboxFileResult{Data: append([]byte(nil), b...), Size: int64(len(b))}, nil
	case "list":
		return &agentpb.SandboxFileResult{}, nil
	case "delete":
		delete(f.files, req.GetPath())
		return &agentpb.SandboxFileResult{}, nil
	}
	return &agentpb.SandboxFileResult{}, nil
}

func (f *fakeBackend) StreamReadFile(_ context.Context, _, _, p string, _ bool, _ int64, dst io.Writer) (int64, error) {
	b := f.files[p]
	n, err := dst.Write(b)
	return int64(n), err
}

func (f *fakeBackend) StreamWriteFile(_ context.Context, _, _, p string, _ int, _ bool, _ int64, src io.Reader) (int64, error) {
	b, err := io.ReadAll(src)
	if err != nil {
		return 0, err
	}
	f.files[p] = b
	return int64(len(b)), nil
}

func (f *fakeBackend) Usage(_ context.Context, _ *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error) {
	return &agentpb.SandboxUsageResult{CpuMilli: 250, MemoryMb: 64}, nil
}

func (f *fakeBackend) OpenPTY(_ context.Context, _, _ string, _ []string, _, _ uint32) (PTYSession, error) {
	return nil, ErrUnsupported
}

func (f *fakeBackend) ProcessOp(_ context.Context, req *agentpb.SandboxProcessOp) (*agentpb.SandboxProcessResult, error) {
	if req.GetOp() == "list" {
		return &agentpb.SandboxProcessResult{}, nil
	}
	return &agentpb.SandboxProcessResult{Process: &agentpb.SandboxProcessInfo{Id: "sbp_1", Status: "running"}}, nil
}

func (f *fakeBackend) WatchFiles(_ context.Context, _, _, _ string, _ time.Duration, emit func(WatchEvent) bool) error {
	emit(WatchEvent{Type: "create", Path: "/home/user/new.txt", At: time.Now().UTC()})
	return nil
}

func (f *fakeBackend) CodeOp(_ context.Context, req *agentpb.SandboxCodeOp) (*agentpb.SandboxCodeResult, error) {
	return &agentpb.SandboxCodeResult{Stdout: "42\n", ExecutionCount: 1}, nil
}

func TestDirectSandboxDataPlaneAuthStreamingAndDeltas(t *testing.T) {
	kr, err := sandboxtoken.NewEphemeralKeyRing()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	fb := &fakeBackend{files: map[string][]byte{}}
	srv := New("nod_1", fb, nil)
	srv.now = func() time.Time { return now }
	srv.SyncAuth(kr.PublicKeys(), nil, nil)

	mint := func(sbxID string, caps []string, epoch int, jti string) string {
		tok, err := sandboxtoken.Sign(kr.Signer(), sandboxtoken.Claims{
			Org: "org_a", Sandbox: sbxID, Node: "nod_1", Capabilities: caps,
			Epoch: epoch, JTI: jti, IAT: now.Unix(), Exp: now.Add(15 * time.Minute).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	h := srv.Handler()
	tok := mint("sbx_1", []string{sandboxtoken.CapExec, sandboxtoken.CapFilesRead, sandboxtoken.CapFilesWrite, sandboxtoken.CapStats, sandboxtoken.CapInterpreter}, 1, "bst_1")

	// 1. Direct exec works with zero panel calls.
	req := httptest.NewRequest(http.MethodPost, "/v1/n/nod_1/sandboxes/sbx_1/exec", strings.NewReader(`{"cmd":"echo ok"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "out:echo ok") {
		t.Fatalf("direct exec status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Binary streaming file upload + download (zero base64!).
	payload := bytes.Repeat([]byte{0x00, 0xff, 0x42, 0x13}, 1024)
	req = httptest.NewRequest(http.MethodPut, "/v1/n/nod_1/sandboxes/sbx_1/files/stream?path=/home/user/bin.dat", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stream put status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/n/nod_1/sandboxes/sbx_1/files/stream?path=/home/user/bin.dat", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("stream get status=%d len=%d want=%d", rec.Code, rec.Body.Len(), len(payload))
	}

	// 3. Cross-sandbox rejected with 403; missing capability rejected with 403.
	req = httptest.NewRequest(http.MethodGet, "/v1/n/nod_1/sandboxes/sbx_other/stats", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-sandbox status=%d want 403", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/n/nod_1/sandboxes/sbx_1/processes", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing cap status=%d want 403", rec.Code)
	}

	// 4. Direct code interpreter run works.
	req = httptest.NewRequest(http.MethodPost, "/v1/n/nod_1/sandboxes/sbx_1/code/run", strings.NewReader(`{"code":"6*7"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code run status=%d body=%s", rec.Code, rec.Body.String())
	}
	var cr map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &cr)
	if cr["stdout"] != "42\n" {
		t.Fatalf("unexpected code run response: %+v", cr)
	}

	// 5. Usage deltas recorded and drained cleanly.
	deltas := srv.DrainUsageDeltas()
	if len(deltas) != 1 || deltas[0].GetSandboxId() != "sbx_1" || deltas[0].GetExecCount() != 2 || deltas[0].GetDataRxBytes() < int64(len(payload)) || deltas[0].GetDataTxBytes() < int64(len(payload)) {
		t.Fatalf("unexpected usage deltas: %+v", deltas)
	}
	if len(srv.DrainUsageDeltas()) != 0 {
		t.Fatal("expected DrainUsageDeltas to clear accumulated deltas")
	}

	// 6. SyncAuth revocation immediately rejects tok!
	srv.SyncAuth(kr.PublicKeys(), map[string]int32{"sbx_1": 2}, nil)
	req = httptest.NewRequest(http.MethodGet, "/v1/n/nod_1/sandboxes/sbx_1/stats", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked epoch token status=%d want 401", rec.Code)
	}
}

type fakePTYSession struct {
	events chan PTYEvent
	mu     sync.Mutex
	closed bool
}

func (p *fakePTYSession) Events() <-chan PTYEvent { return p.events }
func (p *fakePTYSession) Write([]byte) error      { return nil }
func (p *fakePTYSession) Resize(_, _ uint32) error {
	return nil
}
func (p *fakePTYSession) Close() {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.events)
	}
	p.mu.Unlock()
}

type hardeningBackend struct {
	fakeBackend
	ptySess      *fakePTYSession
	watchStarted chan struct{}
	watchEnded   chan struct{}
}

func (b *hardeningBackend) OpenPTY(_ context.Context, _, _ string, _ []string, _, _ uint32) (PTYSession, error) {
	return b.ptySess, nil
}

func (b *hardeningBackend) WatchFiles(ctx context.Context, _, _, _ string, _ time.Duration, _ func(WatchEvent) bool) error {
	if b.watchStarted != nil {
		close(b.watchStarted)
	}
	<-ctx.Done()
	if b.watchEnded != nil {
		close(b.watchEnded)
	}
	return ctx.Err()
}

func TestDirectDataPlaneHardeningQueryTokenRevocationAndTerminal(t *testing.T) {
	kr, err := sandboxtoken.NewEphemeralKeyRing()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	hb := &hardeningBackend{
		fakeBackend:  fakeBackend{files: map[string][]byte{}},
		watchStarted: make(chan struct{}),
		watchEnded:   make(chan struct{}),
	}
	srv := New("nod_1", hb, nil)
	srv.now = func() time.Time { return now }
	srv.SyncAuth(kr.PublicKeys(), nil, nil)

	mint := func(caps []string, jti string) string {
		tok, err := sandboxtoken.Sign(kr.Signer(), sandboxtoken.Claims{
			Org: "org_a", Sandbox: "sbx_1", Node: "nod_1", Capabilities: caps,
			Epoch: 1, JTI: jti, IAT: now.Unix(), Exp: now.Add(15 * time.Minute).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	h := srv.Handler()
	tok := mint([]string{sandboxtoken.CapExec, sandboxtoken.CapFilesRead, sandboxtoken.CapStats, sandboxtoken.CapPTY, sandboxtoken.CapWatch}, "bst_hard_1")

	// 1. ?token= query param must be rejected on REST endpoints such as /stats (B18).
	req := httptest.NewRequest(http.MethodGet, "/v1/n/nod_1/sandboxes/sbx_1/stats?token="+tok, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("REST ?token= status = %d, want 401", rec.Code)
	}

	// 2. SyncAuth JTI revocation immediately cancels a live /files/watch SSE stream (B7).
	ts := httptest.NewServer(h)
	defer ts.Close()
	watchDone := make(chan error, 1)
	go func() {
		wReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/n/nod_1/sandboxes/sbx_1/files/watch?path=/home/user", nil)
		wReq.Header.Set("Authorization", "Bearer "+tok)
		wResp, wErr := http.DefaultClient.Do(wReq)
		if wResp != nil {
			_, _ = io.ReadAll(wResp.Body)
			wResp.Body.Close()
		}
		watchDone <- wErr
	}()
	select {
	case <-hb.watchStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("watch stream never started")
	}
	srv.SyncAuth(kr.PublicKeys(), nil, []*agentpb.RevokedSandboxJTI{{Jti: "bst_hard_1", ExpiresUnix: now.Add(time.Hour).Unix()}})
	select {
	case <-hb.watchEnded:
	case <-time.After(3 * time.Second):
		t.Fatal("SyncAuth revocation did not cancel live /files/watch stream")
	}
	<-watchDone

	// 3. Terminal WS emits real non-zero exit code and unblocks/releases slot on client disconnect (B3).
	tok2 := mint([]string{sandboxtoken.CapPTY}, "bst_hard_2")
	hb.ptySess = &fakePTYSession{events: make(chan PTYEvent, 4)}
	hb.ptySess.events <- PTYEvent{Started: true, Shell: "/bin/sh"}
	hb.ptySess.events <- PTYEvent{Data: []byte("bye\n")}
	hb.ptySess.events <- PTYEvent{Exited: true, ExitCode: 42}
	close(hb.ptySess.events)
	hb.ptySess.closed = true

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/n/nod_1/sandboxes/sbx_1/terminal?token=" + tok2
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial terminal ws: %v", err)
	}
	defer conn.CloseNow()

	var sawExit bool
	var gotCode int
	for range 6 {
		typ, msg, rerr := conn.Read(ctx)
		if rerr != nil {
			break
		}
		if typ == websocket.MessageText {
			var ev map[string]any
			_ = json.Unmarshal(msg, &ev)
			if ev["type"] == "exit" {
				sawExit = true
				if c, ok := ev["code"].(float64); ok {
					gotCode = int(c)
				}
				break
			}
		}
	}
	if !sawExit || gotCode != 42 {
		t.Fatalf("terminal WS exit = (saw=%v code=%d), want (true, 42)", sawExit, gotCode)
	}
}
