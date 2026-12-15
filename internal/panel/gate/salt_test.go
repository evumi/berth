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

func TestAttackModeKeysPreseedTomorrowAcrossMidnight(t *testing.T) {
	now := time.Date(2026, 12, 8, 23, 55, 0, 0, time.UTC)
	g := New(Config{Now: func() time.Time { return now }})

	cur1, prev1, next1 := g.attackModeKeys()
	if len(cur1) != 32 || len(prev1) != 32 || len(next1) != 32 {
		t.Fatalf("unexpected initial pow keys: %d %d %d", len(cur1), len(prev1), len(next1))
	}
	if bytes.Equal(cur1, prev1) || bytes.Equal(cur1, next1) || bytes.Equal(prev1, next1) {
		t.Fatal("today, yesterday, and tomorrow PoW keys must be distinct")
	}

	// Cross UTC midnight: previous tomorrow key becomes today's key, previous today becomes yesterday's.
	now = time.Date(2026, 12, 9, 0, 1, 0, 0, time.UTC)
	cur2, prev2, next2 := g.attackModeKeys()
	if !bytes.Equal(cur2, next1) {
		t.Fatal("day+1 current PoW key did not match pre-seeded next PoW key from previous day")
	}
	if !bytes.Equal(prev2, cur1) {
		t.Fatal("day+1 previous PoW key did not match prior day's current PoW key")
	}
	if bytes.Equal(next2, cur2) || bytes.Equal(next2, prev2) {
		t.Fatal("day+2 next PoW key must be fresh")
	}
}
