package procstat

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVmRSS(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status")
	for _, tc := range []struct {
		name, body string
		want       uint64
		ok         bool
	}{
		{"linux", "Name:\tberth\nVmPeak:\t  90000 kB\nVmRSS:\t   51200 kB\nThreads:\t12\n", 51200, true},
		{"no line", "Name:\tberth\n", 0, false},
		{"garbled", "VmRSS:\tlots\n", 0, false},
	} {
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, ok := VmRSS(p); got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %d %v", tc.name, got, ok)
		}
	}
	if _, ok := VmRSS(filepath.Join(t.TempDir(), "missing")); ok {
		t.Error("missing file reported a value")
	}
}
