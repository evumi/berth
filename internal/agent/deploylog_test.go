package agent

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agentpb"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func TestPullAggregator(t *testing.T) {
	const mb = 1 << 20
	slow := []docker.PullEvent{{ID: "latest", Status: "Pulling from traefik/whoami"},
		{ID: "a", Status: "Already exists"}, {ID: "b", Status: "Pulling fs layer"}, {ID: "c", Status: "Pulling fs layer"}}
	// 30 Downloading messages per layer, 100 ms apart: 6 s of per-layer spam
	for i := 1; i <= 30; i++ {
		slow = append(slow, docker.PullEvent{ID: "b", Status: "Downloading", Current: int64(i) * mb / 10, Total: 3 * mb},
			docker.PullEvent{ID: "c", Status: "Downloading", Current: int64(i) * mb / 30, Total: mb})
	}
	slow = append(slow, docker.PullEvent{ID: "b", Status: "Download complete"}, docker.PullEvent{ID: "b", Status: "Extracting", Current: 1, Total: 3 * mb},
		docker.PullEvent{ID: "b", Status: "Pull complete"}, docker.PullEvent{ID: "c", Status: "Pull complete"},
		docker.PullEvent{Status: "Digest: sha256:0123abcd"}, docker.PullEvent{Status: "Status: Downloaded newer image for traefik/whoami:latest"})

	cases := []struct {
		name      string
		events    []docker.PullEvent
		step      time.Duration
		maxProg   int
		wantLines []string
	}{
		{
			name: "slow pull", events: slow, step: 100 * time.Millisecond, maxProg: 8,
			wantLines: []string{
				"  Digest: sha256:0123abcd",
				"  Status: Downloaded newer image for traefik/whoami:latest",
				"  3 layers (1 already present), 4.0 MB downloaded",
			},
		},
		{
			name: "no sizes reported", step: 10 * time.Millisecond, maxProg: 0,
			events:    []docker.PullEvent{{ID: "x", Status: "Pull complete"}, {ID: "y", Status: "Pull complete"}},
			wantLines: []string{"  2 layers"},
		},
		{
			name: "cached image", step: 10 * time.Millisecond, maxProg: 0,
			events: []docker.PullEvent{{ID: "latest", Status: "Pulling from library/nginx"},
				{Status: "Digest: sha256:feed"}, {Status: "Status: Image is up to date for nginx:latest"}},
			wantLines: []string{"  Digest: sha256:feed", "  Status: Image is up to date for nginx:latest"},
		},
		{
			name: "fast pull", step: 10 * time.Millisecond, maxProg: 0,
			events: []docker.PullEvent{{ID: "x", Status: "Downloading", Current: 10, Total: 2048},
				{ID: "x", Status: "Pull complete"}, {Status: "Digest: sha256:aa"}},
			wantLines: []string{"  Digest: sha256:aa", "  1 layers, 2.0 KB downloaded"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t: time.Unix(1000, 0)}
			var lines []string
			a := newPullAggregator(clk.now, func(s string) { lines = append(lines, s) })
			for _, ev := range tc.events {
				clk.t = clk.t.Add(tc.step)
				a.observe(ev)
			}
			a.finish(true)
			prog := 0
			for _, l := range lines {
				if strings.Contains(l, "layers complete") {
					prog++
				}
			}
			if prog > tc.maxProg {
				t.Fatalf("%d progress lines (max %d):\n%s", prog, tc.maxProg, strings.Join(lines, "\n"))
			}
			if tc.maxProg > 0 && prog == 0 {
				t.Fatalf("no progress line for a slow pull:\n%s", strings.Join(lines, "\n"))
			}
			if len(lines) != prog+len(tc.wantLines) {
				t.Fatalf("lines:\n%s", strings.Join(lines, "\n"))
			}
			for i, w := range tc.wantLines {
				if got := lines[prog+i]; !strings.HasPrefix(got, w) {
					t.Fatalf("line %d = %q, want prefix %q", prog+i, got, w)
				}
			}
		})
	}
}

// deployChunks returns the DEPLOY log chunks of id, and whether eof came before the result.
func deployChunks(t *testing.T, s *sink, id string) (lines []string, eofBeforeResult bool) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	eof := false
	for _, m := range s.msgs {
		if l := m.GetLog(); l != nil && l.GetStreamId() == id {
			if l.GetKind() != agentpb.LogKind_LOG_KIND_DEPLOY {
				t.Fatalf("chunk kind %v", l.GetKind())
			}
			if l.GetEof() {
				eof = true
				continue
			}
			lines = append(lines, string(l.GetData()))
		}
		if r := m.GetResult(); r != nil && r.GetRequestId() == id {
			eofBeforeResult = eof
		}
	}
	return lines, eofBeforeResult
}

