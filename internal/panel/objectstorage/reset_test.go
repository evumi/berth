package objectstorage

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestManualPreviewResetPreservesProductionAndBindings(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	app := ownedApp(t, f)
	prod, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "prod-assets"}, "")
	must(t, err)
	prev, err := f.m.CreateBucket(ctx, "org1", "project", "preview", BucketInput{Name: "preview-assets"}, "")
	must(t, err)
	b, err := f.m.Bind(ctx, "org1", "project", "preview", BindingInput{ServiceID: app.ID, Bucket: prev.ID, Permission: "write"}, "")
	must(t, err)
	d, err := load(ctx, f.st.Org("org1"), "project")
	must(t, err)
	var prodName, prevName string
	for _, bucket := range d.Buckets {
		if bucket.ID == prod.ID {
			prodName = bucket.Name
		}
		if bucket.ID == prev.ID {
			prevName = bucket.Name
		}
	}
	must(t, f.c.Write(ctx, prodName, Object{Key: "keep"}, strings.NewReader("production")))
	must(t, f.c.Write(ctx, prevName, Object{Key: "remove"}, strings.NewReader("preview")))
	if err = f.m.ResetPreviewData(ctx, "org2", "project"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("tenant isolation: %v", err)
	}
	f.m.mu.Lock()
	f.m.syncing = map[string]bool{"org1/project/standby/svc_standby": true}
	f.m.mu.Unlock()
	must(t, f.m.ResetPreviewData(ctx, "org1", "project")) // a standby copy does not hold it up
	if len(f.c.objects[prodName]) != 1 || len(f.c.objects[prevName]) != 0 {
		t.Fatal("reset crossed scope or did not empty preview")
	}
	d, err = load(ctx, f.st.Org("org1"), "project")
	must(t, err)
	if len(d.Buckets) != 2 || len(d.Bindings) != 1 || d.Bindings[0].ID != b.ID {
		t.Fatal("reset removed resource definitions")
	}
}
