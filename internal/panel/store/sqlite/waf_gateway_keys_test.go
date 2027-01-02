package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Two keys fit a service in an environment, for a rotation; the newest comes first, and each
// environment has its own.
func TestWAFGatewayKeys(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "gwk", 403)
	s := db.Org(g.org.ID)
	at := time.Now().UTC().Truncate(time.Second)
	add := func(id, env string, n int) error {
		return s.CreateWAFGatewayKey(ctx, &store.WAFGatewayKey{ID: id, EnvironmentID: env, ServiceID: g.service.ID, Cipher: []byte("c-" + id), Nonce: []byte("n"), CreatedBy: g.user.ID, CreatedAt: at.Add(time.Duration(n) * time.Second)})
	}
	must(t, add("wgk_1", g.prod.ID, 1))
	must(t, add("wgk_2", g.prod.ID, 2))
	if err := add("wgk_3", g.prod.ID, 3); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("a third key: %v", err)
	}
	must(t, add("wgk_p", g.preview.ID, 0))
	ks, err := s.WAFGatewayKeys(ctx, g.project.ID)
	must(t, err)
	if len(ks) != 3 || ks[0].ID != "wgk_2" || string(ks[0].Cipher) != "c-wgk_2" || ks[0].ProjectID != g.project.ID || ks[0].ServiceID != g.service.ID || ks[0].CreatedBy != g.user.ID || !ks[0].CreatedAt.Equal(at.Add(2*time.Second)) || ks[2].EnvironmentID != g.preview.ID {
		t.Fatalf("%+v", ks)
	}
	gone, err := s.DeleteWAFGatewayKey(ctx, g.project.ID, "wgk_1")
	must(t, err)
	if gone.EnvironmentID != g.prod.ID {
		t.Fatalf("%+v", gone)
	}
	if _, err := s.DeleteWAFGatewayKey(ctx, g.project.ID, "wgk_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	must(t, add("wgk_3", g.prod.ID, 3))
}
