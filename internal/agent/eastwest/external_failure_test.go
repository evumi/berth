package eastwest

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

type stoppableExternal struct {
	fakeExternal
	stopped []string
}

func (s *stoppableExternal) StopExternal(_ context.Context, id string) error {
	s.stopped = append(s.stopped, id)
	return nil
}

func TestExternalUpdateStopsListenerWhenFirewallFails(t *testing.T) {
	ctx := context.Background()
	ext := &stoppableExternal{}
	ext.set(pgContainer())
	fe := &fakeExec{}
	m := New(Config{Docker: newFakeDocker("berth-env_a"), External: ext, Isolator: &Isolator{Exec: fe}, ExternalStateFile: t.TempDir() + "/state.json", Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	fe.fail = func(string) bool { return true }
	err := m.SetExternalAllowlist(ctx, &agentpb.SetExternalAllowlist{ContainerId: "ctr_pg", InstanceId: "ins_pg", ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"203.0.113.0/24"}}}})
	if err == nil || len(ext.stopped) != 1 || ext.stopped[0] != "ctr_pg" {
		t.Fatalf("failed change left listener open: %v %v", err, ext.stopped)
	}
}

func TestPrepareExternalRejectsIPv6OnlyFirewallFailure(t *testing.T) {
	ctx := context.Background()
	fe := &fakeExec{}
	m := New(Config{Docker: newFakeDocker("berth-env_a"), External: &fakeExternal{}, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil }})
	m.Init(ctx)
	fe.fail = func(name string) bool { return strings.HasPrefix(name, "ip6tables-restore ") }
	_, err := m.PrepareExternal(ctx, "ins_new", "berth-env_a", []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"203.0.113.0/24"}}})
	if !errors.Is(err, ErrAllowlistNotEnforced) {
		t.Fatalf("IPv6 failure accepted: %v", err)
	}
}
