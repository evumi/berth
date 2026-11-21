package dbtemplate

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestCloneAndCloneTo(t *testing.T) {
	var tpl Template
	var calls atomic.Int32
	init := func(p string) error {
		calls.Add(1)
		return os.WriteFile(p, []byte("schema"), 0o600)
	}
	a := tpl.Clone(t, init)
	want := filepath.Join(t.TempDir(), "custom.db")
	b := tpl.CloneTo(t, want, init)
	if b != want || a == b {
		t.Fatalf("paths a=%q b=%q", a, b)
	}
	if err := os.WriteFile(a, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(b)
	if err != nil || string(got) != "schema" {
		t.Fatalf("clone not private: %q %v", got, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("initialize ran %d times", calls.Load())
	}
}
