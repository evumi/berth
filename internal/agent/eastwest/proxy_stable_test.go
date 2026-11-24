package eastwest

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// These tests state the contract of the env proxies in terms of what a client sees: a service's
// proxy keeps its container, and so its address and its established connections, for as long as
// the service's own names exist, whatever other services do. They look containers up by the
// alias they carry, not by name, so they do not depend on how the agent names or groups them.

type stableHarness struct {
	t   *testing.T
	fd  *fakeDocker
	m   *Manager
	ver int
}

func newStableHarness(t *testing.T) *stableHarness {
	t.Helper()
	fd := newFakeDocker("berth-env_a")
	// ReplaceGrace < 0: a replaced proxy goes at once, so a leftover never hides a recreation.
	m := New(Config{Docker: fd, IsolationOff: "x", Log: quiet(), HostAddrs: hosts, ReplaceGrace: -1})
	return &stableHarness{t: t, fd: fd, m: m}
}

func (h *stableHarness) apply(svcs ...*agentpb.ProxiedService) {
	h.t.Helper()
	h.ver++
	if _, _, err := h.m.Apply(context.Background(), &agentpb.ApplyEnvProxies{Version: fmt.Sprintf("%016d", h.ver), Envs: []*agentpb.EnvProxy{env("env_a", svcs...)}}); err != nil {
		h.t.Fatalf("apply %d: %v", h.ver, err)
	}
}

// holder is the running container that answers for alias (nil: none).
func (h *stableHarness) holder(alias string) *fakeContainer {
	h.fd.mu.Lock()
	defer h.fd.mu.Unlock()
	var found *fakeContainer
	for _, c := range h.fd.cs {
		if strings.HasSuffix(c.Name, replacedSuffix) {
			continue
		}
		for _, a := range strings.Split(c.Labels[LabelAliases], ",") {
			if a == alias {
				if found != nil {
					h.t.Fatalf("alias %s is served by two containers: %s and %s", alias, found.Name, c.Name)
				}
				found = c
			}
		}
	}
	return found
}

// touches reports whether any operation since the last takeOps names the container.
func touches(ops, container string) bool {
	for _, op := range strings.Split(ops, "; ") {
		f := strings.Fields(op)
		if len(f) >= 2 && (f[1] == container || f[1] == container+replacedSuffix) {
			return true
		}
		if len(f) >= 3 && f[0] == "rename" && f[2] == container {
			return true
		}
	}
	return false
}

func ipOf(c *fakeContainer) netip.Addr { return c.IPs["berth-env_a"] }

func withHost(s *agentpb.ProxiedService, id string) *agentpb.ProxiedService {
	s.ServiceId = id
	return s
}

func withExtra(s *agentpb.ProxiedService, port int32, backend string) *agentpb.ProxiedService {
	s.ExtraPorts = []*agentpb.ProxiedPort{{Port: port, Backends: []string{backend}}}
	return s
}

