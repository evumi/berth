package deploy

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func deployChunk(s string) *agentpb.LogChunk {
	return &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_DEPLOY, Data: []byte(s)}
}

func eofChunk() *agentpb.LogChunk {
	return &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_DEPLOY, Eof: true}
}

// secretForms are the ways a variable value can show up in output; none may reach the log.
var secretForms = []string{secretValue, base64.StdEncoding.EncodeToString([]byte(secretValue)), url.QueryEscape(secretValue) + "%21"}

func storedLog(t *testing.T, e *tenv, id string) string {
	t.Helper()
	b, err := e.st.Org(e.org).BuildLog(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDeploymentLogImageAndDatabase(t *testing.T) {
	cases := []struct {
		name   string
		mut    func(*core.Service)
		output string // container start-up output (unredacted, as a careless agent might send it)
		probe  string
	}{
		{name: "image", output: "listening on :8080\n", probe: "HTTP /healthz"},
		{
			name: "postgres",
			mut: func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceDatabase, Image: "postgres:17", DatabaseKind: "postgres"}
				s.Port, s.Public = 5432, false
			},
			output: "PostgreSQL init process complete; ready for start up.\n", probe: "postgres probe",
		},
		{
			name: "libsql",
			mut: func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceDatabase, Image: "ghcr.io/tursodatabase/libsql-server:latest", DatabaseKind: "libsql"}
				s.Port, s.Public = 8080, false
			},
			output: "sqld listening on 0.0.0.0:8080\n", probe: "HTTP /healthz",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.service("svc_app", func(s *core.Service) {
				s.Health.Path = "/healthz"
				if tc.mut != nil {
					tc.mut(s)
				}
			})
			e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				switch {
				case m.GetPull() != nil:
					e.agents.emit(m.RequestId, deployChunk("  1/2 layers complete, 1.0 MB of 2.0 MB downloaded\n"))
					e.agents.emit(m.RequestId, deployChunk("  Digest: sha256:abc\n"))
					e.agents.emit(m.RequestId, eofChunk())
				case m.GetHealth() != nil:
					e.agents.emit(m.RequestId, deployChunk(tc.output))
					// Agents redact; the panel scrubs again in case one did not.
					for _, f := range secretForms {
						e.agents.emit(m.RequestId, deployChunk("POSTGRES_PASSWORD="+f+"\n"))
					}
					e.agents.emit(m.RequestId, deployChunk("partial line without newline"))
					e.agents.emit(m.RequestId, eofChunk())
					res := okRes(m)
					res.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: true}}
					return res, nil, true
				}
				return nil, nil, false
			})
			d := e.queue("svc_app", nil)
			updates, unsub := e.o.Subscribe(e.org, d.ID)
			defer unsub()
			var streamed strings.Builder
			for u := range updates {
				streamed.Write(u.BuildLog)
			}
			e.wait(d.ID, core.DeployLive)
			log := storedLog(t, e, d.ID)
			if log != streamed.String() {
				t.Fatalf("streamed %q, stored %q", streamed.String(), log)
			}
			pullReq, healthReq := e.agents.cmds("pull")[0].msg.GetPull(), e.agents.cmds("health")[0].msg.GetHealth()
			if !pullReq.GetProgress() || !healthReq.GetStreamOutput() || !contains(healthReq.GetRedact(), secretValue) {
				t.Fatalf("pull %v, health %v", pullReq, healthReq)
			}
			inst := shortInstance(e.instances(d.ID)[0].ID)
			for _, want := range []string{
				"==> Deploy\nStarting 1 instance(s) of " + e.dep(d.ID).Image,
				"Pulling " + e.dep(d.ID).Image + " on node node1…\n  1/2 layers complete, 1.0 MB of 2.0 MB downloaded\n  Digest: sha256:abc\nPulled ",
				"Creating instance " + inst + " on node node1…\nStarted container ctr-ins_",
				"pass its health check (" + tc.probe + " on port",
				"[" + inst + "] " + tc.output,
				"[" + inst + "] POSTGRES_PASSWORD=***\n",
				"[" + inst + "] partial line without newline\nInstance " + inst + " is healthy (",
				"==> Live\nDeployment is live.\n",
			} {
				if !strings.Contains(log, want) {
					t.Fatalf("log has no %q:\n%s", want, log)
				}
			}
			for _, f := range secretForms {
				if strings.Contains(log, strings.TrimSuffix(f, "%21")) {
					t.Fatalf("secret form %q in log:\n%s", f, log)
				}
			}
		})
	}
}

