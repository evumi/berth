package debugsrv

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCheckAddr(t *testing.T) {
	for _, tc := range []struct {
		addr string
		ok   bool
	}{
		{"127.0.0.1:6060", true},
		{"[::1]:6060", true},
		{"localhost:6060", true},
		{"127.0.0.2:6060", true},
		{"0.0.0.0:6060", false},
		{":6060", false},
		{"[::]:6060", false},
		{"10.0.0.1:6060", false},
		{"example.com:6060", false},
		{"127.0.0.1", false},
		{"127.0.0.1:", false},
	} {
		if err := CheckAddr(tc.addr); (err == nil) != tc.ok {
			t.Errorf("CheckAddr(%q) = %v, want ok=%v", tc.addr, err, tc.ok)
		}
	}
}

func TestStartRefusesNonLoopback(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	if err := Start(context.Background(), "0.0.0.0:0", log); err == nil {
		t.Fatal("Start on 0.0.0.0 succeeded")
	}
	if err := Start(context.Background(), "", log); err != nil {
		t.Fatalf("Start with no address: %v", err)
	}
}

func TestHandlerServesHeapProfile(t *testing.T) {
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	res, err := http.Get(srv.URL + "/debug/pprof/heap")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || len(b) == 0 {
		t.Fatalf("heap profile: %d, %d bytes", res.StatusCode, len(b))
	}
}
