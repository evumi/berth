package duckdb

import (
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func r2() *core.DuckDBR2 {
	return &core.DuckDBR2{Bucket: "evumi-data", Endpoint: "acct.r2.cloudflarestorage.com", Prefix: "evumi"}
}

func TestNormalize(t *testing.T) {
	for _, tc := range []struct {
		name  string
		svc   core.Service
		field string // "" = valid
		check func(*testing.T, *core.Service)
	}{
		{name: "defaults add a volume", svc: core.Service{Source: core.Source{Type: core.SourceImage}, DuckDB: &core.DuckDB{}, Replicas: 3, Strategy: core.StrategyRolling},
			check: func(t *testing.T, s *core.Service) {
				if s.DuckDB.MountPath != DefaultMountPath || s.DuckDB.Storage != "local" {
					t.Fatalf("defaults: %+v", s.DuckDB)
				}
				if len(s.Volumes) != 1 || s.Volumes[0] != (core.Volume{Name: VolumeName, MountPath: DefaultMountPath}) {
					t.Fatalf("volumes: %+v", s.Volumes)
				}
				if !s.Stateful || s.Replicas != 1 || s.Strategy != core.StrategyRecreate {
					t.Fatalf("not a single writer: %+v", s)
				}
			}},
		{name: "reuses the volume at the mount path", svc: core.Service{Source: core.Source{Type: core.SourceImage},
			Volumes: []core.Volume{{Name: "analytics", MountPath: "/data/analytics"}}, DuckDB: &core.DuckDB{MountPath: "/data/analytics"}},
			check: func(t *testing.T, s *core.Service) {
				if len(s.Volumes) != 1 {
					t.Fatalf("volumes: %+v", s.Volumes)
				}
			}},
		{name: "local drops r2 settings", svc: core.Service{DuckDB: &core.DuckDB{Storage: "local", R2: r2()}},
			check: func(t *testing.T, s *core.Service) {
				if s.DuckDB.R2 != nil {
					t.Fatal("r2 kept")
				}
			}},
		{name: "r2 defaults the region and trims the prefix", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "b-1", Endpoint: "minio:9000", Prefix: "/a/b/"}}},
			check: func(t *testing.T, s *core.Service) {
				if s.DuckDB.R2.Region != "auto" || s.DuckDB.R2.Prefix != "a/b" {
					t.Fatalf("r2: %+v", s.DuckDB.R2)
				}
			}},
		{name: "database service", svc: core.Service{Source: core.Source{Type: core.SourceDatabase}, DuckDB: &core.DuckDB{}}, field: "duckdb."},
		{name: "volume overlap", svc: core.Service{VolumeOverlap: true, DuckDB: &core.DuckDB{}}, field: "duckdb."},
		{name: "relative mount", svc: core.Service{DuckDB: &core.DuckDB{MountPath: "data"}}, field: "duckdb.mount_path"},
		{name: "unclean mount", svc: core.Service{DuckDB: &core.DuckDB{MountPath: "/data/../etc"}}, field: "duckdb.mount_path"},
		{name: "duckdb volume elsewhere", svc: core.Service{Volumes: []core.Volume{{Name: "duckdb", MountPath: "/x"}}, DuckDB: &core.DuckDB{}}, field: "duckdb.mount_path"},
		{name: "unknown storage", svc: core.Service{DuckDB: &core.DuckDB{Storage: "s3"}}, field: "duckdb.storage"},
		{name: "r2 without settings", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2"}}, field: "duckdb.r2"},
		{name: "bad bucket", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "Bad_Bucket", Endpoint: "x.com", Prefix: "p"}}}, field: "duckdb.r2.bucket"},
		{name: "endpoint with scheme", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "https://x.com", Prefix: "p"}}}, field: "duckdb.r2.endpoint"},
		{name: "endpoint bad port", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "x.com:0", Prefix: "p"}}}, field: "duckdb.r2.endpoint"},
		{name: "prefix with dot", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "x.com", Prefix: "a.b"}}}, field: "duckdb.r2.prefix"},
		{name: "long prefix", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "x.com", Prefix: strings.Repeat("a", 60) + "/" + strings.Repeat("b", 60) + "/" + strings.Repeat("c", 60)}}}, field: "duckdb.r2.prefix"},
		{name: "empty prefix", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "x.com", Prefix: "/"}}}, field: "duckdb.r2.prefix"},
		{name: "prefix traversal", svc: core.Service{DuckDB: &core.DuckDB{Storage: "r2", R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "x.com", Prefix: "a/../b"}}}, field: "duckdb.r2.prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := tc.svc
			err := Normalize(&svc)
			if tc.field == "" {
				if err != nil {
					t.Fatal(err)
				}
				if tc.check != nil {
					tc.check(t, &svc)
				}
				return
			}
			var ie *InvalidError
			if !errors.As(err, &ie) || ie.Field != tc.field {
				t.Fatalf("got %v, want an error on %s", err, tc.field)
			}
		})
	}
}

