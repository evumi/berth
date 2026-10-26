package sqlite

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestSystemSettings(t *testing.T) {
	db := openTest(t)
	s := db.System()
	ctx := context.Background()
	_, err := s.SystemSetting(ctx, "panel_domain")
	isErr(t, err, core.ErrNotFound)
	must(t, s.PutSystemSetting(ctx, "panel_domain", []byte(`{"domain":"a.example.com"}`)))
	must(t, s.PutSystemSetting(ctx, "panel_domain", []byte(`{"domain":"b.example.com"}`)))
	must(t, s.PutSystemSetting(ctx, "other", []byte(`{}`)))
	v, err := s.SystemSetting(ctx, "panel_domain")
	must(t, err)
	if string(v) != `{"domain":"b.example.com"}` {
		t.Fatalf("value %s", v)
	}
	must(t, s.DeleteSystemSetting(ctx, "panel_domain"))
	must(t, s.DeleteSystemSetting(ctx, "panel_domain"))
	_, err = s.SystemSetting(ctx, "panel_domain")
	isErr(t, err, core.ErrNotFound)
	if _, err := s.SystemSetting(ctx, "other"); err != nil {
		t.Fatal(err)
	}
}
