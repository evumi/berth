package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/machinetokens"
	"github.com/evumi/berth/internal/panel/oauth"
	quotapkg "github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// pipeListener serves an http.Server completely over in-memory net.Pipe connections so both
// REST and WebSocket tests run deterministically without binding OS loopback TCP ports.
type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{ch: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr("berth.test") }

func (l *pipeListener) dialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.ch <- c2:
		return c1, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// fakeSandboxStream is a controllable core.SandboxExecStream for tests.
type fakeSandboxStream struct {
	events    chan core.SandboxExecEvent
	cancelled chan struct{}
	closed    chan struct{}
	once      sync.Once
	closeOnce sync.Once
}

func newFakeSandboxStream() *fakeSandboxStream {
	return &fakeSandboxStream{
		events:    make(chan core.SandboxExecEvent, 16),
		cancelled: make(chan struct{}),
		closed:    make(chan struct{}),
	}
}

func (s *fakeSandboxStream) Events() <-chan core.SandboxExecEvent { return s.events }
func (s *fakeSandboxStream) Cancel() {
	s.once.Do(func() { close(s.cancelled) })
}
func (s *fakeSandboxStream) Close() {
	s.closeOnce.Do(func() {
		close(s.events)
		close(s.closed)
	})
}

// fakeSandboxAgent backs a real *sandboxes.Manager in API tests.
type fakeSandboxAgent struct {
	mu           sync.Mutex
	files        map[string][]byte
	lastExec     *agentpb.SandboxExecStart
	execHook     func(start *agentpb.SandboxExecStart) core.SandboxExecStream
	sendErr      error
	createErr    string
	exposedPorts map[int]bool
	sent         []*agentpb.PanelMessage
	checkpointOK bool
}

func (a *fakeSandboxAgent) SandboxCheckpoint(_ string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkpointOK
}

func newFakeSandboxAgent() *fakeSandboxAgent {
	return &fakeSandboxAgent{
		files:        map[string][]byte{},
		exposedPorts: map[int]bool{},
	}
}

func (a *fakeSandboxAgent) Send(_ context.Context, _ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, msg)
	if a.sendErr != nil {
		return nil, a.sendErr
	}
	switch cmd := msg.Cmd.(type) {
	case *agentpb.PanelMessage_CreateSandbox:
		if a.createErr != "" {
			return &agentpb.CommandResult{Ok: false, Error: a.createErr}, nil
		}
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_CreateSandbox{
				CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cmd.CreateSandbox.SandboxId},
			},
		}, nil
	case *agentpb.PanelMessage_DestroySandbox:
		return &agentpb.CommandResult{Ok: true}, nil
	case *agentpb.PanelMessage_SandboxFileOp:
		op := cmd.SandboxFileOp
		switch op.Op {
		case "write":
			a.files[op.Path] = append([]byte(nil), op.Data...)
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_SandboxFile{
					SandboxFile: &agentpb.SandboxFileResult{Size: int64(len(op.Data))},
				},
			}, nil
		case "read":
			b, ok := a.files[op.Path]
			if !ok {
				return &agentpb.CommandResult{Ok: false, Error: "no such file or directory"}, nil
			}
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_SandboxFile{
					SandboxFile: &agentpb.SandboxFileResult{Data: append([]byte(nil), b...), Size: int64(len(b))},
				},
			}, nil
		case "list":
			var entries []*agentpb.SandboxFileEntry
			for p, b := range a.files {
				if strings.HasPrefix(p, op.Path) {
					name := strings.TrimPrefix(p, strings.TrimSuffix(op.Path, "/")+"/")
					entries = append(entries, &agentpb.SandboxFileEntry{
						Name:        name,
						Path:        p,
						Size:        int64(len(b)),
						Mode:        "-rw-r--r--",
						ModTimeUnix: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Unix(),
					})
				}
			}
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_SandboxFile{
					SandboxFile: &agentpb.SandboxFileResult{Entries: entries},
				},
			}, nil
		case "delete":
			delete(a.files, op.Path)
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxFile{SandboxFile: &agentpb.SandboxFileResult{}}}, nil
		}
	case *agentpb.PanelMessage_SandboxExposePort:
		ep := cmd.SandboxExposePort
		if ep.Op == "expose" {
			a.exposedPorts[int(ep.ContainerPort)] = true
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_SandboxExposePort{
					SandboxExposePort: &agentpb.SandboxExposePortResult{
						HostPort:    41000 + ep.ContainerPort,
						BackendAddr: fmt.Sprintf("100.64.0.2:%d", 41000+ep.ContainerPort),
					},
				},
			}, nil
		}
		delete(a.exposedPorts, int(ep.ContainerPort))
		return &agentpb.CommandResult{Ok: true}, nil
	case *agentpb.PanelMessage_SandboxSnapshotOp:
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_SandboxSnapshot{
				SandboxSnapshot: &agentpb.SandboxSnapshotResult{
					SizeBytes: 1024,
					Sha256:    "deadbeef",
				},
			},
		}, nil
	case *agentpb.PanelMessage_SandboxPoolSync:
		return &agentpb.CommandResult{Ok: true}, nil
	case *agentpb.PanelMessage_StopSandbox:
		return &agentpb.CommandResult{Ok: true}, nil
	case *agentpb.PanelMessage_StartSandbox:
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_StartSandbox{
				StartSandbox: &agentpb.StartSandboxResult{ContainerId: "ctr_restarted_" + cmd.StartSandbox.GetSpec().GetSandboxId()},
			},
		}, nil
	case *agentpb.PanelMessage_PauseSandbox:
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_PauseSandbox{
				PauseSandbox: &agentpb.PauseSandboxResult{
					CheckpointId: cmd.PauseSandbox.GetCheckpointId(),
					SizeBytes:    256 << 20,
					Sha256:       "ckptsha256",
					CpuSignature: "linux/amd64:avx2",
					Archived:     cmd.PauseSandbox.GetArchiveS3() != nil,
				},
			},
		}, nil
	case *agentpb.PanelMessage_ResumeSandbox:
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_ResumeSandbox{
				ResumeSandbox: &agentpb.ResumeSandboxResult{
					ContainerId:  "ctr_resumed_" + cmd.ResumeSandbox.GetSandboxId(),
					RestoredMode: "memory",
				},
			},
		}, nil
	case *agentpb.PanelMessage_RevertSandbox:
		return &agentpb.CommandResult{Ok: true}, nil
	case *agentpb.PanelMessage_ForkSandbox:
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_CreateSandbox{
				CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_fork_" + cmd.ForkSandbox.GetTarget().GetSandboxId()},
			},
		}, nil
	case *agentpb.PanelMessage_SandboxProcessOp:
		op := cmd.SandboxProcessOp
		info := &agentpb.SandboxProcessInfo{
			Id:          "proc_test1",
			Tag:         op.GetTag(),
			CmdSummary:  op.GetCmd(),
			Status:      "running",
			StartedUnix: time.Now().Unix(),
		}
		if op.GetProcessId() != "" {
			info.Id = op.GetProcessId()
		}
		switch op.GetOp() {
		case "list":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxProcess{SandboxProcess: &agentpb.SandboxProcessResult{Processes: []*agentpb.SandboxProcessInfo{info}}}}, nil
		case "logs":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxProcess{SandboxProcess: &agentpb.SandboxProcessResult{Process: info, Logs: []byte("server ready\n")}}}, nil
		default:
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxProcess{SandboxProcess: &agentpb.SandboxProcessResult{Process: info}}}, nil
		}
	case *agentpb.PanelMessage_SandboxCodeOp:
		op := cmd.SandboxCodeOp
		ctxInfo := &agentpb.SandboxCodeContext{Id: "ctx_py1", Language: "python", Cwd: "/home/user", Status: "ready", CreatedUnix: time.Now().Unix()}
		switch op.GetOp() {
		case "list_contexts":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxCode{SandboxCode: &agentpb.SandboxCodeResult{Contexts: []*agentpb.SandboxCodeContext{ctxInfo}}}}, nil
		case "run_code":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxCode{SandboxCode: &agentpb.SandboxCodeResult{
				Context:        ctxInfo,
				Stdout:         "hello from kernel\n",
				ExecutionCount: 1,
				DurationMs:     5,
				Results:        []*agentpb.SandboxCodeOutputItem{{Text: "42", Json: `{"answer":42}`}},
			}}}, nil
		default:
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxCode{SandboxCode: &agentpb.SandboxCodeResult{Context: ctxInfo}}}, nil
		}
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

func (a *fakeSandboxAgent) OpenSandboxExec(_ context.Context, _ string, start *agentpb.SandboxExecStart) (core.SandboxExecStream, error) {
	a.mu.Lock()
	a.lastExec = start
	hook := a.execHook
	a.mu.Unlock()
	if hook != nil {
		return hook(start), nil
	}
	st := newFakeSandboxStream()
	go func() {
		out := "ran:" + start.Cmd
		if len(start.Argv) > 0 {
			out = "argv:" + strings.Join(start.Argv, " ")
		}
		if len(start.Stdin) > 0 {
			out += "|stdin:" + string(start.Stdin)
		}
		st.events <- core.SandboxExecEvent{Stream: "stdout", Data: []byte(out)}
		st.events <- core.SandboxExecEvent{Stream: "stderr", Data: []byte("err-line")}
		st.events <- core.SandboxExecEvent{End: &core.SandboxExecEnd{ExitCode: 0, DurationMS: 12}}
		st.Close()
	}()
	return st, nil
}

func (a *fakeSandboxAgent) ConnectedNodes() []string { return []string{"nod_sbx1"} }
func (a *fakeSandboxAgent) Sandboxes(string) bool    { return true }

type fakeSandboxPicker struct {
	node core.Node
	err  error
}

func (p *fakeSandboxPicker) PickSandboxNode(_ context.Context, _ scheduler.SandboxPlacementRequest) (core.Node, error) {
	if p.err != nil {
		return core.Node{}, p.err
	}
	return p.node, nil
}

type sandboxQuotaAdapter struct{ c quotapkg.Checker }

func (q sandboxQuotaAdapter) CheckSandbox(ctx context.Context, os store.OrgStore, cpuMilli, memoryMB int) error {
	return q.c.CheckSandbox(ctx, nil, os, cpuMilli, memoryMB)
}

type fakeSnapshotS3 struct{}

func (fakeSnapshotS3) ResolveSnapshotS3(_ context.Context, _, _ string) (*sandboxes.SnapshotS3Target, error) {
	return &sandboxes.SnapshotS3Target{
		Target: &agentpb.S3Target{
			Endpoint: "https://s3.example.test",
			Bucket:   "berth-snaps",
			Region:   "us-east-1",
		},
		KeyPrefix: "tenant",
	}, nil
}

type sandboxTestEnv struct {
	t       *testing.T
	db      *sqlite.DB
	s       *server
	agent   *fakeSandboxAgent
	picker  *fakeSandboxPicker
	routes  *fakeRoutes
	rec     *recorder
	pl      *pipeListener
	baseURL string
	wsBase  string
	oauth   *oauth.Service
	now     time.Time

	orgA   string
	orgB   string
	ownerA *pipeClient
	engA   *pipeClient
	qaA    *pipeClient
	viewA  *pipeClient
	selA   *pipeClient
	ownerB *pipeClient

	ownerAID string
	engAID   string
	viewAID  string
}

type pipeClient struct {
	env    *sandboxTestEnv
	hc     *http.Client
	bearer string
	noCSRF bool
}

func (e *sandboxTestEnv) client() *pipeClient {
	jar, _ := cookiejar.New(nil)
	tr := &http.Transport{DialContext: e.pl.dialContext}
	return &pipeClient{
		env: e,
		hc:  &http.Client{Jar: jar, Transport: tr, Timeout: 10 * time.Second},
	}
}

func (c *pipeClient) csrf() string {
	u, _ := url.Parse(c.env.baseURL)
	for _, ck := range c.hc.Jar.Cookies(u) {
		if ck.Name == auth.CSRFCookie {
			return ck.Value
		}
	}
	return ""
}

func (c *pipeClient) do(method, path string, body any) resp {
	c.env.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, c.env.baseURL+"/api/v1"+path, rd)
	if err != nil {
		c.env.t.Fatal(err)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if !c.noCSRF {
		if v := c.csrf(); v != "" {
			req.Header.Set(auth.CSRFHeader, v)
		}
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.env.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, body: b, header: res.Header}
}

func (c *pipeClient) must(status int, method, path string, body any, out any) resp {
	c.env.t.Helper()
	r := c.do(method, path, body)
	if r.status != status {
		c.env.t.Fatalf("%s %s: status %d, want %d: %s", method, path, r.status, status, r.body)
	}
	if out != nil {
		r.json(c.env.t, out)
	}
	return r
}

func (e *sandboxTestEnv) login(email, password string) *pipeClient {
	e.t.Helper()
	c := e.client()
	c.must(200, "POST", "/auth/login", map[string]string{"email": email, "password": password}, nil)
	return c
}

