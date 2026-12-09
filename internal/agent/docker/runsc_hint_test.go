package docker

import (
	"errors"
	"strings"
	"testing"
)

func TestWithRunscStartHint(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  string
		hint bool
	}{
		{"runsc exec failure", "Error response from daemon: /usr/local/lib/gvisor/runsc start abc failed: exit status 128", true},
		{"other runsc failure", "runsc start abc failed: exit status 1", false},
		{"exit 128 without runsc", "runc start failed: exit status 128", false},
		{"unrelated", "port is already allocated", false},
	} {
		orig := errors.New(tc.err)
		got := withRunscStartHint(orig)
		if !errors.Is(got, orig) {
			t.Errorf("%s: original error not wrapped", tc.name)
		}
		if has := strings.Contains(got.Error(), "does not exist in the image"); has != tc.hint {
			t.Errorf("%s: hint=%v, want %v (%q)", tc.name, has, tc.hint, got)
		}
	}
	if withRunscStartHint(nil) != nil {
		t.Error("nil must stay nil")
	}
}
