package gitsrc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/netguard"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
)

func TestCloneLogsLocalPhasesAndScrubsToken(t *testing.T) {
	f := newFixture(t)
	f.commit(t, "fixture", map[string]string{"README": "hello"})
	var logs strings.Builder
	co, err := Clone(context.Background(), Options{URL: f.url(), Ref: "main", AllowLocal: true, Token: "main", Logf: func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) }})
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	for _, want := range []string{"fetching ref", "with token", "checking tree", "checked tree (1 files", "checking out"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("missing %q in %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "main") {
		t.Fatalf("token leaked in phase: %s", logs.String())
	}
}

func TestCloneStallsAfterInfoRefsAndReleasesHTTPBody(t *testing.T) {
	uploadStarted := make(chan struct{})
	uploadDone := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			packet := func(s string) { fmt.Fprintf(w, "%04x%s", len(s)+4, s) }
			packet("# service=git-upload-pack\n")
			fmt.Fprint(w, "0000")
			hash := strings.Repeat("1", 40)
			packet(hash + " HEAD\x00multi_ack_detailed side-band-64k ofs-delta shallow symref=HEAD:refs/heads/main\n")
			packet(hash + " refs/heads/main\n")
			fmt.Fprint(w, "0000")
			return
		}
		close(uploadStarted)
		defer close(uploadDone)
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	installHTTPS()
	previous := gitclient.Protocols["https"]
	tr := server.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{ControlContext: dialControl}).DialContext
	gitclient.InstallProtocol("https", githttp.NewClient(&http.Client{Transport: &budgetTransport{next: tr}}))
	defer gitclient.InstallProtocol("https", previous)
	defer tr.CloseIdleConnections()
	var logs strings.Builder
	started := time.Now()
	_, err := Clone(context.Background(), Options{URL: server.URL + "/repo", Ref: "main", Token: "never-log-this-token", Dial: &netguard.Policy{AllowLocal: true}, StallTimeout: 100 * time.Millisecond,
		Logf: func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) }})
	if !errors.Is(err, ErrStalled) || time.Since(started) > 2*time.Second {
		t.Fatalf("stall not detected promptly: %v", err)
	}
	select {
	case <-uploadStarted:
	default:
		t.Fatal("never reached upload-pack")
	}
	select {
	case <-uploadDone:
	case <-time.After(time.Second):
		t.Fatal("canceled clone left its response open")
	}
	if !strings.Contains(logs.String(), "remote answered info/refs: 200") || !strings.Contains(logs.String(), "connecting to") || strings.Contains(logs.String()+err.Error(), "never-log-this-token") {
		t.Fatalf("unsafe or incomplete logs: %s, %v", logs.String(), err)
	}
}

func TestCloneProgressAndStallStateAreIndependent(t *testing.T) {
	ctxA, a, cancelA := observeClone(context.Background(), Options{StallTimeout: 80 * time.Millisecond}, true)
	defer cancelA(nil)
	defer a.close()
	ctxB, b, cancelB := observeClone(context.Background(), Options{StallTimeout: 80 * time.Millisecond}, true)
	defer cancelB(nil)
	defer b.close()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(time.Second)
	for {
		select {
		case <-ctxA.Done():
			if !errors.Is(context.Cause(ctxA), ErrStalled) || ctxB.Err() != nil {
				t.Fatalf("clone state leaked: A=%v B=%v", context.Cause(ctxA), context.Cause(ctxB))
			}
			b.mu.Lock()
			total := b.bytes
			b.mu.Unlock()
			if total == 0 {
				t.Fatal("response bytes not counted")
			}
			return
		case <-tick.C:
			b.data(1024, true)
		case <-deadline:
			t.Fatal("idle clone did not stall")
		}
	}
}

func TestCloneOverallTimeoutNamesPhaseAndKeepsCause(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	ctx, o, stop := observeClone(ctx, Options{Timeout: time.Millisecond}, true)
	defer stop(nil)
	defer o.close()
	o.setStage("fetching ref main", true)
	<-ctx.Done()
	err := scrubErr(wrapCtx(ctx, errors.New("transport ended")), "")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "fetching ref main") || !strings.Contains(err.Error(), "clone timeout 1ms") {
		t.Fatal(err)
	}
}