func (e *sandboxTestEnv) createUser(email, password string) *core.User {
	e.t.Helper()
	hash, _ := auth.HashPassword(password)
	u := &core.User{Email: email, Name: email, PasswordHash: hash}
	if err := e.db.System().CreateUser(context.Background(), u); err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *sandboxTestEnv) bearerClient(userID string, orgIDs, scopes []string) *pipeClient {
	e.t.Helper()
	ctx := context.Background()
	now := e.now
	g := &store.OAuthGrant{
		UserID:            userID,
		ClientID:          oauth.ClientID,
		DeviceName:        "test-cli",
		Scopes:            scopes,
		OrgIDs:            orgIDs,
		HighRiskExpiresAt: now.Add(time.Hour),
		CreatedAt:         now,
		LastUsedAt:        now,
	}
	if err := e.db.System().CreateOAuthGrant(ctx, g); err != nil {
		e.t.Fatal(err)
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	rawTok := oauth.AccessPrefix + hex.EncodeToString(b)
	if err := e.db.System().CreateOAuthTokens(ctx, &store.OAuthToken{
		Hash:      auth.HashToken(rawTok),
		GrantID:   g.ID,
		Kind:      store.OAuthAccess,
		ExpiresAt: now.Add(time.Hour),
		CreatedAt: now,
	}); err != nil {
		e.t.Fatal(err)
	}
	c := e.client()
	c.bearer = rawTok
	c.noCSRF = true
	return c
}

func newSandboxTestEnv(t *testing.T, withManager bool) *sandboxTestEnv {
	t.Helper()
	path := harnessSchema.Clone(t, func(path string) error {
		db, err := sqlite.Open(path)
		if err != nil {
			return err
		}
		return db.Close()
	})
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	agent := newFakeSandboxAgent()
	picker := &fakeSandboxPicker{node: core.Node{ID: "nod_sbx1", Name: "sbx-worker-1", Status: core.NodeOnline, Worker: true}}
	if err := db.System().UpsertNode(context.Background(), &picker.node); err != nil {
		t.Fatal(err)
	}
	routes := &fakeRoutes{}
	rec := &recorder{}
	oauthSvc, err := oauth.New(oauth.Config{
		Store:     db.System(),
		MasterKey: kek,
		PanelURL:  func() string { return "http://berth.test" },
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	d := Deps{
		Store:         db,
		Secrets:       box,
		Routes:        routes,
		Certs:         routes,
		OAuth:         oauthSvc,
		DefaultQuotas: quotapkg.Builtin,
		BaseDomain:    "berth.test",
		PanelOrigin:   "http://berth.test",
		Clock:         func() time.Time { return now },
	}
	if withManager {
		d.Sandboxes = sandboxes.New(sandboxes.Config{
			Store:      db,
			Secrets:    box,
			Agents:     agent,
			Nodes:      picker,
			Quota:      sandboxQuotaAdapter{c: quotapkg.Checker{Defaults: quotapkg.Builtin}},
			Routes:     routes,
			Snapshots:  fakeSnapshotS3{},
			BaseDomain: "berth.test",
			Now:        func() time.Time { return now },
		})
	}
	srv := newServer(d)
	pl := newPipeListener()

	var inflight sync.WaitGroup
	handler := rec.wrap(srv.routes())
	httpSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inflight.Add(1)
			defer inflight.Done()
			handler.ServeHTTP(w, r)
		}),
	}
	go func() { _ = httpSrv.Serve(pl) }()
	t.Cleanup(func() {
		_ = pl.Close()
		_ = httpSrv.Close()
		done := make(chan struct{})
		go func() { inflight.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Log("handlers still running after pipe server closed")
		}
		_ = db.Close()
	})

	env := &sandboxTestEnv{
		t:       t,
		db:      db,
		s:       srv,
		agent:   agent,
		picker:  picker,
		routes:  routes,
		rec:     rec,
		pl:      pl,
		baseURL: "http://berth.test",
		wsBase:  "ws://berth.test",
		oauth:   oauthSvc,
		now:     now,
	}

	// Setup orgA (first org -> platform admin) and orgB.
	ownerA := env.client()
	var setup struct {
		User core.User `json:"user"`
		Org  core.Org  `json:"org"`
	}
	ownerA.must(201, "POST", "/setup", map[string]string{
		"email": "owner-a@example.com", "password": "owner a password", "name": "Owner A", "org_name": "Org Alpha",
	}, &setup)
	env.orgA = setup.Org.ID
	env.ownerA = ownerA
	env.ownerAID = setup.User.ID

	engUser := env.createUser("eng-a@example.com", "eng a password")
	env.engAID = engUser.ID
	ownerA.must(201, "POST", "/orgs/"+env.orgA+"/members", map[string]string{"email": engUser.Email, "role": "eng"}, nil)
	env.engA = env.login(engUser.Email, "eng a password")

	qaUser := env.createUser("qa-a@example.com", "qa a password")
	ownerA.must(201, "POST", "/orgs/"+env.orgA+"/members", map[string]string{"email": qaUser.Email, "role": "qa"}, nil)
	env.qaA = env.login(qaUser.Email, "qa a password")

	viewUser := env.createUser("viewer-a@example.com", "viewer a password")
	env.viewAID = viewUser.ID
	ownerA.must(201, "POST", "/orgs/"+env.orgA+"/members", map[string]string{"email": viewUser.Email, "role": "viewer"}, nil)
	env.viewA = env.login(viewUser.Email, "viewer a password")

	selUser := env.createUser("sel-a@example.com", "sel a password")
	ownerA.must(201, "POST", "/orgs/"+env.orgA+"/members", map[string]any{
		"email": selUser.Email, "role": "eng", "access_scope": "selected_projects",
	}, nil)
	env.selA = env.login(selUser.Email, "sel a password")

	// Second org owned by a non-platform-admin user.
	ownerBUser := env.createUser("owner-b@example.com", "owner b password")
	env.ownerB = env.login(ownerBUser.Email, "owner b password")
	var orgB core.Org
	env.ownerB.must(201, "POST", "/orgs", map[string]string{"name": "Org Beta"}, &orgB)
	env.orgB = orgB.ID

	return env
}

func TestSandboxErrorMapping(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		status  int
		code    string
		field   string
		message string
	}{
		{
			name:    "sandbox input error keeps field and message",
			err:     &sandboxes.InputError{Field: "template", Message: "unknown sandbox template"},
			status:  422,
			code:    codeInvalid,
			field:   "template",
			message: "unknown sandbox template",
		},
		{
			name:    "sandbox state error maps to conflict before core sentinel",
			err:     &sandboxes.StateError{Message: "sandbox is stopped, not running"},
			status:  409,
			code:    codeConflict,
			message: "sandbox is stopped, not running",
		},
		{
			name:    "sandbox unavailable error maps to 503",
			err:     &sandboxes.UnavailableError{Message: "no gVisor node online", Err: core.ErrNotFound},
			status:  503,
			code:    codeUnavailable,
			message: "no gVisor node online",
		},
		{
			name:    "sandbox unavailable default message",
			err:     &sandboxes.UnavailableError{},
			status:  503,
			code:    codeUnavailable,
			message: "sandboxes are not available",
		},
		{
			name:    "quota error preserves safe message",
			err:     &quotapkg.Error{Msg: "the org has reached its limit of 10 active sandboxes"},
			status:  429,
			code:    codeQuota,
			message: "the org has reached its limit of 10 active sandboxes",
		},
		{
			name:    "wrapped forbidden",
			err:     fmt.Errorf("standard runtime is disabled by platform policy: %w", core.ErrForbidden),
			status:  403,
			code:    codeForbidden,
			message: "not allowed",
		},
		{
			name:    "wrapped not found",
			err:     fmt.Errorf("sandbox sbx_x: %w", core.ErrNotFound),
			status:  404,
			code:    codeNotFound,
			message: "not found",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := mapError(tc.err)
			if e.Status != tc.status || e.Code != tc.code || e.Field != tc.field || e.Message != tc.message {
				t.Fatalf("mapError(%v) = %+v, want status=%d code=%q field=%q msg=%q",
					tc.err, e, tc.status, tc.code, tc.field, tc.message)
			}
		})
	}
}

func TestSandboxUnavailableWhenNil(t *testing.T) {
	e := newSandboxTestEnv(t, false)
	o := "/orgs/" + e.orgA
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/platform/sandboxes/settings", nil},
		{"PUT", "/platform/sandboxes/settings", map[string]any{"allow_standard_runtime": true}},
		{"GET", o + "/sandboxes/templates", nil},
		{"GET", o + "/sandboxes/snapshots", nil},
		{"DELETE", o + "/sandboxes/snapshots/sbs_1", nil},
		{"GET", o + "/sandboxes", nil},
		{"POST", o + "/sandboxes", map[string]any{"template": "python"}},
		{"GET", o + "/sandboxes/sbx_1", nil},
		{"POST", o + "/sandboxes/sbx_1/exec", map[string]any{"cmd": "echo hi"}},
		{"GET", o + "/sandboxes/sbx_1/exec/ws", nil},
		{"GET", o + "/sandboxes/sbx_1/files?path=/home/user/a.txt", nil},
		{"PUT", o + "/sandboxes/sbx_1/files", map[string]any{"path": "/home/user/a.txt", "content": "x"}},
		{"DELETE", o + "/sandboxes/sbx_1/files?path=/home/user/a.txt", nil},
		{"PATCH", o + "/sandboxes/sbx_1/timeout", map[string]any{"idle_timeout_seconds": 600}},
		{"POST", o + "/sandboxes/sbx_1/kill", nil},
		{"DELETE", o + "/sandboxes/sbx_1", nil},
		{"POST", o + "/sandboxes/sbx_1/ports", map[string]any{"container_port": 3000}},
		{"DELETE", o + "/sandboxes/sbx_1/ports/3000", nil},
		{"POST", o + "/sandboxes/sbx_1/snapshots", map[string]any{"name": "s1"}},
	} {
		r := e.ownerA.do(tc.method, tc.path, tc.body)
		if r.status != 503 || r.errCode() != codeUnavailable {
			t.Errorf("%s %s: got %d (%s), want 503 unavailable", tc.method, tc.path, r.status, r.body)
		}
	}
}

