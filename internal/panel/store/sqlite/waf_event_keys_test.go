package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Two keys fit an environment, for a rotation; the newest comes first, and each environment has
// its own.
func TestWAFEventKeys(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "evk", 402)
	s := db.Org(g.org.ID)
	at := time.Now().UTC().Truncate(time.Second)
	add := func(id, env string, n int) error {
		return s.CreateWAFEventKey(ctx, &store.WAFEventKey{ID: id, EnvironmentID: env, Cipher: []byte("c-" + id), Nonce: []byte("n"), CreatedBy: g.user.ID, CreatedAt: at.Add(time.Duration(n) * time.Second)})
	}
	must(t, add("wek_1", g.prod.ID, 1))
	must(t, add("wek_2", g.prod.ID, 2))
	if err := add("wek_3", g.prod.ID, 3); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("a third key: %v", err)
	}
	must(t, add("wek_p", g.preview.ID, 0))
	ks, err := s.WAFEventKeys(ctx, g.project.ID)
	must(t, err)
	if len(ks) != 3 || ks[0].ID != "wek_2" || string(ks[0].Cipher) != "c-wek_2" || ks[0].ProjectID != g.project.ID || ks[0].CreatedBy != g.user.ID || !ks[0].CreatedAt.Equal(at.Add(2*time.Second)) || ks[2].EnvironmentID != g.preview.ID {
		t.Fatalf("%+v", ks)
	}
	gone, err := s.DeleteWAFEventKey(ctx, g.project.ID, "wek_1")
	must(t, err)
	if gone.EnvironmentID != g.prod.ID {
		t.Fatalf("%+v", gone)
	}
	if _, err := s.DeleteWAFEventKey(ctx, g.project.ID, "wek_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	must(t, add("wek_3", g.prod.ID, 3))
}
