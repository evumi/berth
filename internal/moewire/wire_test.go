package moewire

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture() Request {
	return Request{Kind: "request", Source: "export default x=>x", Input: json.RawMessage(`{"ok":true}`)}
}
func socketClient(t *testing.T, h http.Handler) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "moewire-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	c := NewClient(socket)
	t.Cleanup(c.Close)
	return c
}
func TestRoundTrip(t *testing.T) {
	c := socketClient(t, NewHandler("v1", 2, func(_ context.Context, r Request) (json.RawMessage, string) { return r.Input, "" }))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	h, err := c.Hello(ctx)
	if err != nil || h.Protocol != 1 || h.Version != "v1" {
		t.Fatalf("%+v %v", h, err)
	}
	out, err := c.Execute(ctx, fixture())
	if err != nil || string(out) != `{"ok":true}` {
		t.Fatalf("%s %v", out, err)
	}
	if _, err = c.Execute(context.Background(), fixture()); err == nil {
		t.Fatal("unbounded client call accepted")
	}
}
func TestStrictRequests(t *testing.T) {
	called := false
	h := NewHandler("v1", 1, func(context.Context, Request) (json.RawMessage, string) { called = true; return nil, "internal" })
	for _, body := range []string{strings.Repeat("x", MaxRequest+1), `{"kind":"request","source":"","input":{},"secret":1}`, `{"kind":"request","source":"","input":{}} {}`, `{"kind":"request","source":"","input":{},"limits":{"Unknown":1}}`} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/execute", strings.NewReader(body)))
		if w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
	if called {
		t.Fatal("executor called for bad input")
	}
}
func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    Executor
		want string
	}{
		{"secret", func(context.Context, Request) (json.RawMessage, string) { return nil, "secret-token" }, "internal"},
		{"panic", func(context.Context, Request) (json.RawMessage, string) { panic("secret-token") }, "internal"},
		{"large", func(context.Context, Request) (json.RawMessage, string) {
			return json.RawMessage(`"` + strings.Repeat("x", MaxOutput) + `"`), ""
		}, "output_limit"},
		{"timeout", func(ctx context.Context, _ Request) (json.RawMessage, string) {
			<-ctx.Done()
			return nil, "secret-token"
		}, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := socketClient(t, NewHandler("v1", 1, tc.f))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			r := fixture()
			r.Limits.Timeout = time.Millisecond
			_, err := c.Execute(ctx, r)
			if err == nil || err.Error() != "execution plugin "+tc.want {
				t.Fatal(err)
			}
		})
	}
}
func TestBusyAndCancellation(t *testing.T) {
	entered := make(chan struct{})
	exited := make(chan struct{})
	c := socketClient(t, NewHandler("v1", 1, func(ctx context.Context, _ Request) (json.RawMessage, string) {
		close(entered)
		<-ctx.Done()
		close(exited)
		return nil, "timeout"
	}))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); c.Execute(ctx, fixture()) }()
	<-entered
	other, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if _, err := c.Execute(other, fixture()); err == nil {
		t.Fatal("admission exceeded")
	}
	cancel()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("cancellation lost")
	}
	<-done
}
func TestStrictResponses(t *testing.T) {
	for _, body := range []string{`{"output":{},"secret":1}`, `{"output":{}} {}`, strings.Repeat("x", MaxResponse+1), `{"output":{},"error":"timeout"}`} {
		c := socketClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := c.Execute(ctx, fixture())
		cancel()
		if err == nil {
			t.Fatal("invalid response accepted")
		}
	}
}