func TestSandboxRESTLifecycleAndSettings(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	o := "/orgs/" + e.orgA

	// Platform settings (platform admin only).
	var ps core.SandboxPlatformSettings
	e.ownerA.must(200, "GET", "/platform/sandboxes/settings", nil, &ps)
	if ps.AllowStandardRuntime {
		t.Fatalf("expected allow_standard_runtime=false by default")
	}
	e.ownerB.must(403, "GET", "/platform/sandboxes/settings", nil, nil)
	e.engA.must(403, "PUT", "/platform/sandboxes/settings", map[string]any{"allow_standard_runtime": true}, nil)

	// Invalid template in platform settings -> 422 with field.
	badPS := e.ownerA.do("PUT", "/platform/sandboxes/settings", map[string]any{"prepull_templates": []string{"nonexistent"}})
	if badPS.status != 422 || badPS.errCode() != codeInvalid {
		t.Fatalf("invalid prepull template: %d %s", badPS.status, badPS.body)
	}
	e.ownerA.must(200, "PUT", "/platform/sandboxes/settings", map[string]any{
		"allow_standard_runtime": true,
		"prepull_templates":      []string{"python", "node"},
		"warm_pool":              map[string]int{"python": 2},
	}, &ps)
	if !ps.AllowStandardRuntime || len(ps.PrepullTemplates) != 2 || ps.WarmPool["python"] != 2 {
		t.Fatalf("unexpected saved platform settings: %+v", ps)
	}

	// Templates endpoint reflects catalog and defaults.
	var tplResp struct {
		Items    []core.SandboxTemplate `json:"items"`
		Next     string                 `json:"next"`
		Defaults sandboxDefaults        `json:"defaults"`
	}
	e.viewA.must(200, "GET", o+"/sandboxes/templates", nil, &tplResp)
	if len(tplResp.Items) == 0 || tplResp.Defaults.CPUMilli != core.DefaultSandboxCPUMilli || !tplResp.Defaults.AllowStandardRuntime {
		t.Fatalf("unexpected templates response: %+v", tplResp)
	}

	// Create sandbox with secret env var (never leaked back in any response).
	secretVal := "super-secret-sandbox-token-987654"
	var sbx core.Sandbox
	e.engA.must(201, "POST", o+"/sandboxes", map[string]any{
		"name":         "agent-1",
		"template":     "python",
		"network_mode": "internet",
		"env":          map[string]string{"API_KEY": secretVal},
	}, &sbx)
	if sbx.ID == "" || sbx.Status != core.SandboxRunning || sbx.Template != "python" {
		t.Fatalf("unexpected created sandbox: %+v", sbx)
	}
	if len(sbx.EnvMeta) != 1 || sbx.EnvMeta[0].Key != "API_KEY" || sbx.EnvMeta[0].Last4 != "7654" {
		t.Fatalf("unexpected env meta: %+v", sbx.EnvMeta)
	}
	if e.rec.contains(secretVal) {
		t.Fatal("sandbox secret env value leaked in HTTP response!")
	}

	// List sandboxes (with status/node_id/limit filters and validation).
	var listResp list[core.Sandbox]
	e.viewA.must(200, "GET", o+"/sandboxes?status=running&node_id=nod_sbx1&limit=10", nil, &listResp)
	if len(listResp.Items) != 1 || listResp.Items[0].ID != sbx.ID {
		t.Fatalf("unexpected list: %+v", listResp)
	}
	e.viewA.must(422, "GET", o+"/sandboxes?status=invalid", nil, nil)
	e.viewA.must(422, "GET", o+"/sandboxes?limit=999", nil, nil)

	// Get sandbox.
	var got core.Sandbox
	e.viewA.must(200, "GET", o+"/sandboxes/"+sbx.ID, nil, &got)
	if got.ID != sbx.ID || got.ContainerID != "ctr_"+sbx.ID {
		t.Fatalf("unexpected get: %+v", got)
	}
	e.viewA.must(404, "GET", o+"/sandboxes/sbx_missing", nil, nil)

	// Sync exec (cmd + base64 stdin + Cache-Control: no-store).
	var execRes sandboxes.ExecResult
	er := e.engA.must(200, "POST", o+"/sandboxes/"+sbx.ID+"/exec", map[string]any{
		"cmd":            "cat",
		"stdin":          base64.StdEncoding.EncodeToString([]byte("hello-stdin")),
		"stdin_encoding": "base64",
	}, &execRes)
	if er.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("exec Cache-Control = %q, want no-store", er.header.Get("Cache-Control"))
	}
	if execRes.ExitCode != 0 || execRes.Stdout != "ran:cat|stdin:hello-stdin" || execRes.Stderr != "err-line" {
		t.Fatalf("unexpected exec result: %+v", execRes)
	}
	e.engA.must(422, "POST", o+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo", "stdin": "!!!", "stdin_encoding": "base64"}, nil)
	e.engA.must(422, "POST", o+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo", "stdin_encoding": "hex"}, nil)

	// Files: write (utf8 + octal string mode & base64 + numeric mode), read (utf8 & base64), list, delete.
	var writeResp sandboxFileWriteResp
	e.engA.must(200, "PUT", o+"/sandboxes/"+sbx.ID+"/files", map[string]any{
		"path":    "/home/user/hello.txt",
		"content": "hello world",
		"mode":    "0644",
	}, &writeResp)
	if writeResp.Path != "/home/user/hello.txt" || writeResp.Size != 11 {
		t.Fatalf("unexpected write resp: %+v", writeResp)
	}
	e.engA.must(200, "PUT", o+"/sandboxes/"+sbx.ID+"/files", map[string]any{
		"path":     "/home/user/bin.dat",
		"content":  base64.StdEncoding.EncodeToString([]byte{0x01, 0x02, 0xff}),
		"encoding": "base64",
		"mode":     0o755,
	}, &writeResp)
	if writeResp.Size != 3 {
		t.Fatalf("unexpected base64 write resp: %+v", writeResp)
	}
	e.engA.must(422, "PUT", o+"/sandboxes/"+sbx.ID+"/files", map[string]any{"path": "/home/user/x", "content": "a", "mode": "999"}, nil)
	e.engA.must(422, "PUT", o+"/sandboxes/"+sbx.ID+"/files", map[string]any{"path": "/home/user/x", "content": "a", "encoding": "bogus"}, nil)

	var readResp sandboxFileReadResp
	fr := e.engA.must(200, "GET", o+"/sandboxes/"+sbx.ID+"/files?path=/home/user/hello.txt", nil, &readResp)
	if fr.header.Get("Cache-Control") != "no-store" || readResp.Content != "hello world" || readResp.Encoding != "utf8" || readResp.Size != 11 {
		t.Fatalf("unexpected utf8 read resp: %+v", readResp)
	}
	e.engA.must(200, "GET", o+"/sandboxes/"+sbx.ID+"/files?path=/home/user/bin.dat&encoding=base64", nil, &readResp)
	rawBin, err := base64.StdEncoding.DecodeString(readResp.Content)
	if err != nil || !bytes.Equal(rawBin, []byte{0x01, 0x02, 0xff}) || readResp.Encoding != "base64" {
		t.Fatalf("unexpected base64 read resp: %+v (%v)", readResp, err)
	}
	e.engA.must(422, "GET", o+"/sandboxes/"+sbx.ID+"/files", nil, nil)
	e.engA.must(422, "GET", o+"/sandboxes/"+sbx.ID+"/files?path=/home/user/hello.txt&encoding=hex", nil, nil)

	var flResp sandboxFileListResp
	e.engA.must(200, "GET", o+"/sandboxes/"+sbx.ID+"/files?list=1&path=/home/user&depth=2", nil, &flResp)
	if flResp.Path != "/home/user" || len(flResp.Entries) != 2 {
		t.Fatalf("unexpected list files: %+v", flResp)
	}
	e.engA.must(200, "GET", o+"/sandboxes/"+sbx.ID+"/files?list=true", nil, &flResp)
	if flResp.Path != "/home/user" || len(flResp.Entries) != 2 {
		t.Fatalf("unexpected list=true files: %+v", flResp)
	}
	e.engA.must(422, "GET", o+"/sandboxes/"+sbx.ID+"/files?list=maybe", nil, nil)

	e.engA.must(204, "DELETE", o+"/sandboxes/"+sbx.ID+"/files?path=/home/user/hello.txt", nil, nil)
	e.engA.must(404, "GET", o+"/sandboxes/"+sbx.ID+"/files?path=/home/user/hello.txt", nil, nil)
	e.engA.must(422, "DELETE", o+"/sandboxes/"+sbx.ID+"/files", nil, nil)

	// Extend timeout.
	var extended core.Sandbox
	e.engA.must(200, "PATCH", o+"/sandboxes/"+sbx.ID+"/timeout", map[string]int{"idle_timeout_seconds": 900}, &extended)
	if extended.IdleTimeoutSeconds != 900 {
		t.Fatalf("timeout not extended: %+v", extended)
	}
	e.engA.must(422, "PATCH", o+"/sandboxes/"+sbx.ID+"/timeout", map[string]int{"idle_timeout_seconds": 10}, nil)

	// Preview ports: default protected=true when omitted, explicit protected=false supported.
	// Internal host_port, backend_addr, and token_hash MUST NEVER appear in API JSON responses.
	var portRes sandboxes.ExposePortResult
	pr := e.engA.must(201, "POST", o+"/sandboxes/"+sbx.ID+"/ports", map[string]any{"container_port": 3000}, &portRes)
	if pr.header.Get("Cache-Control") != "no-store" || !portRes.Port.Protected || portRes.Port.ContainerPort != 3000 || !strings.HasPrefix(portRes.URL, "https://") {
		t.Fatalf("unexpected default-protected port resp: %+v", portRes)
	}
	for _, secretField := range []string{"backend_addr", "host_port", "100.64.0.2", "token_hash"} {
		if strings.Contains(string(pr.body), secretField) {
			t.Fatalf("POST /ports JSON leaked %q: %s", secretField, pr.body)
		}
	}
	getWithPort := e.viewA.must(200, "GET", o+"/sandboxes/"+sbx.ID, nil, nil)
	listWithPort := e.viewA.must(200, "GET", o+"/sandboxes", nil, nil)
	for _, secretField := range []string{"backend_addr", "host_port", "100.64.0.2", "token_hash"} {
		if strings.Contains(string(getWithPort.body), secretField) {
			t.Fatalf("GET /sandboxes/{id} JSON leaked %q: %s", secretField, getWithPort.body)
		}
		if strings.Contains(string(listWithPort.body), secretField) {
			t.Fatalf("GET /sandboxes JSON leaked %q: %s", secretField, listWithPort.body)
		}
	}
	var portRes2 sandboxes.ExposePortResult
	e.engA.must(201, "POST", o+"/sandboxes/"+sbx.ID+"/ports", map[string]any{"container_port": 5173, "protected": false}, &portRes2)
	if portRes2.Port.Protected {
		t.Fatalf("expected protected=false, got true")
	}
	e.engA.must(422, "DELETE", o+"/sandboxes/"+sbx.ID+"/ports/notaport", nil, nil)
	e.engA.must(204, "DELETE", o+"/sandboxes/"+sbx.ID+"/ports/3000", nil, nil)
	e.engA.must(404, "DELETE", o+"/sandboxes/"+sbx.ID+"/ports/3000", nil, nil)

	// Snapshots: create, list, delete.
	var snap core.SandboxSnapshot
	e.engA.must(201, "POST", o+"/sandboxes/"+sbx.ID+"/snapshots", map[string]string{"name": "checkpoint-1"}, &snap)
	if snap.ID == "" || snap.Name != "checkpoint-1" || snap.SandboxID != sbx.ID {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	var snapList list[core.SandboxSnapshot]
	e.viewA.must(200, "GET", o+"/sandboxes/snapshots", nil, &snapList)
	if len(snapList.Items) != 1 || snapList.Items[0].ID != snap.ID {
		t.Fatalf("unexpected snapshots list: %+v", snapList)
	}
	e.engA.must(204, "DELETE", o+"/sandboxes/snapshots/"+snap.ID, nil, nil)
	e.viewA.must(200, "GET", o+"/sandboxes/snapshots", nil, &snapList)
	if len(snapList.Items) != 0 {
		t.Fatalf("expected empty snapshots after delete: %+v", snapList)
	}

	// Kill (empty body) -> stopped; exec on stopped sandbox -> 409 conflict.
	var killed core.Sandbox
	e.engA.must(200, "POST", o+"/sandboxes/"+sbx.ID+"/kill", nil, &killed)
	if killed.Status != core.SandboxStopped {
		t.Fatalf("expected stopped status, got %q", killed.Status)
	}
	rConflict := e.engA.do("POST", o+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo nope"})
	if rConflict.status != 409 || rConflict.errCode() != codeConflict {
		t.Fatalf("exec on stopped sandbox: got %d %s, want 409 conflict", rConflict.status, rConflict.body)
	}

	// Delete sandbox -> 204; subsequent GET -> 404.
	e.engA.must(204, "DELETE", o+"/sandboxes/"+sbx.ID, nil, nil)
	e.viewA.must(404, "GET", o+"/sandboxes/"+sbx.ID, nil, nil)

	// Verify audit entries recorded with actor ID (engA).
	var auditResp list[core.AuditEntry]
	e.ownerA.must(200, "GET", o+"/audit?limit=100", nil, &auditResp)
	actions := map[string]string{}
	for _, entry := range auditResp.Items {
		actions[entry.Action] = entry.ActorID
	}
	for _, wantAction := range []string{
		"sandbox.create", "sandbox.exec", "sandbox.file_read", "sandbox.expose_port", "sandbox.unexpose_port",
		"sandbox.snapshot_create", "sandbox.snapshot_delete", "sandbox.kill", "sandbox.delete",
	} {
		if actions[wantAction] != e.engAID {
			t.Errorf("audit action %q actor = %q, want %q", wantAction, actions[wantAction], e.engAID)
		}
	}
}

func TestSandboxOrgQuotas(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA
	oB := "/orgs/" + e.orgB

	// Default sandbox quotas appear in GET /orgs/{org}/quota.
	var q quotaView
	e.ownerA.must(200, "GET", oA+"/quota", nil, &q)
	if q.Limits.MaxSandboxes != core.DefaultMaxSandboxes ||
		q.Limits.MaxSandboxCPUMilli != core.DefaultMaxSandboxCPUMilli ||
		q.Limits.MaxSandboxMemoryMB != core.DefaultMaxSandboxMemoryMB {
		t.Fatalf("unexpected default sandbox quota limits: %+v", q.Limits)
	}

	// Non-platform-admin org owner cannot patch sandbox quotas.
	e.ownerB.must(403, "PATCH", oB, map[string]int{"max_sandboxes": 50}, nil)

	// Invalid negative quota -> 422.
	e.ownerA.must(422, "PATCH", oA, map[string]int{"max_sandboxes": -1}, nil)

	// Platform admin updates sandbox quotas on orgA.
	var patched core.Org
	e.ownerA.must(200, "PATCH", oA, map[string]int{
		"max_sandboxes":         1,
		"max_sandbox_cpu_milli": 2000,
		"max_sandbox_memory_mb": 1024,
	}, &patched)
	if patched.MaxSandboxes != 1 || patched.MaxSandboxCPUMilli != 2000 || patched.MaxSandboxMemoryMB != 1024 {
		t.Fatalf("unexpected patched org quotas: %+v", patched)
	}
	e.ownerA.must(200, "GET", oA+"/quota", nil, &q)
	if q.Limits.MaxSandboxes != 1 || q.Limits.MaxSandboxCPUMilli != 2000 || q.Limits.MaxSandboxMemoryMB != 1024 {
		t.Fatalf("quota view did not reflect patched sandbox limits: %+v", q.Limits)
	}

	// Creating 1st sandbox succeeds and increments usage; 2nd hits 429 quota_exceeded.
	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "alpine", "cpu_milli": 500, "memory_mb": 256}, &sbx)
	e.ownerA.must(200, "GET", oA+"/quota", nil, &q)
	if q.Usage.Sandboxes != 1 || q.Usage.SandboxCPUMilli != 500 || q.Usage.SandboxMemoryMB != 256 {
		t.Fatalf("unexpected sandbox quota usage: %+v", q.Usage)
	}
	r := e.engA.do("POST", oA+"/sandboxes", map[string]any{"template": "alpine"})
	if r.status != 429 || r.errCode() != codeQuota {
		t.Fatalf("2nd sandbox over quota: got %d %s, want 429 quota_exceeded", r.status, r.body)
	}
}

func TestSandboxRBACAndCrossTenant(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA
	oB := "/orgs/" + e.orgB

	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "python", "network_mode": "internet"}, &sbx)

	// Viewer: allowed templates, list, get, list snapshots; FORBIDDEN on files read, exec, writes.
	e.viewA.must(200, "GET", oA+"/sandboxes/templates", nil, nil)
	e.viewA.must(200, "GET", oA+"/sandboxes", nil, nil)
	e.viewA.must(200, "GET", oA+"/sandboxes/"+sbx.ID, nil, nil)
	e.viewA.must(200, "GET", oA+"/sandboxes/snapshots", nil, nil)
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", oA + "/sandboxes/" + sbx.ID + "/files?path=/home/user/a.txt", nil},
		{"GET", oA + "/sandboxes/" + sbx.ID + "/files?list=1", nil},
		{"PUT", oA + "/sandboxes/" + sbx.ID + "/files", map[string]any{"path": "/home/user/a.txt", "content": "x"}},
		{"DELETE", oA + "/sandboxes/" + sbx.ID + "/files?path=/home/user/a.txt", nil},
		{"POST", oA + "/sandboxes", map[string]any{"template": "alpine"}},
		{"POST", oA + "/sandboxes/" + sbx.ID + "/exec", map[string]any{"cmd": "id"}},
		{"GET", oA + "/sandboxes/" + sbx.ID + "/exec/ws", nil},
		{"PATCH", oA + "/sandboxes/" + sbx.ID + "/timeout", map[string]int{"idle_timeout_seconds": 600}},
		{"POST", oA + "/sandboxes/" + sbx.ID + "/kill", nil},
		{"DELETE", oA + "/sandboxes/" + sbx.ID, nil},
		{"POST", oA + "/sandboxes/" + sbx.ID + "/ports", map[string]any{"container_port": 3000}},
		{"DELETE", oA + "/sandboxes/" + sbx.ID + "/ports/3000", nil},
		{"POST", oA + "/sandboxes/" + sbx.ID + "/snapshots", map[string]any{"name": "s1"}},
		{"DELETE", oA + "/sandboxes/snapshots/sbs_1", nil},
	} {
		e.viewA.must(403, tc.method, tc.path, tc.body, nil)
		e.qaA.must(403, tc.method, tc.path, tc.body, nil)
	}

	// selected_projects member (even with role=eng) is rejected with 403 on all org-wide sandbox routes.
	e.selA.must(200, "GET", oA+"/sandboxes/templates", nil, nil)
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", oA + "/sandboxes", nil},
		{"GET", oA + "/sandboxes/" + sbx.ID, nil},
		{"GET", oA + "/sandboxes/snapshots", nil},
		{"POST", oA + "/sandboxes", map[string]any{"template": "alpine"}},
		{"POST", oA + "/sandboxes/" + sbx.ID + "/exec", map[string]any{"cmd": "id"}},
		{"GET", oA + "/sandboxes/" + sbx.ID + "/files?list=1", nil},
		{"POST", oA + "/sandboxes/" + sbx.ID + "/kill", nil},
	} {
		e.selA.must(403, tc.method, tc.path, tc.body, nil)
	}

	// Non-member (ownerB) gets 404 on orgA routes (Hard Rule 2).
	e.ownerB.must(404, "GET", oA+"/sandboxes", nil, nil)
	e.ownerB.must(404, "GET", oA+"/sandboxes/"+sbx.ID, nil, nil)
	e.ownerB.must(404, "POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "id"}, nil)

	// Cross-tenant ID: ownerB requesting orgA's sandbox under orgB gets 404.
	e.ownerB.must(404, "GET", oB+"/sandboxes/"+sbx.ID, nil, nil)
	e.ownerB.must(404, "POST", oB+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "id"}, nil)
	e.ownerB.must(404, "POST", oB+"/sandboxes/"+sbx.ID+"/kill", nil, nil)
}

