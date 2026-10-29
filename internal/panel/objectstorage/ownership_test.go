package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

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

func TestServiceDeletionRetainsBucketsAndOtherBindings(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	view := f.live(t)
	os := f.st.Org("org1")
	app := ownedApp(t, f)
	other := &core.Service{ID: "other-app", ProjectID: "project", Source: core.Source{Type: core.SourceImage}}
	must(t, os.CreateService(ctx, other))
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "shared-assets", OwnerServiceID: app.ID}, "")
	must(t, err)
	own, err := f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: app.ID, Bucket: b.ID, Permission: "write"}, "")
	must(t, err)
	second, err := f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: other.ID, Bucket: b.ID, Permission: "read"}, "")
	must(t, err)
	if own.Locked {
		t.Fatal("storage binding unexpectedly locked")
	}
	must(t, f.m.Unbind(ctx, "org1", "project", "", own.ID))
	names, err := f.c.Buckets(ctx)
	must(t, err)
	if len(names) != 1 {
		t.Fatal("unbind deleted bucket")
	}
	td := &ownedTeardown{os: os, fail: true}
	f.m.Teardown = td
	must(t, os.MarkServiceDeleting(ctx, app.ID))
	_, err = f.m.ServiceDeleting(ctx, os, app)
	must(t, err)
	d, err := load(ctx, os, "project")
	must(t, err)
	if len(td.calls) != 0 || !d.Enabled || d.ServiceID != view.ServiceID || len(d.Buckets) != 1 || d.Buckets[0].OwnerServiceID != "" {
		t.Fatal("service deletion removed project storage")
	}
	for _, x := range d.Bindings {
		if x.ID == second.ID && x.Status != "active" {
			t.Fatal("other binding revoked")
		}
	}
}
