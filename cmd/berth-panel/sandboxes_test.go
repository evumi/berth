package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
)

type fakeInnerDrainer struct {
	offlineErr error
	drained    []string
	offlined   []string
	onlined    []string
}

func (f *fakeInnerDrainer) DrainNode(_ context.Context, nodeID string) (deploy.DrainReport, error) {
	f.drained = append(f.drained, nodeID)
	return deploy.DrainReport{}, nil
}

func (f *fakeInnerDrainer) TakeNodeOffline(_ context.Context, nodeID string) error {
	if f.offlineErr != nil {
		return f.offlineErr
	}
	f.offlined = append(f.offlined, nodeID)
	return nil
}

func (f *fakeInnerDrainer) BringNodeOnline(_ context.Context, nodeID string) error {
	f.onlined = append(f.onlined, nodeID)
	return nil
}

func (f *fakeInnerDrainer) NodeOfflineReport(nodeID string) (deploy.OfflineReport, bool) {
	return deploy.OfflineReport{NodeID: nodeID, State: core.NodeOfflineMoving}, true
}

type fakeSandboxDrainer struct {
	drained []string
}

func (f *fakeSandboxDrainer) DrainNode(_ context.Context, nodeID string) error {
	f.drained = append(f.drained, nodeID)
	return nil
}

func TestSandboxDrainerTakeNodeOfflineAndDrain(t *testing.T) {
	ctx := context.Background()
	inner := &fakeInnerDrainer{}
	sbx := &fakeSandboxDrainer{}
	d := sandboxDrainer{inner: inner, sandboxes: sbx}

	// TakeNodeOffline drains active sandboxes once TakeNodeOffline succeeds.
	if err := d.TakeNodeOffline(ctx, "nod_1"); err != nil {
		t.Fatal(err)
	}
	if len(inner.offlined) != 1 || inner.offlined[0] != "nod_1" {
		t.Fatalf("inner.offlined = %v", inner.offlined)
	}
	if len(sbx.drained) != 1 || sbx.drained[0] != "nod_1" {
		t.Fatalf("sbx.drained = %v", sbx.drained)
	}

	// Failed TakeNodeOffline must NOT destroy active sandboxes.
	inner.offlineErr = core.ErrConflict
	if err := d.TakeNodeOffline(ctx, "nod_2"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected conflict, got %v", err)
	}
	if len(sbx.drained) != 1 {
		t.Fatalf("sandboxes drained despite failed TakeNodeOffline: %v", sbx.drained)
	}

	// BringNodeOnline and NodeOfflineReport delegate properly.
	if err := d.BringNodeOnline(ctx, "nod_1"); err != nil || len(inner.onlined) != 1 {
		t.Fatalf("BringNodeOnline = (%v, %v)", err, inner.onlined)
	}
	if rep, ok := d.NodeOfflineReport("nod_1"); !ok || rep.NodeID != "nod_1" {
		t.Fatalf("NodeOfflineReport = (%+v, %v)", rep, ok)
	}
}

func TestScrubS3Error(t *testing.T) {
	raw := errors.New("put failed: access=AKIA123456 secret=s3cr3t/key+val escaped=s3cr3t%2Fkey%2Bval")
	got := scrubS3Error(raw, "AKIA123456", "s3cr3t/key+val")
	for _, leak := range []string{"AKIA123456", "s3cr3t/key+val", "s3cr3t%2Fkey%2Bval"} {
		if strings.Contains(got.Error(), leak) {
			t.Fatalf("scrubS3Error leaked %q in %q", leak, got.Error())
		}
	}
}
