package cfcompat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/queues"
)

// The handler tests that store and claim messages need a real Valkey: BERTH_TEST_VALKEY=host:port
// of a throwaway server whose default user has no password (see internal/queues/engine_test.go).
// Routing, auth and validation tests run without it.

type answer struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Messages []string        `json:"messages"`
	Result   json.RawMessage `json:"result"`
}

// fakeResolver hands out one queue for the token "good" and refuses everything else.
type fakeResolver struct {
	q     *Queue
	perms []Perm
	calls int
}

func (f *fakeResolver) Resolve(r *http.Request, accountID, queueID string, perm Perm) (*Queue, error) {
	f.calls++
	if r.Header.Get("Authorization") == "" {
		return nil, ErrNoToken
	}
	if r.Header.Get("Authorization") != "Bearer good" {
		return nil, ErrBadToken
	}
	ok := false
	for _, p := range f.perms {
		ok = ok || p == perm
	}
	if !ok {
		return nil, NoPerm(perm)
	}
	if err := CheckAccount(accountID, "prj_aaaaaaaaaaaaaaaaaaaa"); err != nil {
		return nil, err
	}
	if f.q == nil || queueID != f.q.Def.Name {
		return nil, ErrNoQueue
	}
	return f.q, nil
}

// noExec fails the test when the handler reaches the engine.
type noExec struct{ t *testing.T }

func (n noExec) Exec(context.Context, ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	n.t.Error("the engine was called")
	return nil, errors.New("no engine")
}

func call(t *testing.T, h http.Handler, method, path, auth, body string) (int, answer, http.Header) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var a answer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("%s %s: not JSON: %q", method, path, w.Body.String())
	}
	if w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("content type %q", w.Header().Get("Content-Type"))
	}
	if a.Messages == nil || a.Errors == nil {
		t.Fatalf("%s %s: errors and messages must be arrays: %s", method, path, w.Body.String())
	}
	return w.Code, a, w.Header()
}

const base = "/client/v4/accounts/acct/queues/jobs/messages"

