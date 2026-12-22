package deploy

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A wake from scale to zero used to run the predeploy command (migrations) before the visitor
// got an answer, every time.
func TestWakeRunsPredeployOnlyWhenSettingsChanged(t *testing.T) {
	later := func(by, service string) func(*testing.T, *tenv) {
		return func(t *testing.T, e *tenv) {
			v := &core.Variable{ProjectID: e.proj, EnvironmentID: e.env, ServiceID: service, Key: "DATABASE_URL", Ciphertext: []byte("x"), Nonce: []byte("n"),
				UpdatedBy: by, UpdatedAt: e.o.cfg.Now().Add(time.Minute)}
			if err := e.st.Org(e.org).SetVariable(context.Background(), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *tenv)
		want   int // predeploy runs after the first deployment's
	}{
		{name: "nothing changed", want: 0},
		{name: "someone changed the service's variable", change: later("usr_1", "svc_app"), want: 1},
		{name: "someone changed an environment variable", change: later("usr_1", ""), want: 1},
		{name: "another service's variable", change: later("usr_1", "svc_other"), want: 0},
		{name: "the platform rewrote a link variable", change: later("", "svc_app"), want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			e := newTestEnv(t, 1)
			e.service("svc_other", nil)
			jobGitService(e, func(s *core.Service) {
				s.Kind, s.Port = core.ServiceHTTP, 8080
				s.ScaleToZero = &core.ScaleToZero{Enabled: true, IdleMinutes: 15, WakeTimeoutSecs: 30}
			})
			runs := 0
			buildWith(e, `{"predeploy":["npm","run","migrate"]}`, func(_ *agentpb.RunJob, req string) *agentpb.CommandResult {
				runs++
				e.agents.emit(req, &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_JOB, Eof: true})
				return &agentpb.CommandResult{RequestId: req, Ok: true, Result: &agentpb.CommandResult_RunJob{RunJob: &agentpb.RunJobResult{}}}
			})
			e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
			e.settle()
			if runs != 1 {
				t.Fatalf("the release ran predeploy %d times, want 1", runs)
			}
			if tt.change != nil {
				tt.change(t, e)
			}
			for wake := 1; wake <= 2; wake++ {
				if _, _, err := e.o.SleepService(ctx, e.org, "svc_app"); err != nil {
					t.Fatal(err)
				}
				_, d, err := e.o.WakeService(ctx, e.org, "svc_app", "auto-wake")
				if err != nil {
					t.Fatal(err)
				}
				e.wait(d.ID, core.DeployLive)
				e.settle()
				if wake == 1 && runs != 1+tt.want {
					t.Fatalf("after the first wake predeploy ran %d times, want %d", runs, 1+tt.want)
				}
			}
			// The jobs stay with the version: the next release runs the command again.
			before := runs
			e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
			if runs != before+1 {
				t.Fatalf("a release after waking ran predeploy %d times, want 1", runs-before)
			}
		})
	}
}
