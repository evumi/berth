package deploy

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
)

// A wake from scale to zero used to run the predeploy command (migrations) before the visitor
// got an answer, every time.
func TestWakeRunsPredeployOnlyWhenSettingsChanged(t *testing.T) {
	type step func(*testing.T, *tenv)
	at := time.Minute
	setKey := func(by, service, key, val string) step {
		return func(t *testing.T, e *tenv) {
			at += time.Minute
			v := &core.Variable{
				ID: "var_" + service + "_" + key, OrgID: e.org, ProjectID: e.proj,
				EnvironmentID: e.env, ServiceID: service, Key: key,
				UpdatedBy: by, UpdatedAt: e.o.cfg.Now().Add(at),
			}
			if err := e.secrets.(*secrets.Box).EncryptVariable(context.Background(), v, []byte(val)); err != nil {
				t.Fatal(err)
			}
			if err := e.st.Org(e.org).SetVariable(context.Background(), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	set := func(by, service, val string) step {
		return setKey(by, service, "DATABASE_URL", val)
	}
	removeKey := func(key string) step {
		return func(t *testing.T, e *tenv) {
			os := e.st.Org(e.org)
			vars, err := os.Variables(context.Background(), e.env)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range vars {
				if v.Key == key {
					if err := os.DeleteVariable(context.Background(), v.ID); err != nil {
						t.Fatal(err)
					}
					return
				}
			}
			t.Fatalf("variable %s not found in %+v", key, vars)
		}
	}
	setOrg := func(previews bool, val string) step {
		return func(t *testing.T, e *tenv) {
			at += time.Minute
			v := &core.OrgVariable{
				OrgID: e.org, Key: "DATABASE_URL", Production: !previews, Previews: previews,
				UpdatedBy: "usr_1", UpdatedAt: e.o.cfg.Now().Add(at),
			}
			if err := e.secrets.(*secrets.Box).EncryptOrgVariable(context.Background(), v, []byte(val)); err != nil {
				t.Fatal(err)
			}
			if err := e.st.Org(e.org).SetOrgVariable(context.Background(), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	setFile := func(path, content string) step {
		return func(t *testing.T, e *tenv) {
			f := &core.ServiceFile{
				OrgID: e.org, ProjectID: e.proj, EnvironmentID: e.env, ServiceID: "svc_app",
				Path: path, Mode: 0o444, UID: 65534,
			}
			if err := e.secrets.(*secrets.Box).EncryptServiceFile(context.Background(), f, []byte(content)); err != nil {
				t.Fatal(err)
			}
			if err := e.st.Org(e.org).SetServiceFile(context.Background(), f); err != nil {
				t.Fatal(err)
			}
		}
	}
	deleteFile := func(path string) step {
		return func(t *testing.T, e *tenv) {
			os := e.st.Org(e.org)
			files, err := os.ServiceFiles(context.Background(), e.env, "svc_app")
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				if f.Path == path {
					if err := os.DeleteServiceFile(context.Background(), f.ID); err != nil {
						t.Fatal(err)
					}
					return
				}
			}
			t.Fatalf("service file %s not found", path)
		}
	}
	for _, tt := range []struct {
		name           string
		before, change step // the first deployment, and the first wake
		want           int  // predeploy runs after the first deployment's
	}{
		{name: "nothing changed", before: set("usr_1", "svc_app", "postgres://a"), want: 0},
		{name: "someone set the service's variable", change: set("usr_1", "svc_app", "postgres://a"), want: 1},
		{name: "someone changed the service's variable", before: set("usr_1", "svc_app", "postgres://a"), change: set("usr_1", "svc_app", "postgres://b"), want: 1},
		{name: "someone changed an environment variable", change: set("usr_1", "", "postgres://env"), want: 1},
		{name: "someone deleted the service's variable", before: set("usr_1", "svc_app", "postgres://a"), change: removeKey("DATABASE_URL"), want: 1},
		{name: "another service's variable", change: set("usr_1", "svc_other", "postgres://other"), want: 0},
		{name: "another service's variable is gone", before: set("usr_1", "svc_other", "postgres://other"), change: removeKey("DATABASE_URL"), want: 0},
		{name: "the platform rewrote a link variable with the same value", before: set("", "svc_app", "postgres://a"), change: set("", "svc_app", "postgres://a"), want: 0},
		{name: "the platform rewrote a link variable with a new value", before: set("", "svc_app", "postgres://a"), change: set("", "svc_app", "postgres://b"), want: 1},
		{name: "an object storage binding variable changed", before: setKey("", "svc_app", "S3_BUCKET", "bucket-a"), change: setKey("", "svc_app", "S3_BUCKET", "bucket-b"), want: 1},
		{name: "an organization variable", change: setOrg(false, "postgres://org"), want: 1},
		{name: "an organization variable for previews", change: setOrg(true, "postgres://org-preview"), want: 0},
		{name: "a config file unchanged", before: setFile("/app/config.yml", "a: 1\n"), want: 0},
		{name: "a config file added", change: setFile("/app/config.yml", "a: 1\n"), want: 1},
		{name: "a config file edited", before: setFile("/app/config.yml", "a: 1\n"), change: setFile("/app/config.yml", "a: 2\n"), want: 1},
		{name: "a config file deleted", before: setFile("/app/config.yml", "a: 1\n"), change: deleteFile("/app/config.yml"), want: 1},
		{name: "the panel restarted", change: func(_ *testing.T, e *tenv) { e.o.predeployed.Clear() }, want: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			e := newSQLiteEnv(t)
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
