package docker

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestNestedSandboxSecurityOpt(t *testing.T) {
	opt, err := nestedSandboxSecurityOpt()
	if err != nil {
		t.Fatal(err)
	}
	type rule struct {
		Names    []string
		Action   string
		Includes struct{ Caps []string }
		Args     []any
	}
	type profile struct {
		DefaultAction string
		Syscalls      []rule
	}
	var base, got profile
	if err := json.Unmarshal(defaultSeccompProfile, &base); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(opt, "seccomp=")), &got); err != nil {
		t.Fatal(err)
	}
	if got.DefaultAction != "SCMP_ACT_ERRNO" || len(got.Syscalls) != len(base.Syscalls)+1 {
		t.Fatalf("default %s, %d rules, want Docker's profile and one more rule", got.DefaultAction, len(got.Syscalls))
	}
	added := got.Syscalls[len(got.Syscalls)-1]
	if added.Action != "SCMP_ACT_ALLOW" || !slices.Equal(added.Names, nestedSandboxSyscalls) {
		t.Fatalf("added rule = %+v", added)
	}
	// Calls that stay behind a capability, such as loading modules or joining a namespace.
	for _, name := range []string{"bpf", "init_module", "kexec_load", "setns", "perf_event_open", "reboot"} {
		for _, r := range got.Syscalls {
			if slices.Contains(r.Names, name) && r.Action == "SCMP_ACT_ALLOW" && len(r.Includes.Caps) == 0 {
				t.Errorf("%s is allowed without a capability", name)
			}
		}
	}
}
