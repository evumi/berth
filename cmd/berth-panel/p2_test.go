package main

import (
	"flag"
	"io"
	"testing"
)

// TestBackupHourFlag: 0 means midnight, unset means the built-in default, and values outside
// 0-23 fail flag parsing.
func TestBackupHourFlag(t *testing.T) {
	parse := func(args ...string) (*int, error) {
		var h hourFlag
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.Var(&h, "backup-hour", "")
		err := fs.Parse(args)
		return h.h, err
	}
	if h, err := parse(); err != nil || h != nil {
		t.Fatalf("unset: %v %v", h, err)
	}
	for _, v := range []int{0, 3, 23} {
		if h, err := parse("--backup-hour", itoa(v)); err != nil || h == nil || *h != v {
			t.Fatalf("%d: %v %v", v, h, err)
		}
	}
	for _, bad := range []string{"-1", "24", "99", "x", ""} {
		if _, err := parse("--backup-hour=" + bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func itoa(n int) string { var h hourFlag; h.h = &n; return h.String() }
