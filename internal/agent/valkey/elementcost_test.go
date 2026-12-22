package valkey

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestElementCostBoundsTinyElements(t *testing.T) {
	// 20000 one-byte strings: 20 KB of payload, far below MaxTotal when only bytes count.
	reply := "*20000\r\n" + strings.Repeat("$1\r\nx\r\n", 20000)
	for _, tc := range []struct {
		name string
		cost int
		want error
	}{
		{"default counts string bytes only", 0, nil},
		{"fixed cost per element", 256, ErrTooLarge},
		{"cost within budget", 64, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := fakeServer(t, reply)
			conn := NewConn(context.Background(), c)
			defer conn.Close()
			conn.ElementCost = tc.cost
			rs, err := conn.Pipeline([][][]byte{Args("XRANGE", "s", "-", "+")})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if err == nil && len(rs[0].Array) != 20000 {
				t.Fatalf("elements = %d", len(rs[0].Array))
			}
		})
	}
}
