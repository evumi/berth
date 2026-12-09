package secrets

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func (e *env) setFile(t *testing.T, g graphIDs, path, content string) *core.ServiceFile {
	t.Helper()
	ctx := context.Background()
	f := &core.ServiceFile{OrgID: g.org, ProjectID: g.project, EnvironmentID: g.prod, ServiceID: g.svc, Path: path, Mode: 0o444}
	must(t, e.box.EncryptServiceFile(ctx, f, []byte(content)))
	must(t, e.db.Org(g.org).SetServiceFile(ctx, f))
	return f
}

func TestServiceFileEncryption(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	f := e.setFile(t, e.a, "/etc/app.yml", "password: hunter2\n")
	if bytes.Contains(f.Ciphertext, []byte("hunter2")) || f.Size != 18 {
		t.Fatalf("stored file %+v", f)
	}
	files, err := e.box.ResolveServiceFiles(ctx, e.db.Org(e.a.org), e.a.prod, e.a.svc)
	must(t, err)
	if len(files) != 1 || string(files[0].Content) != "password: hunter2\n" {
		t.Fatalf("resolved %+v", files)
	}
	// The ciphertext is bound to its path and scope: moving it to another path, service or a
	// variable's identity does not decrypt.
	moved := files[0].File
	moved.Path = "/etc/other.yml"
	if _, err := e.box.DecryptServiceFile(ctx, &moved); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("moved path decrypted or leaked: %v", err)
	}
	moved = files[0].File
	moved.ServiceID = e.a.svc2
	if _, err := e.box.DecryptServiceFile(ctx, &moved); err == nil {
		t.Fatal("other service decrypted")
	}
	if len(e.b.org) > 0 {
		other, err := e.box.ResolveServiceFiles(ctx, e.db.Org(e.b.org), e.b.prod, e.b.svc)
		must(t, err)
		if len(other) != 0 {
			t.Fatal("org B sees A's files")
		}
	}
}