func TestSandboxOAuthScopes(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA

	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "alpine"}, &sbx)
	e.engA.must(200, "PUT", oA+"/sandboxes/"+sbx.ID+"/files", map[string]any{"path": "/home/user/f.txt", "content": "ok"}, nil)

	readTok := e.bearerClient(e.engAID, []string{e.orgA}, []string{oauth.ScopeSandboxesRead})
	writeTok := e.bearerClient(e.engAID, []string{e.orgA}, []string{oauth.ScopeSandboxesWrite})
	termTok := e.bearerClient(e.engAID, []string{e.orgA}, []string{oauth.ScopeTerminal})
	viewerWriteTok := e.bearerClient(e.viewAID, []string{e.orgA}, []string{oauth.ScopeSandboxesRead, oauth.ScopeSandboxesWrite})

	// sandboxes:read allows metadata reads, denies file reads (elevated to sandboxes:write) and writes.
	readTok.must(200, "GET", oA+"/sandboxes/templates", nil, nil)
	readTok.must(200, "GET", oA+"/sandboxes", nil, nil)
	readTok.must(200, "GET", oA+"/sandboxes/"+sbx.ID, nil, nil)
	readTok.must(200, "GET", oA+"/sandboxes/snapshots", nil, nil)
	rFile := readTok.must(403, "GET", oA+"/sandboxes/"+sbx.ID+"/files?path=/home/user/f.txt", nil, nil)
	var ebFile errorBody
	rFile.json(t, &ebFile)
	if ebFile.Error.RequiredScope != oauth.ScopeSandboxesWrite {
		t.Fatalf("GET /files required_scope = %q, want %q", ebFile.Error.RequiredScope, oauth.ScopeSandboxesWrite)
	}
	readTok.must(403, "GET", oA+"/sandboxes/"+sbx.ID+"/files?list=1&path=/home/user", nil, nil)
	r := readTok.must(403, "POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo hi"}, nil)
	var eb errorBody
	r.json(t, &eb)
	if eb.Error.RequiredScope != oauth.ScopeSandboxesWrite {
		t.Fatalf("required_scope = %q, want %q", eb.Error.RequiredScope, oauth.ScopeSandboxesWrite)
	}
	readTok.must(403, "POST", oA+"/sandboxes", map[string]any{"template": "alpine"}, nil)
	readTok.must(403, "PUT", oA+"/sandboxes/"+sbx.ID+"/files", map[string]any{"path": "/home/user/f.txt", "content": "x"}, nil)
	readTok.must(403, "POST", oA+"/sandboxes/"+sbx.ID+"/kill", nil, nil)

	// sandboxes:write allows writes/exec/files, rejects confined-outside paths (/proc/1/environ -> 422),
	// and denies read-only metadata routes unless sandboxes:read is also granted.
	writeTok.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo hi"}, nil)
	writeTok.must(200, "GET", oA+"/sandboxes/"+sbx.ID+"/files?path=/home/user/f.txt", nil, nil)
	writeTok.must(200, "GET", oA+"/sandboxes/"+sbx.ID+"/files?list=1&path=/home/user", nil, nil)
	writeTok.must(422, "GET", oA+"/sandboxes/"+sbx.ID+"/files?path=/proc/1/environ", nil, nil)
	writeTok.must(422, "GET", oA+"/sandboxes/"+sbx.ID+"/files?list=1&path=/etc", nil, nil)
	writeTok.must(422, "PUT", oA+"/sandboxes/"+sbx.ID+"/files", map[string]any{"path": "/etc/evil", "content": "x"}, nil)
	writeTok.must(403, "GET", oA+"/sandboxes", nil, nil)
	writeTok.must(403, "GET", "/platform/sandboxes/settings", nil, nil)

	// terminal token MUST be rejected on all sandbox routes.
	termTok.must(403, "GET", oA+"/sandboxes", nil, nil)
	termTok.must(403, "POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo hi"}, nil)
	termTok.must(403, "GET", oA+"/sandboxes/"+sbx.ID+"/exec/ws", nil, nil)

	// Viewer with sandboxes:write token is STILL blocked by org role check.
	viewerWriteTok.must(200, "GET", oA+"/sandboxes", nil, nil)
	viewerWriteTok.must(403, "POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo hi"}, nil)
	viewerWriteTok.must(403, "GET", oA+"/sandboxes/"+sbx.ID+"/files?path=/home/user/f.txt", nil, nil)
}

func TestSandboxRateLimits(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA
	e.s.sandboxCreates = revealLimiter{limit: 2, window: time.Minute}
	e.s.sandboxExecs = revealLimiter{limit: 2, window: time.Minute}
	e.s.sandboxFiles = revealLimiter{limit: 2, window: time.Minute}

	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "alpine"}, &sbx)
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "alpine"}, nil)
	rCreate := e.engA.do("POST", oA+"/sandboxes", map[string]any{"template": "alpine"})
	if rCreate.status != 429 || rCreate.errCode() != codeRateLimited || rCreate.header.Get("Retry-After") == "" {
		t.Fatalf("create rate limit: got %d (%s) Retry-After=%q", rCreate.status, rCreate.body, rCreate.header.Get("Retry-After"))
	}

	e.engA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo 1"}, nil)
	e.engA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo 2"}, nil)
	rExec := e.engA.do("POST", oA+"/sandboxes/"+sbx.ID+"/exec", map[string]any{"cmd": "echo 3"})
	if rExec.status != 429 || rExec.errCode() != codeRateLimited || rExec.header.Get("Retry-After") == "" {
		t.Fatalf("exec rate limit: got %d (%s) Retry-After=%q", rExec.status, rExec.body, rExec.header.Get("Retry-After"))
	}

	e.engA.must(200, "PUT", oA+"/sandboxes/"+sbx.ID+"/files", map[string]any{"path": "/home/user/a.txt", "content": "hi"}, nil)
	rRead := e.engA.must(200, "GET", oA+"/sandboxes/"+sbx.ID+"/files?path=/home/user/a.txt", nil, nil)
	if rRead.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /files Cache-Control = %q, want no-store", rRead.header.Get("Cache-Control"))
	}
	rFiles := e.engA.do("GET", oA+"/sandboxes/"+sbx.ID+"/files?path=/home/user/a.txt", nil)
	if rFiles.status != 429 || rFiles.errCode() != codeRateLimited || rFiles.header.Get("Retry-After") == "" {
		t.Fatalf("files rate limit: got %d (%s) Retry-After=%q", rFiles.status, rFiles.body, rFiles.header.Get("Retry-After"))
	}
}

func TestSandboxExecWS(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA

	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "python"}, &sbx)

	wsURL := func(org, id, query string) string {
		u := e.wsBase + "/api/v1/orgs/" + org + "/sandboxes/" + id + "/exec/ws"
		if query != "" {
			u += "?" + query
		}
		return u
	}
	dialWS := func(c *pipeClient, org, id, query string, hdr http.Header, subprotocols []string) (*websocket.Conn, *http.Response, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, res, err := websocket.Dial(ctx, wsURL(org, id, query), &websocket.DialOptions{
			HTTPClient:   c.hc,
			HTTPHeader:   hdr,
			Subprotocols: subprotocols,
		})
		if conn != nil {
			t.Cleanup(func() { _ = conn.CloseNow() })
		}
		return conn, res, err
	}

	// Non-WS GET -> 400 invalid (when Origin + CSRF pass).
	req, _ := http.NewRequest("GET", e.baseURL+"/api/v1"+oA+"/sandboxes/"+sbx.ID+"/exec/ws?csrf="+url.QueryEscape(e.engA.csrf()), nil)
	req.Header.Set("Origin", e.baseURL)
	httpRes, err := e.engA.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	httpRes.Body.Close()
	if httpRes.StatusCode != 400 {
		t.Fatalf("non-WS upgrade status = %d, want 400", httpRes.StatusCode)
	}

	// Handshake rejections: missing origin, foreign origin, missing csrf, viewer, cross-org ID.
	for _, tc := range []struct {
		name   string
		c      *pipeClient
		org    string
		id     string
		query  string
		hdr    http.Header
		status int
	}{
		{"missing origin", e.engA, e.orgA, sbx.ID, "csrf=" + url.QueryEscape(e.engA.csrf()), http.Header{}, 403},
		{"foreign origin", e.engA, e.orgA, sbx.ID, "csrf=" + url.QueryEscape(e.engA.csrf()), http.Header{"Origin": {"https://evil.example"}}, 403},
		{"missing csrf", e.engA, e.orgA, sbx.ID, "", http.Header{"Origin": {e.baseURL}}, 403},
		{"wrong csrf", e.engA, e.orgA, sbx.ID, "csrf=wrong", http.Header{"Origin": {e.baseURL}}, 403},
		{"viewer forbidden", e.viewA, e.orgA, sbx.ID, "csrf=" + url.QueryEscape(e.viewA.csrf()), http.Header{"Origin": {e.baseURL}}, 403},
		{"selected_projects forbidden", e.selA, e.orgA, sbx.ID, "csrf=" + url.QueryEscape(e.selA.csrf()), http.Header{"Origin": {e.baseURL}}, 403},
		{"unknown sandbox 404", e.engA, e.orgA, "sbx_missing", "csrf=" + url.QueryEscape(e.engA.csrf()), http.Header{"Origin": {e.baseURL}}, 404},
		{"cross-org sandbox 404", e.ownerB, e.orgB, sbx.ID, "csrf=" + url.QueryEscape(e.ownerB.csrf()), http.Header{"Origin": {e.baseURL}}, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, res, err := dialWS(tc.c, tc.org, tc.id, tc.query, tc.hdr, nil)
			if err == nil {
				t.Fatalf("expected handshake error, got nil")
			}
			if res == nil || res.StatusCode != tc.status {
				code := 0
				if res != nil {
					code = res.StatusCode
				}
				t.Fatalf("status = %d, want %d (err=%v)", code, tc.status, err)
			}
		})
	}

	// Browser cookie + Origin + Sec-WebSocket-Protocol CSRF token succeeds without echoing CSRF subprotocol.
	conn, res, err := dialWS(e.engA, e.orgA, sbx.ID, "", http.Header{"Origin": {e.baseURL}},
		[]string{sandboxExecSubprotocol, terminalCSRFPrefix + e.engA.csrf()})
	if err != nil {
		t.Fatalf("dial browser WS: %v", err)
	}
	if gotProto := res.Header.Get("Sec-WebSocket-Protocol"); gotProto != sandboxExecSubprotocol {
		t.Fatalf("negotiated subprotocol = %q, want %q", gotProto, sandboxExecSubprotocol)
	}

	writeFrame := func(c *websocket.Conn, v any) {
		t.Helper()
		b, _ := json.Marshal(v)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("ws write: %v", err)
		}
	}
	readFrame := func(c *websocket.Conn) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("ws read: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("unmarshal %q: %v", b, err)
		}
		return m
	}

	// 1) Stream stdout, stderr, exit for command 1.
	writeFrame(conn, map[string]any{"type": "exec", "cmd": "echo hi"})
	f1 := readFrame(conn)
	f2 := readFrame(conn)
	f3 := readFrame(conn)
	if f1["type"] != "stdout" || f1["data"] != "ran:echo hi" {
		t.Fatalf("frame 1 = %v", f1)
	}
	if f2["type"] != "stderr" || f2["data"] != "err-line" {
		t.Fatalf("frame 2 = %v", f2)
	}
	if f3["type"] != "exit" || f3["exit_code"] != float64(0) {
		t.Fatalf("frame 3 = %v", f3)
	}

	// 2) Sequential command 2 on the same socket with argv + base64 stdin.
	writeFrame(conn, map[string]any{
		"type":           "exec",
		"argv":           []string{"cat", "-"},
		"stdin":          base64.StdEncoding.EncodeToString([]byte("second")),
		"stdin_encoding": "base64",
	})
	f1 = readFrame(conn)
	_ = readFrame(conn)
	f3 = readFrame(conn)
	if f1["type"] != "stdout" || f1["data"] != "argv:cat -|stdin:second" || f3["type"] != "exit" {
		t.Fatalf("second exec frames: %v / %v", f1, f3)
	}

	// 3) Invalid frame type -> error frame, socket stays alive.
	writeFrame(conn, map[string]any{"type": "bogus"})
	errFrame := readFrame(conn)
	if errFrame["type"] != "error" || errFrame["code"] != codeInvalid {
		t.Fatalf("invalid frame error = %v", errFrame)
	}

	// 4) Cancel an active blocking stream + reject concurrent exec while running.
	blocking := newFakeSandboxStream()
	startedCh := make(chan struct{}, 1)
	e.agent.mu.Lock()
	e.agent.execHook = func(_ *agentpb.SandboxExecStart) core.SandboxExecStream {
		startedCh <- struct{}{}
		go func() {
			<-blocking.cancelled
			blocking.events <- core.SandboxExecEvent{End: &core.SandboxExecEnd{ExitCode: 137, ErrorCode: "cancelled", ErrorMessage: "cancelled by client"}}
			blocking.Close()
		}()
		return blocking
	}
	e.agent.mu.Unlock()

	writeFrame(conn, map[string]any{"type": "exec", "cmd": "sleep 60"})
	<-startedCh
	// Second exec while active -> conflict error frame.
	writeFrame(conn, map[string]any{"type": "exec", "cmd": "echo overlap"})
	conflictFrame := readFrame(conn)
	if conflictFrame["type"] != "error" || conflictFrame["code"] != codeConflict {
		t.Fatalf("concurrent exec frame = %v, want conflict", conflictFrame)
	}
	// Now cancel.
	writeFrame(conn, map[string]any{"type": "cancel"})
	exitFrame := readFrame(conn)
	if exitFrame["type"] != "exit" || exitFrame["exit_code"] != float64(137) || exitFrame["error_code"] != "cancelled" {
		t.Fatalf("cancelled exit frame = %v", exitFrame)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	// Reset execHook.
	e.agent.mu.Lock()
	e.agent.execHook = nil
	e.agent.mu.Unlock()

	// 5) OAuth Bearer token with sandboxes:write connects without Origin/CSRF; terminal token is rejected.
	writeTok := e.bearerClient(e.engAID, []string{e.orgA}, []string{oauth.ScopeSandboxesWrite})
	bConn, _, err := dialWS(writeTok, e.orgA, sbx.ID, "", http.Header{"Authorization": {"Bearer " + writeTok.bearer}}, nil)
	if err != nil {
		t.Fatalf("bearer WS dial failed: %v", err)
	}
	writeFrame(bConn, map[string]any{"type": "exec", "cmd": "whoami"})
	bf1 := readFrame(bConn)
	_ = readFrame(bConn)
	bf3 := readFrame(bConn)
	if bf1["data"] != "ran:whoami" || bf3["type"] != "exit" {
		t.Fatalf("bearer WS frames: %v / %v", bf1, bf3)
	}
	_ = bConn.Close(websocket.StatusNormalClosure, "")

	termTok := e.bearerClient(e.engAID, []string{e.orgA}, []string{oauth.ScopeTerminal})
	_, termRes, err := dialWS(termTok, e.orgA, sbx.ID, "", http.Header{"Authorization": {"Bearer " + termTok.bearer}}, nil)
	if err == nil || termRes == nil || termRes.StatusCode != 403 {
		t.Fatalf("terminal token on sandbox WS: err=%v res=%v, want 403", err, termRes)
	}

	// 6) Stopped sandbox rejects WS handshake with 409 conflict.
	e.engA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/kill", nil, nil)
	_, stopRes, err := dialWS(e.engA, e.orgA, sbx.ID, "csrf="+url.QueryEscape(e.engA.csrf()), http.Header{"Origin": {e.baseURL}}, nil)
	if err == nil || stopRes == nil || stopRes.StatusCode != 409 {
		t.Fatalf("stopped sandbox WS: err=%v res=%v, want 409", err, stopRes)
	}
}

