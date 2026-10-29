package deploy

import (
	"context"
	"strings"
	"testing"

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
