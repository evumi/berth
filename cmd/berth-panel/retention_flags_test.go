package main

import "testing"

func TestCheckRetentionFlags(t *testing.T) {
	for _, c := range []struct {
		keep, days int
		ok         bool
	}{{10, 5, true}, {1, 1, true}, {0, 5, false}, {10, 0, false}, {-1, 5, false}} {
		if err := checkRetentionFlags(c.keep, c.days); (err == nil) != c.ok {
			t.Errorf("keep=%d days=%d: %v", c.keep, c.days, err)
		}
	}
}
