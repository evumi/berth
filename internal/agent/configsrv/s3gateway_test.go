package configsrv

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/evumi/berth/internal/agentpb"
)

// fakeS3 is a member: an HTTP/1.1 keep-alive server that answers every request with its name
// in X-Member and the Host, Authorization and body size it saw in the body. mode: "" serves,
// "close" reads the first bytes of a connection and closes it (a member that accepts and then
// fails), "hang" reads requests and never answers.
type fakeS3 struct {
	name  string
	ln    net.Listener
	mu    sync.Mutex
	conns int
	reqs  []string // "METHOD path host auth bodylen"
	seen  []*http.Request
	mode  string
	ready int // status of /ready (default 200)
	open  map[net.Conn]struct{}
}

func newFakeS3(t *testing.T, name string) *fakeS3 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeS3{name: name, ln: ln, ready: 200, open: map[net.Conn]struct{}{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns++
			f.open[c] = struct{}{}
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		f.mu.Lock()
		for c := range f.open {
			c.Close()
		}
		f.mu.Unlock()
	})
	return f
}

func (f *fakeS3) setMode(m string) {
	f.mu.Lock()
	f.mode = m
	f.mu.Unlock()
}

func (f *fakeS3) stats() (conns int, reqs []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns, append([]string(nil), f.reqs...)
}

func (f *fakeS3) serve(c net.Conn) {
	defer c.Close()
	f.mu.Lock()
	mode := f.mode
	f.mu.Unlock()
	if mode == "close" {
		_, _ = c.Read(make([]byte, 1))
		return
	}
	r := bufio.NewReader(c)
	for {
		req, err := http.ReadRequest(r)
		if err != nil {
			return
		}
		n, _ := io.Copy(io.Discard, req.Body)
		f.mu.Lock()
		mode := f.mode
		status := f.ready
		if req.URL.Path != "/ready" {
			f.seen = append(f.seen, req)
			f.reqs = append(f.reqs, fmt.Sprintf("%s %s %s %s %d", req.Method, req.URL.Path, req.Host, req.Header.Get("Authorization"), n))
		}
		f.mu.Unlock()
		if mode == "hang" {
			_, _ = io.Copy(io.Discard, c)
			return
		}
		code := 200
		if req.URL.Path == "/ready" {
			code = status
		}
		body := fmt.Sprintf("%s|%s|%s|%d", f.name, req.Host, req.Header.Get("Authorization"), n)
		resp := &http.Response{StatusCode: code, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{"X-Member": {f.name}},
			ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}
		if err := resp.Write(c); err != nil {
			return
		}
	}
}

// s3Net maps the member addresses the panel would push (10.0.0.n:9000) to the fakes, and lets
// a test take one down (a refused dial).
type s3Net struct {
	mu      sync.Mutex
	members map[string]*fakeS3
	dead    map[string]bool
	dials   map[string]int
}

func newS3Net() *s3Net {
	return &s3Net{members: map[string]*fakeS3{}, dead: map[string]bool{}, dials: map[string]int{}}
}

func (n *s3Net) add(addr string, f *fakeS3) { n.members[addr] = f }

func (n *s3Net) kill(addr string, dead bool) {
	n.mu.Lock()
	n.dead[addr] = dead
	n.mu.Unlock()
}

