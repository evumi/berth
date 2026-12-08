package gate

import (
	"bytes"
	"testing"
	"time"
)

func TestVisitorSaltsPreseedTomorrowAcrossMidnight(t *testing.T) {
	now := time.Date(2026, 12, 8, 23, 50, 0, 0, time.UTC)
	g := New(Config{Now: func() time.Time { return now }})

	d1, s1, nd1, ns1 := g.visitorSalts()
	if d1 != "2026-12-08" || nd1 != "2026-12-09" || len(s1) != 32 || len(ns1) != 32 {
		t.Fatalf("unexpected initial salts: (%q, %d), (%q, %d)", d1, len(s1), nd1, len(ns1))
	}
	if bytes.Equal(s1, ns1) {
		t.Fatal("today and tomorrow salts must differ")
	}

	// Cross UTC midnight: previous tomorrow salt becomes today's exact salt.
	now = time.Date(2026, 12, 9, 0, 1, 0, 0, time.UTC)
	d2, s2, nd2, ns2 := g.visitorSalts()
	if d2 != "2026-12-09" || nd2 != "2026-12-10" {
		t.Fatalf("unexpected rollover days: %q, %q", d2, nd2)
	}
	if !bytes.Equal(s2, ns1) {
		t.Fatal("day+1 current salt did not match pre-seeded next salt from previous day")
	}
	if bytes.Equal(ns2, s2) {
		t.Fatal("day+2 next salt must be fresh")
	}
}
