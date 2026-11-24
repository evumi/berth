package configsrv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/queues"
)

// Routing a send without a region to the nearest cell that has a consumer
// (QueueDef.route_to_consumers; docs/proposals/regional-platform-services.md, queue routing).

func routedDef(name string, route bool, regions ...string) *agentpb.QueueDef {
	return &agentpb.QueueDef{Name: name, Mode: "pull", MaxAttempts: 3, TimeoutSeconds: 30, RouteToConsumers: route, ConsumerRegions: regions}
}

// sendCell is a pure function of the entry the panel sent: no Valkey needed.
func TestSendCellRouting(t *testing.T) {
	cells := []cellSpec{{"nrt", "10.0.0.1:6379", true}, {"sgp", "10.0.0.2:6379", false}, {"fra", "10.0.0.3:6379", false}}
	for _, tc := range []struct {
		name      string
		own       string
		route     bool
		consumers []string
		want      string
	}{
		{"own cell has consumers: stays", "nrt", true, []string{"nrt", "sgp"}, "nrt"},
		{"own cell has none: nearest cell with consumers, in the project's order", "nrt", true, []string{"fra", "sgp"}, "sgp"},
		{"own cell is not the first of the order", "sgp", true, []string{"fra"}, "fra"},
		{"no cell has consumers: stays", "nrt", true, nil, "nrt"},
		{"the setting is off: stays", "nrt", false, []string{"sgp"}, "nrt"},
		{"a region the panel did not list is ignored", "nrt", true, []string{"ams"}, "nrt"},
	} {
		e := newQEntry(regionalQEnv("envr", "t", tc.own, cells, routedDef("jobs", tc.route, tc.consumers...)))
		if got := e.sendCell(e.defs["jobs"]).region; got != tc.want {
			t.Errorf("%s: went to %s, want %s", tc.name, got, tc.want)
		}
	}
	// A single Valkey (no cells) and the alarm queue never route.
	single := qEnv("envs", "t", "10.0.0.1:6379", true, true, routedDef("jobs", true, "sgp"))
	if e := newQEntry(single); e.sendCell(e.defs["jobs"]) != e.ownCell() {
		t.Error("a single Valkey routed")
	}
	e := newQEntry(regionalQEnv("enva", "t", "nrt", cells, &agentpb.QueueDef{Name: queues.AlarmQueue, Mode: "push", RouteToConsumers: true, ConsumerRegions: []string{"sgp"}}))
	if e.defs[queues.AlarmQueue].route {
		t.Error("the alarm queue routes")
	}
}

// Against two real Valkeys: the send lands in the cell with the consumer and the answer says
// where; an explicit region never re-routes; with the setting off nothing moves.
func TestRoutedSendLandsInTheCellWithConsumers(t *testing.T) {
	a, b := testValkey(t), testValkeyB(t)
	env := uniq("rc")
	envUserFor(t, a, env)
	envUserFor(t, b, env)
	tok, _ := configdoc.NewToken()
	cells := []cellSpec{{"nrt", a, true}, {"sgp", b, false}}
	_, c := regionalNode(t, env, tok, "nrt", cells, Config{},
		routedDef("away", true, "sgp"),        // no consumer here, one in sgp
		routedDef("here", true, "nrt", "sgp"), // the own cell has one
		routedDef("nobody", true),             // none anywhere
		routedDef("off", false, "sgp"))        // consumers elsewhere, routing not asked for

	send := func(q, extra string) map[string]any {
		t.Helper()
		code, body := c.do("POST", gw, tok, "/v1/queues/"+q+"/messages", `{"body":1`+extra+`}`)
		if code != 201 {
			t.Fatalf("%s: %d %s", q, code, body)
		}
		return decode(t, body)
	}
	if m := send("away", ""); m["region"] != "sgp" {
		t.Errorf("no consumer in the own cell: %v", m)
	}
	if m := send("here", ""); m["region"] != "nrt" {
		t.Errorf("a consumer in the own cell: %v", m)
	}
	if m := send("nobody", ""); m["region"] != "nrt" {
		t.Errorf("no consumer anywhere: %v", m)
	}
	if m := send("off", ""); m["region"] != "nrt" {
		t.Errorf("routing off: %v", m)
	}
	// A send that names a region never re-routes, even to a cell without a consumer.
	if m := send("away", `,"region":"nrt"`); m["region"] != "nrt" {
		t.Errorf("explicit region moved: %v", m)
	}
	// A batch routes as one.
	code, body := c.do("POST", gw, tok, "/v1/queues/away/messages/batch", `{"messages":[{"body":1},{"body":2}]}`)
	if code != 201 || strings.Count(body, `"region":"sgp"`) != 2 {
		t.Errorf("batch: %d %s", code, body)
	}
	// The routed messages are in the sgp cell, the explicit one in the own cell.
	code, body = c.do("POST", gw, tok, "/v1/queues/away/messages/pull", `{"region":"sgp","batch_size":10}`)
	if got := decode(t, body)["messages"].([]any); code != 200 || len(got) != 3 {
		t.Errorf("sgp pull: %d %s", code, body)
	}
	code, body = c.do("POST", gw, tok, "/v1/queues/away/messages/pull", `{"batch_size":10}`)
	if got := decode(t, body)["messages"].([]any); code != 200 || len(got) != 1 {
		t.Errorf("own pull: %d %s", code, body)
	}
}

// A pull marks the cell it pulled from, so the panel can see a pull consumer there; the mark is
// throttled, and a project with one cell writes none.
func TestPullMarksTheCellItPulledFrom(t *testing.T) {
	a, b := testValkey(t), testValkeyB(t)
	env := uniq("rm")
	envUserFor(t, a, env)
	envUserFor(t, b, env)
	tok, _ := configdoc.NewToken()
	cells := []cellSpec{{"nrt", a, true}, {"sgp", b, false}}
	s, c := regionalNode(t, env, tok, "nrt", cells, Config{}, routedDef("jobs", true))
	q := s.envs[env].q
	pulled := func(region string) bool {
		t.Helper()
		def := queues.Def{Env: env, Name: "jobs", Namespace: "e:" + env + ":", Mode: "pull"}
		ok, err := queues.PulledRecently(context.Background(), cellExec{s, q, q.cellFor(region)}, def)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if pulled("nrt") || pulled("sgp") {
		t.Fatal("marked before any pull")
	}
	if code, body := c.do("POST", gw, tok, "/v1/queues/jobs/messages/pull", `{"region":"sgp"}`); code != 200 {
		t.Fatalf("pull: %d %s", code, body)
	}
	if !pulled("sgp") || pulled("nrt") {
		t.Fatalf("a pull from sgp marked sgp=%v nrt=%v", pulled("sgp"), pulled("nrt"))
	}
	// The next pull inside the throttle does not write again.
	s.pulledAt.Range(func(k, _ any) bool { s.pulledAt.Store(k, time.Now()); return true })
	before := time.Now()
	if code, _ := c.do("POST", gw, tok, "/v1/queues/jobs/messages/pull", `{"region":"sgp"}`); code != 200 {
		t.Fatal(code)
	}
	if at, _ := s.pulledAt.Load(env + "|jobs|sgp"); at.(time.Time).After(before) {
		t.Error("the marker was written again inside the throttle")
	}
}