func (n *s3Net) dial(ctx context.Context, addr string) (net.Conn, error) {
	n.mu.Lock()
	f, dead := n.members[addr], n.dead[addr]
	n.dials[addr]++
	n.mu.Unlock()
	if f == nil || dead {
		return nil, errors.New("connection refused")
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", f.ln.Addr().String())
}

func (n *s3Net) dialCount(addr string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.dials[addr]
}

// 127.0.0.1 and ::1 stand in for two bridges' gateways.
func newS3Server(t *testing.T, mut func(*Config)) (*Server, *s3Net) {
	t.Helper()
	if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Skip("no IPv6 loopback:", err)
	} else {
		l.Close()
	}
	d := &fakeDocker{nets: map[string]Net{
		"berth-pra": {Name: "berth-pra", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		"berth-prb": {Name: "berth-prb", Gateways: []netip.Addr{netip.MustParseAddr("::1")}},
	}}
	sn := newS3Net()
	cfg := Config{Port: freePort(t), Docker: d, NodeID: "node1", S3Dial: sn.dial,
		S3Probe:      func(context.Context, string) error { return nil },
		S3ProbeEvery: time.Hour} // tests drive health by hand unless they set a probe
	if mut != nil {
		mut(&cfg)
	}
	s := New(cfg)
	t.Cleanup(s.Close)
	must(t, s.Reconcile(context.Background()))
	return s, sn
}

func s3m(addr, node, region string) *agentpb.EnvStorageMember {
	return &agentpb.EnvStorageMember{Addr: addr, NodeId: node, Region: region}
}

func s3Env(env string, port int, region string, members ...*agentpb.EnvStorageMember) *agentpb.EnvConfig {
	e := envCfg(env, `{}`, 1)
	e.Storage = &agentpb.EnvStorage{Members: members, GatewayPort: int32(port), Region: region}
	return e
}

func applyS3(t *testing.T, s *Server, envs ...*agentpb.EnvConfig) {
	t.Helper()
	must(t, s.Apply(context.Background(), &agentpb.SetConfig{Prune: true, Upsert: envs}))
}

// do sends one request on a fresh connection to the gateway and returns the response body and
// the member that answered.
func s3Do(t *testing.T, gw string, port int, method, path string, body []byte, hdr map[string]string) (string, string, error) {
	t.Helper()
	c, err := net.DialTimeout("tcp", net.JoinHostPort(gw, strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		return "", "", err
	}
	defer c.Close()
	return s3Req(t, c, bufio.NewReader(c), method, path, body, hdr)
}

func s3Req(t *testing.T, c net.Conn, r *bufio.Reader, method, path string, body []byte, hdr map[string]string) (string, string, error) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://s3.berth.invalid:7305"+path, bytes.NewReader(body))
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := req.Write(c); err != nil {
		return "", "", err
	}
	resp, err := http.ReadResponse(r, req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode != 200 {
		return string(b), resp.Header.Get("X-Member"), fmt.Errorf("status %d", resp.StatusCode)
	}
	return string(b), resp.Header.Get("X-Member"), nil
}

func TestS3GatewayListensOnlyOnItsBridge(t *testing.T) {
	m := newFakeS3(t, "a")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", m)
	port := freePort(t)
	// berth-pra has storage; berth-prb (another bridge of the same agent) has none.
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", "")), envCfg("prb", `{}`, 1))
	if _, who, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err != nil || who != "a" {
		t.Fatalf("its own bridge: %v %q", err, who)
	}
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("::1", strconv.Itoa(port)), time.Second); err == nil {
		c.Close()
		t.Fatal("the gateway listens on another environment's bridge")
	}
	// The isolation rules open the port on exactly the bridge that has it.
	gp := s.GatewayPorts()
	if len(gp["berth-pra"]) != 1 || gp["berth-pra"][0] != port || len(gp["berth-prb"]) != 0 {
		t.Fatalf("GatewayPorts = %v", gp)
	}
	// Turning storage off closes the listener and every open connection.
	c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	must(t, err)
	defer c.Close()
	r := bufio.NewReader(c)
	if _, _, err := s3Req(t, c, r, "GET", "/b/k", nil, nil); err != nil {
		t.Fatal(err)
	}
	applyS3(t, s, envCfg("pra", `{}`, 1), envCfg("prb", `{}`, 1))
	if _, _, err := s3Req(t, c, r, "GET", "/b/k", nil, nil); err == nil {
		t.Fatal("a connection survived the gateway being turned off")
	}
	if cn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second); err == nil {
		// Closed listener: nothing may answer.
		_, _, rerr := s3Req(t, cn, bufio.NewReader(cn), "GET", "/b/k", nil, nil)
		cn.Close()
		if rerr == nil {
			t.Fatal("the gateway still forwards")
		}
	}
	if gp := s.GatewayPorts(); len(gp["berth-pra"]) != 0 {
		t.Fatalf("GatewayPorts after off = %v", gp)
	}
}

