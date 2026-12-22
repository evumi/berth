package configsrv

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/signing"
)

// These tests run against a real Valkey (BERTH_TEST_VALKEY=host:port, default user without a
// password; see internal/queues/engine_test.go). Each environment gets its own ACL user
// confined to its prefix, as the panel sets them up.

func testValkey(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("BERTH_TEST_VALKEY")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY not set")
	}
	return addr
}

func adminDo(t *testing.T, addr string, args ...string) *agentpb.ValkeyReply {
	t.Helper()
	c, err := valkey.Dial(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r, err := c.Do(valkey.Args(args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// envUser makes an environment's ACL user and removes it and its keys afterwards.
func envUserFor(t *testing.T, addr, env string) (user, pw string) {
	t.Helper()
	user, pw = "env-"+env, "pw-"+env
	p := "e:" + env + ":"
	adminDo(t, addr, "ACL", "SETUSER", user, "reset", "on", ">"+pw, "~"+p+"*", "resetchannels", "&"+p+"*", "+@all", "-@admin",
		"-@dangerous", "-keys", "-scan", "-randomkey", "-dbsize", "-pubsub", "-function")
	t.Cleanup(func() {
		adminDo(t, addr, "ACL", "DELUSER", user)
		adminDo(t, addr, "EVAL", `local c = "0" repeat local r = redis.call("SCAN", c, "MATCH", ARGV[1], "COUNT", 1000) c = r[1] for _, k in ipairs(r[2]) do redis.call("UNLINK", k) end until c == "0" return 0`, "0", p+"*")
	})
	return user, pw
}

var testKey = []byte("0123456789abcdef0123456789abcdef")

func qEnv(env, tok, addr string, queuesOn, alarms bool, defs ...*agentpb.QueueDef) *agentpb.EnvConfig {
	e := envCfg(env, `{}`, 1, th(tok, time.Time{}))
	if addr == "" {
		return e
	}
	e.Queues = &agentpb.EnvQueues{Backend: addr, User: "env-" + env, Password: "pw-" + env, Prefix: "e:" + env + ":",
		MessageKey: testKey, SigningSecret: "bsk_secret-" + env, Queues: defs, Alarms: alarms, QueuesEnabled: queuesOn, MessagesPerDay: 1000}
	return e
}

type qclient struct {
	t    *testing.T
	port int
}

func (c qclient) do(method, gw, tok, path, body string) (int, string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, "http://"+net.JoinHostPort(gw, strconv.Itoa(c.port))+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func uniq(s string) string {
	return s + strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
}

func TestQueuesAppAPI(t *testing.T) {
	addr := testValkey(t)
	ctx := context.Background()
	enva, envb, envc := uniq("qa"), uniq("qb"), uniq("qc")
	port := freePort(t)
	s := New(Config{Port: port, Docker: &fakeDocker{nets: map[string]Net{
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
		qEnv(enva, ta, addr, true, true, jobs, emails),
		qEnv(envb, tb, addr, true, false, jobs), // a preview: the same queue name, its own data
		qEnv(envc, tc, "", false, false),
	}}))
	c := qclient{t, port}
	A, B, C := "127.0.0.2", "127.0.0.3", "127.0.0.4"

	code, body := c.do("POST", A, ta, "/v1/queues/jobs/messages", `{"body":{"n":1},"dedup_id":"one"}`)
	if code != 201 || !strings.Contains(body, `"deduplicated":false`) {
		t.Fatalf("send: %d %s", code, body)
	}
	if code, body = c.do("POST", A, ta, "/v1/queues/jobs/messages", `{"body":{"n":1},"dedup_id":"one"}`); !strings.Contains(body, `"deduplicated":true`) {
		t.Fatalf("dedup: %d %s", code, body)
	}
	if code, body = c.do("POST", A, ta, "/v1/queues/jobs/messages/batch", `{"messages":[{"body":"aGk=","content_type":"bytes"},{"body":"hi","content_type":"text","delay_seconds":60}]}`); code != 201 {
		t.Fatalf("batch: %d %s", code, body)
	}
	// The preview's queue of the same name is empty: it never sees production's messages.
	if code, body = c.do("POST", B, tb, "/v1/queues/jobs/messages/pull", `{}`); code != 200 || body != "{\"messages\":[]}\n" {
		t.Fatalf("preview pull: %d %s", code, body)
	}
	if code, _ = c.do("POST", A, tb, "/v1/queues/jobs/messages", `{"body":1}`); code != 401 {
		t.Fatalf("B's token on A's bridge: %d", code)
	}
	code, body = c.do("POST", A, ta, "/v1/queues/jobs/messages/pull", `{"batch_size":10,"visibility_timeout_ms":1000}`)
	var pulled struct {
		Messages []struct {
			ID          string          `json:"id"`
			ContentType string          `json:"content_type"`
			Lease       string          `json:"lease_id"`
			Body        json.RawMessage `json:"body"`
			Attempts    int             `json:"attempts"`
		}
	}
	_ = json.Unmarshal([]byte(body), &pulled)
	if code != 200 || len(pulled.Messages) != 2 || string(pulled.Messages[0].Body) != `{"n":1}` || pulled.Messages[1].ContentType != "bytes" ||
		string(pulled.Messages[1].Body) != `"aGk="` || pulled.Messages[0].Attempts != 1 {
		t.Fatalf("pull: %d %s", code, body)
	}
	ack := `{"acks":["` + pulled.Messages[0].Lease + `"],"retries":[{"lease_id":"` + pulled.Messages[1].Lease + `","delay_seconds":0}]}`
	if code, body = c.do("POST", A, ta, "/v1/queues/jobs/messages/ack", ack); code != 200 || !strings.Contains(body, `"acked":1,"retried":1`) {
		t.Fatalf("ack: %d %s", code, body)
	}
	// The retried message comes back with a new lease; the old lease no longer settles it.
	code, body = c.do("POST", A, ta, "/v1/queues/jobs/messages/pull", `{}`)
	if code != 200 || !strings.Contains(body, `"attempts":2`) {
		t.Fatalf("pull again: %d %s", code, body)
	}
	if code, body = c.do("POST", A, ta, "/v1/queues/jobs/messages/ack", `{"acks":["`+pulled.Messages[1].Lease+`"]}`); !strings.Contains(body, `"acked":0`) {
		t.Fatalf("stale lease: %d %s", code, body)
	}

	for _, tc := range []struct {
		method, path, body string
		code               int
		want               string
	}{
		{"POST", "/v1/queues/nope/messages", `{"body":1}`, 404, "not_found"},
		{"POST", "/v1/queues/emails/messages/pull", `{}`, 409, "conflict"},
		{"POST", "/v1/queues/jobs/messages", `{"body":1,"content_type":"v8"}`, 400, "v8"},
		{"POST", "/v1/queues/jobs/messages", `{"body":"` + strings.Repeat("a", 300<<10) + `","content_type":"text"}`, 413, "too_large"},
		{"POST", "/v1/queues/jobs/messages", `{"body":1,"delay_seconds":604801}`, 400, "delay_seconds"},
		{"POST", "/v1/queues/jobs/messages/pull", `{"batch_size":101}`, 400, "batch_size"},
		{"POST", "/v1/queues/jobs/messages/ack", `{"acks":["msg_x"]}`, 400, "lease"},
		{"GET", "/v1/queues/jobs/messages", ``, 405, "POST"},
		{"POST", "/v1/queues/jobs/other", `{}`, 404, "no such path"},
		{"PUT", "/v1/alarms/" + "bad key", `{}`, 404, "alarm key"},
	} {
		if code, body := c.do(tc.method, A, ta, tc.path, tc.body); code != tc.code || !strings.Contains(body, tc.want) {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, code, body)
		}
	}
	if code, body = c.do("POST", C, tc, "/v1/queues/jobs/messages", `{"body":1}`); code != 404 || !strings.Contains(body, "capability_disabled") {
		t.Fatalf("queues off: %d %s", code, body)
	}
	if code, body = c.do("PUT", B, tb, "/v1/alarms/x", `{"scheduled_time":1}`); code != 404 || !strings.Contains(body, "capability_disabled") {
		t.Fatalf("alarms off: %d %s", code, body)
	}

	// Alarms: set, move (replace), read, delete.
	at := time.Now().Add(time.Hour).UnixMilli()
	if code, body = c.do("PUT", A, ta, "/v1/alarms/user-42", `{"scheduled_time":`+strconv.FormatInt(at, 10)+`,"data":{"plan":"pro"}}`); code != 200 || !strings.Contains(body, `"replaced":false`) {
		t.Fatalf("set alarm: %d %s", code, body)
	}
	if code, body = c.do("PUT", A, ta, "/v1/alarms/user-42", `{"scheduled_time":`+strconv.FormatInt(at+1000, 10)+`,"data":{"plan":"team"}}`); !strings.Contains(body, `"replaced":true`) {
		t.Fatalf("move alarm: %d %s", code, body)
	}
	if code, body = c.do("GET", A, ta, "/v1/alarms/user-42", ``); code != 200 || !strings.Contains(body, strconv.FormatInt(at+1000, 10)) || !strings.Contains(body, `"team"`) {
		t.Fatalf("get alarm: %d %s", code, body)
	}
	if code, _ = c.do("DELETE", A, ta, "/v1/alarms/user-42", ``); code != 204 {
		t.Fatalf("delete alarm: %d", code)
	}
	if code, _ = c.do("GET", A, ta, "/v1/alarms/user-42", ``); code != 404 {
		t.Fatalf("deleted alarm: %d", code)
	}
	if code, _ = c.do("DELETE", A, ta, "/v1/alarms/user-42", ``); code != 204 {
		t.Fatalf("delete again: %d", code)
	}
}

// consumer is an app instance: it records deliveries and answers with the configured status
// and body.
type consumer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	got    []delivered
	status atomic.Int32
	answer atomic.Value // string
	// answerFn, when set, computes the answer from the batch body instead of answer.
	answerFn atomic.Value // func([]byte) string
}

type delivered struct {
	source, queue, alarmKey string
	body                    []byte
	sigOK                   bool
}

func newConsumer(t *testing.T, secret string) *consumer {
	c := &consumer{}
	c.status.Store(200)
	c.answer.Store("")
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ok := signing.Verify([]byte(secret), r.Header.Get(signing.Header), b, time.Now(), 0) == nil
		c.mu.Lock()
		c.got = append(c.got, delivered{source: r.Header.Get("Berth-Source"), queue: r.Header.Get("Berth-Queue"),
			alarmKey: r.Header.Get("Berth-Alarm-Key"), body: b, sigOK: ok})
		c.mu.Unlock()
		w.WriteHeader(int(c.status.Load()))
		ans := c.answer.Load().(string)
		if fn, _ := c.answerFn.Load().(func([]byte) string); fn != nil {
			ans = fn(b)
		}
		_, _ = io.WriteString(w, ans)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *consumer) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.got)
}

func (c *consumer) last() delivered {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.got[len(c.got)-1]
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDispatcher(t *testing.T) {
	addr := testValkey(t)
	ctx := t.Context()
	env := uniq("qd")
	port := freePort(t)
	d := &fakeDocker{nets: map[string]Net{"berth-" + env: {Name: "berth-" + env, Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.2")}}}}
	envUserFor(t, addr, env)
	cons := newConsumer(t, "bsk_secret-"+env)
	var clock atomic.Int64
	clock.Store(time.Now().UnixMilli())
	now := func() time.Time { return time.UnixMilli(clock.Load()) }
	var reachable atomic.Bool
	reachable.Store(true)
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadAddr := dead.Addr().String()
	dead.Close() // nothing listens here: connection refused
	s := New(Config{Port: port, Docker: d, Now: now, NodeID: "nod_test",
		Backends: func(ctx context.Context, e, svc string) ([]string, error) {
			if e != env || svc != "svc_x" {
				return nil, nil
			}
			if !reachable.Load() {
				return []string{deadAddr}, nil
			}
			return []string{strings.TrimPrefix(cons.srv.URL, "http://")}, nil
		}})
	t.Cleanup(s.Close)
	must(t, s.Reconcile(ctx))
	tok, _ := configdoc.NewToken()
	emails := &agentpb.QueueDef{Name: "emails", Mode: "push", ConsumerServiceId: "svc_x", Path: "/jobs?x=1", MaxBatchSize: 10, Concurrency: 2, MaxAttempts: 3, TimeoutSeconds: 5}
	alarms := &agentpb.QueueDef{Name: "_alarms", Mode: "push", ConsumerServiceId: "svc_x", Path: "/alarm", TimeoutSeconds: 5}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{qEnv(env, tok, addr, true, true, emails, alarms)}}))
	go s.RunQueues(ctx)
	c := qclient{t, port}
	def := queues.Def{Env: env, Name: "emails", MaxAttempts: 3}
	ex := envExec{s, s.envs[env].q}

	// Delivered as a batch with a valid signature; a 2xx with no body acknowledges it.
	if code, body := c.do("POST", "127.0.0.2", tok, "/v1/queues/emails/messages", `{"body":{"to":"a@b"}}`); code != 201 {
		t.Fatalf("send: %d %s", code, body)
	}
	waitFor(t, "the first delivery", func() bool { return cons.count() == 1 })
	got := cons.last()
	var batch struct {
		Queue    string
		Messages []struct {
			ID          string
			Body        json.RawMessage
			Attempts    int
			ContentType string `json:"contentType"`
			Timestamp   int64
		}
	}
	_ = json.Unmarshal(got.body, &batch)
	if !got.sigOK || got.source != "queue" || got.queue != "emails" || batch.Queue != "emails" || len(batch.Messages) != 1 ||
		string(batch.Messages[0].Body) != `{"to":"a@b"}` || batch.Messages[0].Attempts != 1 || batch.Messages[0].ContentType != "json" {
		t.Fatalf("delivery %+v %s", got, got.body)
	}
	waitFor(t, "the ack", func() bool {
		st, _, _ := queues.ReadStats(ctx, ex, def, now())
		return st != nil && st.InFlight == 0 && st.Delivered1h == 1
	})

	// Any non-2xx (here a 404) is retried with the backoff; after max_attempts: the DLQ.
	cons.status.Store(404)
	c.do("POST", "127.0.0.2", tok, "/v1/queues/emails/messages", `{"body":"x","content_type":"text"}`)
	for attempt := 1; attempt <= 3; attempt++ {
		waitFor(t, "attempt "+strconv.Itoa(attempt), func() bool { return cons.count() == 1+attempt })
		waitFor(t, "the failure settled", func() bool {
			st, _, _ := queues.ReadStats(ctx, ex, def, now())
			return st != nil && st.InFlight == 0
		})
		clock.Add(queues.Backoff(attempt).Milliseconds()) // the next attempt is due
	}
	waitFor(t, "the dead letter", func() bool {
		st, _, _ := queues.ReadStats(ctx, ex, def, now())
		return st != nil && st.Dead == 1
	})
	log, _ := queues.Deliveries(ctx, ex, def, 3)
	if len(log) != 3 || log[0].Result != "dead" || log[0].Status != 404 || log[1].Result != "failed" || log[0].NodeID != "nod_test" {
		t.Fatalf("log %+v", log)
	}

	// A 2xx can retry single messages; the others are acknowledged.
	cons.status.Store(200)
	// The answer and the count are set up before sending: the dispatcher may deliver both
	// messages before this goroutine runs again (it did on a busy CI runner). The consumer
	// retries the message whose body is 1, whichever batch it arrives in.
	cons.answerFn.Store(func(b []byte) string {
		var batch struct {
			Messages []struct {
				ID   string          `json:"id"`
				Body json.RawMessage `json:"body"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(b, &batch)
		for _, m := range batch.Messages {
			if string(m.Body) == "1" {
				return `{"retries":[{"id":"` + m.ID + `","delaySeconds":30}]}`
			}
		}
		return ""
	})
	before := cons.count()
	for i := range 2 {
		if code, body := c.do("POST", "127.0.0.2", tok, "/v1/queues/emails/messages", `{"body":`+strconv.Itoa(i)+`}`); code != 201 && code != 200 {
			t.Fatalf("send %d: %d %s", i, code, body)
		}
	}
	waitFor(t, "the pair", func() bool {
		st, _, _ := queues.ReadStats(ctx, ex, def, now())
		return cons.count() > before && st != nil && st.InFlight == 0 && st.Ready == 0
	})
	cons.answerFn.Store(func([]byte) string { return "" })
	st, _, _ := queues.ReadStats(ctx, ex, def, now())
	if st.Delayed != 1 {
		t.Fatalf("explicit retry not delayed: %+v", st)
	}
	clock.Add(30_000)
	waitFor(t, "the retried message", func() bool {
		st, _, _ := queues.ReadStats(ctx, ex, def, now())
		return st != nil && st.Delayed == 0 && st.InFlight == 0 && st.Ready == 0
	})

	// An unreachable consumer (nothing listening) uses up no attempt: the message waits.
	reachable.Store(false)
	s.invalidateBackends(env, "svc_x")
	_, body := c.do("POST", "127.0.0.2", tok, "/v1/queues/emails/messages", `{"body":"wait"}`)
	var r struct{ ID string }
	_ = json.Unmarshal([]byte(body), &r)
	waitFor(t, "the release", func() bool {
		in, err := queues.GetMessage(ctx, ex, def, r.ID)
		return err == nil && in.State == "delayed" && in.Attempts == 0
	})
	reachable.Store(true)
	s.invalidateBackends(env, "svc_x")
	clock.Add(releaseDelay.Milliseconds())
	waitFor(t, "delivery once reachable", func() bool {
		_, err := queues.GetMessage(ctx, ex, def, r.ID)
		return err == queues.ErrNotFound
	})

	// Alarms: due ones are POSTed to the alarm target with their key and data.
	due := now().Add(time.Second).UnixMilli()
	if code, body := c.do("PUT", "127.0.0.2", tok, "/v1/alarms/user-7", `{"scheduled_time":`+strconv.FormatInt(due, 10)+`,"data":{"n":7}}`); code != 200 {
		t.Fatalf("alarm: %d %s", code, body)
	}
	before = cons.count()
	clock.Add(1000)
	waitFor(t, "the alarm", func() bool { return cons.count() > before })
	got = cons.last()
	var info struct {
		Key           string
		ScheduledTime int64
		Data          json.RawMessage
		RetryCount    int
		IsRetry       bool
	}
	_ = json.Unmarshal(got.body, &info)
	if !got.sigOK || got.source != "alarm" || got.alarmKey != "user-7" || info.Key != "user-7" || info.ScheduledTime != due ||
		string(info.Data) != `{"n":7}` || info.RetryCount != 0 || info.IsRetry {
		t.Fatalf("alarm delivery %+v %s", got, got.body)
	}
}

func TestQueuesEntryValidation(t *testing.T) {
	ok := qEnv("enva", "t", "127.0.0.1:6379", true, true, &agentpb.QueueDef{Name: "jobs", Mode: "pull"})
	must(t, validate(ok))
	for name, mut := range map[string]func(*agentpb.EnvQueues){
		"prefix":   func(q *agentpb.EnvQueues) { q.Prefix = "e:other:" },
		"backend":  func(q *agentpb.EnvQueues) { q.Backend = "valkey:6379" },
		"key":      func(q *agentpb.EnvQueues) { q.MessageKey = []byte("short") },
		"secret":   func(q *agentpb.EnvQueues) { q.SigningSecret = "" },
		"name":     func(q *agentpb.EnvQueues) { q.Queues = []*agentpb.QueueDef{{Name: "Bad Name", Mode: "pull"}} },
		"mode":     func(q *agentpb.EnvQueues) { q.Queues = []*agentpb.QueueDef{{Name: "x", Mode: "sideways"}} },
		"consumer": func(q *agentpb.EnvQueues) { q.Queues = []*agentpb.QueueDef{{Name: "x", Mode: "push", Path: "/x"}} },
		"limits": func(q *agentpb.EnvQueues) {
			q.Queues = []*agentpb.QueueDef{{Name: "x", Mode: "pull", Concurrency: 1000}}
		},
	} {
		e := qEnv("enva", "t", "127.0.0.1:6379", true, true)
		mut(e.Queues)
		if validate(e) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSettle(t *testing.T) {
	ids := []string{"a", "b", "c"}
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	for _, tc := range []struct {
		body    string
		acks    string
		retries map[time.Duration]string
	}{
		{``, "a,b,c", nil},
		{`not json`, "a,b,c", nil},
		{`{"retries":[{"id":"b","delaySeconds":` + f(5) + `}]}`, "a,c", map[time.Duration]string{5 * time.Second: "b"}},
		{`{"acks":["a"],"retryAll":{}}`, "a", map[time.Duration]string{-1: "b,c"}},
		{`{"acks":["a"],"retryAll":{},"failed":true}`, "a", map[time.Duration]string{-1: "b,c"}},
		{`{"ackAll":true,"retries":[{"id":"c"}]}`, "a,b", map[time.Duration]string{-1: "c"}},
		{`{"retries":[{"id":"zzz"}]}`, "a,b,c", nil},
	} {
		acks, retries, failed := settle(false, ids, []byte(tc.body))
		if failed != strings.Contains(tc.body, "failed") {
			t.Errorf("%s: failed %v", tc.body, failed)
		}
		if strings.Join(acks, ",") != tc.acks || len(retries) != len(tc.retries) {
			t.Errorf("%s: acks %v retries %v", tc.body, acks, retries)
		}
		for d, want := range tc.retries {
			if strings.Join(retries[d], ",") != want {
				t.Errorf("%s: retries %v", tc.body, retries)
			}
		}
	}
	if acks, _, _ := settle(true, []string{"a"}, []byte(`{"retryAll":{}}`)); len(acks) != 1 {
		t.Error("an alarm's 2xx is an ack")
	}
}

func TestPreviewQueueCiphertextSharesScopeNotDeployment(t *testing.T) {
	entry := func(env, scope, project string) *qEntry {
		e := qEnv(env, "token", "127.0.0.1:6379", true, false)
		e.OrgId = "org"
		e.ProjectId = project
		e.Queues.ResourceEnvironmentId = scope
		e.Queues.Prefix = "e:" + scope + ":"
		if err := validateQueues(e); err != nil {
			t.Fatal(err)
		}
		return newQEntry(e)
	}
	a := entry("pr1", "env_resources_p", "p")
	b := entry("pr2", "env_resources_p", "p")
	aad := func(e *qEntry) queues.AAD {
		return queues.AAD{Org: e.org, Project: e.project, Env: e.resourceEnv, Queue: "jobs", ID: "message"}
	}
	sealed, err := queues.Seal(a.key, aad(a), queues.Payload{Body: []byte("shared")})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := queues.Open(b.key, aad(b), sealed); err != nil || string(got.Body) != "shared" {
		t.Fatal("preview scope cannot consume", err)
	}
	for _, other := range []*qEntry{entry("prod", "prod", "p"), entry("pr3", "env_resources_other", "other")} {
		if _, err := queues.Open(other.key, aad(other), sealed); err == nil {
			t.Fatal("cross-scope payload accepted")
		}
	}
}
