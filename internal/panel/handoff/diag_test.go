package handoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logBuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func closedLoopback(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// Field report: three ~5s 502s through the handoff helper could not be told apart because the
// error was dropped. Each real failure stage is now logged under its own class, once, with the
// target name and nothing from the request beyond its method; the request is still sent once.
func TestUpstreamFailureIsClassifiedAndRedacted(t *testing.T) {
	var closedSends atomic.Int32
	closer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		closedSends.Add(1)
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	}))
	defer closer.Close()
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer plain.Close()
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer untrusted.Close()

	tests := []struct {
		name   string
		target Target
		class  string // "a|b": the OS decides (an unread request body turns a close into a reset)
	}{
		{"refused", Target{URL: "http://" + closedLoopback(t)}, "dial_refused"},
		{"plaintext behind https", Target{URL: "https://panel.example", DialAddress: plain.Listener.Addr().String(), BridgeToken: "bridge-secret-1"}, "tls_error"},
		{"untrusted certificate", Target{URL: "https://panel.example", DialAddress: untrusted.Listener.Addr().String()}, "tls_error"},
		{"closed mid-request", Target{URL: closer.URL}, "upstream_closed|connection_reset"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &logBuf{}
			p, err := New(Config{InitialTarget: "new", Targets: map[string]Target{"new": tt.target}, Logger: slog.New(slog.NewJSONHandler(logs, nil))})
			if err != nil {
				t.Fatal(err)
			}
			before := closedSends.Load()
			req := httptest.NewRequest("POST", "http://panel/api/v1/hooks/path-secret-2?token=query-secret-3", strings.NewReader("body-secret-4"))
			req.Header.Set("Authorization", "Bearer header-secret-5")
			req.Header.Set("Cookie", "berth_session=cookie-secret-6")
			w := httptest.NewRecorder()
			p.ServeHTTP(w, req)
			if w.Code != http.StatusBadGateway {
				t.Fatalf("status = %d", w.Code)
			}
			if tt.name == "closed mid-request" && closedSends.Load() != before+1 {
				t.Fatalf("sent %d times", closedSends.Load()-before)
			}
			out := logs.String()
			var rec map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rec); err != nil {
				t.Fatalf("want exactly one JSON record, got %q", out)
			}
			class, _ := rec["class"].(string)
			if !slices.Contains(strings.Split(tt.class, "|"), class) || rec["target"] != "new" || rec["method"] != "POST" {
				t.Fatalf("record = %v", rec)
			}
			if _, ok := rec["elapsed_ms"]; !ok {
				t.Fatalf("no elapsed_ms: %v", rec)
			}
			for _, secret := range []string{"secret-1", "secret-2", "secret-3", "secret-4", "secret-5", "secret-6", "/api/v1"} {
				if strings.Contains(out, secret) {
					t.Fatalf("log contains %q: %s", secret, out)
				}
			}
		})
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestClassifyUpstream(t *testing.T) {
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	tests := []struct {
		err  error
		want string
	}{
		{dial(timeoutErr{}), "dial_timeout"}, // the 5s pinned dial budget
		{dial(os.NewSyscallError("connect", syscall.ECONNREFUSED)), "dial_refused"},
		{dial(os.NewSyscallError("connect", syscall.EHOSTUNREACH)), "dial_unreachable"},
		{dial(errors.New("no route")), "dial_error"},
		{errors.New("net/http: TLS handshake timeout"), "tls_handshake_timeout"},
		{&net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, "connection_reset"},
		{fmt.Errorf("readLoopPeekFailLocked: %w", io.EOF), "upstream_closed"},
		{&net.OpError{Op: "readfrom", Net: "tcp", Err: &net.OpError{Op: "write", Net: "tcp", Err: net.ErrClosed}}, "upstream_closed"},
		{errors.Join(context.Canceled, net.ErrClosed), "client_canceled"},
		{errors.New("net/http: timeout awaiting response headers"), "response_header_timeout"},
		{context.DeadlineExceeded, "timeout"},
		{&net.OpError{Op: "read", Err: timeoutErr{}}, "timeout"},
		{context.Canceled, "client_canceled"},
		{errors.New("something else"), "other"},
	}
	for _, tt := range tests {
		if got := classifyUpstream(tt.err); got != tt.want {
			t.Errorf("classifyUpstream(%v) = %s, want %s", tt.err, got, tt.want)
		}
	}
}