func TestNormalizeNil(t *testing.T) {
	svc := core.Service{Replicas: 3}
	if err := Normalize(&svc); err != nil || svc.Replicas != 3 || len(svc.Volumes) != 0 {
		t.Fatalf("a service without duckdb changed: %v %+v", err, svc)
	}
}

func TestEnv(t *testing.T) {
	prod := &core.Environment{ID: "env_PROD", Name: "production", Kind: core.EnvProduction}
	prev := &core.Environment{ID: "env_ABC", Name: "pr-1", Kind: core.EnvPreview}
	creds := map[string]string{AccessKeyIDKey: "id", SecretAccessKeyKey: "secret"}
	remote := &core.DuckDB{MountPath: "/data/analytics", Storage: "r2", R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Prefix: "evumi"}}

	local, note, err := Env(&core.DuckDB{MountPath: "/d", Storage: "local"}, prod, nil)
	if err != nil || note != "" || local[StorageKey] != "local" || local[DataDirKey] != "/d" || len(local) != 2 {
		t.Fatalf("local: %v %q %v", local, note, err)
	}

	got, _, err := Env(remote, prod, creds)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{DataDirKey: "/data/analytics", StorageKey: "s3", BucketKey: "bkt", EndpointKey: "acct.r2.cloudflarestorage.com",
		RegionKey: "auto", PrefixKey: "evumi/production", UseSSLKey: "true"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k, v := range got {
		if strings.Contains(v, "secret") || k == AccessKeyIDKey || k == SecretAccessKeyKey {
			t.Errorf("platform values carry credentials: %s", k)
		}
	}

	got, _, err = Env(remote, prev, creds)
	if err != nil || got[PrefixKey] != "evumi/preview-env_abc" {
		t.Fatalf("preview prefix: %v %v", got, err)
	}

	got, note, err = Env(remote, prev, nil)
	if err != nil || got[StorageKey] != "local" || note == "" || got[BucketKey] != "" {
		t.Fatalf("preview without credentials: %v %q %v", got, note, err)
	}

	if _, _, err := Env(remote, prod, map[string]string{AccessKeyIDKey: "id"}); err == nil || !strings.Contains(err.Error(), SecretAccessKeyKey) {
		t.Fatalf("production without credentials: %v", err)
	}
	if out, _, err := Env(nil, prod, creds); out != nil || err != nil {
		t.Fatal("no duckdb, no variables")
	}
}

func TestLocked(t *testing.T) {
	base := &core.DuckDB{MountPath: "/d", Storage: "r2", R2: &core.DuckDBR2{Bucket: "b", Endpoint: "e", Region: "auto", Prefix: "p"}}
	region := Clone(base)
	region.R2.Region = "weur"
	for _, tc := range []struct {
		name      string
		cur, next *core.DuckDB
		want      bool
	}{
		{"added", nil, base, false},
		{"same", base, Clone(base), false},
		{"region only", base, region, false},
		{"removed", base, nil, true},
		{"mount", base, &core.DuckDB{MountPath: "/x", Storage: "r2", R2: base.R2}, true},
		{"to local", base, &core.DuckDB{MountPath: "/d", Storage: "local"}, true},
		{"bucket", base, &core.DuckDB{MountPath: "/d", Storage: "r2", R2: &core.DuckDBR2{Bucket: "c", Endpoint: "e", Prefix: "p"}}, true},
		{"prefix", base, &core.DuckDB{MountPath: "/d", Storage: "r2", R2: &core.DuckDBR2{Bucket: "b", Endpoint: "e", Prefix: "q"}}, true},
	} {
		if got := Locked(tc.cur, tc.next); got != tc.want {
			t.Errorf("%s: Locked = %v, want %v", tc.name, got, tc.want)
		}
	}
	c := Clone(base)
	c.R2.Bucket = "changed"
	if base.R2.Bucket != "b" {
		t.Fatal("Clone shares R2")
	}
}

