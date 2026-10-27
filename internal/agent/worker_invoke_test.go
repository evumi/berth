package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestWorkerInvokeMethodsAndResponseHeaderRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Method", r.Method)
		w.Header().Set("Set-Cookie", "credential=secret-cookie")
		w.Header().Set("X-API-Key", "secret-key")
		w.Header().Set("X-Diagnostic", "prefix-container-secret-suffix")
		w.WriteHeader(201)
		_, _ = w.Write([]byte(r.Method))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{secrets: []string{"container-secret"}}, managed: []*agentpb.RunningContainer{{ContainerId: "c1", State: "running", BackendAddr: addr}}}
	sink := newSink()
	d := jobDispatcher(t, rt, sink)
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"} {
		d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: method, Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{BackendAddr: addr, Method: method, Path: "/"}}})
		got := sink.nextResult(t, method)
		if !got.GetOk() || got.GetInvokeHttp().GetStatus() != 201 {
			t.Fatalf("%s: %v", method, got)
		}
		h := got.GetInvokeHttp().GetHeaders()
		if h["X-Method"] != method || h["Set-Cookie"] != "***" || h["X-Api-Key"] != "***" || h["X-Diagnostic"] != "prefix-***-suffix" {
			t.Fatalf("headers %+v", h)
		}
		if method == "HEAD" && len(got.GetInvokeHttp().GetBodySnippet()) != 0 {
			t.Fatal("HEAD body returned")
		}
	}
}

func TestWorkerInvokeRequiresExactContainerIdentity(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(204) }))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, managed: []*agentpb.RunningContainer{{ContainerId: "new-tenant-container", State: "running", BackendAddr: addr}}}
	sink := newSink()
	d := jobDispatcher(t, rt, sink)
	for _, id := range []string{"", "old-container"} {
		rid := "worker-" + id
		d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: rid, Cmd: &agentpb.PanelMessage_InvokeWorkerHttp{InvokeWorkerHttp: &agentpb.InvokeHTTP{BackendAddr: addr, Method: "POST", Path: "/", ExpectedContainerId: id}}})
		if got := sink.nextResult(t, rid); got.GetOk() {
			t.Fatalf("accepted mismatched identity: %v", got)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invoked replacement tenant")
	}
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "correct", Cmd: &agentpb.PanelMessage_InvokeWorkerHttp{InvokeWorkerHttp: &agentpb.InvokeHTTP{BackendAddr: addr, Method: "POST", Path: "/", ExpectedContainerId: "new-tenant-container"}}})
	got := sink.nextResult(t, "correct")
	if !got.GetOk() || got.GetInvokeHttp().GetContainerId() != "new-tenant-container" || calls.Load() != 1 {
		t.Fatalf("successful identity: %v calls %d", got, calls.Load())
	}
}

type reboundWorker struct {
	*fakeJobs
	lookups atomic.Int32
	address string
}

func (r *reboundWorker) ListManaged(context.Context) ([]*agentpb.RunningContainer, error) {
	id := "expected"
	if r.lookups.Add(1) > 1 {
		id = "replacement"
	}
	return []*agentpb.RunningContainer{{ContainerId: id, BackendAddr: r.address, State: "running"}}, nil
}

func TestWorkerInvokeChecksIdentityAfterDialBeforeWriting(t *testing.T) {
	var calls atomic.Int32
	accepted := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			select {
			case accepted <- struct{}{}:
			default:
			}
		}
	}
	srv.Start()
	defer srv.Close()
	rt := &reboundWorker{fakeJobs: &fakeJobs{fakeRuntime: &fakeRuntime{}}, address: strings.TrimPrefix(srv.URL, "http://")}
	sink := newSink()
	d := jobDispatcher(t, rt.fakeJobs, sink)
	d.rt = rt
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "rebound", Cmd: &agentpb.PanelMessage_InvokeWorkerHttp{InvokeWorkerHttp: &agentpb.InvokeHTTP{BackendAddr: rt.address, Method: "POST", Path: "/", Body: []byte("sensitive payload"), ExpectedContainerId: "expected"}}})
	got := sink.nextResult(t, "rebound")
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("test never established TCP")
	}
	if rt.lookups.Load() != 2 || calls.Load() != 0 || got.GetInvokeHttp().GetStatus() != 0 || got.GetInvokeHttp().GetError() == "" {
		t.Fatalf("wrote HTTP after rebind: calls=%d lookups=%d result=%v", calls.Load(), rt.lookups.Load(), got)
	}
}
