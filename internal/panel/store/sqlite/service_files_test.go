package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func testServiceFile(g *graph, path string, size int) *core.ServiceFile {
	return &core.ServiceFile{EnvironmentID: g.prod.ID, ServiceID: g.service.ID, Path: path, Mode: 0o444, Size: size,
		Ciphertext: []byte("c"), Nonce: []byte("n")}
}

func addServiceFileCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(t *testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	af := testServiceFile(a, "/etc/app/config.yml", 10)
	must(t, sa.SetServiceFile(ctx, af))
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	cases["SetServiceFile"] = func(t *testing.T) {
		// B cannot write into A's environment or service, nor mix its environment with A's service.
		notFound(t, sb.SetServiceFile(ctx, testServiceFile(a, "/x", 1)))
		f := testServiceFile(b, "/x", 1)
		f.ServiceID = a.service.ID
		notFound(t, sb.SetServiceFile(ctx, f))
		f = testServiceFile(a, "/x", 1)
		f.EnvironmentID = b.prod.ID
		notFound(t, sb.SetServiceFile(ctx, f))
		// A caller-supplied id and org are ignored: the row lands in B.
		h := testServiceFile(b, "/etc/app/config.yml", 1)
		h.ID, h.OrgID = af.ID, a.org.ID
		must(t, sb.SetServiceFile(ctx, h))
		if h.ID == af.ID || h.OrgID != b.org.ID {
			t.Fatal("file reused A's id or org")
		}
		got, err := sa.ServiceFile(ctx, af.ID)
		must(t, err)
		if got.Size != 10 {
			t.Fatal("A's file changed")
		}
	}
	cases["ServiceFile"] = func(t *testing.T) { _, err := sb.ServiceFile(ctx, af.ID); notFound(t, err) }
	cases["ServiceFiles"] = func(t *testing.T) {
		l, err := sb.ServiceFiles(ctx, a.prod.ID, a.service.ID)
		must(t, err)
		if len(l) != 0 {
			t.Fatalf("B lists A's files: %+v", l)
		}
	}
	cases["DeleteServiceFile"] = func(t *testing.T) { notFound(t, sb.DeleteServiceFile(ctx, af.ID)) }
}

func TestServiceFiles(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	s := db.Org(g.org.ID)
	must(t, s.SetServiceFile(ctx, testServiceFile(g, "/etc/b.yml", 5)))
	must(t, s.SetServiceFile(ctx, testServiceFile(g, "/etc/a.yml", 3)))
	// Replacing keeps one row per path and takes the new size.
	again := testServiceFile(g, "/etc/a.yml", 7)
	must(t, s.SetServiceFile(ctx, again))
	l, err := s.ServiceFiles(ctx, g.prod.ID, g.service.ID)
	must(t, err)
	if len(l) != 2 || l[0].Path != "/etc/a.yml" || l[0].Size != 7 || l[1].Path != "/etc/b.yml" || l[0].ID != again.ID {
		t.Fatalf("files: %+v", l)
	}
	// The preview environment of the same service starts with none (rule 7).
	if p, err := s.ServiceFiles(ctx, g.preview.ID, g.service.ID); err != nil || len(p) != 0 {
		t.Fatalf("preview files: %+v %v", p, err)
	}

	for name, f := range map[string]*core.ServiceFile{
		"relative":    testServiceFile(g, "etc/a", 1),
		"proc":        testServiceFile(g, "/proc/a", 1),
		"oversized":   testServiceFile(g, "/big", core.MaxServiceFileBytes+1),
		"inside file": testServiceFile(g, "/etc/a.yml/x", 1),
	} {
		if err := s.SetServiceFile(ctx, f); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for i := len(l); i < core.MaxServiceFiles; i++ {
		must(t, s.SetServiceFile(ctx, testServiceFile(g, fmt.Sprintf("/f%d", i), 1)))
	}
	if err := s.SetServiceFile(ctx, testServiceFile(g, "/one-too-many", 1)); !errors.Is(err, core.ErrInvalid) {
		t.Errorf("17th file: %v", err)
	}
	// Replacing an existing path is still allowed at the limit.
	must(t, s.SetServiceFile(ctx, testServiceFile(g, "/f5", 2)))

	// Deleting the service deletes its files.
	must(t, s.DeleteService(ctx, g.service.ID))
	var n int
	must(t, db.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM service_files WHERE service_id = ?`, g.service.ID).Scan(&n))
	if n != 0 {
		t.Fatalf("%d files left after the service was deleted", n)
	}
}

func TestServiceEntrypointRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	s := db.Org(g.org.ID)
	svc, err := s.Service(ctx, g.service.ID)
	must(t, err)
	if len(svc.Entrypoint) != 0 {
		t.Fatalf("default entrypoint %v", svc.Entrypoint)
	}
	svc.Entrypoint = []string{"/bin/gatus", "--flag"}
	must(t, s.UpdateService(ctx, svc))
	got, err := s.Service(ctx, g.service.ID)
	must(t, err)
	if len(got.Entrypoint) != 2 || got.Entrypoint[0] != "/bin/gatus" {
		t.Fatalf("entrypoint %v", got.Entrypoint)
	}
	n := &core.Service{ProjectID: g.project.ID, Slug: "ep", Name: "ep", Entrypoint: []string{"/x"}}
	n.Defaults()
	must(t, s.CreateService(ctx, n))
	if got, _ := s.Service(ctx, n.ID); len(got.Entrypoint) != 1 {
		t.Fatalf("created entrypoint %v", got.Entrypoint)
	}
}
