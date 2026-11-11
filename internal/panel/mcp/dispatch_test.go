package mcp

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/cli/mcpserver"
	"github.com/evumi/berth/internal/panel/auth"
)

func TestDispatcher(t *testing.T) {
	var seen *http.Request
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		switch r.URL.Path {
		case "/api/v1/ok":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"ok":true}`)
		case "/api/v1/big":
			w.Write(make([]byte, maxResponseBytes+1))
		case "/api/v1/denied":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":"forbidden","message":"no","required_scope":"deploy"}}`)
		case "/api/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 0; ; i++ {
				if _, err := io.WriteString(w, "event: log\ndata: line\n\n"); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(time.Millisecond):
				}
			}
		}
	})
	ch := &challenge{clientID: "https://client.example/m.json"}
	d := &dispatcher{api: api, authorization: "Bearer bto_x", remoteAddr: "203.0.113.1:5", host: "panel.example", challenge: ch}
	ctx := t.Context()

	res, err := d.Do(ctx, &catalog.Request{Method: "GET", Path: "/ok"})
	if err != nil || string(res.Body) != `{"ok":true}` {
		t.Fatalf("ok: %v %v", res, err)
	}
	if !auth.IsInternalDispatch(seen.Context()) || seen.Header.Get("Cookie") != "" || seen.Header.Get("Authorization") != "Bearer bto_x" || seen.RemoteAddr != "203.0.113.1:5" {
		t.Fatalf("request %+v", seen)
	}
	if _, err := d.Do(ctx, &catalog.Request{Method: "GET", Path: "/big"}); err == nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatalf("big: %v", err)
	}
	_, err = d.Do(ctx, &catalog.Request{Method: "GET", Path: "/denied"})
	var ae *mcpserver.APIError
	if !errors.As(err, &ae) || ae.Status != 403 || ch.get() != "deploy" {
		t.Fatalf("denied: %v %q", err, ch.get())
	}
	if _, err := d.Stream(ctx, &catalog.Request{Method: "GET", Path: "/denied"}); !errors.As(err, &ae) || ae.Status != 403 {
		t.Fatalf("stream denied: %v", err)
	}
	rd, err := d.Stream(ctx, &catalog.Request{Method: "GET", Path: "/stream"})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if ev, data, err := rd.Next(); err != nil || ev != "log" || string(data) != "line" {
			t.Fatalf("next %q %q %v", ev, data, err)
		}
	}
	done := make(chan struct{})
	go func() { rd.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end the handler")
	}
}

func TestChallengeNotForUngrantable(t *testing.T) {
	c := &challenge{clientID: "https://client.example/m.json"}
	c.missing("terminal")
	c.missing("platform:admin")
	if c.get() != "" {
		t.Fatal("third-party clients cannot be challenged into terminal or platform:admin")
	}
	c.missing("deploy")
	c.missing("logs:read")
	if c.get() != "deploy" {
		t.Fatalf("first missing scope: %q", c.get())
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := newLimiter(2, time.Minute, func() time.Time { return now })
	if ok, _ := l.allow("u"); !ok {
		t.Fatal()
	}
	if ok, _ := l.allow("u"); !ok {
		t.Fatal()
	}
	if ok, wait := l.allow("u"); ok || wait != time.Minute {
		t.Fatalf("third: %v %v", ok, wait)
	}
	if ok, _ := l.allow("v"); !ok {
		t.Fatal("per user")
	}
	now = now.Add(time.Minute)
	if ok, _ := l.allow("u"); !ok {
		t.Fatal("new window")
	}
}
