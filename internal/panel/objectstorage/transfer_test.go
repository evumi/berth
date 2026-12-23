package objectstorage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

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

// slowBody is an upload whose client has not sent everything yet.
type slowBody struct {
	started, finish chan struct{}
	once            sync.Once
}

func newSlowBody() *slowBody {
	return &slowBody{started: make(chan struct{}), finish: make(chan struct{})}
}

func (b *slowBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.finish
	return 0, io.EOF
}

// The project lock is what container starts, failover and the storage pages wait for.
func TestSlowUploadLeavesTheProjectUsable(t *testing.T) {
	f := setup(t)
	f.live(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	slow, sent := newSlowBody(), make(chan error, 1)
	go func() {
		sent <- f.m.Upload(ctx, "org1", "project", "", b.ID, Object{Key: "big"}, slow, false)
	}()
	<-slow.started

	listed := make(chan error, 1)
	go func() {
		_, err := f.m.ListObjects(ctx, "org1", "project", "", b.ID, "", "", 10)
		listed <- err
	}()
	select {
	case err := <-listed:
		must(t, err)
	case <-time.After(2 * time.Second):
		t.Error("the project waits for a client's upload")
	}
	// The name is taken until the first upload ends, as an existing object would be.
	other := make(chan error, 1)
	go func() {
		other <- f.m.Upload(ctx, "org1", "project", "", b.ID, Object{Key: "big"}, strings.NewReader(""), false)
	}()
	var conflict *Error
	select {
	case err := <-other:
		if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
			t.Errorf("second upload of the same name: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the second upload waits for the first")
	}
	close(slow.finish)
	must(t, <-sent)
	must(t, f.m.Upload(ctx, "org1", "project", "", b.ID, Object{Key: "big"}, strings.NewReader(""), true))
}

func TestOneOrgLeavesATransferSlot(t *testing.T) {
	m := &Manager{}
	ctx := context.Background()
	for range maxTransfers - 1 {
		if _, err := m.clientSlot(ctx, "org1"); err != nil {
			t.Fatal(err)
		}
	}
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := m.clientSlot(short, "org1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("one organization took every slot: %v", err)
	}
	release, err := m.clientSlot(ctx, "org2")
	must(t, err)
	release()
	release, err = m.transferSlot(ctx)
	must(t, err)
	release()
}

func TestUploadOverwriteAndLifecycleConflicts(t *testing.T) {
	f := setup(t)
	f.live(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	prod, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	prev, err := f.m.CreateBucket(ctx, "org1", "project", "preview", BucketInput{Name: "preview-uploads"}, "user")
	must(t, err)

	// Start a slow production upload.
	slowProd, prodDone := newSlowBody(), make(chan error, 1)
	go func() {
		prodDone <- f.m.Upload(ctx, "org1", "project", "", prod.ID, Object{Key: "report.txt"}, slowProd, false)
	}()
	<-slowProd.started

	// overwrite=true must succeed even while another upload of the same key is in flight, and
	// finishing it must not erase the first upload's active tracking entry.
	must(t, f.m.Upload(ctx, "org1", "project", "", prod.ID, Object{Key: "report.txt"}, strings.NewReader("override"), true))

	var conflictErr *Error
	if err := f.m.Upload(ctx, "org1", "project", "", prod.ID, Object{Key: "report.txt"}, strings.NewReader("dup"), false); !errors.As(err, &conflictErr) || conflictErr.Status != http.StatusConflict {
		t.Fatalf("overwrite=false while first upload still in flight: got %v, want 409 conflict", err)
	}

	// Disable must conflict while any project upload is in flight.
	if _, err := f.m.Disable(ctx, "org1", "project", ""); !errors.As(err, &conflictErr) || conflictErr.Status != http.StatusConflict {
		t.Fatalf("Disable during active upload: got %v, want 409 conflict", err)
	}

	// ResetPreviewData is scoped to the preview environment, so a production upload does not block it.
	must(t, f.m.ResetPreviewData(ctx, "org1", "project"))

	close(slowProd.finish)
	must(t, <-prodDone)

	// Start a slow preview upload: ResetPreviewData must refuse with ErrConflict while it runs.
	slowPrev, prevDone := newSlowBody(), make(chan error, 1)
	go func() {
		prevDone <- f.m.Upload(ctx, "org1", "project", "preview", prev.ID, Object{Key: "temp.txt"}, slowPrev, false)
	}()
	<-slowPrev.started

	if err := f.m.ResetPreviewData(ctx, "org1", "project"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("ResetPreviewData during active preview upload: got %v, want ErrConflict", err)
	}
	if _, err := f.m.Disable(ctx, "org1", "project", ""); !errors.As(err, &conflictErr) || conflictErr.Status != http.StatusConflict {
		t.Fatalf("Disable during active preview upload: got %v, want 409 conflict", err)
	}

	close(slowPrev.finish)
	must(t, <-prevDone)

	// Once the preview upload finishes, ResetPreviewData empties the bucket and Disable succeeds.
	must(t, f.m.ResetPreviewData(ctx, "org1", "project"))
	if len(f.c.objects["preview-uploads"]) != 0 {
		t.Fatalf("preview bucket not empty after reset: %+v", f.c.objects["preview-uploads"])
	}
	if _, err := f.m.Disable(ctx, "org1", "project", ""); err != nil {
		t.Fatalf("Disable after uploads finished: %v", err)
	}
}