// Any image may declare a protocol; the agent checks its label, so the rules here are the
// structural ones the protocol needs from Berth.
func handoffService() core.Service {
	return core.Service{Source: core.Source{Type: core.SourceImage, Image: "example/app:1"}, DuckDB: &core.DuckDB{Writer: WriterHandoff},
		Port: 8788, VolumeOverlap: true, Replicas: 1, Strategy: core.StrategyBlueGreen, Health: core.HealthCheck{Path: "/ready"}, StopGrace: 60}
}

func TestHandoffWriter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*core.Service)
	}{
		{"unknown protocol", func(s *core.Service) { s.DuckDB.Writer = "evumi-v1" }},
		{"multiple replicas", func(s *core.Service) { s.Replicas = 2 }},
		{"no overlap", func(s *core.Service) { s.VolumeOverlap = false }},
		{"canary", func(s *core.Service) { s.Strategy = core.StrategyCanary }},
		{"recreate", func(s *core.Service) { s.Strategy = core.StrategyRecreate }},
		{"portless readiness", func(s *core.Service) { s.Port = 0 }},
		{"TCP readiness", func(s *core.Service) { s.Health.Path = "" }},
		{"short grace", func(s *core.Service) { s.StopGrace = 10 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := handoffService()
			tc.mutate(&s)
			if err := Normalize(&s); err == nil {
				t.Fatal("unsafe ownership accepted")
			} else if ie := (*InvalidError)(nil); !errors.As(err, &ie) || ie.Field != "duckdb.writer" {
				t.Fatalf("error %v", err)
			}
		})
	}
	s := handoffService()
	if err := Normalize(&s); err != nil {
		t.Fatal(err)
	}
	s.Defaults()
	if s.Stateful || s.Strategy != core.StrategyBlueGreen || s.Replicas != 1 || len(s.Volumes) != 1 || s.InstanceAddressing {
		t.Fatalf("handoff service %+v", s)
	}
	if err := ValidateWriter(&s, nil); err != nil {
		t.Fatal(err)
	}
	changed := s
	changed.StopGrace = 5
	if ValidateWriter(&changed, nil) == nil {
		t.Fatal("a later settings change bypassed the protocol rules")
	}
	next := Clone(s.DuckDB)
	next.Writer = ""
	if Locked(s.DuckDB, next) {
		t.Fatal("a protocol change keeps the data where it is")
	}
}

func leaseService() core.Service {
	return core.Service{Source: core.Source{Type: core.SourceImage, Image: "example/app:1"},
		DuckDB: &core.DuckDB{Writer: WriterLease, Storage: core.DuckDBStorageR2, R2: r2()},
		Port:   8788, Replicas: 2, Strategy: core.StrategyRolling, Health: core.HealthCheck{Path: "/ready"}, StopGrace: 60, Stateful: true}
}

func TestLeaseWriter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*core.Service)
	}{
		{"local storage", func(s *core.Service) { s.DuckDB.Storage = core.DuckDBStorageLocal; s.DuckDB.R2 = nil }},
		{"missing r2", func(s *core.Service) { s.DuckDB.R2 = nil }},
		{"volume", func(s *core.Service) { s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}} }},
		{"volume overlap", func(s *core.Service) { s.VolumeOverlap = true }},
		{"recreate", func(s *core.Service) { s.Strategy = core.StrategyRecreate }},
		{"no replicas", func(s *core.Service) { s.Replicas = 0 }},
		{"portless", func(s *core.Service) { s.Port = 0 }},
		{"TCP readiness", func(s *core.Service) { s.Health.Path = "" }},
		{"short grace", func(s *core.Service) { s.StopGrace = 10 }},
		{"relative mount", func(s *core.Service) { s.DuckDB.MountPath = "data" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := leaseService()
			tc.mutate(&s)
			if Normalize(&s) == nil {
				t.Fatal("unsafe multi-node ownership accepted")
			}
		})
	}
	s := leaseService()
	if err := Normalize(&s); err != nil {
		t.Fatal(err)
	}
	if s.Stateful || len(s.Volumes) != 0 || s.Replicas != 2 || s.DuckDB.MountPath != DefaultMountPath || !s.InstanceAddressing || !PeerAddressed(&s) {
		t.Fatalf("lease service %+v", s)
	}
	if err := ValidateWriter(&s, map[string]string{StorageKey: "s3"}); err != nil {
		t.Fatal(err)
	}
	if ValidateWriter(&s, map[string]string{StorageKey: "local"}) == nil {
		t.Fatal("lease writer without its bucket accepted")
	}
}