// Another service's names, ports or backends appearing, changing or disappearing never recreate,
// re-address, reload or touch the container that holds a service that did not change.
func TestProxyUntouchedByOtherServices(t *testing.T) {
	mk := func() *agentpb.ProxiedService { return svc("rdc--m2", 6379, "100.64.0.2:30001") }
	cases := []struct {
		name  string
		steps [][]*agentpb.ProxiedService // the other services at each apply
	}{
		{"service on another port joins and leaves", [][]*agentpb.ProxiedService{
			{svc("mgc--m1", 27017, "100.64.0.3:30002")}, {}}},
		{"service on the same port joins and leaves", [][]*agentpb.ProxiedService{
			{svc("kv--m1", 6379, "100.64.0.3:30002")}, {}}},
		{"several join, one leaves, a replacement joins", [][]*agentpb.ProxiedService{
			{svc("mgc--m1", 27017, "100.64.0.3:30002"), svc("myc--m3", 3306, "100.64.0.3:30003")},
			{svc("myc--m3", 3306, "100.64.0.3:30003")},
			{svc("myc--m3", 3306, "100.64.0.3:30003"), svc("berth-d2-3mgvhiso", 5432, "100.64.0.4:30004")}}},
		{"another service gains a hostname (its alias set changes)", [][]*agentpb.ProxiedService{
			{svc("web", 8080, "100.64.0.3:30002")},
			{withHost(svc("web", 8080, "100.64.0.3:30002"), "svc_web")}}},
		{"another service changes port", [][]*agentpb.ProxiedService{
			{svc("web", 8080, "100.64.0.3:30002")}, {svc("web", 9090, "100.64.0.3:30002")}}},
		{"another service gains an extra port that clashes", [][]*agentpb.ProxiedService{
			{svc("d2--m1", 8080, "100.64.0.3:30002")},
			{withExtra(svc("d2--m1", 8080, "100.64.0.3:30002"), 6379, "100.64.0.3:30005")}}},
		{"another service's backends change", [][]*agentpb.ProxiedService{
			{svc("web", 8080, "100.64.0.3:30002")}, {svc("web", 8080, "100.64.0.9:30009")},
			{svc("web", 8080, "100.64.0.9:30009", "100.64.0.3:30002")}}},
		{"another service flaps in and out", [][]*agentpb.ProxiedService{
			{svc("web", 8080, "100.64.0.3:30002")}, {}, {svc("web", 8080, "100.64.0.3:30002")}, {}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newStableHarness(t)
			h.apply(mk())
			a := h.holder("rdc--m2")
			if a == nil {
				t.Fatal("no container for rdc--m2")
			}
			id, name, ip := a.ID, a.Name, ipOf(a)
			h.fd.takeOps()
			for i, others := range tc.steps {
				h.apply(append([]*agentpb.ProxiedService{mk()}, others...)...)
				ops := h.fd.takeOps()
				got := h.holder("rdc--m2")
				if got == nil || got.ID != id || got.Name != name || ipOf(got) != ip {
					t.Fatalf("step %d: rdc--m2's container changed (ops: %s)", i, ops)
				}
				if touches(ops, name) {
					t.Fatalf("step %d: rdc--m2's container was touched: %s", i, ops)
				}
			}
		})
	}
}

// A changed backend list reloads the proxy of that service in place: same container, same
// address, only its own config copied and HAProxy told to reload.
func TestProxyBackendChangeReloadsInPlace(t *testing.T) {
	a := func(bs ...string) *agentpb.ProxiedService { return svc("rdc--m2", 6379, bs...) }
	b := func(bs ...string) *agentpb.ProxiedService { return svc("mgc--m1", 27017, bs...) }
	cases := []struct {
		name         string
		next         []*agentpb.ProxiedService
		changed, not string
	}{
		{"address of one backend changes", []*agentpb.ProxiedService{a("100.64.0.2:30001", "100.64.0.7:30001"), b("100.64.0.3:30002", "100.64.0.4:30002")}, "rdc--m2", "mgc--m1"},
		{"a backend is added", []*agentpb.ProxiedService{a("100.64.0.2:30001", "100.64.0.5:30001", "100.64.0.8:30008"), b("100.64.0.3:30002", "100.64.0.4:30002")}, "rdc--m2", "mgc--m1"},
		{"a backend is removed", []*agentpb.ProxiedService{a("100.64.0.2:30001", "100.64.0.5:30001"), b("100.64.0.3:30002")}, "mgc--m1", "rdc--m2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newStableHarness(t)
			h.apply(a("100.64.0.2:30001", "100.64.0.5:30001"), b("100.64.0.3:30002", "100.64.0.4:30002"))
			before := map[string]*fakeContainer{}
			ips := map[string]netip.Addr{}
			for _, al := range []string{"rdc--m2", "mgc--m1"} {
				before[al] = h.holder(al)
				ips[al] = ipOf(before[al])
			}
			h.fd.takeOps()
			h.apply(tc.next...)
			ops := h.fd.takeOps()
			for al, c := range before {
				got := h.holder(al)
				if got == nil || got.ID != c.ID || ipOf(got) != ips[al] {
					t.Fatalf("%s was recreated: %s", al, ops)
				}
			}
			ch := before[tc.changed].Name
			if want := "copy " + ch + "; reload " + ch; ops != want {
				t.Fatalf("ops = %q, want %q", ops, want)
			}
			if untouched := before[tc.not].Name; touches(ops, untouched) {
				t.Fatalf("%s was touched by %s's change: %s", untouched, tc.changed, ops)
			}
		})
	}
}

