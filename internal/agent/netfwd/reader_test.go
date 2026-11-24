package netfwd

import (
	"net"
	"net/netip"
	"testing"
	"time"
)

// A Reader route (REDIS_READ_URL) sends a new connection to the first member, in the panel's
// order, that is a replica with its link up, and to the master only while there is none.
func TestRedisReaderRoute(t *testing.T) {
	master := newFakeRedis(t, "master", "pw")
	near := newFakeRedis(t, "slave", "pw")
	far := newFakeRedis(t, "slave", "pw")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	// near first: the panel orders by node, region, then ordinal; the master's place is moot.
	spec := RouteSpec{Key: "e|redis|6381", Listen: l, Redis: &RedisSpec{Reader: true,
		Members: []netip.AddrPort{near.addr(), far.addr(), master.addr()}, User: "berth-probe", Password: "pw", Primary: master.addr()}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	reachedBy := func() string {
		t.Helper()
		before := map[string]int64{"near": near.accepted.Load(), "far": far.accepted.Load(), "master": master.accepted.Load()}
		c, err := net.Dial("tcp", l.String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		auth(t, c, "pw")
		if err := echo(t, c, "x"); err != nil {
			t.Fatal(err)
		}
		for name, f := range map[string]*fakeRedis{"near": near, "far": far, "master": master} {
			if f.accepted.Load() > before[name] {
				return name
			}
		}
		t.Fatal("the connection reached no member")
		return ""
	}
	waitFor(t, "replicas known", 2*time.Second, func() bool { return pickOf(f, "e|redis|6381") == near.addr().String() })
	if got := reachedBy(); got != "near" {
		t.Fatalf("a read went to %s, want the nearest replica", got)
	}
	// The nearest replica's link drops: its sessions close and new reads use the next replica.
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth(t, c, "pw")
	if err := echo(t, c, "x"); err != nil {
		t.Fatal(err)
	}
	near.link.Store("connecting")
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the session on the replica that lost its link is still open")
	}
	if got := reachedBy(); got != "far" {
		t.Fatalf("with the nearest replica cut off a read went to %s, want the other replica", got)
	}
	// No replica left: the master serves the reads.
	far.link.Store("down")
	waitFor(t, "master only", 2*time.Second, func() bool { return pickOf(f, "e|redis|6381") == master.addr().String() })
	if got := reachedBy(); got != "master" {
		t.Fatalf("with no healthy replica a read went to %s, want the master", got)
	}
	// The nearest replica returns: reads go back to it.
	near.link.Store("connected")
	waitFor(t, "near again", 2*time.Second, func() bool { return pickOf(f, "e|redis|6381") == near.addr().String() })
	if got := reachedBy(); got != "near" {
		t.Fatalf("after recovery a read went to %s, want the nearest replica", got)
	}
}

// A read session stays on a replica while a nearer one comes back (reads are harmless anywhere),
// and the master route of the same members still follows the master only.
func TestRedisReaderSessionsStayAndMasterRouteIsUnchanged(t *testing.T) {
	master := newFakeRedis(t, "master", "pw")
	near := newFakeRedis(t, "slave", "pw")
	far := newFakeRedis(t, "slave", "pw")
	near.link.Store("down")
	f := New(Config{Timing: fast})
	defer f.Close()
	members := []netip.AddrPort{near.addr(), far.addr(), master.addr()}
	rl, ml := freeAddr(t), freeAddr(t)
	if err := f.Apply([]RouteSpec{
		{Key: "e|redis|6381", Listen: rl, Redis: &RedisSpec{Reader: true, Members: members, User: "berth-probe", Password: "pw"}},
		{Key: "e|redis|6379", Listen: ml, Redis: &RedisSpec{Members: []netip.AddrPort{master.addr(), near.addr(), far.addr()}, User: "berth-probe", Password: "pw", Primary: master.addr()}},
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "far serves reads", 2*time.Second, func() bool { return pickOf(f, "e|redis|6381") == far.addr().String() })
	c, err := net.Dial("tcp", rl.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	auth(t, c, "pw")
	if err := echo(t, c, "a"); err != nil {
		t.Fatal(err)
	}
	near.link.Store("connected") // nearer replica returns
	time.Sleep(10 * fast.ProbeInterval)
	if err := echo(t, c, "b"); err != nil {
		t.Fatalf("the read session was closed when a nearer replica came back: %v", err)
	}
	// The master route never picks a replica.
	before := master.accepted.Load()
	mc, err := net.Dial("tcp", ml.String())
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Close()
	auth(t, mc, "pw")
	if err := echo(t, mc, "w"); err != nil {
		t.Fatal(err)
	}
	if master.accepted.Load() == before {
		t.Fatal("the master route did not reach the master")
	}
}

// pickOf is the member a new connection to route key would go to.
func pickOf(f *Forwarder, key string) string {
	for _, st := range f.Stats() {
		if st.Key == key {
			return st.Master
		}
	}
	return ""
}
