package wafplugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func TestDisabledRestoreAndBounds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m := New(ctx, Config{DataDir: dir, Version: "v1.2.3"})
	if err := m.Set(ctx, &agentpb.SetWAFPlugin{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	m.Close()
	if _, err := os.Stat(filepath.Join(dir, "waf-plugin.json")); err != nil {
		t.Fatal(err)
	}
	m = New(ctx, Config{DataDir: dir, Version: "v1.2.3"})
	defer m.Close()
	if m.Status().State != "disabled" {
		t.Fatal(m.Status())
	}
	if err := m.Configure(ctx, make([]core.WAFProfile, wafwire.MaxProfiles+1)); err == nil {
		t.Fatal("unbounded profiles")
	}
	for i := 0; i < 1100; i++ {
		m.Event(core.WAFEvent{At: time.Now()})
	}
	if m.Status().Dropped != 100 || len(m.Events()) != 100 {
		t.Fatal("unbounded event queue")
	}
	if _, err := m.Inspect(ctx, wafwire.Request{}); err == nil || m.Status().Failures != 1 {
		t.Fatal("missing plugin not counted")
	}
}
