package eastwest

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestRestricted(t *testing.T) {
	tests := []struct {
		name string
		p    *agentpb.ExternalPort
		want bool
	}{
		{"no allowlist is open", &agentpb.ExternalPort{}, false},
		{"0.0.0.0/0 still needs rules", &agentpb.ExternalPort{AllowCidrs: []string{"0.0.0.0/0"}}, true},
		{"::/0 still needs rules", &agentpb.ExternalPort{AllowCidrs: []string{"::/0"}}, true},
		{"list containing 0/0 still needs rules", &agentpb.ExternalPort{AllowCidrs: []string{"203.0.113.0/24", "::/0"}}, true},
		{"prefix is restricted", &agentpb.ExternalPort{AllowCidrs: []string{"203.0.113.0/24"}}, true},
		{"closed is restricted", &agentpb.ExternalPort{Closed: true, AllowCidrs: []string{"0.0.0.0/32"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Restricted(tt.p); got != tt.want {
				t.Fatalf("restricted = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPrepareExternalRefusesRestrictedWithoutEnforcement(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	m := New(Config{Docker: fd, External: &fakeExternal{}, Log: quiet(), HostAddrs: hosts})

	restrictedPort := []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"203.0.113.0/24"}}}
	done, err := m.PrepareExternal(ctx, "ins_pg", "berth-env_a", restrictedPort)
	if !errors.Is(err, ErrAllowlistNotEnforced) {
		t.Fatalf("restricted port without enforcement: err = %v, want ErrAllowlistNotEnforced", err)
	}
	done()
	if len(m.extPending) != 0 {
		t.Fatalf("refused port left a pending entry: %v", m.extPending)
	}

	closed := []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, Closed: true, AllowCidrs: closedCIDRsForTest()}}
	if _, err := m.PrepareExternal(ctx, "ins_pg", "berth-env_a", closed); !errors.Is(err, ErrAllowlistNotEnforced) {
		t.Fatalf("closed port without enforcement: err = %v, want ErrAllowlistNotEnforced", err)
	}

	open := []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432}}
	if _, err := m.PrepareExternal(ctx, "ins_pg", "berth-env_a", open); errors.Is(err, ErrAllowlistNotEnforced) {
		t.Fatalf("open port must not be refused: %v", err)
	}
}

func TestPrepareExternalRefusesWhenRulesFail(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{}
	m := New(Config{Docker: fd, External: &fakeExternal{}, ExternalStateFile: t.TempDir() + "/state.json", Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	fe.fail = func(string) bool { return true }

	restrictedPort := []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"203.0.113.0/24"}}}
	if _, err := m.PrepareExternal(ctx, "ins_pg", "berth-env_a", restrictedPort); !errors.Is(err, ErrAllowlistNotEnforced) {
		t.Fatalf("rule write failure: err = %v, want ErrAllowlistNotEnforced", err)
	}
	if len(m.extPending) != 0 {
		t.Fatalf("refused port left a pending entry: %v", m.extPending)
	}
}

func closedCIDRsForTest() []string { return []string{"0.0.0.0/32", "::/128"} }
