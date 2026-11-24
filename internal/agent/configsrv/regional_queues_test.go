package configsrv

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/queues"
)

// Regional queues (docs/proposals/regional-platform-services.md §2.3) against real Valkeys:
// BERTH_TEST_VALKEY is the nrt cell and BERTH_TEST_VALKEY_B the sgp cell (a second throwaway
// server; the tests that need two cells are skipped without it). One environment on the
// loopback gateway 127.0.0.1, so they also run where 127.0.0.2 does not exist.

func testValkeyB(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("BERTH_TEST_VALKEY_B")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY_B not set")
	}
	return addr
}

// closedAddr is an address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := l.Addr().String()
	l.Close()
	return a
}

type cellSpec struct {
	region, backend string
	home            bool
}

// regionalQEnv is an environment's queues entry as the panel sends it to a node whose own cell
// is own: the top-level backend is that cell's, cells lists all of them.
func regionalQEnv(env, tok, own string, cells []cellSpec, defs ...*agentpb.QueueDef) *agentpb.EnvConfig {
	e := qEnv(env, tok, "", true, true, defs...)
	e.Queues = &agentpb.EnvQueues{User: "env-" + env, Password: "pw-" + env, Prefix: "e:" + env + ":", MessageKey: testKey,
		SigningSecret: "bsk_secret-" + env, Queues: defs, Alarms: true, QueuesEnabled: true, MessagesPerDay: 1000, CellRegion: own}
	for _, c := range cells {
		if c.region == own {
			e.Queues.Backend = c.backend
		}
		e.Queues.Cells = append(e.Queues.Cells, &agentpb.QueueCell{Region: c.region, Backend: c.backend, Home: c.home})
	}
	return e
}

func regionalNode(t *testing.T, env, tok, own string, cells []cellSpec, cfg Config, defs ...*agentpb.QueueDef) (*Server, qclient) {
	t.Helper()
	ctx := context.Background()
	port := freePort(t)
	cfg.Port, cfg.NodeID = port, "nod_"+own
	cfg.Docker = &fakeDocker{nets: map[string]Net{"berth-" + env: {Name: "berth-" + env, Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}}
	s := New(cfg)
	t.Cleanup(s.Close)
	must(t, s.Reconcile(ctx))
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{regionalQEnv(env, tok, own, cells, defs...)}}))
	return s, qclient{t, port}
}

const gw = "127.0.0.1"

func decode(t *testing.T, body string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return m
}

