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

func TestDuckDBHandoffMissingSettingsStartsNothing(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = duckSecrets{}
	e.start()
	e.service("svc_analytics", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceImage, Image: "ghcr.io/evumi/evumi@sha256:ba23a68a5283a8bb5d32221b5c0e4f9afbc8b5d1e2d88a1688983c2e4ae00f60"}
		s.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Handoff: "evumi-v1", Storage: "local"}
		s.Command = []string{"bun", "--smol", "run", "apps/analytics/src/index.ts"}
		s.VolumeOverlap = true
		s.Replicas = 1
		s.Strategy = core.StrategyBlueGreen
		s.Health.Path = "/_evumi/ready"
		s.StopGrace = 60
		s.Volumes = []core.Volume{{Name: "analytics", MountPath: "/data/analytics"}}
	})
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "ownership settings") {
		t.Fatalf("unexpected error %q", d.Error)
	}
	if len(e.agents.cmds("run")) != 0 {
		t.Fatal("candidate started without handoff settings")
	}
}

func TestDuckDBHandoffDeployAndRollbackGuard(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = duckSecrets{vars: map[string]string{"EVUMI_HANDOFF": "1", "EVUMI_HANDOFF_COMPATIBILITY": "evumi-0.2.10", "EVUMI_HANDOFF_BOOTSTRAP": "1", "INTERNAL_API_SECRET": strings.Repeat("s", 32)}}
	e.start()
	e.service("svc_analytics", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceImage, Image: "ghcr.io/evumi/evumi@sha256:ba23a68a5283a8bb5d32221b5c0e4f9afbc8b5d1e2d88a1688983c2e4ae00f60"}
		s.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Handoff: "evumi-v1", Storage: "local"}
		s.Command = []string{"bun", "--smol", "run", "apps/analytics/src/index.ts"}
		s.VolumeOverlap = true
		s.Replicas = 1
		s.Strategy = core.StrategyBlueGreen
		s.Health.Path = "/_evumi/ready"
		s.StopGrace = 60
		s.Volumes = []core.Volume{{Name: "analytics", MountPath: "/data/analytics"}}
	})
	for _, key := range []string{"EVUMI_HANDOFF", "EVUMI_HANDOFF_COMPATIBILITY", "EVUMI_HANDOFF_BOOTSTRAP", "INTERNAL_API_SECRET"} {
		if err := e.st.Org(e.org).SetVariable(context.Background(), &core.Variable{ID: "var_" + key, OrgID: e.org, ProjectID: e.proj, EnvironmentID: e.env, Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	first := e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	// A historical deployment from a non-protocol image must fail before any new run.
	if err := e.st.Org(e.org).SetDeploymentImage(context.Background(), first.ID, "ghcr.io/evumi/evumi:0.2.7", "", ""); err != nil {
		t.Fatal(err)
	}
	before := len(e.agents.cmds("run"))
	failed := e.wait(e.queue("svc_analytics", func(d *core.Deployment) { d.RollbackOf = first.ID; d.Trigger = "rollback" }).ID, core.DeployFailed)
	if !strings.Contains(failed.Error, "unreviewed previous image") || len(e.agents.cmds("run")) != before {
		t.Fatalf("unsafe rollback ran: %s", failed.Error)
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
	svc := e.service("svc_cleanup", func(s *core.Service) { s.StopGrace = 60 })
	os := &cleanupContextStore{OrgStore: e.st.Org(e.org)}
	inst := &core.Instance{ID: "ins_cleanup", OrgID: e.org, ServiceID: svc.ID, EnvironmentID: e.env, NodeID: "node1", ContainerID: "ctr-cleanup", State: core.InstanceHealthy}
	if err := os.CreateInstance(context.Background(), inst); err != nil {
		t.Fatal(err)
	}
	e.agents.setHook(func(_ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if msg.GetStop() != nil {
			time.Sleep(10100 * time.Millisecond)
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

// Moving an evumi-v1 analytics service to the lease protocol stops the single-node writer
// before the first lease writer starts, even though the service asks for an overlapping
// strategy: the old writer knows nothing of the lease.
func TestDuckDBLeaseUpgradeStopsTheSingleNodeWriterFirst(t *testing.T) {
	const leaseImage = "ghcr.io/evumi/evumi@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	prev := duckdb.ReviewedLeaseImages
	duckdb.ReviewedLeaseImages = []string{leaseImage}
	t.Cleanup(func() { duckdb.ReviewedLeaseImages = prev })
	e := newTestEnv(t, 1)
	e.stop()
	e.secrets = duckSecrets{vars: map[string]string{"EVUMI_HANDOFF": "1", "EVUMI_OWNERSHIP": "redis", "EVUMI_HANDOFF_COMPATIBILITY": "evumi-0.2.10", "EVUMI_HANDOFF_BOOTSTRAP": "1",
		"INTERNAL_API_SECRET": strings.Repeat("s", 32), duckdb.AccessKeyIDKey: "key-id", duckdb.SecretAccessKeyKey: "key-secret"}}
	e.start()
	svc := e.service("svc_analytics", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceImage, Image: "ghcr.io/evumi/evumi@sha256:ba23a68a5283a8bb5d32221b5c0e4f9afbc8b5d1e2d88a1688983c2e4ae00f60"}
		s.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Handoff: "evumi-v1", Storage: "local"}
		s.Command = duckdb.AnalyticsCommand
		s.VolumeOverlap = true
		s.Replicas = 1
		s.Strategy = core.StrategyBlueGreen
		s.Health.Path = "/_evumi/ready"
		s.StopGrace = 60
		s.Volumes = []core.Volume{{Name: "analytics", MountPath: "/data/analytics"}}
	})
	for _, key := range []string{"EVUMI_HANDOFF", "EVUMI_OWNERSHIP", "EVUMI_HANDOFF_COMPATIBILITY", "EVUMI_HANDOFF_BOOTSTRAP", "INTERNAL_API_SECRET"} {
		if err := e.st.Org(e.org).SetVariable(context.Background(), &core.Variable{ID: "var_" + key, OrgID: e.org, ProjectID: e.proj, EnvironmentID: e.env, Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	e.settle()

	svc.Source.Image = leaseImage
	svc.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Handoff: duckdb.LeaseHandoff, Storage: core.DuckDBStorageR2,
		R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Prefix: "evumi"}}
	svc.Volumes, svc.VolumeOverlap, svc.Stateful = nil, false, false
	if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	d := e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	if !strings.Contains(e.events(d.ID), "(recreate strategy)") {
		t.Fatalf("not recreated:\n%s", e.events(d.ID))
	}
	kinds := e.agents.kinds()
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
		t.Fatalf("the old writer must stop before the lease writer runs: %v", kinds)
	}
	e.settle()
	// Once a lease image is live, later deployments overlap again.
	e.agents.reset()
	d = e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
	if !strings.Contains(e.events(d.ID), "(bluegreen strategy)") {
		t.Fatalf("recreated a lease writer:\n%s", e.events(d.ID))
	}
}

// A hand-installed analytics started from a release tag and adopted onto evumi-v1 has its tag
// pinned to the digest the release pushed. Its first deployment hands over from the tag-started
// instance (the same image); another tag is still refused.
func TestDuckDBHandoffAdoptedFromReleaseTag(t *testing.T) {
	for name, tc := range map[string]struct {
		tag  string
		want core.DeployStatus
	}{"same release": {"ghcr.io/evumi/evumi:0.2.21", core.DeployLive}, "other release": {"ghcr.io/evumi/evumi:0.2.19", core.DeployFailed}} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.stop()
			e.secrets = duckSecrets{vars: map[string]string{"EVUMI_HANDOFF": "1", "EVUMI_HANDOFF_COMPATIBILITY": "evumi-0.2.21", "EVUMI_HANDOFF_BOOTSTRAP": "0", "INTERNAL_API_SECRET": strings.Repeat("s", 32), duckdb.AnalyticsDataDirKey: "/data/analytics"}}
			e.start()
			e.service("svc_analytics", func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceImage, Image: tc.tag}
				s.Command = []string{"bun", "--smol", "run", "apps/analytics/src/index.ts"}
				s.VolumeOverlap, s.Replicas, s.Strategy, s.Health.Path, s.StopGrace = true, 1, core.StrategyBlueGreen, "/_evumi/ready", 60
				s.Volumes = []core.Volume{{Name: "analytics-data", MountPath: "/data/analytics"}}
			})
			for _, key := range []string{"EVUMI_HANDOFF", "EVUMI_HANDOFF_COMPATIBILITY", "EVUMI_HANDOFF_BOOTSTRAP", "INTERNAL_API_SECRET"} {
				if err := e.st.Org(e.org).SetVariable(context.Background(), &core.Variable{ID: "var_" + key, OrgID: e.org, ProjectID: e.proj, EnvironmentID: e.env, Key: key}); err != nil {
					t.Fatal(err)
				}
			}
			e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
			svc, err := e.st.Org(e.org).Service(context.Background(), "svc_analytics")
			if err != nil {
				t.Fatal(err)
			}
			svc.Source.Image = duckdb.ReleaseDigests["ghcr.io/evumi/evumi:0.2.21"]
			svc.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Handoff: "evumi-v1", Storage: core.DuckDBStorageLocal}
			if err := e.st.Org(e.org).UpdateService(context.Background(), svc); err != nil {
				t.Fatal(err)
			}
			before := len(e.agents.cmds("run"))
			d := e.wait(e.queue("svc_analytics", nil).ID, tc.want)
			if tc.want == core.DeployFailed && (!strings.Contains(d.Error, "unreviewed previous image") || len(e.agents.cmds("run")) != before) {
				t.Fatalf("overlap with another image: %q", d.Error)
			}
		})
	}
}