func TestDispatchPullProgress(t *testing.T) {
	rt := &fakeRuntime{pullEvents: []docker.PullEvent{
		{ID: "l1", Status: "Downloading", Current: 5, Total: 10}, {ID: "l1", Status: "Pull complete"},
		{Status: "Digest: sha256:abc"}, {Status: "Status: Downloaded newer image for reg.example/app:1 as robot:s3cretPass"},
	}}
	s := newSink()
	d := newTestDispatcher(t, rt, s)
	ctx := context.Background()
	auth := &agentpb.RegistryAuth{Server: "reg.example", Username: "robot", Password: "s3cretPass"}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "p1", Cmd: &agentpb.PanelMessage_Pull{Pull: &agentpb.PullImage{Image: "reg.example/app:1", Auth: auth, Progress: true}}})
	if r := s.nextResult(t, "p1"); !r.GetOk() {
		t.Fatalf("pull: %+v", r)
	}
	lines, eofFirst := deployChunks(t, s, "p1")
	all := strings.Join(lines, "")
	if !eofFirst || !strings.Contains(all, "Digest: sha256:abc") || !strings.Contains(all, "1 layers") {
		t.Fatalf("eof before result %v, lines %q", eofFirst, all)
	}
	if strings.Contains(all, "s3cretPass") || !strings.Contains(all, "robot:***") {
		t.Fatalf("registry password not redacted: %q", all)
	}

	// Without progress (an older panel) nothing but the result is sent.
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "p2", Cmd: &agentpb.PanelMessage_Pull{Pull: &agentpb.PullImage{Image: "reg.example/app:1"}}})
	s.nextResult(t, "p2")
	if lines, _ := deployChunks(t, s, "p2"); len(lines) != 0 {
		t.Fatalf("log chunks without progress: %q", lines)
	}
}

func healthyBackend(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u.Host
}

func TestCheckHealthStreamsRedactedOutput(t *testing.T) {
	const secret = "pg-p@ss/word+1"
	const own = "container-own-secret-9"
	rt := &fakeRuntime{follow: true, secrets: []string{own}, logLines: []string{
		"POSTGRES_PASSWORD=" + own + "\n",
		"listening on :5432\n",
		"password is " + secret + "\n",
		"b64 " + base64.StdEncoding.EncodeToString([]byte(secret)) + "\n",
		"url postgres://u:" + url.QueryEscape(secret) + "@db/x\n",
		"path " + url.PathEscape(secret) + "\n",
	}}
	s := newSink()
	d := newTestDispatcher(t, rt, s)
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "h1", Cmd: &agentpb.PanelMessage_Health{Health: &agentpb.CheckHealth{
		BackendAddr: healthyBackend(t), Path: "/", ContainerId: "c1", StreamOutput: true, Redact: []string{secret}, StartTimeoutSeconds: 5,
	}}})
	r := s.nextResult(t, "h1")
	if !r.GetHealth().GetHealthy() {
		t.Fatalf("health: %+v", r)
	}
	lines, eofFirst := deployChunks(t, s, "h1")
	all := strings.Join(lines, "")
	if !eofFirst || len(lines) != 6 || !strings.Contains(all, "listening on :5432") {
		t.Fatalf("eof before result %v, lines %q", eofFirst, lines)
	}
	for _, v := range []string{own, secret, base64.StdEncoding.EncodeToString([]byte(secret)), url.QueryEscape(secret), url.PathEscape(secret)} {
		if strings.Contains(all, v) {
			t.Fatalf("secret form %q leaked: %q", v, all)
		}
	}
	if strings.Count(all, "***") != 5 {
		t.Fatalf("redaction: %q", all)
	}

	// An older panel does not ask for output: none is sent.
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "h2", Cmd: &agentpb.PanelMessage_Health{Health: &agentpb.CheckHealth{
		BackendAddr: healthyBackend(t), Path: "/", ContainerId: "c1", StartTimeoutSeconds: 5,
	}}})
	s.nextResult(t, "h2")
	if lines, _ := deployChunks(t, s, "h2"); len(lines) != 0 {
		t.Fatalf("output without stream_output: %q", lines)
	}
}

