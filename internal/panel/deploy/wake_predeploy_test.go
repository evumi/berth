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
	type step func(*testing.T, *tenv)
	at := time.Minute
	set := func(by, service string) step {
		return func(t *testing.T, e *tenv) {
			at += time.Minute
			v := &core.Variable{ID: "var_" + service, ProjectID: e.proj, EnvironmentID: e.env, ServiceID: service, Key: "DATABASE_URL", Ciphertext: []byte("x"), Nonce: []byte("n"),
				UpdatedBy: by, UpdatedAt: e.o.cfg.Now().Add(at)}
			if err := e.st.Org(e.org).SetVariable(context.Background(), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(t *testing.T, e *tenv) {
		os := e.st.Org(e.org)
		vars, err := os.Variables(context.Background(), e.env)
		if err != nil || len(vars) != 1 {
			t.Fatalf("variables %+v, %v", vars, err)
		}
		if err := os.DeleteVariable(context.Background(), vars[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	setOrg := func(previews bool) step {
		return func(t *testing.T, e *tenv) {
			at += time.Minute
			v := &core.OrgVariable{Key: "DATABASE_URL", Ciphertext: []byte("x"), Nonce: []byte("n"), Production: !previews, Previews: previews, UpdatedBy: "usr_1", UpdatedAt: e.o.cfg.Now().Add(at)}
			if err := e.st.Org(e.org).SetOrgVariable(context.Background(), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tt := range []struct {
		name           string
		before, change step // the first deployment, and the first wake
		want           int  // predeploy runs after the first deployment's
	}{
		{name: "nothing changed", before: set("usr_1", "svc_app"), want: 0},
		{name: "someone set the service's variable", change: set("usr_1", "svc_app"), want: 1},
		{name: "someone changed the service's variable", before: set("usr_1", "svc_app"), change: set("usr_1", "svc_app"), want: 1},
		{name: "someone changed an environment variable", change: set("usr_1", ""), want: 1},
		{name: "someone deleted the service's variable", before: set("usr_1", "svc_app"), change: remove, want: 1},
		{name: "another service's variable", change: set("usr_1", "svc_other"), want: 0},
		{name: "another service's variable is gone", before: set("usr_1", "svc_other"), change: remove, want: 0},
		{name: "the platform rewrote a link variable", before: set("", "svc_app"), change: set("", "svc_app"), want: 0},
		{name: "an organization variable", change: setOrg(false), want: 1},
		{name: "an organization variable for previews", change: setOrg(true), want: 0},
		{name: "the panel restarted", change: func(_ *testing.T, e *tenv) { e.o.predeployed.Clear() }, want: 1},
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
			if tt.before != nil {
				tt.before(t, e)
			}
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
				if runs != 1+tt.want {
					t.Fatalf("after wake %d predeploy ran %d times, want %d", wake, runs, 1+tt.want)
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
