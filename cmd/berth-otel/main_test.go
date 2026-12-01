package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"

	"golang.org/x/net/http2"

	"github.com/evumi/berth/internal/otelwire"
)

func TestAddressSpaceLimitBytes(t *testing.T) {
	if got := addressSpaceLimitBytes("128MiB"); got != (128+4096)<<20 {
		t.Fatalf("got %d", got)
	}
	if got := addressSpaceLimitBytes("99999MiB"); got != 16384<<20 {
		t.Fatalf("expected cap at 16384 MiB, got %d", got)
	}
	if got := addressSpaceLimitBytes(""); got != (256+4096)<<20 {
		t.Fatalf("expected default 256+4096 MiB, got %d", got)
	}
}

func TestEgressClientOverSingleH2Conn(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	h2s := &http2.Server{}
	go h2s.ServeConn(c2, &http2.ServeConnOpts{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(otelwire.EgressResponse{
				StatusCode:    200,
				RejectedCount: int64(len(b)),
			})
		}),
	})

	cli, err := newEgressClientFromConn(c1)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, "http://egress/send", bytes.NewReader([]byte("hello")))
			resp, err := cli.Do(req)
			if err != nil {
				t.Errorf("roundtrip failed: %v", err)
				return
			}
			defer resp.Body.Close()
			var er otelwire.EgressResponse
			if err := json.NewDecoder(resp.Body).Decode(&er); err != nil {
				t.Errorf("decode failed: %v", err)
				return
			}
			if er.StatusCode != 200 || er.RejectedCount != 5 {
				t.Errorf("unexpected response: %+v", er)
			}
		}()
	}
	wg.Wait()
}

func TestEgressTransportHealthAndOnDeadCallback(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()

	h2s := &http2.Server{}
	go h2s.ServeConn(c2, &http2.ServeConnOpts{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	})

	deadCh := make(chan struct{}, 1)
	tr, err := newEgressTransportFromConn(c1, func() {
		select {
		case deadCh <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.healthy(); err != nil {
		t.Fatalf("expected healthy initially, got %v", err)
	}

	// Close peer connection; RoundTrip failure detects dead conn and fires onDead + fails health.
	_ = c2.Close()
	req, _ := http.NewRequest(http.MethodPost, "http://egress/send", bytes.NewReader([]byte("x")))
	_, _ = tr.RoundTrip(req)
	tr.checkDead()

	select {
	case <-deadCh:
	default:
		t.Fatal("expected onDead callback when single h2c egress conn closed")
	}
	if err := tr.healthy(); err == nil {
		t.Fatal("expected healthy() error after h2c egress conn closed")
	}
}
