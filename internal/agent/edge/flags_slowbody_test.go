package edge

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/flags"
)

// startedBody reports the first Read and then waits, like an upload that stalls.
type startedBody struct {
	once    sync.Once
	started *sync.WaitGroup
	release <-chan struct{}
}

func (b *startedBody) Read([]byte) (int, error) {
	b.once.Do(b.started.Done)
	<-b.release
	return 0, io.EOF
}

// The evaluation slots are shared by every site on the node, so a client that is still
// sending its body must not hold one.
func TestFlagsSlowBodiesDoNotHoldEvaluationSlots(t *testing.T) {
	payload, err := flags.MarshalEdgePayload(flags.Document{Flags: []flags.Flag{
		{Key: "banner", Status: flags.StatusRunning, Percentage: 100, Salt: "salt_banner_1", ClientExposed: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := New(Config{})
	var hosts []*agentpb.EdgeHost
	for _, h := range []string{"a.example.com", "b.example.com"} {
		hosts = append(hosts, &agentpb.EdgeHost{Host: h, OrgId: "org_1", ServiceId: "svc_1", EnvId: "env_1", FlagsJson: payload,
			Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999"}}})
	}
	if err := srv.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: hosts}); err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	var started, done sync.WaitGroup
	for i := range cap(srv.flagsInflight) {
		started.Add(1)
		done.Add(1)
		r := httptest.NewRequest(http.MethodPost, "http://a.example.com"+flagsPath, &startedBody{started: &started, release: release})
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", i+1)
		r.Header.Set("Origin", "http://a.example.com")
		go func() { defer done.Done(); srv.ServeHTTP(httptest.NewRecorder(), r) }()
	}
	defer done.Wait()
	defer close(release)
	wait := make(chan struct{})
	go func() { started.Wait(); close(wait) }()
	select {
	case <-wait:
	case <-time.After(5 * time.Second):
		t.Fatal("bodies were never read")
	}

	r := httptest.NewRequest(http.MethodGet, "http://b.example.com"+flagsPath, nil)
	r.RemoteAddr = "198.51.100.7:1234"
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("another site's evaluation = %d %s, want 200", w.Code, w.Body)
	}
}