// An agent without the feature sends no DEPLOY chunks: the log still has the panel's lines and
// nothing waits for chunks that never come.
func TestDeploymentLogOldAgent(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_app", nil)
	start := time.Now()
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("deployment took %s", took)
	}
	log := storedLog(t, e, d.ID)
	for _, want := range []string{"==> Deploy\n", "Pulling nginx:1.27 on node node1…\nPulled nginx:1.27 on node node1 in ", "Started container ", "is healthy (", "==> Live\n"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log has no %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "] ") {
		t.Fatalf("container output without an agent sending any:\n%s", log)
	}
}

func TestDeploymentLogCrash(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_app", nil)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() == nil {
			return nil, nil, false
		}
		e.agents.emit(m.RequestId, deployChunk("connecting to db...\n"))
		e.agents.emit(m.RequestId, deployChunk("Error: connect ECONNREFUSED 10.0.0.5:5432\n"))
		e.agents.emit(m.RequestId, eofChunk())
		res := okRes(m)
		res.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Detail: "container is not running: exited with code 1"}}
		return res, nil, true
	})
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployFailed)
	log := storedLog(t, e, d.ID)
	inst := shortInstance(e.instances(d.ID)[0].ID)
	want := "[" + inst + "] Error: connect ECONNREFUSED 10.0.0.5:5432\nInstance " + inst + " failed its health check after "
	if !strings.Contains(log, want) || !strings.Contains(log, "container is not running: exited with code 1\n==> Failed\nInstance ") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestDeploymentLogPullFailure(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_app", nil)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() == nil {
			return nil, nil, false
		}
		e.agents.emit(m.RequestId, eofChunk())
		return &agentpb.CommandResult{RequestId: m.RequestId, Error: "pull nginx:1.27: manifest unknown"}, nil, true
	})
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployFailed)
	log := storedLog(t, e, d.ID)
	if !strings.Contains(log, "Pull failed after ") || !strings.Contains(log, "manifest unknown\n==> Failed\n") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestLinePrefixer(t *testing.T) {
	p := &linePrefixer{prefix: []byte("[a] "), atStart: true}
	var out strings.Builder
	for _, c := range []string{"one\ntw", "o\n", "three\nfour\n"} {
		out.Write(p.apply([]byte(c)))
	}
	if out.String() != "[a] one\n[a] two\n[a] three\n[a] four\n" {
		t.Fatalf("%q", out.String())
	}
}

type assertPersistedHook struct {
	st     store.Store
	mu     sync.Mutex
	seen   strings.Builder
	failed string
}

func (h *assertPersistedHook) PublishBuild(orgID, deploymentID string, chunk []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen.Write(chunk)
	stored, err := h.st.Org(orgID).BuildLog(context.Background(), deploymentID)
	if err != nil {
		if h.failed == "" {
			h.failed = "BuildLog read error: " + err.Error()
		}
		return
	}
	wantPrefix := h.seen.String()
	if !strings.HasPrefix(string(stored), wantPrefix) {
		if h.failed == "" {
			h.failed = "published bytes not yet persisted: stored=" + string(stored) + " wantPrefix=" + wantPrefix
		}
	}
}

