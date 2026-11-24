package configsrv

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
)

// Regional KV (docs/proposals/regional-platform-services.md §2.2, §2.5): the proxy connects to
// the cell the panel chose for this node, and the read port to a nearby member. One environment
// on the loopback gateway 127.0.0.1 keeps these tests independent of Linux's 127.0.0.0/8 aliases.

const thisNode = "nod_here"

func newRegionalKVServer(t *testing.T) (s *Server, kvPort, readPort int) {
	t.Helper()
	port, kvPort, readPort := freePort(t), freePort(t), freePort(t)
	d := &fakeDocker{nets: map[string]Net{"berth-enva": {Name: "berth-enva", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}}
	s = New(Config{Port: port, KVPort: kvPort, KVReadPort: readPort, Docker: d, NodeID: thisNode})
	t.Cleanup(s.Close)
	must(t, s.Reconcile(context.Background()))
	return s, kvPort, readPort
}

var kvUsers = map[string][2]string{"env-enva": {"pa", "e:enva:"}}

// rpc is a connected client: it sends inline commands and reads one reply line.
type rpc struct {
	c net.Conn
	r *bufio.Reader
}

func dialRPC(t *testing.T, port int) *rpc {
	t.Helper()
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &rpc{c: c, r: bufio.NewReader(c)}
}

func (r *rpc) do(cmd string) (string, error) {
	_ = r.c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(r.c, cmd+"\r\n"); err != nil {
		return "", err
	}
	return r.r.ReadString('\n')
}

// authed connects and authenticates as the environment's user; a proxy that closed the
// connection (no cell, no member) shows as an error.
func authedRPC(t *testing.T, port int) (*rpc, error) {
	t.Helper()
	r := dialRPC(t, port)
	if l, err := r.do("AUTH env-enva pa"); err != nil || l != "+OK\r\n" {
		if err == nil {
			t.Fatalf("AUTH: %q", l)
		}
		return nil, err
	}
	return r, nil
}

func kvCell(backend, region string) *agentpb.EnvKV {
	return &agentpb.EnvKV{Backend: backend, User: "env-enva", Password: "pa", Prefix: "e:enva:", CellRegion: region}
}

// The same environment on two nodes of two regions reaches two different Valkeys, and a node
// that moves to another region (or whose cell changes) has its connections to the old cell closed.
func TestKVProxyFollowsTheNodesCell(t *testing.T) {
	ctx := context.Background()
	nrt, sgp := newFakeValkey(t, kvUsers), newFakeValkey(t, kvUsers)
	nrtNode, _, _ := newRegionalKVServer(t)
	sgpNode, sgpKV, _ := newRegionalKVServer(t)
	tok, _ := configdoc.NewToken()
	must(t, nrtNode.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kvCell(nrt.addr(), "nrt"))}}))
	must(t, sgpNode.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kvCell(sgp.addr(), "sgp"))}}))

	kvPort := nrtNode.cfg.KVPort
	a, err := authedRPC(t, kvPort)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := a.do("SET e:enva:k tokyo"); err != nil || l != "+OK\r\n" {
		t.Fatalf("SET: %q %v", l, err)
	}
	b, err := authedRPC(t, sgpKV)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := b.do("SET e:enva:k singapore"); err != nil || l != "+OK\r\n" {
		t.Fatalf("SET: %q %v", l, err)
	}
	nrt.mu.Lock()
	sgp.mu.Lock()
	if nrt.data["e:enva:k"] != "tokyo" || sgp.data["e:enva:k"] != "singapore" {
		t.Fatalf("two nodes of one environment share a cell: nrt=%v sgp=%v", nrt.data, sgp.data)
	}
	sgp.mu.Unlock()
	nrt.mu.Unlock()

	// The same cell again (a periodic re-push, the primary list reordered): nothing closes.
	must(t, nrtNode.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kvCell(nrt.addr(), "nrt"))}}))
	if l, err := a.do("GET e:enva:k"); err != nil || l != "$5\r\n" {
		t.Fatalf("connection to an unchanged cell: %q %v", l, err)
	}
	_, _ = a.r.ReadString('\n') // the value line
	// The node moved to the other region: its old connection is closed, new ones reach sgp.
	must(t, nrtNode.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kvCell(sgp.addr(), "sgp"))}}))
	if l, err := a.do("GET e:enva:k"); err == nil {
		t.Fatalf("a connection to the old cell survived the move: %q", l)
	}
	c, err := authedRPC(t, kvPort)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := c.do("GET e:enva:k"); err != nil || l != "$9\r\n" { // "singapore"
		t.Fatalf("after the move: %q %v", l, err)
	}
}

// Naming another region with the same backend still closes connections (the cell is part of
// the entry), so a relabelled node does not keep sessions of its old cell.
func TestKVCellRegionChangeClosesConnections(t *testing.T) {
	ctx := context.Background()
	vk := newFakeValkey(t, kvUsers)
	s, kvPort, _ := newRegionalKVServer(t)
	tok, _ := configdoc.NewToken()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kvCell(vk.addr(), "nrt"))}}))
	a, err := authedRPC(t, kvPort)
	if err != nil {
		t.Fatal(err)
	}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kvCell(vk.addr(), "sgp"))}}))
	if l, err := a.do("PING"); err == nil {
		t.Fatalf("connection survived a cell change: %q", l)
	}
}