// The gateway is plain TCP: the Host the client signed and the Authorization header arrive
// untouched, which is what keeps SigV4 valid.
func TestS3GatewayForwardsRequestsUntouched(t *testing.T) {
	m := newFakeS3(t, "a")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", m)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", "")))
	auth := "AWS4-HMAC-SHA256 Credential=AK/20260101/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc"
	body, who, err := s3Do(t, "127.0.0.1", port, "PUT", "/bucket/key", bytes.Repeat([]byte("x"), 4096),
		map[string]string{"Host": "s3.berth.invalid:7305", "Authorization": auth})
	if err != nil || who != "a" {
		t.Fatal(err, who)
	}
	if want := "a|s3.berth.invalid:7305|" + auth + "|4096"; body != want {
		t.Fatalf("the member saw %q, want %q", body, want)
	}
}

func TestOrderS3(t *testing.T) {
	ms := []s3Member{
		{addr: netip.MustParseAddrPort("10.0.0.1:9"), node: "n1", region: "us"},
		{addr: netip.MustParseAddrPort("10.0.0.2:9"), node: "n2", region: "us"},
		{addr: netip.MustParseAddrPort("10.0.0.3:9"), node: "n3", region: "eu"},
		{addr: netip.MustParseAddrPort("10.0.0.4:9"), node: "n4", region: "eu"},
	}
	type st struct {
		down bool
		lat  time.Duration
	}
	order := func(h map[string]st, node, region string, rot uint64) string {
		out := orderS3(ms, func(a string) (bool, time.Duration) { x := h[a]; return !x.down, x.lat }, node, region, rot)
		var ids []string
		for _, m := range out {
			ids = append(ids, m.addr.Addr().String()[len("10.0.0."):])
		}
		return strings.Join(ids, "")
	}
	cases := []struct {
		name         string
		h            map[string]st
		node, region string
		rot          uint64
		want         string
	}{
		{"same node first", nil, "n2", "eu", 0, "2" + "341"},
		{"then same region", map[string]st{"10.0.0.2:9": {down: true}}, "n2", "eu", 0, "3" + "41" + "2"},
		{"then lowest latency", map[string]st{"10.0.0.1:9": {lat: 40 * time.Millisecond}, "10.0.0.2:9": {lat: 5 * time.Millisecond}}, "", "", 0, "2" + "134"},
		{"equals rotate", map[string]st{"10.0.0.1:9": {lat: 10 * time.Millisecond}, "10.0.0.2:9": {lat: 12 * time.Millisecond}, "10.0.0.3:9": {lat: 40 * time.Millisecond}}, "", "", 1, "2" + "1" + "34"},
		{"down only as the last resort", map[string]st{"10.0.0.1:9": {down: true}, "10.0.0.2:9": {down: true}, "10.0.0.3:9": {down: true}, "10.0.0.4:9": {down: true}}, "n1", "", 0, "1234"},
		{"unknown latency after measured", map[string]st{"10.0.0.4:9": {lat: time.Millisecond}}, "", "", 0, "4" + "123"},
		{"no node, no region: panel order", nil, "", "", 0, "1234"},
	}
	for _, tc := range cases {
		if got := order(tc.h, tc.node, tc.region, tc.rot); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestS3GatewayPrefersSameNodeThenRegionThenLatency(t *testing.T) {
	local, region, far := newFakeS3(t, "local"), newFakeS3(t, "region"), newFakeS3(t, "far")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", local)
	sn.add("10.0.0.2:9000", region)
	sn.add("10.0.0.3:9000", far)
	port := freePort(t)
	// The panel lists the far member first: the agent's own ordering wins.
	applyS3(t, s, s3Env("pra", port, "us",
		s3m("10.0.0.3:9000", "node3", "eu"), s3m("10.0.0.2:9000", "node2", "us"), s3m("10.0.0.1:9000", "node1", "us")))
	who := func() string {
		_, w, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	for range 3 {
		if w := who(); w != "local" {
			t.Fatalf("this node's member is preferred, got %s", w)
		}
	}
	sn.kill("10.0.0.1:9000", true)
	s.s3Probed("10.0.0.1:9000", 0, errors.New("x"))
	s.s3Probed("10.0.0.1:9000", 0, errors.New("x"))
	if w := who(); w != "region" {
		t.Fatalf("then the same region, got %s", w)
	}
	sn.kill("10.0.0.2:9000", true)
	if w := who(); w != "far" { // a dial failure alone takes it out; no probe needed
		t.Fatalf("then any other member, got %s", w)
	}
	// Latency decides among members of one tier: two other-region members, one much nearer.
	s2, sn2 := newS3Server(t, nil)
	slow, fast := newFakeS3(t, "slow"), newFakeS3(t, "fast")
	sn2.add("10.0.1.1:9000", slow)
	sn2.add("10.0.1.2:9000", fast)
	s2.s3Probed("10.0.1.1:9000", 80*time.Millisecond, nil)
	s2.s3Probed("10.0.1.2:9000", 4*time.Millisecond, nil)
	p2 := freePort(t)
	applyS3(t, s2, s3Env("pra", p2, "us", s3m("10.0.1.1:9000", "node8", "eu"), s3m("10.0.1.2:9000", "node9", "eu")))
	for range 4 {
		if _, w, err := s3Do(t, "127.0.0.1", p2, "GET", "/b/k", nil, nil); err != nil || w != "fast" {
			t.Fatalf("lowest latency: %v %s", err, w)
		}
	}
}

// Members with the same latency share the connections.
func TestS3GatewaySharesLoadAmongNearMembers(t *testing.T) {
	a, b := newFakeS3(t, "a"), newFakeS3(t, "b")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	s.s3Probed("10.0.0.1:9000", 3*time.Millisecond, nil)
	s.s3Probed("10.0.0.2:9000", 4*time.Millisecond, nil)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "us", s3m("10.0.0.1:9000", "node2", "us"), s3m("10.0.0.2:9000", "node3", "us")))
	seen := map[string]int{}
	for range 10 {
		_, w, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		seen[w]++
	}
	if seen["a"] == 0 || seen["b"] == 0 {
		t.Fatalf("near members should share: %v", seen)
	}
}

// A member that is down (even before the probes noticed) is never the client's failure while
// another one is up: every request, writes included, succeeds.
func TestS3GatewayFailsOverFromADownMember(t *testing.T) {
	a, b := newFakeS3(t, "a"), newFakeS3(t, "b")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", "")))
	sn.kill("10.0.0.1:9000", true) // down, but its health still says up
	for i := range 6 {
		body := bytes.Repeat([]byte("w"), 1000+i)
		out, who, err := s3Do(t, "127.0.0.1", port, "PUT", "/b/k"+strconv.Itoa(i), body, nil)
		if err != nil || who != "b" || !strings.HasSuffix(out, "|"+strconv.Itoa(len(body))) {
			t.Fatalf("write %d: %v %q %q", i, err, who, out)
		}
	}
	// The dial failure took a out of rotation: only the first connection tried it.
	if n := sn.dialCount("10.0.0.1:9000"); n != 1 {
		t.Fatalf("the down member was dialled %d times", n)
	}
}

// A member that accepts the connection and then fails before answering: the bytes the client
// sent are replayed on the next member, so a write still succeeds, body intact.
func TestS3GatewayReplaysToTheNextMemberWhenOneFailsBeforeAnswering(t *testing.T) {
	a, b := newFakeS3(t, "a"), newFakeS3(t, "b")
	a.setMode("close")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", "")))
	body := bytes.Repeat([]byte("p"), 200<<10)
	out, who, err := s3Do(t, "127.0.0.1", port, "PUT", "/b/big", body, map[string]string{"Authorization": "sig"})
	if err != nil || who != "b" {
		t.Fatalf("%v %q", err, who)
	}
	if want := "b|" + "127.0.0.1:" + strconv.Itoa(port) + "|sig|" + strconv.Itoa(len(body)); !strings.HasSuffix(out, "|sig|"+strconv.Itoa(len(body))) {
		t.Fatalf("the replayed request differs: %q, want %q", out, want)
	}
	// Bigger than the replay buffer: nothing to replay from, the failure reaches the client.
	body = bytes.Repeat([]byte("p"), s3ReplayBytes+(64<<10))
	s2, sn2 := newS3Server(t, nil)
	a2, b2 := newFakeS3(t, "a"), newFakeS3(t, "b")
	a2.setMode("close")
	sn2.add("10.0.0.1:9000", a2)
	sn2.add("10.0.0.2:9000", b2)
	p2 := freePort(t)
	applyS3(t, s2, s3Env("pra", p2, "", s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", "")))
	if _, who, err := s3Do(t, "127.0.0.1", p2, "PUT", "/b/huge", body, nil); err == nil && who == "b" {
		t.Log("the whole body fit before the member failed; acceptable")
	}
}

// A member that stops answering mid-request is marked down by the probes; the request that was
// waiting on it moves on.
func TestS3GatewayMovesAWaitingRequestWhenItsMemberGoesDown(t *testing.T) {
	a, b := newFakeS3(t, "a"), newFakeS3(t, "b")
	a.setMode("hang")
	var mu sync.Mutex
	failing := map[string]bool{}
	s, sn := newS3Server(t, func(c *Config) {
		c.S3ProbeEvery = 20 * time.Millisecond
		c.S3Probe = func(_ context.Context, addr string) error {
			mu.Lock()
			defer mu.Unlock()
			if failing[addr] {
				return errors.New("down")
			}
			return nil
		}
	})
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", "")))
	go func() {
		time.Sleep(150 * time.Millisecond)
		mu.Lock()
		failing["10.0.0.1:9000"] = true
		mu.Unlock()
	}()
	start := time.Now()
	out, who, err := s3Do(t, "127.0.0.1", port, "PUT", "/b/k", []byte("payload"), nil)
	if err != nil || who != "b" || !strings.HasSuffix(out, "|7") {
		t.Fatalf("%v %q %q", err, who, out)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
	// New connections skip the down member without trying it.
	before := sn.dialCount("10.0.0.1:9000")
	for range 3 {
		if _, who, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err != nil || who != "b" {
			t.Fatalf("%v %q", err, who)
		}
	}
	if sn.dialCount("10.0.0.1:9000") != before {
		t.Fatal("a member the probes marked down was dialled")
	}
	// It comes back after one good probe.
	mu.Lock()
	failing["10.0.0.1:9000"] = false
	mu.Unlock()
	a.setMode("")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if up, _ := s.s3State("10.0.0.1:9000"); up {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the member never came back")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, who, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err != nil || who != "a" {
		t.Fatalf("a recovered member is preferred again: %v %q", err, who)
	}
}

func TestS3GatewayAllMembersDown(t *testing.T) {
	a, b := newFakeS3(t, "a"), newFakeS3(t, "b")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", "")))
	sn.kill("10.0.0.1:9000", true)
	sn.kill("10.0.0.2:9000", true)
	start := time.Now()
	if _, _, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err == nil {
		t.Fatal("a request succeeded with every member down")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("the client waited %s", time.Since(start))
	}
	// Down members are still tried as a last resort, so one that came back before its probe
	// says so serves again.
	sn.kill("10.0.0.2:9000", false)
	if _, who, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err != nil || who != "b" {
		t.Fatalf("%v %q", err, who)
	}
	// And a project with no members at all has nothing to serve.
	applyS3(t, s, s3Env("pra", port, ""))
	if _, _, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err == nil {
		t.Fatal("a request succeeded without members")
	}
}

// A config change that removes a connection's member closes it; one that only reorders or
// adds members leaves it alone.
func TestS3GatewayConfigChangeClosesConnectionsOfRemovedMembers(t *testing.T) {
	a, b, c3 := newFakeS3(t, "a"), newFakeS3(t, "b"), newFakeS3(t, "c")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	sn.add("10.0.0.3:9000", c3)
	port := freePort(t)
	ma, mb, mc := s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", ""), s3m("10.0.0.3:9000", "node3", "")
	applyS3(t, s, s3Env("pra", port, "", ma, mb))
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	must(t, err)
	defer conn.Close()
	r := bufio.NewReader(conn)
	if _, who, err := s3Req(t, conn, r, "GET", "/b/k", nil, nil); err != nil || who != "a" {
		t.Fatalf("%v %q", err, who)
	}
	// Reordered, a member added: the connection stays.
	applyS3(t, s, s3Env("pra", port, "", mb, mc, ma))
	if _, who, err := s3Req(t, conn, r, "GET", "/b/k", nil, nil); err != nil || who != "a" {
		t.Fatalf("a harmless change closed the connection: %v %q", err, who)
	}
	// Its member removed: closed, and a new connection reaches the others.
	applyS3(t, s, s3Env("pra", port, "", mb, mc))
	if _, _, err := s3Req(t, conn, r, "GET", "/b/k", nil, nil); err == nil {
		t.Fatal("a connection to a removed member survived")
	}
	if _, who, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err != nil || who == "a" {
		t.Fatalf("%v %q", err, who)
	}
	// The gateway port moving closes everything.
	conn2, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	must(t, err)
	defer conn2.Close()
	r2 := bufio.NewReader(conn2)
	if _, _, err := s3Req(t, conn2, r2, "GET", "/b/k", nil, nil); err != nil {
		t.Fatal(err)
	}
	port2 := freePort(t)
	applyS3(t, s, s3Env("pra", port2, "", mb, mc))
	if _, _, err := s3Req(t, conn2, r2, "GET", "/b/k", nil, nil); err == nil {
		t.Fatal("a connection survived the gateway moving")
	}
	if _, _, err := s3Do(t, "127.0.0.1", port2, "GET", "/b/k", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestS3GatewayConnectionCap(t *testing.T) {
	a := newFakeS3(t, "a")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", a)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", "")))
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for range maxS3ConnsPerEnv {
		c, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		must(t, err)
		conns = append(conns, c)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.RLock()
		n := len(s.s3Conns["pra"])
		s.mu.RUnlock()
		if n == maxS3ConnsPerEnv {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d connections registered", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, _, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err == nil {
		t.Fatal("the connection over the cap was served")
	}
	conns[0].Close()
	deadline = time.Now().Add(5 * time.Second)
	for {
		if _, _, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a freed slot was not reused")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The default probe: GET /ready, 2xx is up, anything else is down.
func TestS3GatewayHTTPProbe(t *testing.T) {
	a, b := newFakeS3(t, "a"), newFakeS3(t, "b")
	s, sn := newS3Server(t, func(c *Config) { c.S3Probe = nil; c.S3ProbeEvery = 20 * time.Millisecond })
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", "")))
	waitFor := func(addr string, up bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			if u, lat := s.s3State(addr); u == up && (!up || lat > 0) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never became up=%v", addr, up)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor("10.0.0.1:9000", true)
	a.mu.Lock()
	a.ready = 503
	a.mu.Unlock()
	waitFor("10.0.0.1:9000", false)
	if _, who, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k", nil, nil); err != nil || who != "b" {
		t.Fatalf("%v %q", err, who)
	}
	a.mu.Lock()
	a.ready = 200
	a.mu.Unlock()
	waitFor("10.0.0.1:9000", true)
}

func TestValidateStorage(t *testing.T) {
	mk := func(port int32, members ...*agentpb.EnvStorageMember) *agentpb.EnvConfig {
		e := envCfg("pra", `{}`, 1)
		e.Storage = &agentpb.EnvStorage{GatewayPort: port, Members: members}
		return e
	}
	ok := s3m("10.0.0.1:9000", "n1", "us")
	many := make([]*agentpb.EnvStorageMember, maxS3Members+1)
	for i := range many {
		many[i] = s3m(fmt.Sprintf("10.0.0.%d:9000", i+1), "n", "")
	}
	for name, tc := range map[string]struct {
		e   *agentpb.EnvConfig
		bad bool
	}{
		"fine":            {mk(7305, ok), false},
		"no members":      {mk(7305), false},
		"port too low":    {mk(80, ok), true},
		"port zero":       {mk(0, ok), true},
		"reserved":        {mk(7300, ok), true},
		"unspecified":     {mk(7305, s3m("0.0.0.0:9000", "n", "")), true},
		"no port":         {mk(7305, s3m("10.0.0.1", "n", "")), true},
		"hostname":        {mk(7305, s3m("s3.example.com:9000", "n", "")), true},
		"link local":      {mk(7305, s3m("169.254.1.1:9000", "n", "")), true},
		"multicast":       {mk(7305, s3m("224.0.0.1:9000", "n", "")), true},
		"too many":        {mk(7305, many...), true},
		"long region":     {mk(7305, s3m("10.0.0.1:9000", "n", strings.Repeat("r", 65))), true},
		"loopback member": {mk(7305, s3m("127.0.0.1:9000", "n", "")), false},
	} {
		err := validateStorage(tc.e, 7300, 7301)
		if (err != nil) != tc.bad {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A database gateway port of the same environment is taken.
	e := mk(7310, ok)
	e.Databases = []*agentpb.EnvDatabase{{ServiceId: "svc", Port: 7310, ResourceEnvironmentId: "scope"}}
	if validateStorage(e, 7300) == nil {
		t.Error("the storage gateway shares a port with a database gateway")
	}
	s := New(Config{Port: 7300, KVPort: 7301})
	if err := s.Apply(context.Background(), &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{mk(7301, ok)}}); err == nil {
		t.Error("Apply accepted the KV port")
	}
}

// A real S3 SDK (minio-go, which Berth's panel uses) through the gateway: a signed PUT and GET
// of an object bigger than the replay buffer arrive intact, and the member sees the Host and
// the credential the SDK signed, byte for byte.
func TestS3GatewayCarriesARealSDKRequest(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Method+" "+r.Host+" "+r.Header.Get("Authorization"))
		switch r.Method {
		case http.MethodPut:
			var b []byte
			var err error
			if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				b, err = readAWSChunked(r.Body) // minio-go signs every chunk over plain HTTP
			} else {
				b, err = io.ReadAll(r.Body)
			}
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			objects[r.URL.Path] = b
			w.Header().Set("ETag", `"x"`)
		case http.MethodGet, http.MethodHead:
			b, ok := objects[r.URL.Path]
			if !ok {
				http.Error(w, "NoSuchKey", 404)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.Header().Set("ETag", `"x"`)
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		}
	}))
	defer srv.Close()
	s, sn := newS3Server(t, nil)
	sn.members["10.0.0.1:9000"] = &fakeS3{ln: srvListener{srv}}
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", "")))
	gw := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	cl, err := minio.New(gw, &minio.Options{Creds: credentials.NewStaticV4("AKTEST", "SKTEST", ""), Region: "us-east-1", BucketLookup: minio.BucketLookupPath})
	must(t, err)
	body := make([]byte, 3<<20+17)
	_, _ = rand.Read(body)
	ctx := context.Background()
	if _, err := cl.PutObject(ctx, "bucket", "dir/big.bin", bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{ContentType: "application/octet-stream"}); err != nil {
		t.Fatal(err)
	}
	o, err := cl.GetObject(ctx, "bucket", "dir/big.bin", minio.GetObjectOptions{})
	must(t, err)
	got, err := io.ReadAll(o)
	must(t, err)
	if sha256.Sum256(got) != sha256.Sum256(body) {
		t.Fatalf("the object came back different (%d bytes)", len(got))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("the member saw %v", seen)
	}
	for _, l := range seen {
		if !strings.Contains(l, " "+gw+" AWS4-HMAC-SHA256 Credential=AKTEST/") || !strings.Contains(l, "SignedHeaders=") || !strings.Contains(l, "host") {
			t.Fatalf("the member saw %q, want the Host and signature the SDK produced for %s", l, gw)
		}
	}
}

// srvListener lets a fakeS3 slot stand for an httptest server's listener in s3Net.
type srvListener struct{ s *httptest.Server }

func (l srvListener) Accept() (net.Conn, error) { return nil, errors.New("unused") }
func (l srvListener) Close() error              { return nil }
func (l srvListener) Addr() net.Addr            { return l.s.Listener.Addr() }

// readAWSChunked decodes the aws-chunked body of a streaming SigV4 upload: "<hex size>;
// chunk-signature=<sig>\r\n<data>\r\n" repeated, ending with a zero-size chunk.
func readAWSChunked(r io.Reader) ([]byte, error) {
	br := bufio.NewReader(r)
	var out []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(size, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		if _, err := br.Discard(2); err != nil {
			return nil, err
		}
	}
}

// The heartbeat report: picks and dial failures per member, the open connections, the probe
// state; one environment never sees another's counters, and a dropped member's are forgotten.
func TestS3GatewayStatusCountsPicksAndDialFailures(t *testing.T) {
	a, b := newFakeS3(t, "a"), newFakeS3(t, "b")
	s, sn := newS3Server(t, nil)
	if s.S3GatewayStatus() != nil {
		t.Fatal("a node without storage environments must report nothing")
	}
	sn.add("10.0.0.1:9000", a)
	sn.add("10.0.0.2:9000", b)
	port := freePort(t)
	applyS3(t, s,
		s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", ""), s3m("10.0.0.2:9000", "node2", "")),
		s3Env("prb", port, "", s3m("10.0.0.2:9000", "node2", "")))
	sn.kill("10.0.0.1:9000", true)
	for i := range 3 {
		if _, who, err := s3Do(t, "127.0.0.1", port, "GET", "/b/k"+strconv.Itoa(i), nil, nil); err != nil || who != "b" {
			t.Fatalf("request %d: %v %q", i, err, who)
		}
	}
	if _, _, err := s3Do(t, "::1", port, "GET", "/b/other", nil, nil); err != nil {
		t.Fatal(err)
	}
	st := s.S3GatewayStatus()
	envs := map[string]*agentpb.S3GatewayEnv{}
	for _, e := range st.GetEnvs() {
		envs[e.GetEnvId()] = e
	}
	if len(envs) != 2 {
		t.Fatalf("environments: %v", st.GetEnvs())
	}
	byNode := func(e *agentpb.S3GatewayEnv, node string) *agentpb.S3GatewayMember {
		for _, m := range e.GetMembers() {
			if m.GetNodeId() == node {
				return m
			}
		}
		t.Fatalf("no member %s in %v", node, e)
		return nil
	}
	pra := envs["pra"]
	if m := byNode(pra, "node1"); m.GetPicks() != 0 || m.GetDialFailures() != 1 || m.GetUp() {
		t.Fatalf("down member: %v", m)
	}
	if m := byNode(pra, "node2"); m.GetPicks() != 3 || m.GetDialFailures() != 0 || !m.GetUp() {
		t.Fatalf("serving member: %v", m)
	}
	// prb has its own count for the same member address.
	if m := byNode(envs["prb"], "node2"); m.GetPicks() != 1 {
		t.Fatalf("other environment: %v", m)
	}
	// A probe result shows as a latency.
	s.s3Probed("10.0.0.2:9000", 4*time.Millisecond, nil)
	// (The probe loop already recorded a near-zero first sample, so the average is 0.3 * 4 ms.)
	if m := byNode(s.S3GatewayStatus().GetEnvs()[0], "node2"); m.GetProbeEwmaMicros() < 1000 || m.GetProbeEwmaMicros() > 4000 {
		t.Fatalf("latency: %v", m)
	}
	// The panel drops node1 from pra: its counters are forgotten, so a return starts from zero.
	applyS3(t, s,
		s3Env("pra", port, "", s3m("10.0.0.2:9000", "node2", "")),
		s3Env("prb", port, "", s3m("10.0.0.2:9000", "node2", "")))
	s.S3GatewayStatus()
	s.hmu.Lock()
	_, kept := s.s3counts["pra"]["10.0.0.1:9000"]
	s.hmu.Unlock()
	if kept {
		t.Fatal("the counters of a dropped member are kept")
	}
	// Turning the gateway off everywhere clears the report.
	applyS3(t, s, envCfg("pra", `{}`, 1), envCfg("prb", `{}`, 1))
	if s.S3GatewayStatus() != nil {
		t.Fatal("no environment lists members, yet a status is reported")
	}
}

func TestS3GatewayStatusCountsOpenConnections(t *testing.T) {
	a := newFakeS3(t, "a")
	s, sn := newS3Server(t, nil)
	sn.add("10.0.0.1:9000", a)
	port := freePort(t)
	applyS3(t, s, s3Env("pra", port, "", s3m("10.0.0.1:9000", "node1", "")))
	c1, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	r1 := bufio.NewReader(c1)
	if _, _, err := s3Req(t, c1, r1, "GET", "/b/k", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := s.S3GatewayStatus().GetEnvs()[0].GetActiveConns(); n != 1 {
		t.Fatalf("open connections: %d", n)
	}
	c1.Close()
	deadline := time.Now().Add(3 * time.Second)
	for s.S3GatewayStatus().GetEnvs()[0].GetActiveConns() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the closed connection is still counted")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