func TestCheckHealthOutputCaps(t *testing.T) {
	many := make([]string, 700)
	for i := range many {
		many[i] = fmt.Sprintf("line %d\n", i)
	}
	long := make([]string, 200)
	for i := range long {
		long[i] = fmt.Sprintf("%04d %s\n", i, strings.Repeat("x", 3000))
	}
	cases := []struct {
		name     string
		lines    []string
		exited   bool
		wantLive int    // lines sent as they came
		wantNote string // the omitted note
		wantLast string // last line sent
	}{
		{name: "healthy, too many lines", lines: many, wantLive: 500, wantNote: "200 more lines not shown", wantLast: "200 more lines not shown"},
		{name: "crash, too many lines", lines: many, exited: true, wantLive: 500, wantNote: "150 lines omitted; the last 50 lines", wantLast: "line 699\n"},
		{name: "crash, few lines", lines: many[:20], exited: true, wantLive: 20, wantLast: "line 19\n"},
		{name: "byte cap", lines: long, exited: true, wantLive: 87, wantNote: "63 lines omitted", wantLast: "0199 "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{logLines: tc.lines, exited: tc.exited}
			s := newSink()
			d := newTestDispatcher(t, rt, s)
			ctx := context.Background()
			addr := healthyBackend(t)
			d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "h", Cmd: &agentpb.PanelMessage_Health{Health: &agentpb.CheckHealth{
				BackendAddr: addr, Path: "/", ContainerId: "c1", StreamOutput: true, StartTimeoutSeconds: 5,
			}}})
			r := s.nextResult(t, "h")
			if r.GetHealth().GetHealthy() == tc.exited {
				t.Fatalf("health: %+v", r)
			}
			lines, _ := deployChunks(t, s, "h")
			for i := 0; i < tc.wantLive; i++ {
				if lines[i] != tc.lines[i] {
					t.Fatalf("line %d = %.40q, want %.40q", i, lines[i], tc.lines[i])
				}
			}
			rest := strings.Join(lines[tc.wantLive:], "")
			if tc.wantNote != "" && !strings.Contains(rest, tc.wantNote) {
				t.Fatalf("no note %q in %.300q", tc.wantNote, rest)
			}
			if last := lines[len(lines)-1]; !strings.Contains(last, tc.wantLast) {
				t.Fatalf("last line %.80q, want %q", last, tc.wantLast)
			}
			if tc.exited && tc.wantNote != "" && len(lines) != tc.wantLive+1+50 {
				t.Fatalf("%d lines, want %d live + note + 50 tail", len(lines), tc.wantLive)
			}
		})
	}
}

func TestRunContainerRedactorKeepsNonEnvStrictAndRedactsFiles(t *testing.T) {
	red := runContainerRedactor(&agentpb.RunContainer{
		Redact:       []string{"abcd12"},
		RegistryAuth: &agentpb.RegistryAuth{Password: "regp99"},
		Files:        []*agentpb.ContainerFile{{Path: "/etc/berth-tls/key", Content: []byte("filek7")}},
		Env:          map[string]string{"APP_TAG": "abcd12", "REG_TAG": "regp99", "KEY_TAG": "filek7", "MODE_TAG": "wxyz89"},
	})
	// Non-env secrets stay strict substring patterns even when coinciding with short non-secret env vars.
	if got := red.String("xabcd12y xregp99y xfilek7y"); got != "x***y x***y x***y" {
		t.Fatalf("non-env strict secret downgraded: %q", got)
	}
	// Env-only short non-secret stays whole-token only.
	if got := red.String("xwxyz89y wxyz89"); got != "xwxyz89y ***" {
		t.Fatalf("token-only env secret mishandled: %q", got)
	}
}

type restartFakeRuntime struct {
	fakeRuntime
	restarted atomic.Bool
	logCalls  atomic.Int32
}

func (r *restartFakeRuntime) ContainerRunning(context.Context, string) (bool, string, error) {
	if r.restarted.Load() {
		return true, "", nil
	}
	return false, "exited (exit code 0)", nil
}

func (r *restartFakeRuntime) RestartCleanExit(context.Context, string) (bool, error) {
	if r.restarted.CompareAndSwap(false, true) {
		return true, nil
	}
	return false, nil
}

func (r *restartFakeRuntime) Logs(ctx context.Context, req *agentpb.StreamLogs, emit func(docker.LogLine)) error {
	call := r.logCalls.Add(1)
	t0 := time.Unix(1000, 100)
	if call == 1 {
		emit(docker.LogLine{At: t0, Data: []byte("first-run setup complete\n")})
		return nil // simulate follow ending when the container exited 0
	}
	// Simulate Docker replaying the second containing t0, plus the new post-restart line.
	emit(docker.LogLine{At: t0, Data: []byte("first-run setup complete\n")})
	emit(docker.LogLine{At: t0.Add(200 * time.Millisecond), Data: []byte("post-restart server ready\n")})
	<-ctx.Done()
	return nil
}

func TestCheckHealthReconnectsLogsAfterCleanExitRestart(t *testing.T) {
	rt := &restartFakeRuntime{}
	s := newSink()
	d := newTestDispatcher(t, &rt.fakeRuntime, s)
	d.rt = rt
	d.health = &health.Checker{State: rt, Unit: 10 * time.Millisecond}
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "hr", Cmd: &agentpb.PanelMessage_Health{Health: &agentpb.CheckHealth{
		BackendAddr: healthyBackend(t), Path: "/", ContainerId: "c1",
		StreamOutput: true, RestartExited: true, HealthyThreshold: 1, StartTimeoutSeconds: 50,
	}}})
	r := s.nextResult(t, "hr")
	if !r.GetHealth().GetHealthy() {
		t.Fatalf("health: %+v", r)
	}
	lines, eofFirst := deployChunks(t, s, "hr")
	all := strings.Join(lines, "")
	if !eofFirst {
		t.Fatal("expected EOF before result")
	}
	if strings.Count(all, "first-run setup complete\n") != 1 {
		t.Fatalf("first-run log missing or duplicated:\n%s", all)
	}
	if !strings.Contains(all, "[berth] Container exited") {
		t.Fatalf("missing restart notice:\n%s", all)
	}
	if !strings.Contains(all, "post-restart server ready\n") {
		t.Fatalf("missing post-restart logs after reconnect:\n%s", all)
	}
}