func TestRoutingAuthAndValidation(t *testing.T) {
	pull := &Queue{Def: queues.Def{Env: "e1", Name: "jobs", Mode: queues.ModePull}, Exec: noExec{t}}
	f := &fakeResolver{q: pull, perms: []Perm{PermSend, PermConsume}}
	h := &Handler{Resolver: f}
	big := `{"body":"` + strings.Repeat("a", queues.MaxBody+1) + `","content_type":"text"}`
	many := `{"messages":[` + strings.TrimSuffix(strings.Repeat(`{"body":1},`, 101), ",") + `]}`
	cases := []struct {
		name, method, path, auth, body string
		status, code                   int
		msg                            string
	}{
		{"unknown path", "POST", "/client/v4/accounts/acct/queues", "Bearer good", "{}", 404, CodeNoRoute, "No route"},
		{"unknown op", "POST", base + "/nope", "Bearer good", "{}", 404, CodeNoRoute, ""},
		{"other prefix", "POST", "/client/v4/zones/z/queues/jobs/messages", "Bearer good", "{}", 404, CodeNoRoute, ""},
		{"get", "GET", base, "Bearer good", "", 405, CodeMethod, "POST"},
		{"peek", "POST", base + "/peek", "Bearer good", "{}", 501, CodeNoRoute, "not supported"},
		{"bad queue id", "POST", "/client/v4/accounts/acct/queues/a.b/messages", "Bearer good", "{}", 400, CodeQueueIDMalformed, ""},
		{"no token", "POST", base, "", `{"body":1}`, 401, CodeAuth, "Authentication error"},
		{"bad token", "POST", base, "Bearer nope", `{"body":1}`, 403, CodeAuth, "Authentication error"},
		{"other project", "POST", "/client/v4/accounts/prj_bbbbbbbbbbbbbbbbbbbb/queues/jobs/messages", "Bearer good", `{"body":1}`, 404, CodeNoRoute, "Could not route"},
		{"unknown queue", "POST", "/client/v4/accounts/acct/queues/other/messages", "Bearer good", `{"body":1}`, 404, CodeQueueNotFound, ""},
		{"v8", "POST", base, "Bearer good", `{"body":"x","content_type":"v8"}`, 400, CodeMetadataInvalid, "v8 serialization is only available between Workers"},
		{"v8 in batch", "POST", base + "/batch", "Bearer good", `{"messages":[{"body":1},{"body":"x","content_type":"v8"}]}`, 400, CodeMetadataInvalid, "messages[1].content_type v8"},
		{"bad content type", "POST", base, "Bearer good", `{"body":"x","content_type":"xml"}`, 400, CodeMetadataInvalid, "content_type"},
		{"no body", "POST", base, "Bearer good", `{}`, 400, CodeBodyInvalid, "body is required"},
		{"text not a string", "POST", base, "Bearer good", `{"body":1,"content_type":"text"}`, 400, CodeBodyInvalid, ""},
		{"bad base64", "POST", base, "Bearer good", `{"body":"***","content_type":"bytes"}`, 400, CodeBodyInvalid, "base64"},
		{"not json", "POST", base, "Bearer good", `{"body":`, 400, CodeBodyMalformed, "not valid JSON"},
		{"wrong schema", "POST", base, "Bearer good", `{"body":1,"delay_seconds":"soon"}`, 400, CodeBodyInvalid, "delay_seconds must be a number"},
		{"delay too long", "POST", base, "Bearer good", `{"body":1,"delay_seconds":604801}`, 400, CodeMetadataInvalid, "delay_seconds"},
		{"negative delay", "POST", base, "Bearer good", `{"body":1,"delay_seconds":-1}`, 400, CodeMetadataInvalid, ""},
		{"too large", "POST", base, "Bearer good", big, 413, CodeMessageSize, "256 KiB"},
		{"request too large", "POST", base, "Bearer good", `{"body":"` + strings.Repeat("a", 2<<20) + `"}`, 413, CodeBatchSize, ""},
		{"empty batch", "POST", base + "/batch", "Bearer good", `{"messages":[]}`, 400, CodeBatchCount, "1 to 100"},
		{"batch of 101", "POST", base + "/batch", "Bearer good", many, 400, CodeBatchCount, ""},
		{"batch delay", "POST", base + "/batch", "Bearer good", `{"messages":[{"body":1}],"delay_seconds":1e9}`, 400, CodeMetadataInvalid, "batch delay"},
		{"batch_size 0", "POST", base + "/pull", "Bearer good", `{"batch_size":0}`, 400, CodeBodyInvalid, "batch_size"},
		{"batch_size 101", "POST", base + "/pull", "Bearer good", `{"batch_size":101}`, 400, CodeBodyInvalid, "batch_size"},
		{"visibility too long", "POST", base + "/pull", "Bearer good", `{"visibility_timeout_ms":43200001}`, 400, CodeBodyInvalid, "visibility_timeout_ms"},
		{"visibility too short", "POST", base + "/pull", "Bearer good", `{"visibility_timeout_ms":10}`, 400, CodeBodyInvalid, ""},
		{"too many acks", "POST", base + "/ack", "Bearer good", `{"acks":[` + strings.TrimSuffix(strings.Repeat(`{"lease_id":"x"},`, 101), ",") + `]}`, 400, CodeBatchCount, ""},
		{"retry delay", "POST", base + "/ack", "Bearer good", `{"retries":[{"lease_id":"msg_aaaaaaaaaaaaaaaaaaaaaaaaaa.1","delay_seconds":-5}]}`, 400, CodeMetadataInvalid, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, a, _ := call(t, h, c.method, c.path, c.auth, c.body)
			if status != c.status || a.Success || len(a.Errors) != 1 || a.Errors[0].Code != c.code || string(a.Result) != "null" {
				t.Fatalf("got %d %+v, want %d code %d", status, a, c.status, c.code)
			}
			if !strings.Contains(a.Errors[0].Message, c.msg) {
				t.Fatalf("message %q, want %q in it", a.Errors[0].Message, c.msg)
			}
		})
	}

	// Permissions: a send-only token cannot pull or ack; a consume-only token cannot push.
	f.perms = []Perm{PermSend}
	for _, op := range []string{"/pull", "/ack"} {
		if status, a, _ := call(t, h, "POST", base+op, "Bearer good", `{}`); status != 403 || a.Errors[0].Code != CodeUnauthorized ||
			!strings.Contains(a.Errors[0].Message, "queues:consume") {
			t.Fatalf("%s with send only: %d %+v", op, status, a)
		}
	}
	f.perms = []Perm{PermConsume}
	for _, op := range []string{"", "/batch"} {
		if status, a, _ := call(t, h, "POST", base+op, "Bearer good", `{"body":1}`); status != 403 || a.Errors[0].Code != CodeUnauthorized {
			t.Fatalf("%s with consume only: %d %+v", op, status, a)
		}
	}

	// Pulling a push queue is refused with a hint (Cloudflare: a queue with a Worker consumer).
	f.perms = []Perm{PermSend, PermConsume}
	f.q = &Queue{Def: queues.Def{Env: "e1", Name: "jobs", Mode: queues.ModePush}, Exec: noExec{t}}
	if status, a, _ := call(t, h, "POST", base+"/pull", "Bearer good", `{}`); status != 409 || !strings.Contains(a.Errors[0].Message, "switch it to pull") {
		t.Fatalf("pull a push queue: %d %+v", status, a)
	}

	// Rate limits carry Retry-After.
	h2 := &Handler{Resolver: resolverFunc(func() error { return ErrRateLimited })}
	if status, a, hdr := call(t, h2, "POST", base, "Bearer good", `{"body":1}`); status != 429 || a.Errors[0].Code != CodeOverloaded || hdr.Get("Retry-After") != "1" {
		t.Fatalf("rate limited: %d %+v %v", status, a, hdr)
	}
	// Any other resolver error is a generic 500 (no internals in the answer).
	h3 := &Handler{Resolver: resolverFunc(func() error { return errors.New("database is locked: secret detail") })}
	if status, a, _ := call(t, h3, "POST", base, "Bearer good", `{"body":1}`); status != 500 || a.Errors[0].Code != CodeInternal || strings.Contains(a.Errors[0].Message, "secret") {
		t.Fatalf("internal: %d %+v", status, a)
	}
}

