package main

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/evumi/berth/internal/core"
)

type fakePreviewHooks struct {
	reclaimed [][2]string
	dropped   [][2]string
	err       error
}

func (*fakePreviewHooks) SnapshotPreview(context.Context, string, *core.Environment) error {
	return nil
}

func (h *fakePreviewHooks) Drop(_ context.Context, org, env string) error {
	h.dropped = append(h.dropped, [2]string{org, env})
	return h.err
}

func (h *fakePreviewHooks) Reclaim(_ context.Context, org, env string) error {
	h.reclaimed = append(h.reclaimed, [2]string{org, env})
	return h.err
}

func TestPreviewHooksIncludeCronCleanupAndPreserveFailure(t *testing.T) {
	for _, drop := range []bool{false, true} {
		t.Run(map[bool]string{false: "archive", true: "delete"}[drop], func(t *testing.T) {
			pending := errors.New("cron cleanup pending")
			config, queues, storage := &fakePreviewHooks{}, &fakePreviewHooks{}, &fakePreviewHooks{}
			cron := &fakePreviewHooks{err: pending}
			h := previewHooks{config: config, queues: queues, storage: storage, cron: cron}
			call := h.Reclaim
			if drop {
				call = h.Drop
			}
			if err := call(context.Background(), "org-a", "preview-a"); !errors.Is(err, pending) {
				t.Fatalf("cleanup error hidden: %v", err)
			}
			want := [][2]string{{"org-a", "preview-a"}}
			if !reflect.DeepEqual(cron.reclaimed, want) || !reflect.DeepEqual(storage.reclaimed, want) {
				t.Fatalf("runtime cleanup not forwarded: cron=%v storage=%v", cron.reclaimed, storage.reclaimed)
			}
			if drop {
				if !reflect.DeepEqual(config.dropped, want) || !reflect.DeepEqual(queues.dropped, want) {
					t.Fatal("deletion did not drop config/queue definitions")
				}
			} else if !reflect.DeepEqual(queues.reclaimed, want) || len(config.dropped) != 0 {
				t.Fatal("archive changed the definition retention contract")
			}
		})
	}
}
