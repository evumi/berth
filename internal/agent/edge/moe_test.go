package edge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moewire"
)

// recordingMoe allows every request and remembers the last source it was given.
type recordingMoe struct {
	calls  atomic.Int64
	source atomic.Pointer[string]
}

func (m *recordingMoe) Execute(_ context.Context, r moewire.Request) (json.RawMessage, error) {
	m.calls.Add(1)
	m.source.Store(&r.Source)
	return json.RawMessage(`{"action":"allow"}`), nil
}

func scriptProfileJSON(t testing.TB, source string, failClosed bool) []byte {
	t.Helper()
	sum := sha256.Sum256([]byte(source))
	b, err := json.Marshal(core.ScriptProfile{VersionID: "v1", Source: source, SHA256: hex.EncodeToString(sum[:]), FailClosed: failClosed})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func scriptServer(t testing.TB, moe Moe, raw []byte) *Server {
	t.Helper()
	srv := New(Config{Moe: moe, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", ScriptProfileJson: raw}}}); err != nil {
		t.Fatal(err)
	}
	return srv
}

func runScript(srv *Server) (bool, int) {
	rec := httptest.NewRecorder()
	ok := srv.scriptRequest(rec, httptest.NewRequest("GET", "http://example.com/", nil), srv.tab.Load().hosts["example.com"])
	return ok, rec.Code
}

// Every request used to decode the host's whole script profile (up to 128 KiB of JSON) and
// hash its source again. The profile is decoded when the table is applied; a request must not
// allocate in proportion to the script's size.
func TestScriptProfileIsNotParsedPerRequest(t *testing.T) {
	source := "// " + strings.Repeat("x", 100<<10) + "\nexport function request() { return {action: 'allow'} }"
	m := &recordingMoe{}
	srv := scriptServer(t, m, scriptProfileJSON(t, source, true))
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if ok, code := runScript(srv); !ok {
				b.Fatalf("request refused: %d", code)
			}
		}
	})
	if got := res.AllocedBytesPerOp(); got > 32<<10 {
		t.Fatalf("a request allocated %d bytes for a %d byte script: the profile is decoded per request", got, len(source))
	}
	if m.calls.Load() == 0 || *m.source.Load() != source {
		t.Fatal("the script did not run with the profile's source")
	}
}

// A new table replaces the decoded profile: new source, a changed fail policy and a profile
// that no longer verifies all take effect with the Apply, and hosts with the same profile
// bytes share one decoded copy.
func TestScriptProfileFollowsTheTable(t *testing.T) {
	m := &recordingMoe{}
	srv := scriptServer(t, m, scriptProfileJSON(t, "one", true))
	if ok, _ := runScript(srv); !ok || *m.source.Load() != "one" {
		t.Fatal("first profile did not run")
	}
	apply := func(version string, raw []byte) {
		t.Helper()
		if err := srv.Apply(&agentpb.ApplyEdge{Version: version, Hosts: []*agentpb.EdgeHost{{Host: "example.com", ScriptProfileJson: raw}, {Host: "other.example.com", ScriptProfileJson: raw}}}); err != nil {
			t.Fatal(err)
		}
	}
	apply("0000000000000002-a", scriptProfileJSON(t, "two", true))
	if ok, _ := runScript(srv); !ok || *m.source.Load() != "two" {
		t.Fatalf("the new profile's source did not replace the old one: %q", *m.source.Load())
	}
	// A source that does not match its checksum never runs: refused when fail-closed, passed
	// when fail-open.
	for _, closed := range []bool{true, false} {
		var p core.ScriptProfile
		_ = json.Unmarshal(scriptProfileJSON(t, "three", closed), &p)
		p.Source = "tampered"
		raw, _ := json.Marshal(p)
		version := map[bool]string{true: "0000000000000003-a", false: "0000000000000004-a"}[closed]
		apply(version, raw)
		before := m.calls.Load()
		ok, code := runScript(srv)
		if ok == closed || closed && code != 503 || m.calls.Load() != before {
			t.Fatalf("tampered profile, fail_closed=%v: allowed=%v status=%d ran=%v", closed, ok, code, m.calls.Load() != before)
		}
	}
	// Undecodable profiles answer the rules-unavailable page whatever the policy.
	apply("0000000000000005-a", []byte(`{"source":`))
	if ok, code := runScript(srv); ok || code != 503 {
		t.Fatalf("undecodable profile: allowed=%v status=%d", ok, code)
	}
	apply("0000000000000006-a", nil)
	if ok, _ := runScript(srv); !ok {
		t.Fatal("a host without a profile was refused")
	}
}

// Requests run while tables are applied (go test -race).
func TestScriptProfileConcurrentApply(t *testing.T) {
	m := &recordingMoe{}
	srv := scriptServer(t, m, scriptProfileJSON(t, "s0", true))
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if ok, code := runScript(srv); !ok {
					t.Errorf("request refused during an apply: %d", code)
					return
				}
			}
		}()
	}
	for i := 1; i <= 50; i++ {
		raw := scriptProfileJSON(t, "s"+strings.Repeat("x", i), true)
		if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", ScriptProfileJson: raw}}}); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}