type resolverFunc func() error

func (f resolverFunc) Resolve(*http.Request, string, string, Perm) (*Queue, error) { return nil, f() }

func TestCheckAccount(t *testing.T) {
	const mine = "prj_aaaaaaaaaaaaaaaaaaaa"
	for acct, ok := range map[string]bool{
		mine:                               true,
		"023e105f4ecef8ad9ca31a8372d0c353": true, // a Cloudflare account id: accepted
		"anything":                         true,
		"prj_bbbbbbbbbbbbbbbbbbbb":         false, // another Berth project
	} {
		if err := CheckAccount(acct, mine); (err == nil) != ok {
			t.Errorf("%s: %v", acct, err)
		}
	}
}

func TestPullBody(t *testing.T) {
	cases := []struct {
		p    queues.Payload
		want string
	}{
		{queues.Payload{Body: []byte("hello"), ContentType: queues.ContentText}, "hello"},
		{queues.Payload{Body: []byte(`{"a":1}`), ContentType: queues.ContentJSON}, base64.StdEncoding.EncodeToString([]byte(`{"a":1}`))},
		{queues.Payload{Body: []byte{0, 1, 255}, ContentType: queues.ContentBytes}, "AAH/"},
	}
	for _, c := range cases {
		if got := PullBody(c.p); got != c.want {
			t.Errorf("%s: %q, want %q", c.p.ContentType, got, c.want)
		}
	}
}

type fakeBacklogExec struct {
	ready    int64
	inflight int64
	delayed  int64
}

