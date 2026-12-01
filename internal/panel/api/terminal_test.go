package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeTerm is a terminal session the test drives: Input lands in in, the test pushes events
// and ends it.
type fakeTerm struct {
	events chan core.TerminalEvent
	in     chan []byte
	sizes  chan [2]int

	mu     sync.Mutex
	end    core.TerminalEnd
	ended  bool
	closed bool
}

func newFakeTerm() *fakeTerm {
	return &fakeTerm{events: make(chan core.TerminalEvent, 16), in: make(chan []byte, 16), sizes: make(chan [2]int, 4)}
}

func (f *fakeTerm) Events() <-chan core.TerminalEvent { return f.events }
func (f *fakeTerm) End() core.TerminalEnd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.end
}
func (f *fakeTerm) Input(b []byte) error        { f.in <- append([]byte(nil), b...); return nil }
func (f *fakeTerm) Resize(cols, rows int) error { f.sizes <- [2]int{cols, rows}; return nil }
func (f *fakeTerm) finish(e core.TerminalEnd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ended {
		f.ended, f.end = true, e
		close(f.events)
	}
}
func (f *fakeTerm) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.finish(core.TerminalEnd{ExitCode: 129})
}

type fakeTerminals struct {
	mu    sync.Mutex
	reqs  []core.TerminalRequest
	nodes []string
	terms []*fakeTerm
	err   error
}

func (f *fakeTerminals) OpenTerminal(_ context.Context, nodeID string, req core.TerminalRequest) (core.TerminalSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	t := newFakeTerm()
	t.events <- core.TerminalEvent{Started: true, Shell: "/bin/sh"}
	f.reqs, f.nodes, f.terms = append(f.reqs, req), append(f.nodes, nodeID), append(f.terms, t)
	return t, nil
}

func (f *fakeTerminals) last(t *testing.T) (*fakeTerm, core.TerminalRequest) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.terms) == 0 {
		t.Fatal("no terminal opened")
	}
	return f.terms[len(f.terms)-1], f.reqs[len(f.reqs)-1]
}

func (f *fakeTerminals) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.terms)
}

type termWorld struct {
	*world
	h      *harness
	terms  *fakeTerminals
	inst   string
	nodeID string
	viewer *client
	member *client
}

func setupTermWorld(t *testing.T, opts ...harnessOpt) *termWorld {
	t.Helper()
	ft := &fakeTerminals{}
	h := newHarness(t, append([]harnessOpt{func(d *Deps) { d.Terminals = ft }}, opts...)...)
	w := setupWorld(t, h)
	ctx := context.Background()
	n := &core.Node{ID: "nod_term1", Name: "tokyo-1", Status: core.NodeOnline, Worker: true}
	if err := h.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	in := &core.Instance{DeploymentID: w.dep, NodeID: n.ID, ContainerID: "ctr_term", State: core.InstanceHealthy}
	if err := h.db.Org(w.orgA).CreateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	h.createUser("viewer@example.com", "viewer password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	return &termWorld{world: w, h: h, terms: ft, inst: in.ID, nodeID: n.ID,
		viewer: h.login("viewer@example.com", "viewer password"), member: h.login("member@example.com", "member password")}
}

func (tw *termWorld) wsURL(org, inst, query string) string {
	u := strings.Replace(tw.h.srv.URL, "http://", "ws://", 1)
	return u + "/api/v1/orgs/" + org + "/instances/" + inst + "/terminal?" + query
}

// dial opens the socket as c. origin "" sends the panel's own origin; csrf "-" omits it.
func (tw *termWorld) dial(t *testing.T, c *client, org, inst, query string, opts ...func(h http.Header)) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	h := http.Header{"Origin": {tw.h.srv.URL}}
	for _, o := range opts {
		o(h)
	}
	q := query
	if !strings.Contains(q, "csrf=") {
		q = "csrf=" + url.QueryEscape(c.csrf()) + "&" + q
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, res, err := websocket.Dial(ctx, tw.wsURL(org, inst, q), &websocket.DialOptions{HTTPClient: c.hc, HTTPHeader: h})
	if conn != nil {
		t.Cleanup(func() { conn.CloseNow() })
	}
	return conn, res, err
}

func readText(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		typ, b, err := c.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
}

