package panelrelay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestClassifyProbeError(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		connected bool
		want      string
	}{
		{"connect timeout", &url.Error{Op: "Get", Err: &net.OpError{Op: "dial", Err: timeoutErr{}}}, false, reasonConnect},
		{"no route", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, false, reasonConnect},
		{"refused", &url.Error{Op: "Get", Err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}, false, reasonRefused},
		{"no answer", &url.Error{Op: "Get", Err: timeoutErr{}}, true, reasonResponse},
		{"deadline", fmt.Errorf("x: %w", context.DeadlineExceeded), true, reasonResponse},
		{"reset after connect", &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, true, reasonReset},
		{"eof", errors.New("EOF"), true, reasonError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyProbeError(tt.err, tt.connected); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func newProbeRelay(t *testing.T, timeout time.Duration) *Relay {
	t.Helper()
	return New(Config{Log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), ProbeTimeout: timeout})
}

func TestCheckHealthReasons(t *testing.T) {
	r := newProbeRelay(t, 150*time.Millisecond)

	t.Run("refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close() // nothing listens here any more
		ok, answered, reason, took := r.checkHealth(context.Background(), "http://"+addr+testHealth)
		if ok || answered || reason != reasonRefused || took <= 0 {
			t.Fatalf("ok=%v answered=%v reason=%q took=%v", ok, answered, reason, took)
		}
	})

	t.Run("response", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() { // accepts and never answers
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
			}
		}()
		ok, answered, reason, took := r.checkHealth(context.Background(), "http://"+ln.Addr().String()+testHealth)
		if ok || answered || reason != reasonResponse || took < 100*time.Millisecond {
			t.Fatalf("ok=%v answered=%v reason=%q took=%v", ok, answered, reason, took)
		}
	})

	t.Run("answered", func(t *testing.T) {
		p := newFakePanel(t, 503, nil)
		ok, answered, reason, _ := r.checkHealth(context.Background(), p.URL+testHealth)
		if ok || !answered || reason != "" {
			t.Fatalf("ok=%v answered=%v reason=%q", ok, answered, reason)
		}
	})
}

// A backend that was taken out reports when and why its streak began, and how long it was down
// when it comes back.
func TestUnreachableStreakIsLogged(t *testing.T) {
	var logs bytes.Buffer
	r := New(Config{Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err := r.Apply(&agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:1"}, HealthPath: testHealth}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b := r.backends[0]
	r.setHealth(ctx, b, true)
	r.noteUnreachable(ctx, b, reasonConnect, 2*time.Second)
	r.noteUnreachable(ctx, b, reasonResponse, 2*time.Second)
	r.noteUnreachable(ctx, b, reasonRefused, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	r.setHealth(ctx, b, true)

	var line, did, back string
	for _, l := range strings.Split(logs.String(), "\n") {
		switch {
		case strings.Contains(l, "backend unreachable"):
			line = l
		case strings.Contains(l, "did not answer") && did == "":
			did = l
		case strings.Contains(l, "healthy=true") && strings.Contains(l, "down="):
			back = l
		}
	}
	for _, want := range []string{"first_reason=connect", "first_failure="} {
		if !strings.Contains(line, want) {
			t.Errorf("unreachable record lacks %q: %s", want, line)
		}
	}
	for _, want := range []string{"reason=connect", "took=2s", "failures=1"} {
		if !strings.Contains(did, want) {
			t.Errorf("did-not-answer record lacks %q: %s", want, did)
		}
	}
	if !strings.Contains(back, "down=") || strings.Contains(back, "down=0s") {
		t.Errorf("recovery record lacks a down duration: %q", back)
	}
	// A second recovery without an outage in between carries no down.
	if !b.downSince.IsZero() {
		t.Error("downSince not cleared")
	}
}
