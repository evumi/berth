package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeShell is the panel's terminal relay: it checks the handshake, announces ready, echoes
// binary input back upper-cased, records resizes and ends with the exit code it is told.
type fakeShell struct {
	exit     int
	fail     string // an in-socket error frame instead of a shell
	mu       sync.Mutex
	resizes  []string
	handshak http.Header
	query    string
}

func (f *fakeShell) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/terminal") {
			io.WriteString(w, `{}`)
			return
		}
		f.mu.Lock()
		f.handshak, f.query = r.Header.Clone(), r.URL.RawQuery
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer access-secret" {
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("Origin") == "" {
			w.WriteHeader(403)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		ctx := context.Background()
		write := func(v any) {
			b, _ := json.Marshal(v)
			_ = c.Write(ctx, websocket.MessageText, b)
		}
		if f.fail != "" {
			write(map[string]string{"type": "error", "code": f.fail, "message": "nope \x1b[2J"})
			_ = c.Close(websocket.StatusPolicyViolation, f.fail)
			return
		}
		write(map[string]string{"type": "ready", "shell": "/bin/sh"})
		for {
			typ, b, err := c.Read(ctx)
			if err != nil {
				return
			}
			switch typ {
			case websocket.MessageBinary:
				if bytes.Contains(b, []byte{4}) { // Ctrl-D ends the shell
					write(map[string]any{"type": "exit", "code": f.exit})
					_ = c.Close(websocket.StatusNormalClosure, "")
					return
				}
				_ = c.Write(ctx, websocket.MessageBinary, bytes.ToUpper(b))
			case websocket.MessageText:
				f.mu.Lock()
				f.resizes = append(f.resizes, string(b))
				f.mu.Unlock()
			}
		}
	}
}

// pipeTerminal is a non-TTY termIO whose input the test feeds and whose output it polls.
func pipeTerminal(cols, rows int) (*termIO, *io.PipeWriter, *syncBuffer, chan struct{}) {
	pr, pw := io.Pipe()
	out := &syncBuffer{}
	resize := make(chan struct{}, 1)
	return &termIO{in: pr, out: out, cols: cols, rows: rows, resize: resize, raw: func() (func(), error) { return func() {}, nil }}, pw, out, resize
}

