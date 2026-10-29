package resources

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeCaps struct {
	Capabilities
	os            store.OrgStore
	creates       int
	ready         bool
	recoverFailed bool
	actors        []string
}

func (f *fakeCaps) Set(ctx context.Context, org, project, name string, on bool, confirm, by string) (*capabilities.View, *capabilities.Change, error) {
	f.actors = append(f.actors, by)
	if f.recoverFailed {
		if err := f.os.SetProjectValkeyStatus(ctx, project, "valkey", []string{store.ValkeyFailed}, store.ValkeyReady, "", time.Now()); err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, f.os.SetProjectCapability(ctx, project, name, on, by, time.Now())
}
func (f *fakeCaps) EnvKV(context.Context, string, string, string) (*agentpb.EnvKV, error) {
	if !f.ready {
		return nil, errors.New("SECRET backend error")
	}
	return &agentpb.EnvKV{Backend: "host", User: "user", Password: "SECRET"}, nil
}
func (f *fakeCaps) EnvQueues(context.Context, string, string, string) (*agentpb.EnvQueues, error) {
	return &agentpb.EnvQueues{Backend: "host", User: "user", Password: "SECRET", MessageKey: []byte("key"), SigningSecret: "sig"}, nil
}
func (f *fakeCaps) CreateQueue(ctx context.Context, org, p, e string, in capabilities.QueueInput, by string) (*capabilities.QueueView, error) {
	f.creates++
	f.actors = append(f.actors, by)
	return nil, f.os.CreateQueue(ctx, &store.Queue{EnvironmentID: e, BindingServiceIDs: *in.BindingServiceIDs, Name: in.Name, Mode: *in.Mode, ConsumerServiceID: *in.ConsumerServiceID, Path: *in.Path, MaxBatchSize: *in.MaxBatchSize, MaxBatchTimeout: *in.MaxBatchTimeout, Concurrency: *in.Concurrency, MaxAttempts: *in.MaxAttempts, TimeoutSeconds: *in.TimeoutSeconds, RetentionSeconds: *in.RetentionSeconds}, 100)
}

type fakeStorage struct {
	Storage
	views          map[string]*objectstorage.View
	creates, binds int
	missingBinding bool
	race           bool
	actors         []string
}

func (f *fakeStorage) Get(_ context.Context, o, p, e string) (*objectstorage.View, error) {
	if f.views[e] == nil {
		f.views[e] = &objectstorage.View{Status: "ready"}
	}
	return f.views[e], nil
}
func (f *fakeStorage) CreateBucket(_ context.Context, o, p, e string, in objectstorage.BucketInput, by string) (*objectstorage.Bucket, error) {
	f.creates++
	f.actors = append(f.actors, by)
	b := objectstorage.Bucket{OwnerServiceID: in.OwnerServiceID, ID: in.Name, Name: in.Name, EnvironmentID: e}
	f.views[e].Buckets = append(f.views[e].Buckets, b)
	if f.race {
		return nil, core.ErrConflict
	}
	return &b, nil
}
func (f *fakeStorage) Bind(_ context.Context, o, p, e string, in objectstorage.BindingInput, by string) (*objectstorage.Binding, error) {
	f.binds++
	f.actors = append(f.actors, by)
	if f.missingBinding {
		return nil, nil
	}
	b := objectstorage.Binding{ID: "binding", Bucket: in.Bucket, ServiceID: in.ServiceID, EnvironmentID: e, Permission: in.Permission, Status: "active"}
	f.views[e].Bindings = append(f.views[e].Bindings, b)
	if f.race {
		return nil, core.ErrConflict
	}
	return &b, nil
}
func fixture(t *testing.T) (*Manager, *core.Service, *core.Environment, *core.Environment, *fakeCaps, *fakeStorage) {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org")
	prod, err := os.CreateProject(ctx, &core.Project{ID: "p", Name: "project"})
	if err != nil {
		t.Fatal(err)
	}
	preview := &core.Environment{ID: "manual-preview", ProjectID: "p", Kind: core.EnvPreview, Status: core.EnvActive}
	if err = os.CreateEnvironment(ctx, preview); err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "app", ProjectID: "p", Name: "app", Slug: "app"}
	if err = os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err = os.CreateService(ctx, &core.Service{ID: "valkey", ProjectID: "p", Name: "valkey", Slug: "valkey", Platform: core.PlatformValkey}); err != nil {
		t.Fatal(err)
	}
	if err = os.CreateProjectValkey(ctx, &store.ProjectValkey{ProjectID: "p", ServiceID: "valkey", MemoryLimitMB: 64, Status: store.ValkeyReady}); err != nil {
		t.Fatal(err)
	}
	caps := &fakeCaps{os: os, ready: true}
	storage := &fakeStorage{views: map[string]*objectstorage.View{prod.ID: {Enabled: true, Status: "ready"}, "env_resources_p": {Enabled: true, Status: "ready"}}}
	return &Manager{Store: st, Capabilities: caps, Storage: storage, Timeout: 25 * time.Millisecond, PollInterval: time.Millisecond}, svc, prod, preview, caps, storage
}
func config(t *testing.T, s string) *berthjson.Config {
	t.Helper()
	c, e := berthjson.ParseBerth([]byte(s))
	if e != nil {
		t.Fatal(e)
	}
	return c
}
func TestManualPreviewIsolationAndCreateOnly(t *testing.T) {
	m, s, prod, prev, caps, storage := fixture(t)
	ctx := context.Background()
	c := config(t, `{"queues":[{"name":"jobs","mode":"push","path":"/__berth/events"}],"buckets":[{"name":"uploads"}]}`)
	for _, env := range []*core.Environment{prod, prev, prev} {
		if e := m.Reconcile(ctx, deployment("org", s, env), s, env, c, nil); e != nil {
			t.Fatal(e)
		}
	}
	if caps.creates != 2 || storage.creates != 2 || storage.binds != 2 {
		t.Fatalf("creates: queues=%d buckets=%d bindings=%d", caps.creates, storage.creates, storage.binds)
	}
	if storage.views[prod.ID].Buckets[0].Name == storage.views["env_resources_p"].Buckets[0].Name {
		t.Fatal("shared bucket")
	}
	q, _ := caps.os.Queue(ctx, "env_resources_p", "jobs")
	if q.ConsumerServiceID != s.ID {
		t.Fatal("self unresolved")
	}
	c.Queues[0].Concurrency++
	var warnings []string
	if e := m.Reconcile(ctx, deployment("org", s, prev), s, prev, c, func(s string) { warnings = append(warnings, s) }); e != nil {
		t.Fatal(e)
	}
	q, _ = caps.os.Queue(ctx, "env_resources_p", "jobs")
	if len(warnings) != 1 || q.Concurrency == c.Queues[0].Concurrency {
		t.Fatal("existing queue mutated or no warning")
	}
}
func TestRequiredResourceFailures(t *testing.T) {
	t.Run("missing credentials timeout", func(t *testing.T) {
		m, s, _, e, caps, _ := fixture(t)
		caps.ready = false
		err := m.Reconcile(context.Background(), deployment("org", s, e), s, e, config(t, `{"capabilities":["kv"]}`), nil)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "SECRET") {
			t.Fatal(err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		m, s, _, e, _, _ := fixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := m.Reconcile(ctx, deployment("org", s, e), s, e, config(t, `{"capabilities":["kv"]}`), nil); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
	t.Run("cross org", func(t *testing.T) {
		m, s, _, e, _, _ := fixture(t)
		if err := m.Reconcile(context.Background(), deployment("other", s, e), s, e, config(t, `{"capabilities":["kv"]}`), nil); err == nil {
			t.Fatal("cross org accepted")
		}
	})
	t.Run("missing binding", func(t *testing.T) {
		m, s, _, e, _, storage := fixture(t)
		storage.missingBinding = true
		if err := m.Reconcile(context.Background(), deployment("org", s, e), s, e, config(t, `{"buckets":[{"name":"uploads"}]}`), nil); err == nil {
			t.Fatal("missing binding accepted")
		}
	})
	t.Run("binding differs", func(t *testing.T) {
		m, s, _, e, _, storage := fixture(t)
		storage.views["env_resources_p"].Bindings = []objectstorage.Binding{{ServiceID: s.ID, Bucket: "other", Permission: "write", Status: "active"}}
		if err := m.Reconcile(context.Background(), deployment("org", s, e), s, e, config(t, `{"buckets":[{"name":"uploads"}]}`), nil); err == nil || storage.binds != 0 {
			t.Fatal("different binding accepted or mutated")
		}
	})
}
func TestBucketName(t *testing.T) {
	n := BucketName(strings.Repeat("a", 63), "env")
	if len(n) > 63 || n != BucketName(strings.Repeat("a", 63), "env") || n == BucketName(strings.Repeat("a", 63), "other") {
		t.Fatal(n)
	}
}

func deployment(org string, s *core.Service, e *core.Environment) *core.Deployment {
	return &core.Deployment{ID: "deploy-test", OrgID: org, ServiceID: s.ID, EnvironmentID: e.ID, CreatedBy: "actor-test"}
}

func TestActorAuditAndStorageRaces(t *testing.T) {
	m, s, _, env, caps, storage := fixture(t)
	storage.race = true
	cfg := config(t, `{"capabilities":["kv"],"queues":[{"name":"jobs"}],"buckets":[{"name":"uploads"}]}`)
	if err := m.Reconcile(context.Background(), deployment("org", s, env), s, env, cfg, nil); err != nil {
		t.Fatal(err)
	}
	for _, actor := range append(caps.actors, storage.actors...) {
		if actor != "actor-test" {
			t.Fatalf("actor %q", actor)
		}
	}
	entries, err := caps.os.AuditLog(context.Background(), 100, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 5 {
		t.Fatalf("audit entries: %d", len(entries))
	}
	for _, entry := range entries {
		if entry.ActorID != "actor-test" || entry.Action != "resource.ensure" || !strings.Contains(entry.Meta, `"source":"berth.json"`) || !strings.Contains(entry.Meta, `"deployment_id":"deploy-test"`) || strings.Contains(entry.Meta, "SECRET") {
			t.Fatalf("bad audit: %+v", entry)
		}
	}
	if err := m.Reconcile(context.Background(), deployment("org", s, env), s, env, cfg, nil); err != nil {
		t.Fatal(err)
	}
	after, _ := caps.os.AuditLog(context.Background(), 100, store.AuditCursor{})
	if len(after) != len(entries) {
		t.Fatal("unchanged resources audited as creates")
	}
}

func (f *fakeStorage) Enable(_ context.Context, o, p, e string, in objectstorage.EnableInput, by string) (*objectstorage.View, error) {
	f.actors = append(f.actors, by)
	f.views[e].OwnerServiceID = in.OwnerServiceID
	f.views[e].Enabled = true
	f.views[e].Status = "ready"
	return f.views[e], nil
}
func TestRetryFailedEnabledInfrastructure(t *testing.T) {
	m, s, _, env, caps, storage := fixture(t)
	ctx := context.Background()
	if err := caps.os.SetProjectCapability(ctx, s.ProjectID, "kv", true, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := caps.os.SetProjectValkeyStatus(ctx, s.ProjectID, "valkey", []string{store.ValkeyReady}, store.ValkeyFailed, "unavailable", time.Now()); err != nil {
		t.Fatal(err)
	}
	caps.recoverFailed = true
	storage.views["env_resources_p"].Status = "failed"
	cfg := config(t, `{"capabilities":["kv","storage"]}`)
	if err := m.Reconcile(ctx, deployment("org", s, env), s, env, cfg, nil); err != nil {
		t.Fatal(err)
	}
	if len(caps.actors) != 1 || len(storage.actors) != 1 {
		t.Fatal("failed infrastructure was not retried")
	}
}

func TestResourceCreationRecordsStorageOwner(t *testing.T) {
	m, s, _, env, _, storage := fixture(t)
	storage.views["env_resources_p"].Enabled = false
	err := m.Reconcile(context.Background(), deployment("org", s, env), s, env, config(t, `{"buckets":[{"name":"uploads"}]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if storage.views["env_resources_p"].OwnerServiceID != s.ID || storage.views["env_resources_p"].Buckets[0].OwnerServiceID != s.ID {
		t.Fatal("resource creation omitted ownership")
	}
}
