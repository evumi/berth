package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// --max-previews is the creation limit for orgs without their own max_previews; sleeping
// previews count toward it.
func TestPreviewQuotaUsesFlag(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org1"}, "usr1", nil); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org1")
	if _, err := os.CreateProject(ctx, &core.Project{ID: "prj1"}); err != nil {
		t.Fatal(err)
	}
	for i, status := range []core.EnvStatus{core.EnvActive, core.EnvSleeping} {
		e := &core.Environment{ID: "env_p" + string(rune('a'+i)), ProjectID: "prj1", Kind: core.EnvPreview, Name: "pr-" + string(rune('1'+i)), Status: status}
		if err := os.CreateEnvironment(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if err := previewQuota(2).CheckPreview(ctx, os); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("--max-previews 2 with 2 previews (one asleep): %v", err)
	}
	if err := previewQuota(3).CheckPreview(ctx, os); err != nil {
		t.Fatalf("--max-previews 3: %v", err)
	}
	// The org's own limit wins over the flag.
	if err := os.UpdateQuotas(ctx, &core.Org{MaxPreviews: 5}); err != nil {
		t.Fatal(err)
	}
	if err := previewQuota(2).CheckPreview(ctx, os); err != nil {
		t.Fatalf("org max_previews 5: %v", err)
	}
}

type fakeDrain struct{ release chan struct{} }

func (f fakeDrain) Drain(ctx context.Context) bool {
	select {
	case <-f.release:
		return true
	case <-ctx.Done():
		return false
	}
}

// Shutdown waits for accepted webhook events, bounded.
func TestDrainWebhooks(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	f := fakeDrain{release: make(chan struct{})}
	start := time.Now()
	if drainWebhooks(f, 30*time.Millisecond, log) || time.Since(start) < 30*time.Millisecond {
		t.Fatal("did not wait for the bound")
	}
	close(f.release)
	if !drainWebhooks(f, time.Second, log) {
		t.Fatal("finished events not reported")
	}
}