// syncBuffer is a bytes.Buffer the session writes and the test polls.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestTerminalSession(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	shell := &fakeShell{exit: 3}
	server := testPanel(t, shell.handler(t))
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	tio, in, out, resize := pipeTerminal(132, 43)
	errOut := &syncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- terminal(context.Background(), s, server.URL, transport(), "/orgs/org_1/instances/ins_1/terminal", "bash", tio, errOut)
	}()
	// Wait for ready, type, resize, then Ctrl-D.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(errOut.String(), "Connected") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := in.Write([]byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	for !strings.Contains(out.String(), "LS\r") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	tio.setSize(100, 30)
	resize <- struct{}{}
	for {
		shell.mu.Lock()
		n := len(shell.resizes)
		shell.mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := in.Write([]byte{4}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var exit *ErrTerminalExit
		if !errors.As(err, &exit) || exit.Code != 3 {
			t.Fatalf("exit = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
	if !strings.Contains(out.String(), "LS\r") {
		t.Fatalf("output %q", out.String())
	}
	shell.mu.Lock()
	defer shell.mu.Unlock()
	if len(shell.resizes) != 1 || shell.resizes[0] != `{"cols":100,"rows":30,"type":"resize"}` {
		t.Fatalf("resizes %v", shell.resizes)
	}
	if !strings.Contains(shell.query, "cols=132") || !strings.Contains(shell.query, "rows=43") || !strings.Contains(shell.query, "shell=bash") {
		t.Fatalf("query %s", shell.query)
	}
	if shell.handshak.Get("Origin") != server.URL || shell.handshak.Get("User-Agent") != "berth-cli" {
		t.Fatalf("handshake headers %v", shell.handshak)
	}
}

func TestTerminalErrors(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	t.Run("in-socket error is shown without escapes", func(t *testing.T) {
		shell := &fakeShell{fail: "session_limit"}
		server := testPanel(t, shell.handler(t))
		s := store{dir: t.TempDir()}
		seed(t, s, server.URL, false)
		tio, _, _, _ := pipeTerminal(80, 24)
		err := terminal(context.Background(), s, server.URL, transport(), "/orgs/org_1/instances/ins_1/terminal", "", tio, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "session_limit") || strings.ContainsRune(err.Error(), '\x1b') {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing scope names the step-up login", func(t *testing.T) {
		server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"code":"forbidden","message":"missing scope","required_scope":"terminal"}}`)
		})
		s := store{dir: t.TempDir()}
		seed(t, s, server.URL, false)
		tio, _, _, _ := pipeTerminal(80, 24)
		err := terminal(context.Background(), s, server.URL, transport(), "/orgs/org_1/instances/ins_1/terminal", "", tio, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "--scopes terminal") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("bad shell flag", func(t *testing.T) {
		s := store{dir: t.TempDir()}
		err := terminal(context.Background(), s, "https://p.example", transport(), "/orgs/org_1/instances/ins_1/terminal", "zsh", &termIO{}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "--shell") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("command wiring", func(t *testing.T) {
		shell := &fakeShell{exit: 0}
		server := testPanel(t, shell.handler(t))
		s := store{dir: t.TempDir()}
		seed(t, s, server.URL, false)
		// Run uses the process stdin, which is not a TTY under go test; it gets EOF at once,
		// which is sent as Ctrl-D, so the fake shell exits.
		err := Run(context.Background(), []string{"ssh", "--org", "org_1", "--instance", "ins_1", "--panel", server.URL, "--config-dir", s.dir}, io.Discard, io.Discard, "test")
		var exit *ErrTerminalExit
		if err != nil && !errors.As(err, &exit) {
			t.Fatalf("err = %v", err)
		}
		shell.mu.Lock()
		defer shell.mu.Unlock()
		if !strings.Contains(shell.query, "cols=80") {
			t.Fatalf("query %s", shell.query)
		}
	})
}

// A piped stdin is forwarded, and its EOF waits for the shell's real exit status instead of
// hanging the shell up.
func TestTerminalPipedStdin(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	shell := &fakeShell{exit: 7}
	server := testPanel(t, shell.handler(t))
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	out := &syncBuffer{}
	tio := &termIO{in: strings.NewReader("echo hi\n"), out: out, cols: 80, rows: 24, raw: func() (func(), error) { return func() {}, nil }}
	err := terminal(context.Background(), s, server.URL, transport(), "/orgs/org_1/instances/ins_1/terminal", "sh", tio, io.Discard)
	var exit *ErrTerminalExit
	if !errors.As(err, &exit) || exit.Code != 7 {
		t.Fatalf("exit = %v", err)
	}
	if !strings.Contains(out.String(), "ECHO HI") {
		t.Fatalf("output %q", out.String())
	}
}

// ssh --service without --instance opens the newest healthy instance on an online node.
func TestTerminalPicksInstanceFromService(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	instances := `{"items":[
		{"id":"ins_new_starting","state":"starting","node_online":true},
		{"id":"ins_offline","state":"healthy","node_online":false},
		{"id":"ins_good","state":"healthy","node_online":true},
		{"id":"ins_older","state":"healthy","node_online":true}]}`
	var listed, terminalPath string
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/instances"):
			listed = r.URL.RequestURI()
			io.WriteString(w, instances)
		case strings.HasSuffix(r.URL.Path, "/terminal"):
			terminalPath = r.URL.Path
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"code":"forbidden","message":"missing scope","required_scope":"terminal"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	err := Run(context.Background(), []string{"ssh", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--panel", server.URL, "--config-dir", s.dir}, io.Discard, io.Discard, "test")
	if err == nil || !strings.Contains(err.Error(), "--scopes terminal") {
		t.Fatalf("err = %v", err)
	}
	if listed != "/api/v1/orgs/org_1/services/svc_1/instances?environment=env_1" || terminalPath != "/api/v1/orgs/org_1/instances/ins_good/terminal" {
		t.Fatalf("listed %q, terminal %q", listed, terminalPath)
	}

	// No healthy instance on an online node: the newest on an online node; none at all: an error.
	instances = `{"items":[{"id":"ins_offline","state":"healthy","node_online":false},{"id":"ins_starting","state":"starting","node_online":true}]}`
	id, err := pickInstance(context.Background(), s, server.URL, transport(), "org_1", "svc_1", "")
	if err != nil || id != "ins_starting" {
		t.Fatalf("picked %q, %v", id, err)
	}
	instances = `{"items":[{"id":"ins_offline","state":"healthy","node_online":false}]}`
	if _, err := pickInstance(context.Background(), s, server.URL, transport(), "org_1", "svc_1", ""); err == nil {
		t.Fatal("picked an instance on an offline node")
	}
	// Neither --instance nor --service is an error before any request.
	if err := Run(context.Background(), []string{"ssh", "--org", "org_1", "--panel", server.URL, "--config-dir", s.dir}, io.Discard, io.Discard, "test"); err == nil || !strings.Contains(err.Error(), "--instance") {
		t.Fatalf("err = %v", err)
	}
}