func readEntry(near, far *fakeValkey, extra ...*agentpb.DatabaseBackend) *agentpb.EnvKV {
	kv := kvCell(near.addr(), "nrt")
	ms := []*agentpb.DatabaseBackend{{Addr: near.addr(), NodeId: thisNode, Region: "nrt"}, {Addr: far.addr(), NodeId: thisNode, Region: "sgp"}}
	kv.ReadMembers = append(ms, extra...)
	kv.ReadBackend = near.addr()
	return kv
}

// The read port reaches the nearest member that answers, skips one that does not, and is closed
// (not refused later) when the entry has no read member.
func TestKVReadPortReachesTheNearestMember(t *testing.T) {
	ctx := context.Background()
	near, far := newFakeValkey(t, kvUsers), newFakeValkey(t, kvUsers)
	near.data["e:enva:k"], far.data["e:enva:k"] = "near", "far!"
	s, _, readPort := newRegionalKVServer(t)
	if s.KVReadURL("berth-enva") != "127.0.0.1:"+strconv.Itoa(readPort) || s.Status().GetKvReadPort() != int32(readPort) {
		t.Fatalf("read URL %q status %d", s.KVReadURL("berth-enva"), s.Status().GetKvReadPort())
	}
	tok, _ := configdoc.NewToken()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, readEntry(near, far))}}))
	get := func() string {
		t.Helper()
		r, err := authedRPC(t, readPort)
		if err != nil {
			return "closed"
		}
		l, err := r.do("GET e:enva:k")
		if err != nil {
			return "closed"
		}
		if l[0] == '$' {
			v, _ := r.r.ReadString('\n')
			return v[:len(v)-2]
		}
		return l
	}
	if got := get(); got != "near" {
		t.Fatalf("read from %q, want the nearest member", got)
	}
	near.ln.Close() // the nearest member stops answering
	if got := get(); got != "far!" {
		t.Fatalf("read from %q, want the next member", got)
	}
	if got := get(); got != "far!" { // the dead one is skipped without a new dial
		t.Fatalf("read from %q on the second try", got)
	}
	// No read member: nothing to forward to, the port closes the connection.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kvCell(far.addr(), "nrt"))}}))
	if got := get(); got != "closed" {
		t.Fatalf("read without a member: %q", got)
	}
}

// A loopback member of another node is not dialable from here; and a change of the member set
// closes read connections while a mere reordering does not.
func TestKVReadConnectionsAndMemberChanges(t *testing.T) {
	ctx := context.Background()
	a, b := newFakeValkey(t, kvUsers), newFakeValkey(t, kvUsers)
	other := newFakeValkey(t, kvUsers)
	s, _, readPort := newRegionalKVServer(t)
	tok, _ := configdoc.NewToken()
	otherNode := &agentpb.DatabaseBackend{Addr: other.addr(), NodeId: "nod_elsewhere", Region: "nrt"}
	kv := readEntry(a, b)
	kv.ReadMembers = append([]*agentpb.DatabaseBackend{otherNode}, kv.ReadMembers...) // nearest on paper, unreachable from here
	kv.ReadBackend = other.addr()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kv)}}))
	r, err := authedRPC(t, readPort)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := r.do("PING"); err != nil || l != "+PONG\r\n" {
		t.Fatalf("PING: %q %v", l, err)
	}
	if n := other.commands(); len(n) != 0 {
		t.Fatalf("a loopback member of another node was dialled: %v", n)
	}
	// Same members, other order (a different nearness ranking): the connection stays.
	re := readEntry(b, a)
	re.Backend = kv.Backend // the cell itself is unchanged
	re.ReadMembers = append([]*agentpb.DatabaseBackend{otherNode}, re.ReadMembers...)
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, re)}}))
	if l, err := r.do("PING"); err != nil || l != "+PONG\r\n" {
		t.Fatalf("a reordering closed the connection: %q %v", l, err)
	}
	// A member left: its connections end.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, readEntry(a, a))}}))
	if l, err := r.do("PING"); err == nil {
		t.Fatalf("a connection survived a change of members: %q", l)
	}
}

func TestKVRegionalEntryValidation(t *testing.T) {
	ctx := context.Background()
	s, _, _ := newRegionalKVServer(t)
	tok, _ := configdoc.NewToken()
	for name, mut := range map[string]func(*agentpb.EnvKV){
		"region":       func(k *agentpb.EnvKV) { k.CellRegion = "NRT!" },
		"read backend": func(k *agentpb.EnvKV) { k.ReadBackend = "valkey:6379" },
		"any address":  func(k *agentpb.EnvKV) { k.ReadBackend = "0.0.0.0:6379" },
		"read member":  func(k *agentpb.EnvKV) { k.ReadMembers = []*agentpb.DatabaseBackend{{Addr: "10.0.0.1:1"}} },
		"hostname member": func(k *agentpb.EnvKV) {
			k.ReadMembers = []*agentpb.DatabaseBackend{{Addr: "kv.example.com:1", NodeId: "n"}}
		},
		"too many": func(k *agentpb.EnvKV) {
			for i := 0; i < 20; i++ {
				k.ReadMembers = append(k.ReadMembers, &agentpb.DatabaseBackend{Addr: "10.0.0.1:" + strconv.Itoa(1000+i), NodeId: "n"})
			}
		},
	} {
		kv := kvCell("10.0.0.1:6379", "nrt")
		mut(kv)
		if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kv)}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := kvCell("10.0.0.1:6379", "nrt")
	ok.ReadBackend = "10.0.0.2:6379"
	ok.ReadMembers = []*agentpb.DatabaseBackend{{Addr: "10.0.0.2:6379", NodeId: "n", Region: "sgp"}}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, ok)}}))
}
