package configsrv

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
)

// The Cloudflare Queues REST API on the config listener: the config token, the environment of
// the bridge the request arrives on, the same queues as /v1/queues (real Valkey).
func TestCloudflareCompatOnTheNode(t *testing.T) {
	addr := testValkey(t)
	ctx := context.Background()
	enva, envb, envc := uniq("cfa"), uniq("cfb"), uniq("cfc")
	port := freePort(t)
	s := New(Config{Port: port, NodeID: "nod_test", Docker: &fakeDocker{nets: map[string]Net{
		"berth-" + enva: {Name: "berth-" + enva, Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.2")}},
		"berth-" + envb: {Name: "berth-" + envb, Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.3")}},
		"berth-" + envc: {Name: "berth-" + envc, Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.4")}},
	}}})
	t.Cleanup(s.Close)
	must(t, s.Reconcile(ctx))
	envUserFor(t, addr, enva)
	envUserFor(t, addr, envb)
	ta, _ := configdoc.NewToken()
	tb, _ := configdoc.NewToken()
	tc, _ := configdoc.NewToken()
	jobs := &agentpb.QueueDef{Name: "jobs", Mode: "pull", MaxAttempts: 3, TimeoutSeconds: 30}
	emails := &agentpb.QueueDef{Name: "emails", Mode: "push", ConsumerServiceId: "svc_x", Path: "/q", MaxBatchSize: 10, Concurrency: 2, MaxAttempts: 3, TimeoutSeconds: 5}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		qEnv(enva, ta, addr, true, false, jobs, emails),
		qEnv(envb, tb, addr, true, false, jobs), // a preview: the same queue name, its own data
		qEnv(envc, tc, addr, false, true),       // alarms only
	}}))
	c := qclient{t, port}
	A, B, C := "127.0.0.2", "127.0.0.3", "127.0.0.4"
	const p = "/client/v4/accounts/my-account/queues/"
	type env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code int `json:"code"`
		} `json:"errors"`
		Result json.RawMessage `json:"result"`
	}
	do := func(gw, tok, path, body string) (int, env) {
		t.Helper()
		code, raw := c.do("POST", gw, tok, path, body)
		var e env
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatalf("%s: %q", path, raw)
		}
		return code, e
	}

	// Send through the Cloudflare path, read it back through /v1/queues and through Cloudflare.
	if code, e := do(A, ta, p+"jobs/messages", `{"body":{"n":1}}`); code != 200 || !e.Success {
		t.Fatalf("push: %d %+v", code, e)
	}
	if code, e := do(A, ta, p+"jobs/messages/batch", `{"messages":[{"body":"hi","content_type":"text"}]}`); code != 200 || !e.Success {
		t.Fatalf("batch: %d %+v", code, e)
	}
	// Pushing to a push queue works like on Cloudflare (the dispatcher delivers it).
	if code, e := do(A, ta, p+"emails/messages", `{"body":"x","content_type":"text"}`); code != 200 || !e.Success {
		t.Fatalf("push to a push queue: %d %+v", code, e)
	}
	select {
	case <-s.wakeCh:
	default:
		t.Fatal("a push should wake the dispatcher")
	}
	if code, e := do(A, ta, p+"emails/messages/pull", `{}`); code != 409 || e.Errors[0].Code != 10207 {
		t.Fatalf("pull a push queue: %d %+v", code, e)
	}
	// The preview's queue of the same name is empty.
	code, e := do(B, tb, p+"jobs/messages/pull", `{}`)
	if code != 200 || !strings.Contains(string(e.Result), `"messages":[]`) {
		t.Fatalf("preview pull: %d %s", code, e.Result)
	}
	code, e = do(A, ta, p+"jobs/messages/pull", `{"batch_size":10}`)
	var pr struct {
		Messages []struct {
			LeaseID string `json:"lease_id"`
			Body    string `json:"body"`
		} `json:"messages"`
		Backlog int `json:"message_backlog_count"`
	}
	if err := json.Unmarshal(e.Result, &pr); err != nil || code != 200 || len(pr.Messages) != 2 || pr.Backlog != 2 {
		t.Fatalf("pull: %d %s", code, e.Result)
	}
	if b, _ := base64.StdEncoding.DecodeString(pr.Messages[0].Body); string(b) != `{"n":1}` || pr.Messages[1].Body != "hi" {
		t.Fatalf("bodies: %+v", pr.Messages)
	}
	// The preview's token and bridge cannot acknowledge production's leases.
	code, e = do(B, tb, p+"jobs/messages/ack", `{"acks":[{"lease_id":"`+pr.Messages[0].LeaseID+`"}]}`)
	if code != 200 || !strings.Contains(string(e.Result), `"ackCount":0`) {
		t.Fatalf("cross-environment ack: %d %s", code, e.Result)
	}
	code, e = do(A, ta, p+"jobs/messages/ack", `{"acks":[{"lease_id":"`+pr.Messages[0].LeaseID+`"},{"lease_id":"`+pr.Messages[1].LeaseID+`"}]}`)
	if code != 200 || string(e.Result) != `{"ackCount":2,"retryCount":0,"warnings":{}}` {
		t.Fatalf("ack: %d %s", code, e.Result)
	}
	// /v1/queues sees the same queue: nothing left.
	if code, body := c.do("POST", A, ta, "/v1/queues/jobs/messages/pull", `{}`); code != 200 || body != "{\"messages\":[]}\n" {
		t.Fatalf("app API after ack: %d %s", code, body)
	}

	for _, tc := range []struct {
		name, gw, tok, path string
		status, code        int
	}{
		{"no token", A, "", p + "jobs/messages", 401, 10000},
		{"another environment's token", A, tb, p + "jobs/messages", 403, 10000},
		{"garbage token", A, "nope", p + "jobs/messages", 403, 10000},
		{"another project's id", A, ta, "/client/v4/accounts/prj_bbbbbbbbbbbbbbbbbbbb/queues/jobs/messages", 404, 7003},
		{"unknown queue", A, ta, p + "nope/messages", 404, 10104},
		{"the alarm queue", A, ta, p + "_alarms/messages", 404, 10104},
		{"queues off", C, tc, p + "jobs/messages", 404, 10104},
	} {
		code, e := do(tc.gw, tc.tok, tc.path, `{"body":1}`)
		if code != tc.status || e.Success || len(e.Errors) != 1 || e.Errors[0].Code != tc.code {
			t.Errorf("%s: %d %+v", tc.name, code, e)
		}
	}
}
