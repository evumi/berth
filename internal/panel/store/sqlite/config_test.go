package sqlite

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func cfgWrite(doc string, base int64) store.ConfigWrite {
	b := []byte(doc)
	return store.ConfigWrite{Document: b, Digest: configdoc.Digest(b), BaseVersion: base, By: "usr_x", Keep: configdoc.KeepVersions,
		MaxOrgBytes: configdoc.MaxOrgBytes}
}

func cfgToken(env string, seed byte) *store.ConfigToken {
	return &store.ConfigToken{EnvironmentID: env, Hash: bytes.Repeat([]byte{seed}, 32), Cipher: []byte{seed, 1}, Nonce: []byte{seed, 2}}
}

func TestConfigDocuments(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	if _, err := os.ConfigDocument(ctx, g.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("before the first write: %v", err)
	}
	d, err := os.PutConfigDocument(ctx, g.prod.ID, cfgWrite(`{"a":1}`, 0))
	must(t, err)
	if d.Version != 1 || d.ProjectID != g.project.ID {
		t.Fatalf("first write: %+v", d)
	}
	// stale base version
	if _, err := os.PutConfigDocument(ctx, g.prod.ID, cfgWrite(`{"a":2}`, 0)); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	// same document: no new version
	d, err = os.PutConfigDocument(ctx, g.prod.ID, cfgWrite(`{"a":1}`, 1))
	must(t, err)
	if d.Version != 1 {
		t.Fatalf("unchanged write made version %d", d.Version)
	}
	d, err = os.PutConfigDocument(ctx, g.prod.ID, cfgWrite(`{"a":2}`, 1))
	must(t, err)
	if d.Version != 2 {
		t.Fatalf("second write: %+v", d)
	}
	// snapshot (-1) never replaces a document, fills an empty one
	d, err = os.PutConfigDocument(ctx, g.prod.ID, cfgWrite(`{"b":1}`, -1))
	must(t, err)
	if d.Version != 2 || string(d.Document) != `{"a":2}` {
		t.Fatalf("snapshot replaced a document: %+v", d)
	}
	w := cfgWrite(`{"a":2}`, -1)
	w.Action = "snapshot"
	d, err = os.PutConfigDocument(ctx, g.preview.ID, w)
	must(t, err)
	if d.Version != 1 {
		t.Fatalf("snapshot: %+v", d)
	}

	// versions: keep the newest 50
	for i := 3; i <= 60; i++ {
		_, err := os.PutConfigDocument(ctx, g.prod.ID, cfgWrite(`{"a":`+itoa(i)+`}`, int64(i-1)))
		must(t, err)
	}
	vs, err := os.ConfigVersions(ctx, g.prod.ID, 0, 100)
	must(t, err)
	if len(vs) != configdoc.KeepVersions || vs[0].Version != 60 || vs[len(vs)-1].Version != 11 || vs[0].Document != nil {
		t.Fatalf("versions: %d, newest %d, oldest %d", len(vs), vs[0].Version, vs[len(vs)-1].Version)
	}
	page, err := os.ConfigVersions(ctx, g.prod.ID, 20, 5)
	must(t, err)
	if len(page) != 5 || page[0].Version != 19 {
		t.Fatalf("page before 20: %+v", page)
	}
	v, err := os.ConfigVersion(ctx, g.prod.ID, 59)
	must(t, err)
	if string(v.Document) != `{"a":59}` {
		t.Fatalf("version 59: %s", v.Document)
	}
	if _, err := os.ConfigVersion(ctx, g.prod.ID, 3); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("pruned version: %v", err)
	}

	// org quota over current documents only
	n, err := os.ConfigBytes(ctx)
	must(t, err)
	if n != int64(len(`{"a":60}`)+len(`{"a":2}`)) {
		t.Fatalf("ConfigBytes = %d", n)
	}
	small := cfgWrite(`{"a":61}`, 60)
	small.MaxOrgBytes = n - 1
	if _, err := os.PutConfigDocument(ctx, g.prod.ID, small); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("over quota: %v", err)
	}
	small.MaxOrgBytes = n
	if _, err := os.PutConfigDocument(ctx, g.prod.ID, small); err != nil {
		t.Fatalf("at quota: %v", err)
	}

	// tokens
	tok, err := os.CreateConfigToken(ctx, cfgToken(g.prod.ID, 1))
	must(t, err)
	again, err := os.CreateConfigToken(ctx, cfgToken(g.prod.ID, 2))
	must(t, err)
	if !bytes.Equal(again.Hash, tok.Hash) {
		t.Fatal("a second create replaced the token")
	}
	until := time.Now().Add(10 * time.Minute)
	must(t, os.RotateConfigToken(ctx, cfgToken(g.prod.ID, 3), until))
	sys := db.System()
	for _, seed := range []byte{1, 3} {
		got, err := sys.ConfigTokenByHash(ctx, bytes.Repeat([]byte{seed}, 32), time.Now())
		must(t, err)
		if got.EnvironmentID != g.prod.ID || got.OrgID != g.org.ID {
			t.Fatalf("by hash %d: %+v", seed, got)
		}
	}
	if _, err := sys.ConfigTokenByHash(ctx, bytes.Repeat([]byte{1}, 32), until.Add(time.Second)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expired previous token: %v", err)
	}
	ts, err := os.ConfigTokens(ctx, g.project.ID)
	must(t, err)
	if len(ts) != 1 {
		t.Fatalf("tokens: %+v", ts)
	}

	// deleting the config removes document, versions and token; deleting the env cascades
	must(t, os.DeleteConfig(ctx, g.prod.ID))
	if _, err := os.ConfigDocument(ctx, g.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("document kept")
	}
	if l, _ := os.ConfigVersions(ctx, g.prod.ID, 0, 10); len(l) != 0 {
		t.Fatal("versions kept")
	}
	if _, err := os.ConfigToken(ctx, g.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("token kept")
	}
	must(t, os.DeleteProject(ctx, g.project.ID))
	if _, err := os.ConfigDocument(ctx, g.preview.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("preview document kept after the project was deleted")
	}
	var rows int
	must(t, db.q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM config_documents) + (SELECT COUNT(*) FROM config_versions) + (SELECT COUNT(*) FROM config_tokens)`).Scan(&rows))
	if rows != 0 {
		t.Fatalf("%d config rows left after the project was deleted", rows)
	}
}

func itoa(i int) string {
	return string([]byte{byte('0' + i/10), byte('0' + i%10)})
}

// configCrossTenant: org B never reads or writes org A's config.
func configCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	_, err := sa.PutConfigDocument(ctx, a.prod.ID, cfgWrite(`{"secret_plan":"a"}`, 0))
	must(t, err)
	_, err = sa.CreateConfigToken(ctx, cfgToken(a.prod.ID, 7))
	must(t, err)
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	aIntact := func(t *testing.T) {
		t.Helper()
		d, err := sa.ConfigDocument(ctx, a.prod.ID)
		must(t, err)
		if d.Version != 1 || string(d.Document) != `{"secret_plan":"a"}` {
			t.Fatalf("A's document changed: %+v", d)
		}
		tok, err := sa.ConfigToken(ctx, a.prod.ID)
		must(t, err)
		if tok.Hash[0] != 7 || tok.PrevHash != nil {
			t.Fatalf("A's token changed: %+v", tok)
		}
	}
	return map[string]func(*testing.T){
		"ConfigDocument": func(t *testing.T) { _, err := sb.ConfigDocument(ctx, a.prod.ID); notFound(t, err) },
		"PutConfigDocument": func(t *testing.T) {
			for _, base := range []int64{-1, 0, 1} {
				_, err := sb.PutConfigDocument(ctx, a.prod.ID, cfgWrite(`{"evil":1}`, base))
				notFound(t, err)
			}
			aIntact(t)
		},
		"ConfigVersions": func(t *testing.T) {
			l, err := sb.ConfigVersions(ctx, a.prod.ID, 0, 50)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B listed A's versions: %+v", l)
			}
		},
		"ConfigVersion": func(t *testing.T) { _, err := sb.ConfigVersion(ctx, a.prod.ID, 1); notFound(t, err) },
		"DeleteConfig": func(t *testing.T) {
			notFound(t, sb.DeleteConfig(ctx, a.prod.ID))
			aIntact(t)
		},
		"ConfigBytes": func(t *testing.T) {
			n, err := sb.ConfigBytes(ctx)
			must(t, err)
			if n != 0 {
				t.Fatalf("B counts A's bytes: %d", n)
			}
		},
		"ConfigToken": func(t *testing.T) { _, err := sb.ConfigToken(ctx, a.prod.ID); notFound(t, err) },
		"ConfigTokens": func(t *testing.T) {
			l, err := sb.ConfigTokens(ctx, a.project.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B listed A's tokens: %+v", l)
			}
		},
		"CreateConfigToken": func(t *testing.T) {
			_, err := sb.CreateConfigToken(ctx, cfgToken(a.prod.ID, 9))
			notFound(t, err)
			aIntact(t)
		},
		"RotateConfigToken": func(t *testing.T) {
			notFound(t, sb.RotateConfigToken(ctx, cfgToken(a.prod.ID, 9), time.Now().Add(time.Hour)))
			aIntact(t)
		},
	}
}
