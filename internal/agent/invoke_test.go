package agent

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func invokeCall(t *testing.T, d *dispatcher, s *sink, id, method, addr string) *agentpb.CommandResult {
	t.Helper()
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{
		BackendAddr: addr, Method: method, Path: "/", Headers: map[string]string{"Authorization": "Bearer example-token"}}}})
	return s.nextResult(t, id)
}

// The agent can miss a container's stop event. Its address may then be anyone's, so a second
// call shortly after the first must look at who has it now.
func TestInvokeChecksAddressOwnerEveryTime(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  []*agentpb.RunningContainer
		cid  string // "" = refused
	}{
		{"gone", nil, ""},
		{"stopped", []*agentpb.RunningContainer{{ContainerId: "c1", State: "exited"}}, ""},
		{"replaced", []*agentpb.RunningContainer{{ContainerId: "c2", State: "running"}}, "c2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var served atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served.Add(1) }))
			defer srv.Close()
			addr := strings.TrimPrefix(srv.URL, "http://")
			rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, managed: []*agentpb.RunningContainer{{ContainerId: "c1", State: "running", BackendAddr: addr}}}
			s := newSink()
			d := jobDispatcher(t, rt, s)
			if r := invokeCall(t, d, s, "first", http.MethodPost, addr); r.GetInvokeHttp().GetStatus() != http.StatusOK {
				t.Fatalf("first call: %v", r)
			}
			for _, c := range tc.now {
				c.BackendAddr = addr
			}
			rt.managed = tc.now
			r := invokeCall(t, d, s, "second", http.MethodPost, addr)
			if r.GetOk() != (tc.cid != "") || r.GetInvokeHttp().GetContainerId() != tc.cid {
				t.Fatalf("second call: %v", r)
			}
			want := int32(1)
			if tc.cid != "" {
				want = 2
			}
			if got := served.Load(); got != want {
				t.Fatalf("%d requests delivered, want %d", got, want)
			}
		})
	}
}

// An app may close a connection just as the next call would reuse it: the call must neither
// fail nor reach the app twice.
func TestInvokeRunsOnceWhenAppDropsIdleConnections(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var received atomic.Int32
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go func() {
						defer c.Close()
						br := bufio.NewReader(c)
						for first := true; ; first = false {
							if _, err := http.ReadRequest(br); err != nil {
								return
							}
							received.Add(1)
							if !first {
								return // took the request, closes without an answer
							}
							_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
						}
					}()
				}
			}()
			addr := ln.Addr().String()
			rt := &fakeJobs{fakeRuntime: &fakeRuntime{}, managed: []*agentpb.RunningContainer{{ContainerId: "c1", State: "running", BackendAddr: addr}}}
			s := newSink()
			d := jobDispatcher(t, rt, s)
			for _, id := range []string{"first", "second"} {
				if r := invokeCall(t, d, s, id, method, addr); r.GetInvokeHttp().GetStatus() != http.StatusOK {
					t.Fatalf("%s call: %v", id, r)
				}
			}
			if got := received.Load(); got != 2 {
				t.Fatalf("the app received %d requests for 2 calls", got)
			}
		})
	}
}
