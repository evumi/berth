package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type ownedTeardown struct {
	os    store.OrgStore
	calls []string
	fail  bool
}

func (t *ownedTeardown) DeleteService(ctx context.Context, org, id string) (*core.TeardownReport, error) {
	if t.fail {
		return nil, errors.New("offline")
	}
	t.calls = append(t.calls, id)
	return &core.TeardownReport{}, t.os.DeleteService(ctx, id)
}
func ownedApp(t *testing.T, f *fixture) *core.Service {
	t.Helper()
	s := &core.Service{ID: "owner", ProjectID: "project", Source: core.Source{Type: core.SourceImage, Image: "app"}}
	must(t, f.st.Org("org1").CreateService(context.Background(), s))
	return s
}
func TestOwnedStorageDeletionRetriesAndKeepsBindingFixed(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	app := ownedApp(t, f)
	os := f.st.Org("org1")
	v, err := f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "managed", OwnerServiceID: app.ID}, "user")
	must(t, err)
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "owned-live", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, NodeID: "node1", BackendAddr: "100.64.0.1:31900", State: core.InstanceHealthy, Weight: 100}))
	f.m.reconcileProject(ctx, "org1", "project")
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "owned-assets", OwnerServiceID: app.ID}, "user")
	must(t, err)
	bind, err := f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: app.ID, Bucket: b.ID, Permission: "write"}, "user")
	must(t, err)
	if !bind.Locked {
		t.Fatal("owner binding not locked")
	}
	if err = f.m.Unbind(ctx, "org1", "project", "", bind.ID); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("unbind: %v", err)
	}
	td := &ownedTeardown{os: os, fail: true}
	f.m.Teardown = td
	must(t, os.MarkServiceDeleting(ctx, app.ID))
	if _, err = f.m.ServiceDeleting(ctx, os, app); err == nil {
		t.Fatal("cleanup failure ignored")
	}
	d, err := load(ctx, os, "project")
	must(t, err)
	if d.OwnerServiceID != app.ID || d.Enabled {
		t.Fatal("cleanup lost owner or enabled storage")
	}
	td.fail = false
	_, err = f.m.ServiceDeleting(ctx, os, app)
	must(t, err)
	if len(td.calls) != 1 || td.calls[0] != v.ServiceID {
		t.Fatalf("deleted %v", td.calls)
	}
	if _, err = os.ObjectStorage(ctx, "project"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("record survived %v", err)
	}
	_, err = f.m.ServiceDeleting(ctx, os, app)
	must(t, err)
}
func TestOwnedBucketDeletionPreservesManualStorage(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	v := f.live(t)
	app := ownedApp(t, f)
	os := f.st.Org("org1")
	owned, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "owned-assets", OwnerServiceID: app.ID}, "user")
	must(t, err)
	manual, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "manual-assets"}, "user")
	must(t, err)
	must(t, f.c.Write(ctx, owned.Name, Object{Key: "a"}, strings.NewReader("owned")))
	must(t, f.c.Write(ctx, manual.Name, Object{Key: "a"}, strings.NewReader("manual")))
	f.c.deleteErr = errors.New("offline")
	if _, err = f.m.ServiceDeleting(ctx, os, app); err == nil {
		t.Fatal("failed delete succeeded")
	}
	d, err := load(ctx, os, "project")
	must(t, err)
	if len(d.Buckets) != 2 {
		t.Fatal("record lost before deletion")
	}
	f.c.deleteErr = nil
	_, err = f.m.ServiceDeleting(ctx, os, app)
	must(t, err)
	if _, exists := f.c.objects[owned.Name]; exists {
		t.Fatal("owned bucket survived")
	}
	if f.c.objects[manual.Name]["a"].body != "manual" {
		t.Fatal("manual data changed")
	}
	if _, err = os.Service(ctx, v.ServiceID); err != nil {
		t.Fatal("manual source deleted")
	}
}
func TestOwnedStorageWithOtherBucketsKeepsTheStore(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	app := ownedApp(t, f)
	os := f.st.Org("org1")
	v, err := f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "managed", OwnerServiceID: app.ID}, "user")
	must(t, err)
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "owned-live", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, NodeID: "node1", BackendAddr: "100.64.0.1:31900", State: core.InstanceHealthy, Weight: 100}))
	f.m.reconcileProject(ctx, "org1", "project")
	owned, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "owned-assets", OwnerServiceID: app.ID}, "user")
	must(t, err)
	manual, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "manual-assets"}, "user")
	must(t, err)
	must(t, f.c.Write(ctx, manual.Name, Object{Key: "a"}, strings.NewReader("manual")))
	td := &ownedTeardown{os: os}
	f.m.Teardown = td
	must(t, os.MarkServiceDeleting(ctx, app.ID))
	_, err = f.m.ServiceDeleting(ctx, os, app)
	must(t, err)
	if len(td.calls) != 0 {
		t.Fatalf("shared store deleted: %v", td.calls)
	}
	d, err := load(ctx, os, "project")
	must(t, err)
	if d.OwnerServiceID != "" || !d.Enabled || len(d.Buckets) != 1 || d.Buckets[0].ID != manual.ID {
		t.Fatalf("store after owner delete = owner %q enabled %v buckets %+v", d.OwnerServiceID, d.Enabled, d.Buckets)
	}
	if _, exists := f.c.objects[owned.Name]; exists {
		t.Fatal("owned bucket survived")
	}
	if f.c.objects[manual.Name]["a"].body != "manual" {
		t.Fatal("manual data changed")
	}
}
func TestBindingRevokeDoesNotBlockDeletionWhenSourceIsGone(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	v := f.live(t)
	app := ownedApp(t, f)
	os := f.st.Org("org1")
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "shared-assets"}, "user")
	must(t, err)
	_, err = f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: app.ID, Bucket: b.ID, Permission: "read"}, "user")
	must(t, err)
	must(t, os.DeleteService(ctx, v.ServiceID))
	must(t, os.MarkServiceDeleting(ctx, app.ID))
	if _, err = f.m.ServiceDeleting(ctx, os, app); err != nil {
		t.Fatalf("delete blocked by an unreachable source: %v", err)
	}
}
func TestDeletedPreviewRemovesOwnedBucketOnly(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	app := ownedApp(t, f)
	os := f.st.Org("org1")
	prod, err := f.m.CreateBucket(ctx, "org1", "project", f.prod.ID, BucketInput{Name: "owned-prod", OwnerServiceID: app.ID}, "user")
	must(t, err)
	preview, err := f.m.CreateBucket(ctx, "org1", "project", f.preview.ID, BucketInput{Name: "owned-preview", OwnerServiceID: app.ID}, "user")
	must(t, err)
	must(t, f.c.Write(ctx, prod.Name, Object{Key: "keep"}, strings.NewReader("keep")))
	must(t, f.c.Write(ctx, preview.Name, Object{Key: "remove"}, strings.NewReader("remove")))
	must(t, os.UpdateEnvironmentStatus(ctx, f.preview.ID, core.EnvActive, core.EnvDeleted, "", time.Time{}))
	must(t, f.m.Reclaim(ctx, "org1", f.preview.ID))
	if _, ok := f.c.objects[preview.Name]; ok {
		t.Fatal("preview data survived deletion")
	}
	if f.c.objects[prod.Name]["keep"].body != "keep" {
		t.Fatal("production changed")
	}
}

func TestStorageOwnerCannotCrossProjectOrBeClaimedFromHTTP(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	_, err := os.CreateProject(ctx, &core.Project{ID: "other", Name: "Other"})
	must(t, err)
	other := &core.Service{ID: "other-app", ProjectID: "other"}
	must(t, os.CreateService(ctx, other))
	if _, err = f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "managed", OwnerServiceID: other.ID}, "user"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-project owner accepted: %v", err)
	}
	var input EnableInput
	must(t, json.Unmarshal([]byte(`{"mode":"managed","owner_service_id":"other-app"}`), &input))
	if input.OwnerServiceID != "" {
		t.Fatal("HTTP input can set owner")
	}
}
