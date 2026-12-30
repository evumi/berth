package handover

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// While draining, requests are still answered and each answer ends its connection; the server
// is gone afterwards.
func TestServeDrains(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })}, ln)
	}()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}
	get := func() (closes bool) {
		t.Helper()
		r, err := c.Post(url, "text/plain", nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("status %d", r.StatusCode)
		}
		return r.Close
	}
	if get() {
		t.Fatal("the connection is not kept while the server runs")
	}
	cancel()
	for end := time.Now().Add(drainFor / 2); !get(); {
		if time.Now().After(end) {
			t.Fatal("no answer closed its connection while draining")
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not stop")
	}
	if _, err := net.Dial("tcp", ln.Addr().String()); err == nil {
		t.Fatal("still listening")
	}
}

// Nothing to drain: stopping does not wait.
func TestServeStopsAtOnceWhenIdle(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := Serve(ctx, &http.Server{}, ln); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > drainFor/2 {
		t.Fatalf("took %v", d)
	}
}