func (f fakeBacklogExec) Exec(_ context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	out := make([]*agentpb.ValkeyReply, len(cmds))
	for i, cmd := range cmds {
		op := strings.ToUpper(string(cmd[0]))
		key := ""
		if len(cmd) > 1 {
			key = string(cmd[1])
		}
		switch op {
		case "XLEN":
			out[i] = &agentpb.ValkeyReply{IsInt: true, Int: f.ready}
		case "ZRANGEBYSCORE":
			// No due delayed or expired inflight messages -> Claim returns 0 messages.
			out[i] = &agentpb.ValkeyReply{IsArray: true}
		case "ZCARD":
			switch {
			case strings.HasSuffix(key, ":inflight"):
				out[i] = &agentpb.ValkeyReply{IsInt: true, Int: f.inflight}
			case strings.HasSuffix(key, ":delayed"):
				out[i] = &agentpb.ValkeyReply{IsInt: true, Int: f.delayed}
			default:
				out[i] = &agentpb.ValkeyReply{IsInt: true, Int: 0}
			}
		default:
			return nil, errors.New("unexpected command: " + op)
		}
	}
	return out, nil
}

func TestPullEmptyClaimReportsDelayedAndInflightBacklog(t *testing.T) {
	q := &Queue{
		Def:  queues.Def{Env: "e1", Name: "jobs", Mode: queues.ModePull},
		Exec: fakeBacklogExec{ready: 0, inflight: 2, delayed: 3},
	}
	h := &Handler{Resolver: &fakeResolver{q: q, perms: []Perm{PermSend, PermConsume}}}
	status, a, _ := call(t, h, "POST", base+"/pull", "Bearer good", `{}`)
	p := okResult[pullResult](t, status, a)
	if len(p.Messages) != 0 {
		t.Fatalf("messages = %d, want 0", len(p.Messages))
	}
	if p.Backlog == nil || *p.Backlog != 5 {
		t.Fatalf("message_backlog_count = %v, want 5 (2 inflight + 3 delayed)", p.Backlog)
	}
}

// ---- against a real Valkey ----

type conn struct{ addr, user, pw string }

func (c conn) Exec(ctx context.Context, cmds ...[][]byte) ([]*agentpb.ValkeyReply, error) {
	v, err := valkey.Dial(ctx, c.addr)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	if c.user != "" {
		if err := v.Auth(c.user, c.pw); err != nil {
			return nil, err
		}
	}
	return v.Pipeline(cmds)
}

var envSeq int

// envQueue is a queue of a fresh environment whose ACL user is confined to its prefix, like
// the agent's connection.
func envQueue(t *testing.T, mode string) *Queue {
	t.Helper()
	addr := os.Getenv("BERTH_TEST_VALKEY")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY not set")
	}
	envSeq++
	env := "cfc" + strconv.FormatInt(time.Now().UnixNano()%1e12, 36) + strconv.Itoa(envSeq)
	p := queues.Prefix(env)
	admin := conn{addr: addr}
	user, pw := "env-"+env, "pw-"+env
	if _, err := admin.Exec(context.Background(), valkey.Args("ACL", "SETUSER", user, "reset", "on", ">"+pw, "~"+p+"*", "resetchannels", "&"+p+"*",
		"+@all", "-@admin", "-@dangerous", "-keys", "-scan", "-randomkey", "-dbsize", "-pubsub", "-function")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = admin.Exec(ctx, valkey.Args("ACL", "DELUSER", user))
		_, _ = admin.Exec(ctx, valkey.Args("EVAL", `local c = "0" repeat local r = redis.call("SCAN", c, "MATCH", ARGV[1], "COUNT", 1000) c = r[1] for _, k in ipairs(r[2]) do redis.call("UNLINK", k) end until c == "0" return 0`, "0", p+"*"))
	})
	key := []byte("0123456789abcdef0123456789abcdef")
	d := queues.Def{Env: env, Name: "jobs", Mode: mode, MaxAttempts: 3}
	return &Queue{Def: d, Exec: conn{addr: addr, user: user, pw: pw}, Key: key, PerDay: 1000, Node: "test",
		AAD: func(id string) queues.AAD { return queues.AAD{Org: "o", Project: "p", Env: env, Queue: "jobs", ID: id} }}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type pullResult struct {
	Backlog  *int64 `json:"message_backlog_count"`
	Messages []struct {
		ID          string            `json:"id"`
		LeaseID     string            `json:"lease_id"`
		Body        string            `json:"body"`
		Attempts    int               `json:"attempts"`
		TimestampMS int64             `json:"timestamp_ms"`
		Metadata    map[string]string `json:"metadata"`
	} `json:"messages"`
}