func TestSandboxExecWSLimitsIdleRevocationAndCloseCleanup(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA

	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "python"}, &sbx)

	dial := func(c *pipeClient) (*websocket.Conn, *http.Response, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return websocket.Dial(ctx, e.wsBase+"/api/v1"+oA+"/sandboxes/"+sbx.ID+"/exec/ws", &websocket.DialOptions{
			HTTPClient:   c.hc,
			HTTPHeader:   http.Header{"Origin": {e.baseURL}},
			Subprotocols: []string{sandboxExecSubprotocol, terminalCSRFPrefix + c.csrf()},
		})
	}

	// 1. Concurrent WS connection cap returns HTTP 429 before upgrade and releases on close.
	e.s.sandboxWS.perUser = 2
	c1, _, err := dial(e.engA)
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	c2, _, err := dial(e.engA)
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	_, res3, err := dial(e.engA)
	if err == nil || res3 == nil || res3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd WS over per-user limit: err=%v res=%v, want 429", err, res3)
	}
	_ = c1.Close(websocket.StatusNormalClosure, "")
	_ = c2.Close(websocket.StatusNormalClosure, "")
	// Wait briefly for server cleanup to release counter slots, then verify dial succeeds again.
	deadline := time.Now().Add(3 * time.Second)
	var c3 *websocket.Conn
	for time.Now().Before(deadline) {
		c3, _, err = dial(e.engA)
		if err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial after releasing slots failed: %v", err)
	}
	_ = c3.Close(websocket.StatusNormalClosure, "")

	// 2. Abrupt client disconnect during active stream MUST call stream.Close() (no stream leak!).
	st := newFakeSandboxStream()
	started := make(chan struct{}, 1)
	e.agent.mu.Lock()
	e.agent.execHook = func(_ *agentpb.SandboxExecStart) core.SandboxExecStream {
		started <- struct{}{}
		return st
	}
	e.agent.mu.Unlock()

	cDrop, _, err := dial(e.engA)
	if err != nil {
		t.Fatalf("dial drop: %v", err)
	}
	b, _ := json.Marshal(map[string]any{"type": "exec", "cmd": "tail -f /dev/null"})
	if err := cDrop.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	<-started
	// Abruptly close client socket WITHOUT agent sending EOF; server must Cancel + Close stream.
	_ = cDrop.CloseNow()
	select {
	case <-st.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("SandboxExecStream.Close() was not called after WS disconnect")
	}
	e.agent.mu.Lock()
	e.agent.execHook = nil
	e.agent.mu.Unlock()

	// 3. Idle timeout closes an inactive WS with idle_timeout error frame.
	e.s.sandboxWSCfg.Store(&sandboxWSConfig{
		check: 5 * time.Second,
		ping:  5 * time.Second,
		idle:  80 * time.Millisecond,
	})
	cIdle, _, err := dial(e.engA)
	if err != nil {
		t.Fatalf("dial idle: %v", err)
	}
	defer cIdle.CloseNow()
	rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, raw, err := cIdle.Read(rctx)
	rcancel()
	if err != nil {
		t.Fatalf("expected idle_timeout error frame before close, got read err=%v", err)
	}
	var ef map[string]any
	if err := json.Unmarshal(raw, &ef); err != nil || ef["type"] != "error" || ef["code"] != "idle_timeout" {
		t.Fatalf("idle frame = %s, want idle_timeout error", raw)
	}

	// 4. Periodic revocation check closes active WS when user's role is demoted to viewer.
	e.s.sandboxWSCfg.Store(&sandboxWSConfig{
		check: 30 * time.Millisecond,
		ping:  5 * time.Second,
		idle:  5 * time.Minute,
	})
	cRev, _, err := dial(e.engA)
	if err != nil {
		t.Fatalf("dial revoke: %v", err)
	}
	defer cRev.CloseNow()
	if err := e.db.Org(e.orgA).UpdateMember(context.Background(), e.engAID, core.RoleViewer, core.ScopeAllProjects); err != nil {
		t.Fatal(err)
	}
	rctx2, rcancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	_, rawRev, err := cRev.Read(rctx2)
	rcancel2()
	if err != nil {
		t.Fatalf("expected revoked error frame, got read err=%v", err)
	}
	var rf map[string]any
	if err := json.Unmarshal(rawRev, &rf); err != nil || rf["type"] != "error" || rf["code"] != "revoked" {
		t.Fatalf("revoked frame = %s, want revoked error", rawRev)
	}
}

func TestSandboxCustomTemplatesAPI(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA
	oB := "/orgs/" + e.orgB

	// Built-in templates include void, claude-code, codex, arch & debian (12 total).
	var listResp struct {
		Items           []core.SandboxTemplate       `json:"items"`
		CustomTemplates []core.CustomSandboxTemplate `json:"custom_templates"`
	}
	e.engA.must(200, "GET", oA+"/sandboxes/templates", nil, &listResp)
	if len(listResp.Items) != 15 || len(listResp.CustomTemplates) != 0 {
		t.Fatalf("initial templates = %d built-in, %d custom; want 15 and 0", len(listResp.Items), len(listResp.CustomTemplates))
	}

	// Viewer and selected_projects cannot create custom templates.
	e.viewA.must(403, "POST", oA+"/sandboxes/templates", map[string]any{"name": "no", "image": "archlinux:base"}, nil)
	e.selA.must(403, "POST", oA+"/sandboxes/templates", map[string]any{"name": "no", "image": "archlinux:base"}, nil)

	// Engineer creates custom template with encrypted env & allowlist.
	var created core.CustomSandboxTemplate
	cr := e.engA.must(201, "POST", oA+"/sandboxes/templates", map[string]any{
		"name":                 "arch-tools",
		"description":          "Minimal Arch Linux",
		"image":                "archlinux:base",
		"cpu_milli":            1500,
		"memory_mb":            768,
		"network_mode":         "allowlist",
		"egress_allowlist":     []string{"archlinux.org"},
		"idle_timeout_seconds": 600,
		"env":                  map[string]string{"MY_SECRET": "topsecret-value-00004321"},
	}, &created)
	if cr.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /templates Cache-Control = %q, want no-store", cr.header.Get("Cache-Control"))
	}
	if strings.Contains(string(cr.body), "topsecret-value-00004321") {
		t.Fatalf("POST /templates leaked plaintext env: %s", cr.body)
	}
	if created.ID == "" || len(created.EnvMeta) != 1 || created.EnvMeta[0].Last4 != "4321" {
		t.Fatalf("unexpected created template: %+v", created)
	}

	// GET /templates returns the custom template to org-wide members, but hides it from selected_projects.
	e.viewA.must(200, "GET", oA+"/sandboxes/templates", nil, &listResp)
	if len(listResp.CustomTemplates) != 1 || listResp.CustomTemplates[0].ID != created.ID {
		t.Fatalf("viewer list custom_templates = %+v", listResp.CustomTemplates)
	}
	var selList struct {
		Items           []core.SandboxTemplate       `json:"items"`
		CustomTemplates []core.CustomSandboxTemplate `json:"custom_templates"`
	}
	e.selA.must(200, "GET", oA+"/sandboxes/templates", nil, &selList)
	if len(selList.Items) != 15 || len(selList.CustomTemplates) != 0 {
		t.Fatalf("selected_projects should not see org-wide custom templates: %+v", selList)
	}

	// Cross-org GET/PATCH/DELETE -> 404.
	e.ownerB.must(404, "GET", oB+"/sandboxes/templates/"+created.ID, nil, nil)
	e.ownerB.must(404, "PATCH", oB+"/sandboxes/templates/"+created.ID, map[string]any{"description": "evil"}, nil)
	e.ownerB.must(404, "DELETE", oB+"/sandboxes/templates/"+created.ID, nil, nil)

	// Launch sandbox from custom template_id.
	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{
		"name":        "from-arch-tools",
		"template_id": created.ID,
	}, &sbx)
	if sbx.Image != "archlinux:base" || sbx.Template != "arch-tools" || sbx.CPUMilli != 1500 || sbx.MemoryMB != 768 || sbx.IdleTimeoutSeconds != 600 {
		t.Fatalf("sandbox from template_id = %+v", sbx)
	}

	// Update and delete custom template.
	var updated core.CustomSandboxTemplate
	e.engA.must(200, "PATCH", oA+"/sandboxes/templates/"+created.ID, map[string]any{
		"description":  "Updated Arch",
		"network_mode": "isolated",
	}, &updated)
	if updated.Description != "Updated Arch" || updated.NetworkMode != core.SandboxNetworkIsolated || len(updated.EgressAllowlist) != 0 {
		t.Fatalf("updated template = %+v", updated)
	}
	e.viewA.must(403, "DELETE", oA+"/sandboxes/templates/"+created.ID, nil, nil)
	e.engA.must(204, "DELETE", oA+"/sandboxes/templates/"+created.ID, nil, nil)
	e.engA.must(404, "GET", oA+"/sandboxes/templates/"+created.ID, nil, nil)
}

func TestSandboxStatsEndpoint(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA
	oB := "/orgs/" + e.orgB

	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "void"}, &sbx)

	var got core.SandboxStats
	r := e.viewA.must(200, "GET", oA+"/sandboxes/"+sbx.ID+"/stats", nil, &got)
	if cc := r.header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if len(got.Mounts) != 3 || got.Mounts[0].Path != "/home/user" || got.Mounts[1].Path != "/tmp" || got.Mounts[2].Path != "/" {
		t.Fatalf("unexpected mounts: %+v", got.Mounts)
	}

	// Cross-org isolation returns 404.
	e.ownerB.must(404, "GET", oB+"/sandboxes/"+sbx.ID+"/stats", nil, nil)
}

func TestSandboxRegistryCredentialAndNodePinningRBAC(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA
	oB := "/orgs/" + e.orgB

	// Owner creates an org registry credential on ghcr.io.
	var cred core.RegistryCredential
	e.ownerA.must(201, "POST", oA+"/registry-credentials", map[string]any{
		"name":     "ghcr-private",
		"server":   "ghcr.io",
		"username": "org-bot",
		"password": "ghp_owner_secret_password_1234",
	}, &cred)

	// 1. Non-owner (eng) CANNOT attach registry_credential_id on POST /sandboxes or POST /sandboxes/templates.
	rSbx := e.engA.must(403, "POST", oA+"/sandboxes", map[string]any{
		"image":                  "ghcr.io/acme/private:v1",
		"registry_credential_id": cred.ID,
	}, nil)
	if !strings.Contains(string(rSbx.body), "only owners can change image pull credentials") {
		t.Fatalf("unexpected 403 body for eng createSandbox with cred: %s", rSbx.body)
	}
	rTpl := e.engA.must(403, "POST", oA+"/sandboxes/templates", map[string]any{
		"name":                   "eng-priv",
		"image":                  "ghcr.io/acme/private:v1",
		"registry_credential_id": cred.ID,
	}, nil)
	if !strings.Contains(string(rTpl.body), "only owners can change image pull credentials") {
		t.Fatalf("unexpected 403 body for eng createSandboxTemplate with cred: %s", rTpl.body)
	}

	// 2. Owner CAN create a sandbox and custom template with registry_credential_id.
	var ownerSbx core.Sandbox
	e.ownerA.must(201, "POST", oA+"/sandboxes", map[string]any{
		"image":                  "ghcr.io/acme/private:v1",
		"registry_credential_id": cred.ID,
	}, &ownerSbx)
	if ownerSbx.RegistryCredentialID != cred.ID {
		t.Fatalf("owner sandbox cred = %q, want %q", ownerSbx.RegistryCredentialID, cred.ID)
	}

	var ownerTpl core.CustomSandboxTemplate
	e.ownerA.must(201, "POST", oA+"/sandboxes/templates", map[string]any{
		"name":                   "owner-priv-tpl",
		"image":                  "ghcr.io/acme/approved:v1",
		"registry_credential_id": cred.ID,
	}, &ownerTpl)

	// 3. eng CAN launch a sandbox from the owner-created custom template without passing registry_credential_id.
	var engLaunched core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{
		"template_id": ownerTpl.ID,
	}, &engLaunched)
	if engLaunched.Image != "ghcr.io/acme/approved:v1" || engLaunched.RegistryCredentialID != cred.ID {
		t.Fatalf("eng launch from owner cred template = %+v", engLaunched)
	}

	// 4. eng CANNOT swap image on a cred-bound custom template, nor clear/change its registry_credential_id.
	e.engA.must(403, "PATCH", oA+"/sandboxes/templates/"+ownerTpl.ID, map[string]any{
		"image": "ghcr.io/acme/other-secret-repo:latest",
	}, nil)
	e.engA.must(403, "PATCH", oA+"/sandboxes/templates/"+ownerTpl.ID, map[string]any{
		"registry_credential_id": "",
	}, nil)
	// eng CAN still update non-image/non-cred fields (even when UI sends unchanged image + registry_credential_id).
	var patched core.CustomSandboxTemplate
	e.engA.must(200, "PATCH", oA+"/sandboxes/templates/"+ownerTpl.ID, map[string]any{
		"description":            "Updated note",
		"image":                  "ghcr.io/acme/approved:v1",
		"registry_credential_id": cred.ID,
	}, &patched)
	if patched.Description != "Updated note" {
		t.Fatalf("expected description updated, got %+v", patched)
	}

	// 5. eng CANNOT attach a credential to an existing unauthenticated template via PATCH,
	//    but CAN change its image when no credential is bound.
	var publicTpl core.CustomSandboxTemplate
	e.engA.must(201, "POST", oA+"/sandboxes/templates", map[string]any{
		"name":  "eng-pub-tpl",
		"image": "alpine:3.21",
	}, &publicTpl)
	e.engA.must(403, "PATCH", oA+"/sandboxes/templates/"+publicTpl.ID, map[string]any{
		"image":                  "ghcr.io/acme/private:v1",
		"registry_credential_id": cred.ID,
	}, nil)
	e.engA.must(200, "PATCH", oA+"/sandboxes/templates/"+publicTpl.ID, map[string]any{
		"image":                  "debian:bookworm-slim",
		"registry_credential_id": "",
	}, nil)

	// 6. Cross-org PATCH with registry_credential_id returns 404 (not 403, Hard Rule 2).
	e.ownerB.must(404, "PATCH", oB+"/sandboxes/templates/"+ownerTpl.ID, map[string]any{
		"registry_credential_id": cred.ID,
	}, nil)

	// 7. node_id pinning is restricted to platform admins (ownerA allowed; engA and non-admin ownerB get 403).
	e.engA.must(403, "POST", oA+"/sandboxes", map[string]any{
		"template": "alpine",
		"node_id":  "nod_sbx1",
	}, nil)
	e.ownerB.must(403, "POST", oB+"/sandboxes", map[string]any{
		"template": "alpine",
		"node_id":  "nod_sbx1",
	}, nil)
	e.ownerA.must(201, "POST", oA+"/sandboxes", map[string]any{
		"template": "alpine",
		"node_id":  "nod_sbx1",
	}, nil)

	// 8. Placement errors never leak node hostnames or live free RAM in 503 response.
	e.picker.err = fmt.Errorf("node secret-node-07 has 512 MB free memory, need 8192 MB: %w: %w", scheduler.ErrInsufficientSandboxMemory, scheduler.ErrNoNode)
	rUnavail := e.engA.must(503, "POST", oA+"/sandboxes", map[string]any{"template": "alpine"}, nil)
	for _, leak := range []string{"secret-node-07", "512 MB", "8192 MB"} {
		if strings.Contains(string(rUnavail.body), leak) {
			t.Fatalf("503 placement response leaked %q: %s", leak, rUnavail.body)
		}
	}
}