// A send goes to the node's own cell, or to the cell its region option names; a lease taken in
// another cell finds its way back to it; dedup and the message set are per cell.
func TestRegionalQueueSendPullAndDedupPerCell(t *testing.T) {
	a, b := testValkey(t), testValkeyB(t)
	env := uniq("rq")
	envUserFor(t, a, env)
	envUserFor(t, b, env)
	tok, _ := configdoc.NewToken()
	cells := []cellSpec{{"nrt", a, true}, {"sgp", b, false}}
	jobs := &agentpb.QueueDef{Name: "jobs", Mode: "pull", MaxAttempts: 3, TimeoutSeconds: 30}
	s, c := regionalNode(t, env, tok, "nrt", cells, Config{}, jobs)

	code, body := c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1,"dedup_id":"d"}`)
	if m := decode(t, body); code != 201 || m["region"] != "nrt" || m["deduplicated"] != false {
		t.Fatalf("own cell: %d %s", code, body)
	}
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1,"dedup_id":"d"}`); decode(t, body)["deduplicated"] != true {
		t.Fatalf("dedup in the same cell: %d %s", code, body)
	}
	// The same dedup id in the other cell is a new message: dedup is per cell.
	code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":2,"dedup_id":"d","region":"sgp"}`)
	if m := decode(t, body); code != 201 || m["region"] != "sgp" || m["deduplicated"] != false {
		t.Fatalf("other cell: %d %s", code, body)
	}
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":2,"dedup_id":"d","region":"sgp"}`); decode(t, body)["deduplicated"] != true {
		t.Fatalf("dedup in the other cell: %d %s", code, body)
	}
	// A batch can be sent to a region too.
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/batch", `{"messages":[{"body":3}],"region":"sgp"}`); code != 201 || !strings.Contains(body, `"region":"sgp"`) {
		t.Fatalf("batch: %d %s", code, body)
	}

	// The default pull reads the own cell only.
	code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/pull", `{}`)
	own := decode(t, body)["messages"].([]any)
	if code != 200 || len(own) != 1 || own[0].(map[string]any)["body"] != float64(1) || strings.Contains(own[0].(map[string]any)["lease_id"].(string), "@") {
		t.Fatalf("own pull: %d %s", code, body)
	}
	code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/pull", `{"region":"sgp"}`)
	far := decode(t, body)["messages"].([]any)
	if code != 200 || len(far) != 2 || !strings.HasPrefix(far[0].(map[string]any)["lease_id"].(string), "sgp@") {
		t.Fatalf("other cell pull: %d %s", code, body)
	}
	// Acks need no region: the lease says where it came from.
	ack := `{"acks":[{"lease_id":"` + own[0].(map[string]any)["lease_id"].(string) + `"},{"lease_id":"` + far[0].(map[string]any)["lease_id"].(string) + `"},{"lease_id":"` + far[1].(map[string]any)["lease_id"].(string) + `"}]}`
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/ack", ack); code != 200 || decode(t, body)["acked"] != float64(3) {
		t.Fatalf("ack: %d %s", code, body)
	}
	// Each cell holds only its own stats.
	def := queues.Def{Env: env, Name: "jobs", Namespace: "e:" + env + ":", MaxAttempts: 3}
	for region, want := range map[string]int64{"nrt": 1, "sgp": 2} {
		st, _, err := queues.ReadStats(context.Background(), cellExec{s, s.envs[env].q, s.envs[env].q.cellFor(region)}, def, time.Now())
		if err != nil || st == nil || st.Delivered1h != want {
			t.Fatalf("%s stats %+v %v, want %d delivered", region, st, err, want)
		}
	}
	// A region the panel did not list is refused, and says which ones exist.
	code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1,"region":"ams"}`)
	if code != 400 || !strings.Contains(body, "invalid_region") || !strings.Contains(body, "nrt, sgp") {
		t.Fatalf("unlisted region: %d %s", code, body)
	}
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/pull", `{"region":"ams"}`); code != 400 {
		t.Fatalf("unlisted region on pull: %d %s", code, body)
	}
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/ack", `{"acks":[{"lease_id":"ams@abc.1"}]}`); code != 400 {
		t.Fatalf("a lease of an unlisted region: %d %s", code, body)
	}
}

// Without cells the project has one Valkey: naming a region is an error, and nothing in the
// answers changes.
func TestQueueRegionOnASingleValkey(t *testing.T) {
	a := testValkey(t)
	env := uniq("rs")
	envUserFor(t, a, env)
	tok, _ := configdoc.NewToken()
	jobs := &agentpb.QueueDef{Name: "jobs", Mode: "pull", MaxAttempts: 3, TimeoutSeconds: 30}
	ctx := context.Background()
	port := freePort(t)
	s := New(Config{Port: port, Docker: &fakeDocker{nets: map[string]Net{"berth-" + env: {Name: "berth-" + env, Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}}})
	t.Cleanup(s.Close)
	must(t, s.Reconcile(ctx))
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{qEnv(env, tok, a, true, false, jobs)}}))
	c := qclient{t, port}
	code, body := c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1}`)
	if code != 201 || strings.Contains(body, "region") {
		t.Fatalf("send: %d %s", code, body)
	}
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1,"region":"nrt"}`); code != 400 || !strings.Contains(body, "invalid_region") {
		t.Fatalf("region on a single Valkey: %d %s", code, body)
	}
}

// Alarms live in the home cell whatever the node's own cell: the alarm a node in sgp sets is the
// one a node in nrt reads and overwrites, and the sgp cell never gets it.
func TestRegionalAlarmsStayInTheHomeCell(t *testing.T) {
	a, b := testValkey(t), testValkeyB(t)
	env := uniq("ra")
	envUserFor(t, a, env)
	envUserFor(t, b, env)
	tok, _ := configdoc.NewToken()
	cells := []cellSpec{{"nrt", a, true}, {"sgp", b, false}}
	_, sgp := regionalNode(t, env, tok, "sgp", cells, Config{})
	_, nrt := regionalNode(t, env, tok, "nrt", cells, Config{})

	at := time.Now().Add(time.Hour).UnixMilli()
	body := `{"scheduled_time":` + jsonInt(at) + `,"data":{"from":"sgp"}}`
	if code, out := sgp.do("PUT", gw, tok, "/v1/alarms/k1", body); code != 200 {
		t.Fatalf("set from sgp: %d %s", code, out)
	}
	code, out := nrt.do("GET", gw, tok, "/v1/alarms/k1", ``)
	if code != 200 || !strings.Contains(out, `"from":"sgp"`) {
		t.Fatalf("read from nrt: %d %s", code, out)
	}
	// Setting it again from the other region replaces it: one alarm per key.
	if code, out = nrt.do("PUT", gw, tok, "/v1/alarms/k1", strings.Replace(body, "sgp", "nrt", 1)); code != 200 || !strings.Contains(out, `"replaced":true`) {
		t.Fatalf("overwrite from nrt: %d %s", code, out)
	}
	// The sgp cell, asked directly (a node that has sgp as its only Valkey), has no alarm.
	_, only := regionalNode(t, env, tok, "sgp", []cellSpec{{"sgp", b, true}}, Config{})
	if code, out = only.do("GET", gw, tok, "/v1/alarms/k1", ``); code != 404 {
		t.Fatalf("the alarm leaked into the sgp cell: %d %s", code, out)
	}
	if code, _ = sgp.do("DELETE", gw, tok, "/v1/alarms/k1", ``); code != 204 {
		t.Fatalf("cancel from sgp: %d", code)
	}
	if code, out = nrt.do("GET", gw, tok, "/v1/alarms/k1", ``); code != 404 {
		t.Fatalf("cancelled alarm: %d %s", code, out)
	}
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

// spill sends to the next cell only when the sender asked for it and named no region, and
// never for an answer that is the cell's own (quota, a full Valkey).
func TestQueueSpill(t *testing.T) {
	b := testValkeyB(t)
	a := testValkey(t)
	env := uniq("rp")
	envUserFor(t, a, env)
	envUserFor(t, b, env)
	tok, _ := configdoc.NewToken()
	dead := closedAddr(t)
	cells := []cellSpec{{"nrt", dead, true}, {"sgp", b, false}} // the node's own cell does not answer
	jobs := &agentpb.QueueDef{Name: "jobs", Mode: "pull", MaxAttempts: 3, TimeoutSeconds: 30}
	_, c := regionalNode(t, env, tok, "nrt", cells, Config{}, jobs)

	if code, body := c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1}`); code != 503 {
		t.Fatalf("no spill, unreachable cell: %d %s", code, body)
	}
	code, body := c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1,"spill":true}`)
	if m := decode(t, body); code != 201 || m["region"] != "sgp" || m["spilled_from"] != "nrt" {
		t.Fatalf("spill: %d %s", code, body)
	}
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/batch", `{"messages":[{"body":2},{"body":3}],"spill":true}`); code != 201 ||
		strings.Count(body, `"spilled_from":"nrt"`) != 2 {
		t.Fatalf("batch spill: %d %s", code, body)
	}
	// The spilled messages are in the other cell: pulled from there.
	code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages/pull", `{"region":"sgp","batch_size":10}`)
	if got := decode(t, body)["messages"].([]any); code != 200 || len(got) != 3 {
		t.Fatalf("pull the spilled messages: %d %s", code, body)
	}
	// An explicit region is explicit: no spill from it.
	if code, body = c.do("POST", gw, tok, "/v1/queues/jobs/messages", `{"body":1,"region":"nrt","spill":true}`); code != 503 {
		t.Fatalf("a named region spilled: %d %s", code, body)
	}
}

// The dispatcher of a node claims from its own cell only, and the alarm queue from the home cell
// wherever the node is.
func TestRegionalDispatcherUsesTheOwnCellAndAlarmsTheHomeCell(t *testing.T) {
	a, b := testValkey(t), testValkeyB(t)
	env := uniq("rd")
	envUserFor(t, a, env)
	envUserFor(t, b, env)
	tok, _ := configdoc.NewToken()
	cells := []cellSpec{{"nrt", a, true}, {"sgp", b, false}}
	cons := newConsumer(t, "bsk_secret-"+env)
	var clock atomic.Int64
	clock.Store(time.Now().UnixMilli())
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	emails := &agentpb.QueueDef{Name: "emails", Mode: "push", ConsumerServiceId: "svc_x", Path: "/jobs", MaxBatchSize: 10, Concurrency: 2, MaxAttempts: 3, TimeoutSeconds: 5}
	alarms := &agentpb.QueueDef{Name: "_alarms", Mode: "push", ConsumerServiceId: "svc_x", Path: "/alarm", TimeoutSeconds: 5}
	// This node is in sgp: its own cell is B, the alarms are in A.
	s, c := regionalNode(t, env, tok, "sgp", cells, Config{Now: now,
		Backends: func(ctx context.Context, e, svc string) ([]string, error) {
			if e != env || svc != "svc_x" {
				return nil, nil
			}
			return []string{strings.TrimPrefix(cons.srv.URL, "http://")}, nil
		}}, emails, alarms)
	ctx := t.Context()
	go s.RunQueues(ctx)

	q := s.envs[env].q
	d := q.defs["emails"]
	msg := func(body string) []queues.Message {
		m, ierr := queues.ParseMessage(queues.MessageInput{Body: json.RawMessage(body)}, nil, "")
		if ierr != nil {
			t.Fatal(ierr)
		}
		return []queues.Message{m}
	}
	// One message in the other cell (nrt): this node must not deliver it. One in its own (sgp).
	if _, err := s.publish(ctx, cellExec{s, q, q.cellFor("nrt")}, q, d, msg(`"in nrt"`)); err != nil {
		t.Fatal(err)
	}
	if code, body := c.do("POST", gw, tok, "/v1/queues/emails/messages", `{"body":"in sgp"}`); code != 201 {
		t.Fatalf("send: %d %s", code, body)
	}
	waitFor(t, "the delivery from the own cell", func() bool { return cons.count() >= 1 })
	time.Sleep(600 * time.Millisecond) // time to (wrongly) claim the other cell's message too
	if n := cons.count(); n != 1 || !strings.Contains(string(cons.last().body), "in sgp") {
		t.Fatalf("%d deliveries, last %s: a node must claim its own cell's messages only", n, cons.last().body)
	}

	// An alarm set in the home cell is delivered by this node although its own cell is B.
	if code, body := c.do("PUT", gw, tok, "/v1/alarms/wake", `{"scheduled_time":`+jsonInt(now().Add(-time.Second).UnixMilli())+`,"data":{"n":7}}`); code != 200 {
		t.Fatalf("set alarm: %d %s", code, body)
	}
	waitFor(t, "the alarm delivery", func() bool { return cons.count() >= 2 })
	if g := cons.last(); g.source != "alarm" || g.alarmKey != "wake" || !g.sigOK {
		t.Fatalf("alarm delivery %+v %s", g, g.body)
	}
}

func TestQueueCellsValidation(t *testing.T) {
	cells := []cellSpec{{"nrt", "10.0.0.1:6379", true}, {"sgp", "10.0.0.2:6379", false}}
	must(t, validate(regionalQEnv("enva", "t", "nrt", cells)))
	for name, mut := range map[string]func(*agentpb.EnvQueues){
		"unlisted own cell": func(q *agentpb.EnvQueues) { q.CellRegion = "ams" },
		"no own cell":       func(q *agentpb.EnvQueues) { q.CellRegion = "" },
		"bad region":        func(q *agentpb.EnvQueues) { q.Cells[1].Region = "SGP 1"; q.CellRegion = "nrt" },
		"repeated region":   func(q *agentpb.EnvQueues) { q.Cells[1].Region = "nrt" },
		"two homes":         func(q *agentpb.EnvQueues) { q.Cells[1].Home = true },
		"hostname backend":  func(q *agentpb.EnvQueues) { q.Cells[1].Backend = "valkey:6379" },
		"any address":       func(q *agentpb.EnvQueues) { q.Cells[1].Backend = "0.0.0.0:6379" },
		"member":            func(q *agentpb.EnvQueues) { q.Cells[1].Members = []*agentpb.DatabaseBackend{{Addr: "10.0.0.3:1"}} },
		"too many": func(q *agentpb.EnvQueues) {
			for _, r := range []string{"a", "b", "c"} {
				q.Cells = append(q.Cells, &agentpb.QueueCell{Region: r, Backend: "10.0.0.9:1"})
			}
		},
	} {
		e := regionalQEnv("enva", "t", "nrt", cells)
		mut(e.Queues)
		if validate(e) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
