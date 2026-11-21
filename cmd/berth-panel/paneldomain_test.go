package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// --reset-panel-domain removes the stored setting (the recovery path when a wrong domain locks
// the admin out) and is a no-op without one.
func TestResetPanelDomain(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.Open(freshTestDB(t, filepath.Join(dir, "berth.db")))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.System().PutSystemSetting(ctx, paneldomain.SettingKey, []byte(`{"domain":"berth.example.com","active":"berth.example.com","https_only":true}`)); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := resetPanelDomain(dir); err != nil {
		t.Fatal(err)
	}
	db, err = sqlite.Open(filepath.Join(dir, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.System().SystemSetting(ctx, paneldomain.SettingKey); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("setting still there: %v", err)
	}
	if err := resetPanelDomain(dir); err != nil {
		t.Fatalf("second reset: %v", err)
	}
}

func TestPanelRedirectExempt(t *testing.T) {
	for path, want := range map[string]bool{
		"/.well-known/acme-challenge/tok": true,
		"/api/v1/github/webhook":          true,
		"/v1/config":                      true,
		"/v1/config/watch":                true,
		"/gate/authorize":                 true,
		"/":                               false,
		"/login":                          false,
		"/api/v1/me":                      false,
		"/install.sh":                     false,
	} {
		if got := panelRedirectExempt(httptest.NewRequest("GET", path, nil)); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
}