// Over a long sequence of changes every service keeps its container for as long as its own names
// exist, so nothing is repacked or re-addressed, and a service that does change its names is the
// only one replaced.
func TestProxyAssignmentStableAcrossChanges(t *testing.T) {
	type s = *agentpb.ProxiedService
	kv0, kv1 := svc("kv--m0", 6379, "100.64.0.2:31000"), svc("kv--m1", 6379, "100.64.0.3:31001")
	mg := svc("mgc--m1", 27017, "100.64.0.4:31002")
	rd := svc("rdc--m2", 6379, "100.64.0.5:31003")
	d2 := svc("berth-d2-3mgvhiso", 5432, "100.64.0.6:31004")
	d2m3 := svc("berth-d2-3mgvhiso--m3", 5432, "100.64.0.7:31005")
	web := svc("web", 8080, "100.64.0.8:31006")
	steps := []struct {
		name string
		set  []s
	}{
		{"start", []s{kv0, kv1, mg, rd}},
		{"a member leaves, a database joins", []s{kv1, mg, rd, d2}},
		{"the member returns, mongo leaves", []s{kv0, kv1, rd, d2}},
		{"the database's alias changes (its member alias)", []s{kv0, kv1, rd, d2m3}},
		{"kv--m1 gains a hostname", []s{kv0, withHost(svc("kv--m1", 6379, "100.64.0.3:31001"), "svc_kv"), rd, d2m3}},
		{"a web service joins on a new port", []s{kv0, withHost(svc("kv--m1", 6379, "100.64.0.3:31001"), "svc_kv"), rd, d2m3, web}},
		{"every backend moves", []s{svc("kv--m0", 6379, "100.64.1.2:32000"), withHost(svc("kv--m1", 6379, "100.64.1.3:32001"), "svc_kv"),
			svc("rdc--m2", 6379, "100.64.1.5:32003"), svc("berth-d2-3mgvhiso--m3", 5432, "100.64.1.7:32005"), svc("web", 8080, "100.64.1.8:32006")}},
		{"all but one leave", []s{svc("rdc--m2", 6379, "100.64.1.5:32003")}},
	}
	h := newStableHarness(t)
	type seen struct {
		id  string
		own string // the service's own names: alias and service id
	}
	prev := map[string]seen{}
	for _, st := range steps {
		h.apply(st.set...)
		cur := map[string]seen{}
		for _, sv := range st.set {
			c := h.holder(sv.GetAlias())
			if c == nil {
				t.Fatalf("%s: %s has no container", st.name, sv.GetAlias())
			}
			cur[sv.GetAlias()] = seen{id: c.ID, own: sv.GetAlias() + "/" + sv.GetServiceId()}
		}
		for alias, now := range cur {
			if was, ok := prev[alias]; ok && was.own == now.own && was.id != now.id {
				t.Errorf("%s: %s moved to a new container (%s -> %s) although its names did not change", st.name, alias, was.id, now.id)
			}
		}
		// Only containers of the listed services remain (no leftover shards).
		h.fd.mu.Lock()
		for _, c := range h.fd.cs {
			listed := false
			for alias := range cur {
				if cur[alias].id == c.ID {
					listed = true
				}
			}
			if !listed {
				t.Errorf("%s: stray container %s (%s)", st.name, c.Name, c.Labels[LabelAliases])
			}
		}
		h.fd.mu.Unlock()
		prev = cur
	}
}