func expectTermError(t *testing.T, c *websocket.Conn, code string) {
	t.Helper()
	m := readText(t, c)
	if m["type"] != "error" || m["code"] != code {
		t.Fatalf("got %v, want error %s", m, code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("close: %v", err)
	}
}

func TestTerminalHandshakeRejected(t *testing.T) {
	tw := setupTermWorld(t)
	o := tw.orgA
	cases := []struct {
		name   string
		c      *client
		query  string
		opts   []func(http.Header)
		status int
	}{
		{"no origin", tw.owner, "", []func(http.Header){func(h http.Header) { h.Del("Origin") }}, 403},
		{"foreign origin", tw.owner, "", []func(http.Header){func(h http.Header) { h.Set("Origin", "https://evil.example") }}, 403},
		{"origin with path", tw.owner, "", []func(http.Header){func(h http.Header) { h.Set("Origin", tw.h.srv.URL+"/x") }}, 403},
		{"no csrf", tw.owner, "csrf=", nil, 403},
		{"wrong csrf", tw.owner, "csrf=nope", nil, 403},
		{"no session", tw.h.client(), "csrf=x", nil, 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, res, err := tw.dial(t, c.c, o, tw.inst, c.query, c.opts...)
			if err == nil || res == nil || res.StatusCode != c.status {
				t.Fatalf("err %v res %v, want HTTP %d", err, res, c.status)
			}
		})
	}
	// a user of another org: membership check, 404, before anything else
	tw.h.createUser("outsider@example.com", "outsider password")
	out := tw.h.login("outsider@example.com", "outsider password")
	if _, res, err := tw.dial(t, out, o, tw.inst, ""); err == nil || res.StatusCode != 404 {
		t.Fatalf("outsider: %v %v", err, res)
	}
	if tw.terms.count() != 0 {
		t.Fatal("a rejected handshake opened a terminal")
	}
	// a plain GET gets HTTP errors for the same checks
	if r := tw.owner.do("GET", "/orgs/"+o+"/instances/"+tw.inst+"/terminal?csrf="+url.QueryEscape(tw.owner.csrf()), nil); r.status != 403 {
		t.Fatalf("plain GET without Origin: %d", r.status)
	}
}

