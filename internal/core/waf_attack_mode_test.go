package core

import (
	"errors"
	"testing"
)

func TestNormalizeAttackMode(t *testing.T) {
	if got, err := NormalizeAttackMode(nil); err != nil || got != nil {
		t.Fatalf("nil: %+v, %v", got, err)
	}
	got, err := NormalizeAttackMode(&WAFAttackMode{
		Enabled:     true,
		BypassPaths: []string{" /healthz ", "/api/webhooks/", "/healthz", ""},
	})
	if err != nil {
		t.Fatalf("valid attack mode: %v", err)
	}
	if got.Difficulty != AttackModeDefaultDifficulty || got.TTLMinutes != AttackModeDefaultTTLMinutes {
		t.Fatalf("defaults mismatch: %+v", got)
	}
	if len(got.BypassPaths) != 2 || got.BypassPaths[0] != "/healthz" || got.BypassPaths[1] != "/api/webhooks/" {
		t.Fatalf("unexpected bypass paths: %v", got.BypassPaths)
	}
	for _, tc := range []WAFAttackMode{
		{Enabled: true, Difficulty: 10},
		{Enabled: true, Difficulty: 25},
		{Enabled: true, TTLMinutes: 1},
		{Enabled: true, TTLMinutes: 99999},
		{Enabled: true, BypassPaths: []string{"no-leading-slash"}},
		{Enabled: true, BypassPaths: []string{"/bad/*"}},
		{Enabled: true, BypassPaths: []string{"/a/../b"}},
	} {
		if _, err := NormalizeAttackMode(&tc); !errors.Is(err, ErrInvalid) {
			t.Errorf("want ErrInvalid for %+v, got %v", tc, err)
		}
	}
}

func TestEffectiveAttackModeIndependentOfCoraza(t *testing.T) {
	s := DefaultWAFSettings()
	s.Production.AttackMode = &WAFAttackMode{Enabled: true, Difficulty: 16, TTLMinutes: 15, BypassPaths: []string{"/healthz"}}
	prof := EffectiveAttackMode(s, EnvProduction)
	if prof == nil || !prof.Enabled || prof.Difficulty != 16 || prof.TTLSeconds != 900 {
		t.Fatalf("unexpected effective attack mode: %+v", prof)
	}
	if EffectiveAttackMode(s, EnvPreview) != nil {
		t.Fatal("preview attack mode should stay nil")
	}
	// Toggling attack mode must never change EffectiveWAF's CRS profile ID.
	p := DefaultWAFPlatform()
	p.Enabled = true
	s.Production.Enabled = true
	w1 := EffectiveWAF(p, s, EnvProduction, nil)
	s.Production.AttackMode = nil
	w2 := EffectiveWAF(p, s, EnvProduction, nil)
	if w1.ID != w2.ID {
		t.Fatalf("attack mode changed CRS profile ID: %s vs %s", w1.ID, w2.ID)
	}
}