func TestSandboxProjectOrderingDeletingAndCreateDiagnosticsHTTP(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA
	oB := "/orgs/" + e.orgB

	var pA, pB struct {
		Project core.Project `json:"project"`
	}
	e.ownerA.must(201, "POST", oA+"/projects", map[string]any{"name": "ProjA"}, &pA)
	e.ownerB.must(201, "POST", oB+"/projects", map[string]any{"name": "ProjB"}, &pB)

	// Cross-org project_id returns 404 BEFORE runtime_mode=standard 403.
	e.engA.must(404, "POST", oA+"/sandboxes", map[string]any{
		"project_id":   pB.Project.ID,
		"template":     "alpine",
		"runtime_mode": "standard",
	}, nil)

	// Deleting project returns 409 conflict.
	if err := e.db.Org(e.orgA).MarkProjectDeleting(context.Background(), pA.Project.ID); err != nil {
		t.Fatal(err)
	}
	e.engA.must(409, "POST", oA+"/sandboxes", map[string]any{
		"project_id": pA.Project.ID,
		"template":   "alpine",
	}, nil)

	// Agent image-not-found maps to HTTP 422 invalid with diagnostic message (not HTTP 500 internal error).
	e.agent.mu.Lock()
	e.agent.createErr = "manifest unknown: manifest for ghcr.io/acme/nope:v1 not found"
	e.agent.mu.Unlock()
	rImg := e.engA.must(422, "POST", oA+"/sandboxes", map[string]any{"image": "ghcr.io/acme/nope:v1"}, nil)
	if rImg.errCode() != codeInvalid || !strings.Contains(string(rImg.body), "image not found on registry ghcr.io") {
		t.Fatalf("manifest unknown response = %d %s", rImg.status, rImg.body)
	}
	e.agent.mu.Lock()
	e.agent.createErr = ""
	e.agent.sendErr = context.DeadlineExceeded
	e.agent.mu.Unlock()
	rTimeout := e.engA.must(503, "POST", oA+"/sandboxes", map[string]any{"template": "alpine"}, nil)
	if rTimeout.errCode() != codeUnavailable || !strings.Contains(string(rTimeout.body), "timed out") {
		t.Fatalf("timeout response = %d %s", rTimeout.status, rTimeout.body)
	}
}

func TestSandboxExecWSImmediateTermRegRevocationAndLiveness(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA

	var sbx core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "python"}, &sbx)

	// Keep periodic check very long (30s) so ONLY immediate termReg.recheck can close the socket in time!
	e.s.sandboxWSCfg.Store(&sandboxWSConfig{
		check: 30 * time.Second,
		ping:  30 * time.Second,
		idle:  5 * time.Minute,
	})
	dial := func(c *pipeClient, id string) *websocket.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, e.wsBase+"/api/v1"+oA+"/sandboxes/"+id+"/exec/ws", &websocket.DialOptions{
			HTTPClient:   c.hc,
			HTTPHeader:   http.Header{"Origin": {e.baseURL}},
			Subprotocols: []string{sandboxExecSubprotocol, terminalCSRFPrefix + c.csrf()},
		})
		if err != nil {
			t.Fatalf("dial exec/ws: %v", err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}
	readErrCode := func(conn *websocket.Conn) string {
		t.Helper()
		rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, raw, err := conn.Read(rctx)
		if err != nil {
			t.Fatalf("expected error frame before close, got read err=%v", err)
		}
		var f map[string]any
		if err := json.Unmarshal(raw, &f); err != nil || f["type"] != "error" {
			t.Fatalf("unexpected frame: %s", raw)
		}
		code, _ := f["code"].(string)
		return code
	}

	// 1. Immediate revocation on member demotion via PATCH /members (triggers s.termReg.recheck).
	cDemote := dial(e.engA, sbx.ID)
	e.ownerA.must(200, "PATCH", oA+"/members/"+e.engAID, map[string]string{"role": "viewer"}, nil)
	if got := readErrCode(cDemote); got != "revoked" {
		t.Fatalf("demote frame code = %q, want revoked", got)
	}
	// Restore engA role for next sub-checks.
	e.ownerA.must(200, "PATCH", oA+"/members/"+e.engAID, map[string]string{"role": "eng"}, nil)

	// 2. Immediate closure when sandbox is killed (triggers s.termReg.recheck -> liveness fails with not_found).
	cKill := dial(e.engA, sbx.ID)
	e.engA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/kill", nil, nil)
	if got := readErrCode(cKill); got != codeNotFound {
		t.Fatalf("kill frame code = %q, want %q", got, codeNotFound)
	}

	// 3. Periodic liveness check closes exec/ws when sandbox expires in background.
	var sbx2 core.Sandbox
	e.engA.must(201, "POST", oA+"/sandboxes", map[string]any{"template": "python"}, &sbx2)
	e.s.sandboxWSCfg.Store(&sandboxWSConfig{
		check: 25 * time.Millisecond,
		ping:  5 * time.Second,
		idle:  5 * time.Minute,
	})
	cExp := dial(e.engA, sbx2.ID)
	if err := e.db.Org(e.orgA).UpdateSandboxState(context.Background(), sbx2.ID, core.SandboxExpired, sbx2.ContainerID, "expired", e.now); err != nil {
		t.Fatal(err)
	}
	if got := readErrCode(cExp); got != codeNotFound {
		t.Fatalf("expired sandbox frame code = %q, want %q", got, codeNotFound)
	}
}