func TestBuildLogPersistedBeforeHubPublish(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_app", func(s *core.Service) {
		s.Health.Path = "/healthz"
	})
	hook := &assertPersistedHook{st: e.st}
	e.o.SetBuildLogHook(hook)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			e.agents.emit(m.RequestId, deployChunk("layer 1\n"))
			e.agents.emit(m.RequestId, deployChunk("layer 2\n"))
			e.agents.emit(m.RequestId, eofChunk())
		}
		return nil, nil, false
	})
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)

	hook.mu.Lock()
	failed := hook.failed
	seen := hook.seen.String()
	hook.mu.Unlock()
	if failed != "" {
		t.Fatal(failed)
	}
	if stored := storedLog(t, e, d.ID); stored != seen {
		t.Fatalf("stored != published:\n--- stored ---\n%s\n--- published ---\n%s", stored, seen)
	}
}

type statusCheckOrgStore struct {
	store.OrgStore
	onStatus func(next core.DeployStatus, logBefore string)
}

func (s *statusCheckOrgStore) UpdateDeploymentStatus(ctx context.Context, id string, from, to core.DeployStatus, errMsg string, at time.Time) error {
	if s.onStatus != nil {
		b, _ := s.OrgStore.BuildLog(ctx, id)
		s.onStatus(to, string(b))
	}
	return s.OrgStore.UpdateDeploymentStatus(ctx, id, from, to, errMsg, at)
}

func TestTerminalStatusFlushesLogsBeforeStatusUpdate(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, 1)
	e.service("svc_app", nil)

	// 1. Live transition via r.to flushes buffered logs BEFORE UpdateDeploymentStatus(..., DeployLive).
	dLive := &core.Deployment{ServiceID: "svc_app", EnvironmentID: e.env, Status: core.DeploySwitching}
	if err := e.st.Org(e.org).CreateDeployment(ctx, dLive); err != nil {
		t.Fatal(err)
	}
	var seenBeforeLive string
	osLive := &statusCheckOrgStore{
		OrgStore: e.st.Org(e.org),
		onStatus: func(next core.DeployStatus, logBefore string) {
			if next == core.DeployLive {
				seenBeforeLive = logBefore
			}
		},
	}
	rLive := &run{o: e.o, os: osLive, dep: dLive, status: core.DeploySwitching, red: NewRedactor()}
	rLive.appendLog(ctx, []byte("pre-live buffered line\n"))
	if err := rLive.to(ctx, core.DeployLive, "Deployment is live."); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seenBeforeLive, "pre-live buffered line\n") {
		t.Fatalf("logs were truncated when DeployLive was recorded: got %q", seenBeforeLive)
	}
	if after := storedLog(t, e, dLive.ID); !strings.Contains(after, "==> Live\nDeployment is live.\n") {
		t.Fatalf("final live log missing Live banner: %q", after)
	}

	// 2. Failure transition via r.fail flushes buffered logs BEFORE UpdateDeploymentStatus(..., DeployFailed).
	dFail := &core.Deployment{ServiceID: "svc_app", EnvironmentID: e.env, Status: core.DeployStarting}
	if err := e.st.Org(e.org).CreateDeployment(ctx, dFail); err != nil {
		t.Fatal(err)
	}
	var seenBeforeFail string
	osFail := &statusCheckOrgStore{
		OrgStore: e.st.Org(e.org),
		onStatus: func(next core.DeployStatus, logBefore string) {
			if next == core.DeployFailed {
				seenBeforeFail = logBefore
			}
		},
	}
	rFail := &run{o: e.o, os: osFail, dep: dFail, status: core.DeployStarting, red: NewRedactor()}
	rFail.appendLog(ctx, []byte("pre-fail buffered line\n"))
	rFail.fail(errors.New("boom"))
	if !strings.Contains(seenBeforeFail, "pre-fail buffered line\n") {
		t.Fatalf("logs were truncated when DeployFailed was recorded: got %q", seenBeforeFail)
	}
	if after := storedLog(t, e, dFail.ID); !strings.Contains(after, "==> Failed\nBoom.\n") {
		t.Fatalf("final failed log missing Failed banner: %q", after)
	}
}
