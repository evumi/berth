package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// Bursts of concurrent queries must reuse pooled connections: a reopened connection parses the
// whole schema again, which used to be most of an idle panel's CPU (issue #93).
func TestPoolKeepsConnectionsBetweenBursts(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	burst := func() {
		conns := make([]*sql.Conn, maxConns)
		for i := range conns {
			c, err := d.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.PingContext(ctx); err != nil {
				t.Fatal(err)
			}
			conns[i] = c
		}
		for _, c := range conns {
			_ = c.Close()
		}
	}
	for range 3 {
		burst()
	}
	s := d.db.Stats()
	if s.MaxIdleClosed != 0 || s.OpenConnections != maxConns || s.Idle != maxConns {
		t.Fatalf("connections were closed between bursts: %+v", s)
	}
}
