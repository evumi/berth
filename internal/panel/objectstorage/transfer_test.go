package objectstorage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestPanelTransfersScopeAndOverwrite(t *testing.T) {
	f := setup(t)
	f.live(t)
	ctx := context.Background()
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	object := Object{Key: "folder/中文 + #?%.svg", Size: 4, ContentType: "image/svg+xml"}
	must(t, f.m.Upload(ctx, "org1", "project", "", b.ID, object, strings.NewReader("<svg"), false))
	if err = f.m.Upload(ctx, "org1", "project", "", b.ID, object, strings.NewReader("oops"), false); err == nil {
		t.Fatal("duplicate replaced without permission")
	}
	meta, body, err := f.m.OpenObject(ctx, "org1", "project", "", b.ID, object.Key)
	must(t, err)
	data, err := io.ReadAll(body)
	must(t, err)
	must(t, body.Close())
	if string(data) != "<svg" || meta.ContentType != "image/svg+xml" {
		t.Fatalf("wrong transfer: %+v %q", meta, data)
	}
	must(t, f.m.Upload(ctx, "org1", "project", "", b.ID, object, strings.NewReader("next"), true))
	for _, scope := range [][3]string{{"other", "project", ""}, {"org1", "another", ""}, {"org1", "project", "preview"}} {
		if err = f.m.Upload(ctx, scope[0], scope[1], scope[2], b.ID, object, strings.NewReader("nope"), true); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("upload scope: %v", err)
		}
		if _, body, err = f.m.OpenObject(ctx, scope[0], scope[1], scope[2], b.ID, object.Key); !errors.Is(err, core.ErrNotFound) || body != nil {
			t.Fatalf("read scope: %v", err)
		}
	}
	if _, _, err = f.m.OpenObject(ctx, "org1", "project", "", b.ID, "missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	object.Size = MaxUploadSize + 1
	if err = f.m.Upload(ctx, "org1", "project", "", b.ID, object, strings.NewReader("too big"), true); err == nil {
		t.Fatal("oversize accepted")
	}
	must(t, f.m.Upload(ctx, "org1", "project", "", b.ID, Object{Key: "empty/", ContentType: "application/x-directory"}, strings.NewReader(""), false))
	must(t, func() error { _, err := f.m.Disable(ctx, "org1", "project", ""); return err }())
	if _, body, err = f.m.OpenObject(ctx, "org1", "project", "", b.ID, "empty/"); err == nil || body != nil {
		t.Fatal("disabled storage read")
	}
}