func TestLeaseUpgrade(t *testing.T) {
	v1 := &core.DuckDB{Writer: WriterHandoff, Storage: core.DuckDBStorageLocal, MountPath: DefaultMountPath}
	lease := &core.DuckDB{Writer: WriterLease, Storage: core.DuckDBStorageR2, R2: r2(), MountPath: DefaultMountPath}
	if !LeaseUpgrade(v1, lease) {
		t.Fatal("handoff to lease is the upgrade")
	}
	// A single writer: the deployment stops it before the first lease writer starts.
	if !LeaseUpgrade(&core.DuckDB{Storage: core.DuckDBStorageLocal, MountPath: DefaultMountPath}, lease) {
		t.Fatal("single writer to lease is the upgrade too")
	}
	if !Locked(v1, lease) {
		t.Fatal("the upgrade still changes where data lives; only a confirmed migration unlocks it")
	}
	for name, pair := range map[string][2]*core.DuckDB{
		"downgrade":    {lease, v1},
		"lease local":  {v1, {Writer: WriterLease, Storage: core.DuckDBStorageLocal}},
		"nil current":  {nil, lease},
		"same handoff": {v1, v1},
	} {
		if LeaseUpgrade(pair[0], pair[1]) {
			t.Fatalf("%s: treated as the lease upgrade", name)
		}
	}
}

func TestPeerAddressed(t *testing.T) {
	if PeerAddressed(nil) || PeerAddressed(&core.Service{DuckDB: &core.DuckDB{Writer: WriterLease}}) || !PeerAddressed(&core.Service{InstanceAddressing: true}) {
		t.Fatal("instance addresses follow InstanceAddressing only")
	}
	if got := InstanceAlias("app", "ins_ABC"); got != "app--iabc" {
		t.Fatal(got)
	}
}

func TestEnvBoundStorageCredentials(t *testing.T) {
	d := &core.DuckDB{Storage: core.DuckDBStorageR2, R2: &core.DuckDBR2{Bucket: "state", Endpoint: "storage.example.test", Prefix: "analytics"}}
	env := &core.Environment{ID: "env", Kind: core.EnvProduction, Name: "production"}
	binding := map[string]string{"BERTH_S3_BINDING_ID": "binding", "BERTH_S3_PERMISSION": "write", "BERTH_S3_BUCKET": "state", "BERTH_S3_ENDPOINT": "https://storage.example.test", "BERTH_S3_ACCESS_KEY_ID": "access", "BERTH_S3_SECRET_ACCESS_KEY": "secret"}
	out, _, err := Env(d, env, binding)
	if err != nil || out[AccessKeyIDKey] != "access" || out[BindingKey] != "binding" {
		t.Fatalf("binding not resolved: %v", err)
	}
	for _, key := range []string{"BERTH_S3_BUCKET", "BERTH_S3_ENDPOINT", "BERTH_S3_PERMISSION"} {
		changed := map[string]string{}
		for k, v := range binding {
			changed[k] = v
		}
		changed[key] = "different"
		if _, _, err := Env(d, env, changed); err == nil {
			t.Fatalf("accepted mismatched %s", key)
		}
	}
	binding[AccessKeyIDKey], binding[SecretAccessKeyKey] = "explicit-access", "explicit-secret"
	out, _, err = Env(d, env, binding)
	if err != nil || out[BindingKey] != "" {
		t.Fatalf("explicit credentials were replaced: %v", err)
	}
}