func TestTerminalRelayAndAudit(t *testing.T) {
	tw := setupTermWorld(t)
	conn, _, err := tw.dial(t, tw.owner, tw.orgA, tw.inst, "cols=120&rows=40&shell=bash")
	if err != nil {
		t.Fatal(err)
	}
	if m := readText(t, conn); m["type"] != "ready" || m["shell"] != "/bin/sh" {
		t.Fatalf("ready %v", m)
	}
	ft, req := tw.terms.last(t)
	if req.InstanceID != tw.inst || req.ContainerID != "ctr_term" || req.Cols != 120 || req.Rows != 40 ||
		len(req.Argv) != 1 || req.Argv[0] != "/bin/bash" {
		t.Fatalf("request %+v", req)
	}
	ctx := context.Background()
	if err := conn.Write(ctx, websocket.MessageBinary, []byte("echo TYPED_INPUT_7q\r")); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-ft.in:
		if string(b) != "echo TYPED_INPUT_7q\r" {
			t.Fatalf("input %q", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no input")
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":9999,"rows":30}`)); err != nil {
		t.Fatal(err)
	}
	if sz := <-ft.sizes; sz != [2]int{terminalMaxCols, 30} {
		t.Fatalf("resize %v", sz)
	}
	ft.events <- core.TerminalEvent{Data: []byte("OUTPUT_LINE_5z\r\n")}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	typ, b, err := conn.Read(rctx)
	cancel()
	if err != nil || typ != websocket.MessageBinary || string(b) != "OUTPUT_LINE_5z\r\n" {
		t.Fatalf("output %v %q %v", typ, b, err)
	}
	ft.finish(core.TerminalEnd{ExitCode: 3})
	if m := readText(t, conn); m["type"] != "exit" || m["code"] != float64(3) {
		t.Fatalf("exit %v", m)
	}
	rctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	_, _, err = conn.Read(rctx)
	cancel()
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("close %v", err)
	}

	// audit: open and close with ids, duration and exit code; never input or output
	var open, closed *core.AuditEntry
	deadline := time.Now().Add(5 * time.Second)
	for closed == nil && time.Now().Before(deadline) {
		es, err := tw.h.db.Org(tw.orgA).AuditLog(ctx, 100, store.AuditCursor{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range es {
			if strings.Contains(es[i].Meta, "TYPED_INPUT") || strings.Contains(es[i].Meta, "OUTPUT_LINE") {
				t.Fatalf("terminal content in the audit log: %+v", es[i])
			}
			switch es[i].Action {
			case "terminal.open":
				open = &es[i]
			case "terminal.close":
				closed = &es[i]
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if open == nil || closed == nil || open.Target != "instance:"+tw.inst {
		t.Fatalf("open %+v close %+v", open, closed)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(closed.Meta), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["exit_code"] != float64(3) || meta["reason"] != "exit" || meta["instance"] != tw.inst || meta["shell"] != "/bin/sh" {
		t.Fatalf("close meta %v", meta)
	}
	if _, ok := meta["duration_seconds"]; !ok {
		t.Fatalf("no duration: %v", meta)
	}
}

// The browser going away hangs the process up.
func TestTerminalBrowserClose(t *testing.T) {
	tw := setupTermWorld(t)
	conn, _, err := tw.dial(t, tw.owner, tw.orgA, tw.inst, "")
	if err != nil {
		t.Fatal(err)
	}
	readText(t, conn)
	ft, req := tw.terms.last(t)
	if req.Argv != nil || req.Cols != 80 || req.Rows != 24 {
		t.Fatalf("defaults %+v", req)
	}
	conn.Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(5 * time.Second)
	for {
		ft.mu.Lock()
		closed := ft.closed
		ft.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session not closed after the browser left")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTerminalPermissionsAndErrors(t *testing.T) {
	tw := setupTermWorld(t)
	o := tw.orgA

	// viewers never; members only with the org setting
	conn, _, err := tw.dial(t, tw.viewer, o, tw.inst, "")
	if err != nil {
		t.Fatal(err)
	}
	expectTermError(t, conn, "forbidden")
	conn, _, _ = tw.dial(t, tw.member, o, tw.inst, "")
	expectTermError(t, conn, "forbidden")
	if r := tw.member.do("PATCH", "/orgs/"+o, map[string]any{"terminal_for_members": true}); r.status != 403 {
		t.Fatalf("member changed the setting: %d", r.status)
	}
	var org core.Org
	tw.owner.must(200, "PATCH", "/orgs/"+o, map[string]any{"terminal_for_members": true}, &org)
	if !org.TerminalForMembers {
		t.Fatal("setting not saved")
	}
	tw.owner.must(200, "GET", "/orgs/"+o, nil, &org)
	if !org.TerminalForMembers {
		t.Fatal("setting not returned")
	}
	conn, _, _ = tw.dial(t, tw.member, o, tw.inst, "")
	if m := readText(t, conn); m["type"] != "ready" {
		t.Fatalf("member with the setting: %v", m)
	}
	conn.Close(websocket.StatusNormalClosure, "")
	conn, _, _ = tw.dial(t, tw.viewer, o, tw.inst, "")
	expectTermError(t, conn, "forbidden") // the setting never covers viewers

	// an instance of another org is "not found"
	var orgB core.Org
	tw.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &orgB)
	var proj struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	tw.owner.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &proj)
	var svc core.Service
	tw.owner.must(201, "POST", "/orgs/"+orgB.ID+"/projects/"+proj.Project.ID+"/services", map[string]any{
		"name": "b", "source": map[string]any{"type": "image", "image": "nginx:1.27"}}, &svc)
	var dep core.Deployment
	tw.owner.must(201, "POST", "/orgs/"+orgB.ID+"/services/"+svc.ID+"/deployments", map[string]string{"environment_id": proj.Env.ID}, &dep)
	inB := &core.Instance{DeploymentID: dep.ID, NodeID: tw.nodeID, ContainerID: "ctr_b", State: core.InstanceHealthy}
	if err := tw.h.db.Org(orgB.ID).CreateInstance(context.Background(), inB); err != nil {
		t.Fatal(err)
	}
	// before the handshake, like every route (the socket never opens)
	for _, id := range []string{inB.ID, "ins_doesnotexist"} {
		if _, res, err := tw.dial(t, tw.owner, o, id, ""); err == nil || res.StatusCode != 404 {
			t.Fatalf("%s: %v %v", id, err, res)
		}
	}

	// bad parameters
	conn, _, _ = tw.dial(t, tw.owner, o, tw.inst, "shell=/bin/zsh")
	expectTermError(t, conn, "invalid")
	conn, _, _ = tw.dial(t, tw.owner, o, tw.inst, "cols=0")
	expectTermError(t, conn, "invalid")

	// a stopped instance and an offline node
	ctx := context.Background()
	stopped := &core.Instance{DeploymentID: tw.dep, NodeID: tw.nodeID, ContainerID: "ctr_old", State: core.InstanceStopped}
	if err := tw.h.db.Org(o).CreateInstance(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	conn, _, _ = tw.dial(t, tw.owner, o, stopped.ID, "")
	expectTermError(t, conn, "not_found")
	off := &core.Node{ID: "nod_off", Name: "home", Status: core.NodeOffline, Worker: true}
	if err := tw.h.db.System().UpsertNode(ctx, off); err != nil {
		t.Fatal(err)
	}
	onOff := &core.Instance{DeploymentID: tw.dep, NodeID: off.ID, ContainerID: "ctr_off", State: core.InstanceHealthy, Weight: 1, BackendAddr: "10.0.0.9:1234"}
	if err := tw.h.db.Org(o).CreateInstance(ctx, onOff); err != nil {
		t.Fatal(err)
	}
	conn, _, _ = tw.dial(t, tw.owner, o, onOff.ID, "")
	expectTermError(t, conn, "node_offline")
	n := tw.terms.count()
	tw.terms.mu.Lock()
	tw.terms.err = errors.New("node is not connected")
	tw.terms.mu.Unlock()
	conn, _, _ = tw.dial(t, tw.owner, o, tw.inst, "")
	expectTermError(t, conn, "node_offline")
	if tw.terms.count() != n {
		t.Fatal("terminals opened for refused requests")
	}

	// the instances list shows the node's state
	var l list[instanceView]
	tw.viewer.must(200, "GET", "/orgs/"+o+"/services/"+tw.svc+"/instances", nil, &l)
	if len(l.Items) != 2 || l.Items[0].ID != onOff.ID || l.Items[0].NodeOnline || l.Items[1].NodeName != "tokyo-1" || !l.Items[1].NodeOnline ||
		l.Items[0].Routed == nil || !*l.Items[0].Routed || l.Items[1].Routed != nil {
		t.Fatalf("instances %+v", l.Items)
	}
	tw.owner.must(404, "GET", "/orgs/"+o+"/services/"+svc.ID+"/instances", nil, nil)
}

func TestTerminalUnavailable(t *testing.T) {
	tw := setupTermWorld(t, func(d *Deps) { d.Terminals = nil })
	conn, _, err := tw.dial(t, tw.owner, tw.orgA, tw.inst, "")
	if err != nil {
		t.Fatal(err)
	}
	expectTermError(t, conn, "unavailable")
}

func TestTerminalSessionCaps(t *testing.T) {
	tw := setupTermWorld(t)
	var open []*websocket.Conn
	for i := range terminalPerUser {
		c, _, err := tw.dial(t, tw.owner, tw.orgA, tw.inst, "")
		if err != nil {
			t.Fatal(err)
		}
		if m := readText(t, c); m["type"] != "ready" {
			t.Fatalf("%d: %v", i, m)
		}
		open = append(open, c)
	}
	c, _, _ := tw.dial(t, tw.owner, tw.orgA, tw.inst, "")
	expectTermError(t, c, "session_limit")
	// another user of the same org still has room (the org cap is higher)
	tw.owner.must(200, "PATCH", "/orgs/"+tw.orgA, map[string]any{"terminal_for_members": true}, nil)
	c, _, _ = tw.dial(t, tw.member, tw.orgA, tw.inst, "")
	if m := readText(t, c); m["type"] != "ready" {
		t.Fatalf("member: %v", m)
	}
	// closing one frees a slot
	open[0].Close(websocket.StatusNormalClosure, "")
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, _, _ := tw.dial(t, tw.owner, tw.orgA, tw.inst, "")
		m := readText(t, c)
		if m["type"] == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot not freed: %v", m)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// org cap across nodes (each node holds at most half for one org)
	var cnt terminalCounter
	for i := range terminalPerOrg {
		if te := cnt.acquire("org", "u"+string(rune('a'+i)), "node"+string(rune('0'+i%3))); te != nil {
			t.Fatalf("org cap hit at %d: %v", i, te)
		}
	}
	if te := cnt.acquire("org", "someone-else", "node9"); te == nil || te.code != "session_limit" {
		t.Fatalf("org cap not enforced: %v", te)
	}
	cnt.release("org", "ua", "node0")
	if te := cnt.acquire("org", "ua", "node0"); te != nil {
		t.Fatal("release did not free the org slot")
	}
}

// Review 2026-10-26 (round 2): the panel had no per-node cap, so one org could take every
// terminal slot of a shared node (the agent's 16) and lock the other orgs out.
func TestTerminalNodeCaps(t *testing.T) {
	var cnt terminalCounter
	user := func(org string, i int) string { return org + "-u" + string(rune('a'+i/terminalPerUser)) }
	for i := range terminalPerOrgNode {
		if te := cnt.acquire("orgA", user("A", i), "n1"); te != nil {
			t.Fatalf("orgA slot %d: %v", i, te)
		}
	}
	if te := cnt.acquire("orgA", "A-other", "n1"); te == nil || te.code != "node_share_limit" {
		t.Fatalf("org share not enforced: %v", te)
	}
	// orgA can still use another node, and other orgs this one
	if te := cnt.acquire("orgA", "A-other", "n2"); te != nil {
		t.Fatalf("orgA on n2: %v", te)
	}
	for i := range terminalPerNode - terminalPerOrgNode {
		if te := cnt.acquire("orgB", user("B", i), "n1"); te != nil {
			t.Fatalf("orgB slot %d: %v", i, te)
		}
	}
	if te := cnt.acquire("orgZ", "z", "n1"); te == nil || te.code != "node_session_limit" {
		t.Fatalf("node cap not enforced: %v", te)
	}
	cnt.release("orgA", user("A", 0), "n1")
	if te := cnt.acquire("orgZ", "z", "n1"); te != nil {
		t.Fatalf("released node slot not reusable: %v", te)
	}
	// counters return to zero
	cnt.release("orgZ", "z", "n1")
	cnt.release("orgA", "A-other", "n2")
	for i := 1; i < terminalPerOrgNode; i++ {
		cnt.release("orgA", user("A", i), "n1")
	}
	for i := range terminalPerNode - terminalPerOrgNode {
		cnt.release("orgB", user("B", i), "n1")
	}
	if len(cnt.byUser)+len(cnt.byOrg)+len(cnt.byNode)+len(cnt.byOrgNode) != 0 {
		t.Fatalf("leaked counts %v %v %v %v", cnt.byUser, cnt.byOrg, cnt.byNode, cnt.byOrgNode)
	}
}

func TestSameOrigin(t *testing.T) {
	s := &server{d: Deps{PanelOrigin: "https://panel.example.com"}}
	r, _ := http.NewRequest("GET", "http://127.0.0.1:7000/x", nil)
	r.Host = "127.0.0.1:7000"
	for origin, want := range map[string]bool{
		"https://panel.example.com":      true,
		"https://PANEL.example.com":      true,
		"http://127.0.0.1:7000":          true,
		"https://panel.example.com.evil": false,
		"https://evil.example":           false,
		"null":                           false,
		"":                               false,
		"http://127.0.0.1:7001":          false,
		"https://panel.example.com/path": false,
		"javascript://panel.example.com": false,
	} {
		r.Header.Set("Origin", origin)
		if got := s.sameOrigin(r); got != want {
			t.Errorf("%q: %v, want %v", origin, got, want)
		}
	}
	// over TLS, an http:// origin is refused even for the same host
	s.d.Secure = true
	r.Header.Set("Origin", "http://127.0.0.1:7000")
	if s.sameOrigin(r) {
		t.Error("http origin accepted on a TLS panel")
	}
}

func TestTerminalRejectsProxyMemberAndSupportsSubprotocolCSRF(t *testing.T) {
	tw := setupTermWorld(t)
	ctx := context.Background()

	// Database proxy containers carry the shared wildcard DB TLS key; terminal access must be refused.
	proxy := &core.Instance{
		DeploymentID: tw.dep,
		NodeID:       tw.nodeID,
		ContainerID:  "ctr_proxy",
		Member:       databases.ProxyMember,
		State:        core.InstanceHealthy,
	}
	if err := tw.h.db.Org(tw.orgA).CreateInstance(ctx, proxy); err != nil {
		t.Fatal(err)
	}
	conn, _, err := tw.dial(t, tw.owner, tw.orgA, proxy.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	expectTermError(t, conn, "forbidden")
	if tw.terms.count() != 0 {
		t.Fatal("terminal opened on proxy container")
	}

	// Browser clients pass CSRF via Sec-WebSocket-Protocol instead of URL query parameters.
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, res, err := websocket.Dial(dialCtx, tw.wsURL(tw.orgA, tw.inst, ""), &websocket.DialOptions{
		HTTPClient:   tw.owner.hc,
		HTTPHeader:   http.Header{"Origin": {tw.h.srv.URL}},
		Subprotocols: []string{terminalSubprotocol, terminalCSRFPrefix + tw.owner.csrf()},
	})
	if err != nil {
		t.Fatalf("subprotocol csrf dial failed: %v (resp=%v)", err, res)
	}
	t.Cleanup(func() { c.CloseNow() })
	if got := c.Subprotocol(); got != terminalSubprotocol {
		t.Fatalf("negotiated subprotocol = %q, want %q", got, terminalSubprotocol)
	}
	if m := readText(t, c); m["type"] != "ready" {
		t.Fatalf("subprotocol csrf ready = %v", m)
	}
}
