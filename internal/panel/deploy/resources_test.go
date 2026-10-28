package deploy

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
)

func TestResourceHookFailureStopsDeployment(t *testing.T) {
	var called atomic.Int32
	e := newTestEnv(t, 1, func(c *Config) {
		c.ReconcileResources = func(ctx context.Context, dep *core.Deployment, s *core.Service, env *core.Environment, cfg *berthjson.Config, warn func(string)) error {
			called.Add(1)
			return errors.New("resource declarations: required binding unavailable")
		}
	})
	jobGitService(e, nil)
	buildWith(e, `{"capabilities":["kv"],"predeploy":["true"]}`, nil)
	d := e.queue("svc_app", nil)
	failed := e.wait(d.ID, core.DeployFailed)
	if called.Load() != 1 || !strings.Contains(failed.Error, "required binding unavailable") || len(e.agents.cmds("run")) > 0 || len(e.agents.cmds("job")) > 0 {
		t.Fatalf("hook failure not propagated: %v", failed)
	}
	cfg, err := DeploymentJobConfig(context.Background(), e.st.Org(e.org), d.ID)
	if err != nil || !cfg.HasResources() {
		t.Fatal("configuration not recorded before hook", err)
	}
}
func TestResourcesNotReappliedOnRollback(t *testing.T) {
	var called atomic.Int32
	e := newTestEnv(t, 1, func(c *Config) {
		c.ReconcileResources = func(ctx context.Context, dep *core.Deployment, s *core.Service, env *core.Environment, cfg *berthjson.Config, warn func(string)) error {
			called.Add(1)
			return nil
		}
	})
	jobGitService(e, nil)
	buildWith(e, `{"capabilities":["kv"]}`, nil)
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	rb := e.queue("svc_app", func(x *core.Deployment) { x.RollbackOf = d.ID; x.Trigger = "rollback" })
	e.wait(rb.ID, core.DeployLive)
	e.settle()
	reused := e.queue("svc_app", func(x *core.Deployment) { x.Image = e.dep(d.ID).Image })
	e.wait(reused.ID, core.DeployLive)
	if called.Load() != 1 {
		t.Fatal("rollback or image reuse reapplied declarations", called.Load())
	}
}
func TestResourceDeclarationsNeedManager(t *testing.T) {
	e := newTestEnv(t, 1)
	jobGitService(e, nil)
	buildWith(e, `{"capabilities":["kv"]}`, nil)
	d := e.queue("svc_app", nil)
	failed := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(failed.Error, "resource manager is unavailable") {
		t.Fatal(failed.Error)
	}
}

func TestPromotionReconcilesDestinationResources(t *testing.T) {
	seen := make(chan string, 4)
	e := newTestEnv(t, 1, func(c *Config) {
		c.ReconcileResources = func(ctx context.Context, dep *core.Deployment, s *core.Service, env *core.Environment, cfg *berthjson.Config, warn func(string)) error {
			if dep.EnvironmentID != env.ID || !cfg.HasResources() {
				return errors.New("wrong resource context")
			}
			seen <- env.ID
			return nil
		}
	})
	preview := &core.Environment{ID: "env_resource_preview", ProjectID: e.proj, Name: "manual-preview", Kind: core.EnvPreview, Status: core.EnvActive}
	if err := e.st.Org(e.org).CreateEnvironment(context.Background(), preview); err != nil {
		t.Fatal(err)
	}
	jobGitService(e, nil)
	buildWith(e, `{"capabilities":["kv"],"queues":[{"name":"jobs"}],"buckets":[{"name":"uploads"}]}`, nil)
	source := e.queue("svc_app", func(d *core.Deployment) { d.EnvironmentID = preview.ID; d.CommitSHA = strings.Repeat("a", 40) })
	e.wait(source.ID, core.DeployLive)
	e.settle()
	if got := <-seen; got != preview.ID {
		t.Fatalf("preview hook environment %s", got)
	}
	promoted := e.queue("svc_app", func(d *core.Deployment) {
		d.RollbackOf = source.ID
		d.Image = e.dep(source.ID).Image
		d.Trigger = "promote"
	})
	e.wait(promoted.ID, core.DeployLive)
	e.settle()
	select {
	case got := <-seen:
		if got != e.env {
			t.Fatalf("promotion hook environment %s, want %s", got, e.env)
		}
	default:
		t.Fatal("promotion skipped resources")
	}
	cfg, err := DeploymentJobConfig(context.Background(), e.st.Org(e.org), promoted.ID)
	if err != nil || len(cfg.Queues) != 1 || len(cfg.Buckets) != 1 {
		t.Fatal("promotion did not inherit resource config", err)
	}
	rb := e.queue("svc_app", func(d *core.Deployment) { d.RollbackOf = promoted.ID; d.Trigger = "rollback" })
	e.wait(rb.ID, core.DeployLive)
	e.settle()
	select {
	case <-seen:
		t.Fatal("rollback reapplied declarations")
	default:
	}
}
