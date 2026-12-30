package quota

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The reported case: a 1 GiB service that needs 512 MiB must not use up a 1.5 GiB team quota.
func TestExplicitMemoryQuotaCountsReservations(t *testing.T) {
	ctx := context.Background()
	reserved := func(name string, mem, request int) core.Service {
		s := named(name, 1, mem, 100)
		s.Resources.MemoryRequestMB = request
		return s
	}
	c := inheritedChecker(smallNode)
	next := reserved("next", 1024, 512)

	os, _ := setup(t, core.Org{MaxMemoryMB: 1536}, reserved("a", 1024, 512))
	if err := c.CheckServices(ctx, os, &next); err != nil {
		t.Fatalf("1024 MiB reserved of 1536 refused: %v", err)
	}
	u, err := ReadUsage(ctx, os)
	if err != nil || u.MemoryMB != 1024 || u.MemoryRequestMB != 512 {
		t.Fatalf("usage = %+v, %v", u, err)
	}
	over := reserved("over", 2048, 1025)
	if err := c.CheckServices(ctx, os, &over); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("1537 MiB reserved of 1536 accepted: %v", err)
	}

	// Without a reservation the whole limit counts, as before.
	os, pid := setup(t, core.Org{MaxMemoryMB: 1536}, reserved("a", 1024, 0))
	next.Resources.MemoryRequestMB = 0
	if err := c.CheckServices(ctx, os, &next); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("2048 MiB of limits against 1536 accepted: %v", err)
	}
	// Raising only the limit is not growth.
	a := byName(t, os, pid)["a"]
	a.Resources.MemoryMB, a.Resources.MemoryRequestMB = 4096, 1024
	if err := c.CheckServices(ctx, os, a); err != nil {
		t.Fatalf("higher limit with the same reservation: %v", err)
	}
}
