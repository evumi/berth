package memstore

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestSetServiceFilePreservesIDAndValidatesBeforeReplacing(t *testing.T) {
	ctx := context.Background()
	st := New()
	os := st.Org("org_1")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_1", Name: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc_1", ProjectID: "prj_1", Name: "app", Slug: "app"}); err != nil {
		t.Fatal(err)
	}

	first := &core.ServiceFile{
		EnvironmentID: env.ID,
		ServiceID:     "svc_1",
		Path:          "/etc/app/config.yaml",
		Mode:          0o444,
		Size:          10,
		Ciphertext:    []byte("v1-content"),
		Nonce:         []byte("n1"),
	}
	if err := os.SetServiceFile(ctx, first); err != nil {
		t.Fatal(err)
	}
	origID := first.ID
	if origID == "" {
		t.Fatal("expected generated file ID")
	}

	// Overwriting the same path preserves the existing row ID (matching SQLite UPSERT).
	updated := &core.ServiceFile{
		EnvironmentID: env.ID,
		ServiceID:     "svc_1",
		Path:          "/etc/app/config.yaml",
		Mode:          0o400,
		Size:          12,
		Ciphertext:    []byte("v2-content!!"),
		Nonce:         []byte("n2"),
	}
	if err := os.SetServiceFile(ctx, updated); err != nil {
		t.Fatal(err)
	}
	if updated.ID != origID {
		t.Fatalf("overwrite changed ID from %q to %q", origID, updated.ID)
	}

	// A rejected replacement (exceeding MaxServiceFilesSize) must leave the existing file intact.
	tooBig := &core.ServiceFile{
		EnvironmentID: env.ID,
		ServiceID:     "svc_1",
		Path:          "/etc/app/config.yaml",
		Mode:          0o400,
		Size:          core.MaxServiceFilesSize + 1,
		Ciphertext:    []byte("huge"),
		Nonce:         []byte("n3"),
	}
	if err := os.SetServiceFile(ctx, tooBig); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("oversized replacement err = %v, want ErrInvalid", err)
	}
	got, err := os.ServiceFile(ctx, origID)
	if err != nil {
		t.Fatalf("existing file lost after failed replacement: %v", err)
	}
	if string(got.Ciphertext) != "v2-content!!" || got.Size != 12 {
		t.Fatalf("existing file mutated after failed replacement: %+v", got)
	}
}
