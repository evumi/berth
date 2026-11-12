package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/store"
)

type duckSecrets struct {
	fakeSecrets
	vars map[string]string
}

func (s duckSecrets) Resolve(ctx context.Context, os store.OrgStore, env, svc string) (map[string]string, []string, error) {
	out := map[string]string{duckdb.StorageKey: "user-value"}
	for k, v := range s.vars {
		out[k] = v
	}
	return out, nil, nil
}

func duckService(s *core.Service) {
	s.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Storage: core.DuckDBStorageR2,
		R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Prefix: "evumi"}}
	s.Volumes = []core.Volume{{Name: "analytics", MountPath: "/data/analytics"}}
	s.Stateful, s.Strategy = true, core.StrategyRecreate
}

func TestDuckDBR2NeedsCredentialsInProduction(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = duckSecrets{}
	e.start()
	e.service("svc_analytics", duckService)
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, duckdb.SecretAccessKeyKey) {
		t.Fatalf("error %q does not name the missing credentials", d.Error)
	}
	if len(e.agents.cmds("run")) != 0 {
		t.Fatal("a container started without the bucket credentials")
	}
}

func TestDuckDBR2Env(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = duckSecrets{vars: map[string]string{duckdb.AccessKeyIDKey: "key-id", duckdb.SecretAccessKeyKey: "key-secret"}}
	e.start()
	e.service("svc_analytics", duckService)
	e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	runs := e.agents.cmds("run")
	if len(runs) == 0 {
		t.Fatal("no container started")
	}
	env := runs[0].msg.GetRun().Env
	for k, want := range map[string]string{duckdb.StorageKey: "s3", duckdb.DataDirKey: "/data/analytics", duckdb.BucketKey: "bkt",
		duckdb.PrefixKey: "evumi/production", duckdb.AccessKeyIDKey: "key-id", duckdb.SecretAccessKeyKey: "key-secret"} {
		if env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
}

func handoffService(s *core.Service) {
	s.Source = core.Source{Type: core.SourceImage, Image: "example/analytics:1"}
	s.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Writer: duckdb.WriterHandoff, Storage: "local"}
	s.VolumeOverlap, s.Replicas, s.Strategy, s.Health.Path, s.StopGrace = true, 1, core.StrategyBlueGreen, "/ready", 60
	s.Volumes = []core.Volume{{Name: "analytics", MountPath: "/data/analytics"}}
}

// The agent is asked to verify the protocol on every app container, and the deployment records
// it, so the next one overlaps.
func TestDuckDBWriterVerifiedAndRecorded(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_analytics", handoffService)
	first := e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	for _, s := range e.agents.cmds("run") {
		if w := s.msg.GetRun().GetRequiredWriter(); w != duckdb.WriterHandoff {
			t.Fatalf("required writer %q", w)
		}
	}
	if first.Writer != duckdb.WriterHandoff {
		t.Fatalf("deployment writer %q", first.Writer)
	}
	e.settle()
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	if !strings.Contains(e.events(d.ID), "(bluegreen strategy)") {
		t.Fatalf("a verified predecessor did not overlap:\n%s", e.events(d.ID))
	}
}

// An agent that does not echo the protocol (older than the check) never checked the label.
func TestDuckDBWriterUnverifiedFails(t *testing.T) {
	e := newTestEnv(t, 1)
	e.agents.setHook(func(_ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if r := msg.GetRun(); r != nil {
			res := okRes(msg)
			res.Result = &agentpb.CommandResult_Run{Run: &agentpb.RunContainerResult{ContainerId: "ctr-" + r.InstanceId, BackendAddr: "127.0.0.1:39999"}}
			return res, nil, true
		}
		return nil, nil, false
	})
	e.service("svc_analytics", handoffService)
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "writer label") || d.Writer != "" {
		t.Fatalf("error %q writer %q", d.Error, d.Writer)
	}
}

// A running writer that was never verified under the protocol (a single writer, or a
// deployment from before the check) stops before the first protocol writer starts.
func TestDuckDBWriterUnverifiedPredecessorRecreates(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.start()
	svc := e.service("svc_analytics", func(s *core.Service) {
		handoffService(s)
		s.DuckDB.Writer = ""
		s.VolumeOverlap, s.Strategy, s.Stateful = false, core.StrategyRecreate, true
	})
	e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	e.settle()
	handoffService(svc)
	svc.Stateful = false
	if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	if !strings.Contains(e.events(d.ID), "(recreate strategy)") {
		t.Fatalf("not recreated:\n%s", e.events(d.ID))
	}
	assertStopBeforeRun(t, e.agents.kinds())
}