type ackResult struct {
	AckCount   int               `json:"ackCount"`
	RetryCount int               `json:"retryCount"`
	Warnings   map[string]string `json:"warnings"`
}

func okResult[T any](t *testing.T, status int, a answer) T {
	t.Helper()
	if status != 200 || !a.Success || len(a.Errors) != 0 {
		t.Fatalf("not ok: %d %+v", status, a)
	}
	var v T
	if err := json.Unmarshal(a.Result, &v); err != nil {
		t.Fatalf("result %s: %v", a.Result, err)
	}
	return v
}

func TestPushPullAck(t *testing.T) {
	q := envQueue(t, queues.ModePull)
	clk := &clock{t: time.UnixMilli(1_761_000_000_000).UTC()}
	sent := 0
	q.Sent = func() { sent++ }
	h := &Handler{Resolver: &fakeResolver{q: q, perms: []Perm{PermSend, PermConsume}}, Now: clk.now}
	do := func(op, body string) (int, answer) {
		t.Helper()
		status, a, _ := call(t, h, "POST", base+op, "Bearer good", body)
		return status, a
	}

	// The Cloudflare docs' examples, as they are.
	status, a := do("", `{ "body": { "greeting": "hello" } }`)
	if status != 200 || !a.Success || string(a.Result) != "{}" {
		t.Fatalf("push: %d %+v", status, a)
	}
	status, a = do("", `{"body":"plain words","content_type":"text"}`)
	okResult[map[string]any](t, status, a)
	status, a = do("/batch", `{"messages":[{"body":"AAH/","content_type":"bytes"},{"body":[1,2]},{"body":"later","content_type":"text","delay_seconds":60}],"delay_seconds":0}`)
	okResult[map[string]any](t, status, a)
	if sent != 3 {
		t.Fatalf("sent hook ran %d times", sent)
	}

	status, a = do("/pull", `{ "visibility_timeout_ms": 10000, "batch_size": 2 }`)
	p := okResult[pullResult](t, status, a)
	if len(p.Messages) != 2 || p.Backlog == nil || *p.Backlog != 5 {
		t.Fatalf("pull 2: %+v", p)
	}
	m0, m1 := p.Messages[0], p.Messages[1]
	if b, _ := base64.StdEncoding.DecodeString(m0.Body); string(b) != `{"greeting":"hello"}` || m0.Metadata["CF-Content-Type"] != "json" {
		t.Fatalf("json body is base64 of the JSON text: %+v", m0)
	}
	if m1.Body != "plain words" || m1.Metadata["CF-Content-Type"] != "text" || m1.Attempts != 1 || m1.TimestampMS != clk.now().UnixMilli() {
		t.Fatalf("text body is plain: %+v", m1)
	}
	if !strings.HasPrefix(m0.LeaseID, m0.ID+".") || m0.Metadata["CF-sourceMessageSource"] != "api" {
		t.Fatalf("lease %+v", m0)
	}

	// Defaults: 5 messages at most; the delayed one is not due.
	status, a = do("/pull", `{}`)
	p2 := okResult[pullResult](t, status, a)
	if len(p2.Messages) != 2 {
		t.Fatalf("pull rest: %+v", p2)
	}
	if b, _ := base64.StdEncoding.DecodeString(p2.Messages[0].Body); string(b) != "\x00\x01\xff" || p2.Messages[0].Metadata["CF-Content-Type"] != "bytes" {
		t.Fatalf("bytes: %+v", p2.Messages[0])
	}
	if b, _ := base64.StdEncoding.DecodeString(p2.Messages[1].Body); string(b) != "[1,2]" {
		t.Fatalf("json array: %+v", p2.Messages[1])
	}

	// Ack the first, retry the second at once and the third in 600 s (the docs' payload shape),
	// and one unknown lease; acks and retries may also be bare strings.
	unknown := queues.Lease(queues.NewID(), 1)
	status, a = do("/ack", `{"acks":[{"lease_id":"`+m0.LeaseID+`"},"`+unknown+`","garbage"],"retries":[{"lease_id":"`+m1.LeaseID+`","delay_seconds":0},{"lease_id":"`+p2.Messages[0].LeaseID+`","delay_seconds":600}]}`)
	ar := okResult[ackResult](t, status, a)
	if ar.AckCount != 1 || ar.RetryCount != 2 || len(ar.Warnings) != 2 || ar.Warnings[unknown] == "" || ar.Warnings["garbage"] == "" {
		t.Fatalf("ack: %+v", ar)
	}
	// Acking again is a no-op with a warning.
	status, a = do("/ack", `{"acks":[{"lease_id":"`+m0.LeaseID+`"}]}`)
	if ar := okResult[ackResult](t, status, a); ar.AckCount != 0 || ar.Warnings[m0.LeaseID] == "" {
		t.Fatalf("ack twice: %+v", ar)
	}

	// The retried text message is back with attempt 2 and a new lease; the bytes one waits 600 s.
	status, a = do("/pull", `{"batch_size":10,"visibility_timeout_ms":1000}`)
	p3 := okResult[pullResult](t, status, a)
	if len(p3.Messages) != 1 || p3.Messages[0].ID != m1.ID || p3.Messages[0].Attempts != 2 || p3.Messages[0].LeaseID == m1.LeaseID {
		t.Fatalf("after retry: %+v", p3)
	}
	// Past the visibility timeout the message is handed out again; the old lease no longer
	// acknowledges it (a no-op with a warning), the new one does.
	clk.add(2 * time.Second)
	status, a = do("/pull", `{"batch_size":10}`)
	p4 := okResult[pullResult](t, status, a)
	if len(p4.Messages) != 1 || p4.Messages[0].ID != m1.ID || p4.Messages[0].Attempts != 3 {
		t.Fatalf("after expiry: %+v", p4)
	}
	status, a = do("/ack", `{"acks":[{"lease_id":"`+p3.Messages[0].LeaseID+`"}]}`)
	if ar := okResult[ackResult](t, status, a); ar.AckCount != 0 || ar.Warnings[p3.Messages[0].LeaseID] == "" {
		t.Fatalf("stale lease: %+v", ar)
	}
	status, a = do("/ack", `{"acks":[{"lease_id":"`+p4.Messages[0].LeaseID+`"}]}`)
	if ar := okResult[ackResult](t, status, a); ar.AckCount != 1 || len(ar.Warnings) != 0 {
		t.Fatalf("current lease: %+v", ar)
	}

	// 61 s on, the delayed text message is due (and the JSON array, never acknowledged, is
	// visible again); 600 s on, the retried bytes one too.
	clk.add(61 * time.Second)
	status, a = do("/pull", `{"batch_size":10}`)
	p5 := okResult[pullResult](t, status, a)
	if len(p5.Messages) != 2 || p5.Messages[0].Body != "later" || p5.Messages[1].ID != p2.Messages[1].ID || p5.Messages[1].Attempts != 2 {
		t.Fatalf("delayed: %+v", p5)
	}
	clk.add(600 * time.Second)
	status, a = do("/pull", `{"batch_size":10}`)
	p6 := okResult[pullResult](t, status, a)
	if len(p6.Messages) < 1 {
		t.Fatalf("retry delay: %+v", p6)
	}
	found := false
	for _, m := range p6.Messages {
		found = found || m.ID == p2.Messages[0].ID && m.Attempts == 2
	}
	if !found {
		t.Fatalf("the retried bytes message: %+v", p6)
	}
}