func TestProjectScopedMachineTokenBlocksAllSandboxRoutesAndCustomTemplates(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	ctx := context.Background()
	oA := "/orgs/" + e.orgA

	var pA struct {
		Project core.Project `json:"project"`
	}
	e.ownerA.must(201, "POST", oA+"/projects", map[string]any{"name": "ProjA"}, &pA)

	// Seed a custom template so we can also verify listSandboxTemplates hides it for project-scoped callers.
	var tpl core.CustomSandboxTemplate
	e.ownerA.must(201, "POST", oA+"/sandboxes/templates", map[string]any{
		"name":  "org-secret-preset",
		"image": "alpine:3.21",
	}, &tpl)

	// Insert a project-scoped machine token directly with sandboxes:read + sandboxes:write scopes
	// so requireScope passes and requireProjectScope is tested on EVERY registered org sandbox route!
	secret, hash, last4 := machinetokens.NewMachineSecret()
	if err := e.db.Org(e.orgA).CreateMachineToken(ctx, &store.MachineToken{
		ProjectID: pA.Project.ID,
		Name:      "proj-scoped-sbx-test",
		Role:      core.RoleEng,
		Scopes:    []string{oauth.ScopeSandboxesRead, oauth.ScopeSandboxesWrite},
		Hash:      hash,
		Last4:     last4,
		ExpiresAt: e.now.Add(24 * time.Hour),
		CreatedBy: e.ownerAID,
		CreatedAt: e.now,
	}, 50); err != nil {
		t.Fatal(err)
	}

	// Walk EVERY org sandbox route registered on s.mux (catching all 23 routes including templates, stats, terminal).
	repl := strings.NewReplacer(
		"{org}", e.orgA,
		"{sandbox}", "sbx_1",
		"{template}", tpl.ID,
		"{snapshot}", "sbs_1",
		"{port}", "3000",
	)
	checked := map[string]bool{}
	err := chi.Walk(e.s.mux, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		rel := strings.TrimPrefix(route, apiPrefix)
		if rel != "/orgs/{org}/sandboxes" && !strings.HasPrefix(rel, "/orgs/{org}/sandboxes/") {
			return nil
		}
		checked[method+" "+rel] = true
		req := httptest.NewRequest(method, apiPrefix+repl.Replace(rel), strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.s.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("project-scoped token on %s %s: status=%d, want 403 (body=%s)", method, rel, rec.Code, rec.Body.String())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Explicitly verify the 7 previously-unlisted routes were walked and rejected.
	for _, want := range []string{
		"GET /orgs/{org}/sandboxes/templates",
		"POST /orgs/{org}/sandboxes/templates",
		"GET /orgs/{org}/sandboxes/templates/{template}",
		"PATCH /orgs/{org}/sandboxes/templates/{template}",
		"DELETE /orgs/{org}/sandboxes/templates/{template}",
		"GET /orgs/{org}/sandboxes/{sandbox}/stats",
		"GET /orgs/{org}/sandboxes/{sandbox}/terminal",
	} {
		if !checked[want] {
			t.Errorf("expected route %q to be walked and checked", want)
		}
	}

	// Also verify listSandboxTemplates itself checks isProjectScoped(r) (defense-in-depth).
	req := httptest.NewRequest("GET", apiPrefix+oA+"/sandboxes/templates", nil)
	rctx := auth.WithBearer(req.Context(), &auth.Bearer{ProjectID: pA.Project.ID})
	rctx = auth.WithMembership(rctx, &core.Membership{OrgID: e.orgA, UserID: e.engAID, Role: core.RoleEng, AccessScope: core.ScopeAllProjects})
	req = req.WithContext(rctx)
	rec := httptest.NewRecorder()
	e.s.listSandboxTemplates(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("direct listSandboxTemplates status = %d: %s", rec.Code, rec.Body.String())
	}
	var tplResp struct {
		CustomTemplates []core.CustomSandboxTemplate `json:"custom_templates"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tplResp); err != nil {
		t.Fatal(err)
	}
	if len(tplResp.CustomTemplates) != 0 {
		t.Fatalf("listSandboxTemplates leaked custom_templates to project-scoped bearer: %+v", tplResp.CustomTemplates)
	}
}

func TestSandboxScopedTokensMachineTokensProjectRoutesAndEgressSecrets(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	ctx := context.Background()
	oA := "/orgs/" + e.orgA

	var pA, pB struct {
		Project core.Project `json:"project"`
	}
	e.ownerA.must(201, "POST", oA+"/projects", map[string]any{"name": "ProjA"}, &pA)
	e.ownerA.must(201, "POST", oA+"/projects", map[string]any{"name": "ProjB"}, &pB)

	// 1. Create a project-scoped machine token with sandboxes:read + sandboxes:write via real API!
	var mtResp struct {
		Secret string `json:"secret"`
	}
	e.ownerA.must(201, "POST", oA+"/machine-tokens", map[string]any{
		"name":            "sbx-runner-projA",
		"project_id":      pA.Project.ID,
		"role":            "eng",
		"scopes":          []string{oauth.ScopeSandboxesRead, oauth.ScopeSandboxesWrite},
		"expires_in_days": 30,
	}, &mtResp)
	if !strings.HasPrefix(mtResp.Secret, "bmt_") {
		t.Fatalf("unexpected machine token prefix: %q", mtResp.Secret)
	}

	doBearer := func(token, method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, apiPrefix+path, rdr)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		e.s.mux.ServeHTTP(rec, req)
		return rec
	}

	// Project-scoped machine token can create/list/get sandboxes under /projects/{projectA}/sandboxes
	// with host-side egress_secrets (never echoed in plaintext!).
	rec := doBearer(mtResp.Secret, "POST", oA+"/projects/"+pA.Project.ID+"/sandboxes", map[string]any{
		"template":         "python",
		"external_user_id": "tenant_user_1",
		"egress_secrets": []map[string]any{{
			"name":            "openai",
			"target_base_url": "https://api.openai.com",
			"header_name":     "Authorization",
			"header_prefix":   "Bearer ",
			"value":           "sk-super-secret-value-9999",
			"env_base_url":    "OPENAI_BASE_URL",
			"env_placeholder": "OPENAI_API_KEY",
		}},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("project-scoped create sandbox status = %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk-super-secret-value-9999") {
		t.Fatalf("create sandbox response leaked egress secret plaintext: %s", rec.Body.String())
	}
	var sbxA core.Sandbox
	if err := json.Unmarshal(rec.Body.Bytes(), &sbxA); err != nil {
		t.Fatal(err)
	}
	if sbxA.ProjectID != pA.Project.ID || sbxA.NetworkMode != core.SandboxNetworkAllowlist {
		t.Fatalf("unexpected project sandbox fields: %+v", sbxA)
	}
	if len(sbxA.EgressSecretsMeta) != 1 || sbxA.EgressSecretsMeta[0].Last4 != "9999" {
		t.Fatalf("expected egress_secrets meta with last4=9999, got %+v", sbxA.EgressSecretsMeta)
	}
	if !slices.Contains(sbxA.EgressAllowlist, "api.openai.com") {
		t.Fatalf("expected api.openai.com auto-added to egress_allowlist, got %+v", sbxA.EgressAllowlist)
	}
	// Verify agent received SecretValue + Redact entry over gRPC.
	var foundEgressSecret bool
	e.agent.mu.Lock()
	sentCopy := slices.Clone(e.agent.sent)
	e.agent.mu.Unlock()
	for _, cmd := range sentCopy {
		if cs := cmd.GetCreateSandbox(); cs != nil && cs.GetSandboxId() == sbxA.ID {
			if len(cs.GetEgressSecrets()) == 1 && cs.GetEgressSecrets()[0].GetSecretValue() == "sk-super-secret-value-9999" &&
				slices.Contains(cs.GetRedact(), "sk-super-secret-value-9999") {
				foundEgressSecret = true
			}
		}
	}
	if !foundEgressSecret {
		t.Fatal("agent CreateSandbox did not receive egress secret + redaction entry")
	}

	// Create a second sandbox in project B (as org owner).
	var sbxB core.Sandbox
	e.ownerA.must(201, "POST", oA+"/projects/"+pB.Project.ID+"/sandboxes", map[string]any{"template": "python"}, &sbxB)

	// Project A machine token CANNOT access Project B or Sandbox B (returns 404).
	if r := doBearer(mtResp.Secret, "GET", oA+"/projects/"+pB.Project.ID+"/sandboxes", nil); r.Code != http.StatusNotFound {
		t.Fatalf("project A token accessing project B sandboxes = %d, want 404", r.Code)
	}
	if r := doBearer(mtResp.Secret, "GET", oA+"/projects/"+pA.Project.ID+"/sandboxes/"+sbxB.ID, nil); r.Code != http.StatusNotFound {
		t.Fatalf("project A token accessing sandbox B via project A URL = %d, want 404", r.Code)
	}
	// Project A machine token CAN read its own sandbox.
	if r := doBearer(mtResp.Secret, "GET", oA+"/projects/"+pA.Project.ID+"/sandboxes/"+sbxA.ID, nil); r.Code != http.StatusOK {
		t.Fatalf("project A token reading sandbox A = %d: %s", r.Code, r.Body.String())
	}

	// 2. Mint a single-sandbox scoped token (bst_v1.*) with ONLY exec + files:read.
	rec = doBearer(mtResp.Secret, "POST", oA+"/projects/"+pA.Project.ID+"/sandboxes/"+sbxA.ID+"/tokens", map[string]any{
		"capabilities": []string{"exec", "files:read"},
		"ttl_seconds":  600,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue sandbox token status = %d: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("token issue Cache-Control = %q, want no-store", got)
	}
	var tokRes core.SandboxTokenIssueResult
	if err := json.Unmarshal(rec.Body.Bytes(), &tokRes); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tokRes.Token, "bst_v1.") || tokRes.JTI == "" || tokRes.Epoch != 1 {
		t.Fatalf("unexpected token result: %+v", tokRes)
	}

	// Allowed: GET own sandbox, POST exec, GET files.
	if r := doBearer(tokRes.Token, "GET", oA+"/sandboxes/"+sbxA.ID, nil); r.Code != http.StatusOK {
		t.Fatalf("bst_v1 GET own sandbox = %d: %s", r.Code, r.Body.String())
	}
	if r := doBearer(tokRes.Token, "POST", oA+"/sandboxes/"+sbxA.ID+"/exec", map[string]any{"cmd": "echo hi"}); r.Code != http.StatusOK {
		t.Fatalf("bst_v1 POST exec = %d: %s", r.Code, r.Body.String())
	}
	if r := doBearer(tokRes.Token, "GET", oA+"/sandboxes/"+sbxA.ID+"/files?list=1&path=/home/user", nil); r.Code != http.StatusOK {
		t.Fatalf("bst_v1 GET files = %d: %s", r.Code, r.Body.String())
	}

	// Denied (403): PUT files (missing files:write), DELETE sandbox, POST tokens, access another sandbox, GET org.
	if r := doBearer(tokRes.Token, "PUT", oA+"/sandboxes/"+sbxA.ID+"/files", map[string]any{"path": "/home/user/a.txt", "content": "x"}); r.Code != http.StatusForbidden {
		t.Fatalf("bst_v1 PUT files without files:write = %d, want 403", r.Code)
	}
	if r := doBearer(tokRes.Token, "DELETE", oA+"/sandboxes/"+sbxA.ID, nil); r.Code != http.StatusForbidden {
		t.Fatalf("bst_v1 DELETE sandbox = %d, want 403", r.Code)
	}
	if r := doBearer(tokRes.Token, "POST", oA+"/sandboxes/"+sbxA.ID+"/tokens", map[string]any{}); r.Code != http.StatusForbidden {
		t.Fatalf("bst_v1 mint token = %d, want 403", r.Code)
	}
	if r := doBearer(tokRes.Token, "GET", oA+"/sandboxes/"+sbxB.ID, nil); r.Code != http.StatusNotFound {
		t.Fatalf("bst_v1 accessing other sandbox = %d, want 404", r.Code)
	}
	if r := doBearer(tokRes.Token, "GET", oA+"/", nil); r.Code != http.StatusForbidden {
		t.Fatalf("bst_v1 accessing org endpoint = %d, want 403", r.Code)
	}

	// 3. Single-JTI revocation invalidates tokRes immediately while a fresh token still works.
	var tok2 core.SandboxTokenIssueResult
	e.ownerA.must(201, "POST", oA+"/sandboxes/"+sbxA.ID+"/tokens", map[string]any{"capabilities": []string{"exec"}}, &tok2)
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+sbxA.ID+"/tokens/revoke", map[string]any{"jti": tokRes.JTI, "all": false}, nil)
	if r := doBearer(tokRes.Token, "GET", oA+"/sandboxes/"+sbxA.ID, nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("revoked JTI token status = %d, want 401", r.Code)
	}
	if r := doBearer(tok2.Token, "GET", oA+"/sandboxes/"+sbxA.ID, nil); r.Code != http.StatusOK {
		t.Fatalf("unrevoked sibling token status = %d, want 200", r.Code)
	}

	// 4. Epoch-bump revocation (all: true) invalidates tok2 and persists epoch=2 in DB.
	var revAll struct {
		Epoch int `json:"epoch"`
	}
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+sbxA.ID+"/tokens/revoke", map[string]any{"all": true}, &revAll)
	if revAll.Epoch != 2 {
		t.Fatalf("revoke all epoch = %d, want 2", revAll.Epoch)
	}
	if r := doBearer(tok2.Token, "GET", oA+"/sandboxes/"+sbxA.ID, nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("epoch-revoked token status = %d, want 401", r.Code)
	}
	// Verify DB-level epoch bumped too.
	dbSbx, err := e.db.Org(e.orgA).Sandbox(ctx, sbxA.ID)
	if err != nil || dbSbx.TokenEpoch != 2 {
		t.Fatalf("DB sandbox token_epoch = %d (err=%v), want 2", dbSbx.TokenEpoch, err)
	}
}

func TestSandboxPersistenceReadOnlyStopStartPauseResumeAndFork(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA := "/orgs/" + e.orgA

	// 1. Persistent volume sandbox with disk_mb > memory_mb (breaks tmpfs 75% cap & 24h hard deadline).
	var volSbx core.Sandbox
	e.ownerA.must(201, "POST", oA+"/sandboxes", map[string]any{
		"template":       "python",
		"memory_mb":      256,
		"disk_mb":        2048,
		"storage_mode":   "volume",
		"lifecycle_mode": "persistent",
		"idle_action":    "stop",
		"env":            map[string]string{"MY_SECRET": "keep-across-restart"},
	}, &volSbx)
	if volSbx.StorageMode != core.SandboxStorageVolume || volSbx.LifecycleMode != core.SandboxLifecyclePersistent || volSbx.IdleAction != core.SandboxIdleStop {
		t.Fatalf("unexpected volume sandbox fields: %+v", volSbx)
	}
	if !volSbx.HardExpiresAt.IsZero() {
		t.Fatalf("persistent sandbox must have zero hard_expires_at, got %v", volSbx.HardExpiresAt)
	}
	if !strings.HasPrefix(volSbx.VolumeName, "berth-sbx-") {
		t.Fatalf("expected named volume berth-sbx-*, got %q", volSbx.VolumeName)
	}

	// 2. Pause without checkpoint capability returns 503 unless fallback="stop" is requested.
	e.ownerA.must(503, "POST", oA+"/sandboxes/"+volSbx.ID+"/pause", map[string]any{}, nil)
	var stoppedFallback core.Sandbox
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+volSbx.ID+"/pause", map[string]any{"fallback": "stop"}, &stoppedFallback)
	if stoppedFallback.Status != core.SandboxStopped {
		t.Fatalf("pause fallback=stop status = %s, want stopped", stoppedFallback.Status)
	}

	// 3. Start restores the stopped volume sandbox with its preserved encrypted secrets!
	var started core.Sandbox
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+volSbx.ID+"/start", map[string]any{}, &started)
	if started.Status != core.SandboxRunning || !strings.HasPrefix(started.ContainerID, "ctr_restarted_") {
		t.Fatalf("unexpected started sandbox: %+v", started)
	}
	e.agent.mu.Lock()
	var sawRestoredEnv bool
	for _, cmd := range e.agent.sent {
		if st := cmd.GetStartSandbox(); st != nil && st.GetSpec().GetSandboxId() == volSbx.ID {
			if st.GetSpec().GetEnv()["MY_SECRET"] == "keep-across-restart" && st.GetSpec().GetVolumeName() == volSbx.VolumeName {
				sawRestoredEnv = true
			}
		}
	}
	e.agent.mu.Unlock()
	if !sawRestoredEnv {
		t.Fatal("StartSandbox did not restore persisted env secret and volume_name")
	}

	// 4. Enable gVisor memory checkpointing on the node: Pause -> Resume ("memory").
	e.agent.mu.Lock()
	e.agent.checkpointOK = true
	e.agent.mu.Unlock()

	var paused core.Sandbox
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+volSbx.ID+"/pause", map[string]any{}, &paused)
	if paused.Status != core.SandboxPaused || paused.CheckpointState != core.SandboxCheckpointLocal || paused.CheckpointID == "" {
		t.Fatalf("unexpected paused sandbox: %+v", paused)
	}
	var resumed sandboxes.ResumeResult
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+volSbx.ID+"/resume", map[string]any{}, &resumed)
	if resumed.RestoredMode != "memory" || resumed.Sandbox == nil || resumed.Sandbox.Status != core.SandboxRunning {
		t.Fatalf("unexpected resume result: %+v", resumed)
	}
	if resumed.Sandbox.CheckpointState != core.SandboxCheckpointNone || resumed.Sandbox.CheckpointSizeBytes != 0 || resumed.Sandbox.CheckpointID != "" {
		t.Fatalf("expected consumed local checkpoint metadata to be cleared after resume: %+v", resumed.Sandbox)
	}

	// 5. Fork rejects read-only + tmpfs (requires volume staging), and clones into a read-only
	// volume sandbox on the same node.
	e.ownerA.must(422, "POST", oA+"/sandboxes/"+volSbx.ID+"/fork", map[string]any{
		"name":           "forked-invalid-ro-tmpfs",
		"workspace_mode": "read-only",
		"storage_mode":   "tmpfs",
		"disk_mb":        128,
	}, nil)
	var forked core.Sandbox
	e.ownerA.must(201, "POST", oA+"/sandboxes/"+volSbx.ID+"/fork", map[string]any{
		"name":           "forked-review",
		"workspace_mode": "read-only",
		"storage_mode":   "volume",
		"disk_mb":        256,
	}, &forked)
	if forked.Status != core.SandboxRunning || forked.NodeID != volSbx.NodeID || forked.WorkspaceMode != core.SandboxWorkspaceReadOnly {
		t.Fatalf("unexpected forked sandbox: %+v", forked)
	}

	// 6. Read-only workspace rejects writes/deletes to /home/user/* while allowing /tmp/*.
	e.ownerA.must(409, "PUT", oA+"/sandboxes/"+forked.ID+"/files", map[string]any{"path": "/home/user/mutate.txt", "content": "nope"}, nil)
	e.ownerA.must(200, "PUT", oA+"/sandboxes/"+forked.ID+"/files", map[string]any{"path": "/tmp/scratch.txt", "content": "ok"}, nil)

	// 7. Stop on ephemeral tmpfs sandbox returns 409.
	var tmpfsFork core.Sandbox
	e.ownerA.must(201, "POST", oA+"/sandboxes/"+volSbx.ID+"/fork", map[string]any{
		"name":           "forked-tmpfs-ephemeral",
		"workspace_mode": "workspace-write",
		"storage_mode":   "tmpfs",
		"lifecycle_mode": "ephemeral",
		"disk_mb":        128,
	}, &tmpfsFork)
	e.ownerA.must(409, "POST", oA+"/sandboxes/"+tmpfsFork.ID+"/stop", map[string]any{}, nil)
}

func TestSandboxProcessesCodeInterpreterAndUsageLedger(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	ctx := context.Background()
	oA := "/orgs/" + e.orgA

	var sbx core.Sandbox
	e.ownerA.must(201, "POST", oA+"/sandboxes", map[string]any{
		"template":         "code-interpreter",
		"external_user_id": "cust_42",
	}, &sbx)

	// 1. Background processes lifecycle through Panel API.
	var proc core.SandboxProcess
	e.ownerA.must(201, "POST", oA+"/sandboxes/"+sbx.ID+"/processes", map[string]any{"cmd": "python3 -m http.server 8000", "tag": "web"}, &proc)
	if proc.ID != "proc_test1" || proc.Tag != "web" {
		t.Fatalf("unexpected process: %+v", proc)
	}
	var procList struct {
		Items []core.SandboxProcess `json:"items"`
	}
	e.ownerA.must(200, "GET", oA+"/sandboxes/"+sbx.ID+"/processes", nil, &procList)
	if len(procList.Items) != 1 {
		t.Fatalf("expected 1 process, got %d", len(procList.Items))
	}
	var procLogs struct {
		Logs string `json:"logs"`
	}
	e.ownerA.must(200, "GET", oA+"/sandboxes/"+sbx.ID+"/processes/"+proc.ID+"/logs?tail=1024", nil, &procLogs)
	if !strings.Contains(procLogs.Logs, "server ready") {
		t.Fatalf("unexpected logs: %q", procLogs.Logs)
	}
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/processes/"+proc.ID+"/input", map[string]any{"data": "ping\n"}, nil)
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/processes/"+proc.ID+"/signal", map[string]any{"signal": "TERM"}, nil)
	e.ownerA.must(204, "DELETE", oA+"/sandboxes/"+sbx.ID+"/processes/"+proc.ID, nil, nil)

	// 2. Code interpreter contexts & execution.
	var codeCtx core.SandboxCodeContext
	e.ownerA.must(201, "POST", oA+"/sandboxes/"+sbx.ID+"/code/contexts", map[string]any{"language": "python"}, &codeCtx)
	if codeCtx.ID != "ctx_py1" {
		t.Fatalf("unexpected code context: %+v", codeCtx)
	}
	var runRes core.SandboxCodeRunResult
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/code/run", map[string]any{"context_id": codeCtx.ID, "code": "6 * 7"}, &runRes)
	if runRes.Stdout != "hello from kernel\n" || len(runRes.Results) != 1 || runRes.Results[0].Text != "42" {
		t.Fatalf("unexpected code run result: %+v", runRes)
	}
	e.ownerA.must(200, "POST", oA+"/sandboxes/"+sbx.ID+"/code/contexts/"+codeCtx.ID+"/restart", map[string]any{}, &codeCtx)
	e.ownerA.must(204, "DELETE", oA+"/sandboxes/"+sbx.ID+"/code/contexts/"+codeCtx.ID, nil, nil)

	// 3. Stream file upload/download fallback via Panel.
	rPut := e.ownerA.do("PUT", oA+"/sandboxes/"+sbx.ID+"/files/stream?path=/home/user/bin.dat", "raw-bytes-123")
	if rPut.status != http.StatusOK {
		t.Fatalf("PUT files/stream = %d: %s", rPut.status, string(rPut.body))
	}
	rGet := e.ownerA.do("GET", oA+"/sandboxes/"+sbx.ID+"/files/stream?path=/home/user/bin.dat", nil)
	if rGet.status != http.StatusOK || string(rGet.body) != "raw-bytes-123" {
		t.Fatalf("GET files/stream = %d body=%q", rGet.status, string(rGet.body))
	}

	// 4. Usage ledger: record slice, delete & prune sandbox, verify ledger survives query & CSV/NDJSON export!
	if _, err := e.db.Org(e.orgA).InsertSandboxUsageSlice(ctx, &core.SandboxUsageSlice{
		OrgID:             e.orgA,
		SandboxID:         sbx.ID,
		ExternalUserID:    "cust_42",
		Template:          "code-interpreter",
		NodeID:            sbx.NodeID,
		State:             core.SandboxRunning,
		StorageMode:       core.SandboxStorageTmpfs,
		CPUMilli:          2000,
		MemoryMB:          2048,
		DiskMB:            1024,
		WindowStart:       time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second),
		DurationSeconds:   60,
		VCPUSeconds:       120,
		MemoryGiBSeconds:  120,
		StorageGiBSeconds: 0,
		ExecCount:         3,
	}); err != nil {
		t.Fatalf("insert usage slice: %v", err)
	}
	e.ownerA.must(204, "DELETE", oA+"/sandboxes/"+sbx.ID, nil, nil)
	if _, err := e.db.System().PruneOldSandboxes(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("prune sandboxes: %v", err)
	}

	var usageResp struct {
		Granularity string                    `json:"granularity"`
		GroupBy     string                    `json:"group_by"`
		Items       []core.SandboxUsageBucket `json:"items"`
	}
	e.ownerA.must(200, "GET", oA+"/sandboxes/usage?granularity=day&group_by=external_user&external_user_id=cust_42", nil, &usageResp)
	if len(usageResp.Items) != 1 || usageResp.Items[0].ExternalUserID != "cust_42" || usageResp.Items[0].VCPUSeconds < 119.9 || usageResp.Items[0].ExecCount != 3 {
		t.Fatalf("unexpected usage query response after sandbox prune: %+v", usageResp)
	}

	rCSV := e.ownerA.do("GET", oA+"/sandboxes/usage/export?format=csv&external_user_id=cust_42", nil)
	if rCSV.status != http.StatusOK || !strings.Contains(rCSV.header.Get("Content-Type"), "text/csv") || !strings.Contains(string(rCSV.body), "cust_42") {
		t.Fatalf("usage CSV export unexpected: code=%d ct=%q body=%q", rCSV.status, rCSV.header.Get("Content-Type"), string(rCSV.body))
	}

	rND := e.ownerA.do("GET", oA+"/sandboxes/usage/export?format=ndjson", nil)
	if rND.status != http.StatusOK || !strings.Contains(rND.header.Get("Content-Type"), "ndjson") || !strings.Contains(string(rND.body), `"external_user_id":"cust_42"`) {
		t.Fatalf("usage NDJSON export unexpected: code=%d ct=%q body=%q", rND.status, rND.header.Get("Content-Type"), string(rND.body))
	}
}

func TestSandboxStartupAndImageChangeHTTP(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	oA, oB := "/orgs/"+e.orgA, "/orgs/"+e.orgB
	var pA, pB struct {
		Project core.Project `json:"project"`
	}
	e.ownerA.must(201, "POST", oA+"/projects", map[string]any{"name": "ProjA"}, &pA)
	e.ownerA.must(201, "POST", oA+"/projects", map[string]any{"name": "ProjB"}, &pB)
	token := func(project string, scopes ...string) string {
		var out struct {
			Secret string `json:"secret"`
		}
		e.ownerA.must(201, "POST", oA+"/machine-tokens", map[string]any{
			"name": "bosun-" + project + scopes[len(scopes)-1], "project_id": project, "role": "eng", "scopes": scopes, "expires_in_days": 30,
		}, &out)
		return out.Secret
	}
	call := func(tok, method, path string, body any, want int, out any) string {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(method, apiPrefix+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.s.mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Body.String()
	}
	tokA := token(pA.Project.ID, oauth.ScopeSandboxesRead, oauth.ScopeSandboxesWrite)
	tokB := token(pB.Project.ID, oauth.ScopeSandboxesRead, oauth.ScopeSandboxesWrite)
	readA := token(pA.Project.ID, oauth.ScopeSandboxesRead)
	sbxs := oA + "/projects/" + pA.Project.ID + "/sandboxes"

	call(tokA, "POST", sbxs, map[string]any{"template": "debian", "startup": map[string]any{"argv": "sh -c bosun"}}, 422, nil)
	call(tokA, "POST", sbxs, map[string]any{"template": "debian", "startup": map[string]any{"argv": []string{}}}, 422, nil)
	const secret = "startup-plaintext-4321"
	var sbx core.Sandbox
	body := call(tokA, "POST", sbxs, map[string]any{
		"template": "debian", "storage_mode": "volume", "lifecycle_mode": "persistent", "idle_action": "stop",
		"startup": map[string]any{"argv": []string{"/bin/app"}, "env": map[string]string{"APP_TOKEN": secret}, "restart": "always"},
	}, 201, &sbx)
	path := sbxs + "/" + sbx.ID
	var got core.Sandbox
	body += call(tokA, "GET", path, nil, 200, &got)
	body += call(tokA, "GET", sbxs, nil, 200, nil)
	if strings.Contains(body, secret) {
		t.Fatal("startup env value returned by the API")
	}
	if got.Startup == nil || got.Startup.Status == nil || got.Startup.Env[0].Last4 != "4321" {
		t.Fatalf("startup in sandbox detail = %+v", got.Startup)
	}

	change := map[string]any{"image": "debian:trixie-slim"}
	call(tokA, "PATCH", path, change, 409, nil)
	call(tokA, "POST", path+"/stop", map[string]any{}, 200, nil)
	call(readA, "PATCH", path, change, 403, nil)
	call(tokB, "PATCH", path, change, 404, nil)
	call(tokB, "PATCH", oA+"/projects/"+pB.Project.ID+"/sandboxes/"+sbx.ID, change, 404, nil)
	e.ownerB.must(404, "PATCH", oB+"/sandboxes/"+sbx.ID, change, nil)
	e.ownerB.must(404, "PATCH", oA+"/sandboxes/"+sbx.ID, change, nil)
	e.viewA.must(403, "PATCH", oA+"/sandboxes/"+sbx.ID, change, nil)
	call(tokA, "PATCH", path, map[string]any{"template_id": "sbt_x"}, 404, nil)
	call(tokA, "PATCH", path, change, 200, &got)
	if got.Image != "debian:trixie-slim" || got.ID != sbx.ID || got.VolumeName != sbx.VolumeName || got.Status != core.SandboxStopped {
		t.Fatalf("after change: %+v", got)
	}

	// Only owners choose pull credentials, or move one to another image.
	var cred core.RegistryCredential
	e.ownerA.must(201, "POST", oA+"/registry-credentials", map[string]any{
		"name": "ghcr", "server": "ghcr.io", "username": "bot", "password": "ghp_owner_secret_password_1234",
	}, &cred)
	private := map[string]any{"image": "ghcr.io/acme/box:1", "registry_credential_id": cred.ID}
	e.engA.must(403, "PATCH", oA+"/sandboxes/"+sbx.ID, private, nil)
	e.ownerA.must(422, "PATCH", oA+"/sandboxes/"+sbx.ID, map[string]any{"image": "quay.io/acme/box:1", "registry_credential_id": cred.ID}, nil)
	e.ownerA.must(200, "PATCH", oA+"/sandboxes/"+sbx.ID, private, &got)
	if got.RegistryCredentialID != cred.ID {
		t.Fatalf("credential = %q", got.RegistryCredentialID)
	}
	e.engA.must(403, "PATCH", oA+"/sandboxes/"+sbx.ID, map[string]any{"image": "ghcr.io/acme/other:1"}, nil)
	e.ownerA.must(200, "PATCH", oA+"/sandboxes/"+sbx.ID, map[string]any{"image": "ghcr.io/acme/box:2"}, &got)
	if got.RegistryCredentialID != cred.ID {
		t.Fatal("credential lost on a new tag of the same registry")
	}
	got = core.Sandbox{}
	e.ownerA.must(200, "PATCH", oA+"/sandboxes/"+sbx.ID, change, &got)
	if got.RegistryCredentialID != "" {
		t.Fatal("credential kept for another registry")
	}
	var logs struct {
		Items []core.AuditEntry `json:"items"`
	}
	raw := e.ownerA.must(200, "GET", oA+"/audit", nil, &logs)
	if !strings.Contains(string(raw.body), "sandbox.update") || strings.Contains(string(raw.body), secret) {
		t.Fatalf("audit: %s", raw.body)
	}
}

// fakeDemo is demo mode switched on with its own shared organization.
type fakeDemo struct {
	DemoManager
	orgID string
}

func (fakeDemo) Enabled() bool              { return true }
func (fakeDemo) TTL() time.Duration         { return time.Hour }
func (f fakeDemo) DemoOrgID() string        { return f.orgID }
func (fakeDemo) IsDemoUser(string) bool     { return false }
func (f fakeDemo) IsDemoOrg(id string) bool { return id == f.orgID }

// A machine token of an organization without the exemption is told its request is too large; with
// the exemption it gets exactly what it asked for, and every other check still applies.
func TestDemoSandboxExemptionHTTP(t *testing.T) {
	e := newSandboxTestEnv(t, true)
	e.s.d.Demo = fakeDemo{orgID: e.orgA}
	oB := "/orgs/" + e.orgB
	exemption := func(org string) string { return "/platform/orgs/" + org + "/demo-sandbox-exemption" }

	var proj, other struct {
		Project core.Project `json:"project"`
	}
	e.ownerB.must(201, "POST", oB+"/projects", map[string]any{"name": "Machines"}, &proj)
	e.ownerB.must(201, "POST", oB+"/projects", map[string]any{"name": "Other"}, &other)
	var tok struct {
		Secret string `json:"secret"`
	}
	e.ownerB.must(201, "POST", oB+"/machine-tokens", map[string]any{
		"name": "bosun", "project_id": proj.Project.ID, "role": "eng", "expires_in_days": 30,
		"scopes": []string{oauth.ScopeSandboxesRead, oauth.ScopeSandboxesWrite},
	}, &tok)
	call := func(method, path string, body any, want int) []byte {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(method, apiPrefix+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok.Secret)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.s.mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, rec.Code, want, rec.Body)
		}
		return rec.Body.Bytes()
	}
	sbxs := oB + "/projects/" + proj.Project.ID + "/sandboxes"
	want := map[string]any{
		"template": "debian", "cpu_milli": 1000, "memory_mb": 2048, "disk_mb": 10240,
		"storage_mode": "volume", "lifecycle_mode": "persistent", "idle_action": "stop", "idle_timeout_seconds": 3600,
	}
	if b := call("POST", sbxs, want, 422); !bytes.Contains(b, []byte(`"demo_limit"`)) {
		t.Fatalf("refusal = %s, want code demo_limit", b)
	}

	// Only a platform admin changes it: not the organization's owner, not its token.
	on := map[string]any{"exempt": true}
	e.ownerB.must(403, "PUT", exemption(e.orgB), on, nil)
	e.ownerB.must(403, "GET", exemption(e.orgB), nil, nil)
	call("PUT", exemption(e.orgB), on, 403)
	e.ownerB.must(200, "PATCH", oB, map[string]any{"name": "Org B"}, nil)
	e.ownerA.must(422, "PUT", exemption(e.orgB), map[string]any{}, nil)
	e.ownerA.must(404, "PUT", exemption("org_missing"), on, nil)
	e.ownerA.must(422, "PUT", exemption(e.orgA), on, nil) // the shared demo organization
	e.ownerA.must(200, "PUT", exemption(e.orgB), on, nil)
	e.ownerA.must(200, "PUT", exemption(e.orgB), on, nil) // no second audit entry

	var sbx core.Sandbox
	if err := json.Unmarshal(call("POST", sbxs, want, 201), &sbx); err != nil {
		t.Fatal(err)
	}
	var got core.Sandbox
	if err := json.Unmarshal(call("GET", sbxs+"/"+sbx.ID, nil, 200), &got); err != nil {
		t.Fatal(err)
	}
	if got.CPUMilli != 1000 || got.MemoryMB != 2048 || got.DiskMB != 10240 || got.StorageMode != core.SandboxStorageVolume ||
		got.LifecycleMode != core.SandboxLifecyclePersistent || got.IdleAction != core.SandboxIdleStop || got.IdleTimeoutSeconds != 3600 {
		t.Fatalf("exempt sandbox = %+v, want what was requested", got)
	}
	call("PATCH", sbxs+"/"+sbx.ID+"/timeout", map[string]any{"idle_timeout_seconds": 3600}, 200)

	// Project scope, token scopes and quotas are untouched.
	call("POST", oB+"/projects/"+other.Project.ID+"/sandboxes", want, 404)
	call("GET", oB+"/members", nil, 403)
	one := 1
	if err := e.db.Org(e.orgB).UpdateOrg(context.Background(), store.OrgUpdate{MaxSandboxes: &one}); err != nil {
		t.Fatal(err)
	}
	if b := call("POST", sbxs, want, 429); !bytes.Contains(b, []byte(`"quota_exceeded"`)) {
		t.Fatalf("quota refusal = %s", b)
	}

	var log struct {
		Items []core.AuditEntry `json:"items"`
	}
	e.ownerB.must(200, "GET", oB+"/audit?limit=100", nil, &log)
	n := 0
	for _, a := range log.Items {
		if a.Action == "org.demo_sandbox_exemption.update" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d audit entries for the exemption, want 1", n)
	}

	e.ownerA.must(200, "PUT", exemption(e.orgB), map[string]any{"exempt": false}, nil)
	if b := call("POST", sbxs, want, 422); !bytes.Contains(b, []byte(`"demo_limit"`)) {
		t.Fatalf("refusal after the exemption ended = %s", b)
	}
	// What it made while exempt can be stopped and deleted, not started again.
	call("POST", sbxs+"/"+sbx.ID+"/stop", nil, 200)
	if b := call("POST", sbxs+"/"+sbx.ID+"/start", nil, 422); !bytes.Contains(b, []byte(`"demo_limit"`)) {
		t.Fatalf("start after the exemption ended = %s", b)
	}
	call("DELETE", sbxs+"/"+sbx.ID, nil, 204)
}