func assertStopBeforeRun(t *testing.T, kinds []string) {
	t.Helper()
	stop, run := -1, -1
	for i, k := range kinds {
		if k == "stop" && stop < 0 {
			stop = i
		}
		if k == "run" && run < 0 {
			run = i
		}
	}
	if stop < 0 || run < 0 || stop > run {
		t.Fatalf("the old writer must stop before the new one runs: %v", kinds)
	}
}

// A setting changed after the service was saved is checked again before anything starts.
func TestDuckDBWriterRulesCheckedAtDeploy(t *testing.T) {
	e := newTestEnv(t, 1)
	svc := e.service("svc_analytics", handoffService)
	svc.StopGrace = 5
	if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "stop grace") || len(e.agents.cmds("run")) != 0 {
		t.Fatalf("error %q", d.Error)
	}
}

// The store fake normally ignores cancellation; enforce it for cleanup metadata writes.
type cleanupContextStore struct {
	store.OrgStore
	writeErr error
}

func (s *cleanupContextStore) UpdateInstanceRouting(ctx context.Context, id string, from, to core.InstanceState, weight int) error {
	s.writeErr = ctx.Err()
	if s.writeErr != nil {
		return s.writeErr
	}
	return s.OrgStore.UpdateInstanceRouting(ctx, id, from, to, weight)
}

func TestHandoffCleanupMetadataBudgetStartsAfterStop(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.o.cfg.CleanupWriteBudget = 200 * time.Millisecond // stopped above: nothing else reads it
	svc := e.service("svc_cleanup", func(s *core.Service) { s.StopGrace = 60 })
	os := &cleanupContextStore{OrgStore: e.st.Org(e.org)}
	inst := &core.Instance{ID: "ins_cleanup", OrgID: e.org, ServiceID: svc.ID, EnvironmentID: e.env, NodeID: "node1", ContainerID: "ctr-cleanup", State: core.InstanceHealthy}
	if err := os.CreateInstance(context.Background(), inst); err != nil {
		t.Fatal(err)
	}
	e.agents.setHook(func(_ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if msg.GetStop() != nil {
			time.Sleep(e.o.cfg.CleanupWriteBudget + 100*time.Millisecond) // a budget started before the stop would be spent
			return okRes(msg), nil, true
		}
		return nil, nil, false
	})
	r := &run{o: e.o, os: os, svc: svc, newInsts: []*core.Instance{inst}}
	r.cleanupNew(core.InstanceFailed)
	if os.writeErr != nil {
		t.Fatalf("cleanup used expired metadata context: %v", os.writeErr)
	}
}

// Moving a handoff-v1 service to lease-v1 stops the old writer before the first lease writer
// starts, even though the service asks for an overlapping strategy: the old writer knows nothing
// of the lease. Once a lease deployment is live, later ones overlap again.
func TestDuckDBLeaseUpgradeStopsTheOldWriterFirst(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = duckSecrets{vars: map[string]string{duckdb.AccessKeyIDKey: "key-id", duckdb.SecretAccessKeyKey: "key-secret"}}
	e.start()
	svc := e.service("svc_analytics", handoffService)
	e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	e.settle()

	svc.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Writer: duckdb.WriterLease, Storage: core.DuckDBStorageR2,
		R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Prefix: "evumi"}}
	svc.Volumes, svc.VolumeOverlap, svc.Stateful, svc.InstanceAddressing = nil, false, false, true
	if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	if !strings.Contains(e.events(d.ID), "(recreate strategy)") {
		t.Fatalf("not recreated:\n%s", e.events(d.ID))
	}
	assertStopBeforeRun(t, e.agents.kinds())
	runs := e.agents.cmds("run")
	if env := runs[0].msg.GetRun().Env; env[duckdb.InstanceHostKey] != duckdb.InstanceAlias("analytics", runs[0].msg.GetRun().GetInstanceId()) || env[duckdb.StorageKey] != "s3" {
		t.Fatalf("lease env %v", env)
	}
	e.settle()
	e.agents.reset()
	d = e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	if !strings.Contains(e.events(d.ID), "(bluegreen strategy)") {
		t.Fatalf("recreated a lease writer:\n%s", e.events(d.ID))
	}
}