func TestRetryOutOfAttemptsAndLimits(t *testing.T) {
	q := envQueue(t, queues.ModePull)
	q.Def.MaxAttempts = 1
	clk := &clock{t: time.UnixMilli(1_761_000_000_000).UTC()}
	h := &Handler{Resolver: &fakeResolver{q: q, perms: []Perm{PermSend, PermConsume}}, Now: clk.now}
	if status, a, _ := call(t, h, "POST", base, "Bearer good", `{"body":1}`); status != 200 || !a.Success {
		t.Fatalf("push: %d %+v", status, a)
	}
	status, a, _ := call(t, h, "POST", base+"/pull", "Bearer good", `{}`)
	p := okResult[pullResult](t, status, a)
	// The last attempt's retry dead-letters the message; it still counts as retried, like a
	// Cloudflare message that runs out of retries.
	status, a, _ = call(t, h, "POST", base+"/ack", "Bearer good", `{"retries":[{"lease_id":"`+p.Messages[0].LeaseID+`"}]}`)
	if ar := okResult[ackResult](t, status, a); ar.RetryCount != 1 {
		t.Fatalf("retry: %+v", ar)
	}
	st, _, err := queues.ReadStats(context.Background(), q.Exec, q.Def, clk.now())
	if err != nil || st.Dead != 1 || st.Ready != 0 {
		t.Fatalf("stats %+v %v", st, err)
	}
	status, a, _ = call(t, h, "POST", base+"/pull", "Bearer good", `{}`)
	if p := okResult[pullResult](t, status, a); len(p.Messages) != 0 || p.Backlog == nil || *p.Backlog != 0 {
		t.Fatalf("empty: %+v", p)
	}

	// The environment's daily limit answers 429 like Cloudflare's 10253.
	q.PerDay = 1
	if status, a, _ := call(t, h, "POST", base, "Bearer good", `{"body":2}`); status != 429 || a.Errors[0].Code != CodeLimitExceeded {
		t.Fatalf("daily limit: %d %+v", status, a)
	}

	// A batch of 100 messages of 30 KiB each (3 MB, above Cloudflare's 256 KB batch) is
	// accepted: Berth bounds the request at 4 MiB.
	q.PerDay = 0
	var b strings.Builder
	b.WriteString(`{"messages":[`)
	for i := range 100 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"body":"` + strings.Repeat("x", 30<<10) + `","content_type":"text"}`)
	}
	b.WriteString(`]}`)
	if status, a, _ := call(t, h, "POST", base+"/batch", "Bearer good", b.String()); status != 200 || !a.Success {
		t.Fatalf("big batch: %d %+v", status, a)
	}
}

// TestOfficialCloudflareSDK runs sdk/cf-compat-test (the official `cloudflare` npm package,
// pinned) against this handler on a real Valkey. It needs BERTH_TEST_VALKEY, node and
// `pnpm install` in sdk/cf-compat-test; it is skipped otherwise.
func TestOfficialCloudflareSDK(t *testing.T) {
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "sdk", "cf-compat-test"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "cloudflare", "package.json")); err != nil {
		t.Skip("run pnpm install in sdk/cf-compat-test")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found")
	}
	q := envQueue(t, queues.ModePull)
	srv := httptest.NewServer(&Handler{Resolver: &fakeResolver{q: q, perms: []Perm{PermSend, PermConsume}}})
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--test", "sdk.test.mjs")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CF_BASE_URL="+srv.URL+"/client/v4", "CF_TOKEN=good",
		"CF_ACCOUNT=prj_aaaaaaaaaaaaaaaaaaaa", "CF_QUEUE="+q.Def.Name)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatalf("the official SDK test failed: %v", err)
	}
}