// Mid-upgrade (EVUMI_OWNERSHIP=redis in the project), the evumi-v1 analytics still on its
// volume starts with the lease setting blanked, and the app deploys only a lease image: an
// older one would run the lease unreviewed or fork the replicated control database.
func TestEvumiMidUpgradeDeploys(t *testing.T) {
	vars := map[string]string{"EVUMI_HANDOFF": "1", "EVUMI_HANDOFF_COMPATIBILITY": "evumi-0.2.21", "EVUMI_HANDOFF_BOOTSTRAP": "0",
		"INTERNAL_API_SECRET": strings.Repeat("s", 32), duckdb.OwnershipKey: "redis"}
	t.Run("analytics", func(t *testing.T) {
		e := newTestEnv(t, 1)
		e.stop()
		e.secrets = duckSecrets{vars: vars}
		e.start()
		e.service("svc_analytics", func(s *core.Service) {
			s.Source = core.Source{Type: core.SourceImage, Image: duckdb.ReleaseDigests["ghcr.io/evumi/evumi:0.2.21"]}
			s.DuckDB = &core.DuckDB{MountPath: "/data/analytics", Handoff: "evumi-v1", Storage: core.DuckDBStorageLocal}
			s.Command = duckdb.AnalyticsCommand
			s.VolumeOverlap, s.Replicas, s.Strategy, s.Health.Path, s.StopGrace = true, 1, core.StrategyBlueGreen, "/_evumi/ready", 60
			s.Volumes = []core.Volume{{Name: "analytics-data", MountPath: "/data/analytics"}}
		})
		for _, key := range []string{"EVUMI_HANDOFF", "EVUMI_HANDOFF_COMPATIBILITY", "EVUMI_HANDOFF_BOOTSTRAP", "INTERNAL_API_SECRET"} {
			if err := e.st.Org(e.org).SetVariable(context.Background(), &core.Variable{ID: "var_" + key, OrgID: e.org, ProjectID: e.proj, EnvironmentID: e.env, Key: key}); err != nil {
				t.Fatal(err)
			}
		}
		e.wait(e.queue("svc_analytics", nil).ID, core.DeployLive)
		runs := e.agents.cmds("run")
		if env := runs[len(runs)-1].msg.GetRun().Env; env[duckdb.OwnershipKey] != "" || env["EVUMI_HANDOFF"] != "1" {
			t.Fatalf("EVUMI_OWNERSHIP=%q EVUMI_HANDOFF=%q", env[duckdb.OwnershipKey], env["EVUMI_HANDOFF"])
		}
	})
	for name, tc := range map[string]struct {
		image string
		want  core.DeployStatus
	}{"older image": {"ghcr.io/evumi/evumi:0.2.21", core.DeployFailed}, "lease image": {duckdb.InstanceAliasImages[0], core.DeployLive}} {
		t.Run("app "+name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			e.stop()
			e.secrets = duckSecrets{vars: vars}
			e.start()
			e.service("svc_app", func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceImage, Image: tc.image}
				s.Integration = "evumi"
			})
			d := e.wait(e.queue("svc_app", nil).ID, tc.want)
			if tc.want == core.DeployFailed && (!strings.Contains(d.Error, "multi-node") || len(e.agents.cmds("run")) != 0) {
				t.Fatalf("older app started: %q", d.Error)
			}
		})
	}
}
