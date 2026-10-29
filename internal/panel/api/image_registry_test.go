package api

import (
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"testing"
)

func TestImageRegistryCredentialScope(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	os := h.db.Org(w.orgA)
	c := &core.RegistryCredential{ID: "rcr_image_pull", Name: "pull", Server: "ghcr.io", Username: "bot"}
	if err := os.CreateRegistryCredential(t.Context(), c, store.SealedSecret{Cipher: []byte("sealed"), Nonce: []byte("nonce")}); err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{Source: core.Source{Type: core.SourceImage, Image: "ghcr.io/acme/private:v1", RegistryCredentialID: c.ID}}
	if err := h.s.checkBuildChange(t.Context(), os, nil, svc, core.RoleOwner); err != nil {
		t.Fatal(err)
	}
	if err := h.s.checkBuildChange(t.Context(), os, nil, svc, core.RoleMember); err == nil {
		t.Fatal("member attached credential")
	}
	if err := h.s.checkBuildChange(t.Context(), h.db.Org("other-org"), nil, svc, core.RoleOwner); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org: %v", err)
	}
	changed := *svc
	changed.Source.Image = "attacker.example/acme/private:v1"
	if err := h.s.checkBuildChange(t.Context(), os, svc, &changed, core.RoleOwner); err == nil {
		t.Fatal("credential sent to different registry")
	}
	if err := h.s.checkBuildChange(t.Context(), os, svc, svc, core.RoleMember); err != nil {
		t.Fatal("member cannot preserve credential", err)
	}
	changed = *svc
	changed.Source.RegistryCredentialID = ""
	if err := h.s.checkBuildChange(t.Context(), os, svc, &changed, core.RoleMember); err == nil {
		t.Fatal("member removed credential")
	}
}
