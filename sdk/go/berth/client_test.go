package berth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "bcfg_test"

// fakeServer records requests and answers from a route table.
type fakeServer struct {
	t       *testing.T
	mu      sync.Mutex
	reqs    []seenReq
	answers map[string]answer // "METHOD escaped-path" → answer
}

type seenReq struct {
	Method, Path, Auth, ContentType string
	Body                            any
}

type answer struct {
	status int
	body   string
}

func startFake(t *testing.T) (*fakeServer, string) {
	f := &fakeServer{t: t, answers: map[string]answer{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func newFake(t *testing.T) (*fakeServer, *Client) {
	f, u := startFake(t)
	c, err := New(Options{URL: u + "/v1/", Token: testToken})
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fakeServer) on(method, path string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[method+" "+path] = answer{status, body}
}

func (f *fakeServer) last() seenReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		f.t.Fatal("no request")
	}
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeServer) handle(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	s := seenReq{Method: r.Method, Path: r.URL.EscapedPath(), Auth: r.Header.Get("Authorization"), ContentType: r.Header.Get("Content-Type")}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &s.Body); err != nil {
			f.t.Errorf("request body is not JSON: %q", data)
		}
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, s)
	a, ok := f.answers[r.Method+" "+s.Path]
	f.mu.Unlock()
	if !ok {
		a = answer{404, `{"error":{"code":"not_found","message":"no such route"}}`}
	}
	w.Header().Set("Content-Type", "application/json")
	if a.status == 429 {
		w.Header().Set("Retry-After", "7")
	}
	w.WriteHeader(a.status)
	io.WriteString(w, a.body)
}

func jsonEq(t *testing.T, got any, want string) {
	t.Helper()
	g, _ := json.Marshal(got)
	var a, b any
	json.Unmarshal(g, &a)
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	ga, _ := json.Marshal(a)
	wb, _ := json.Marshal(b)
	if string(ga) != string(wb) {
		t.Fatalf("got %s\nwant %s", ga, wb)
	}
}

func TestSend(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	f.on("POST", "/v1/queues/emails/messages", 201, `{"id":"msg_1","deduplicated":false}`)
	q := c.Queue("emails")

	res, err := q.Send(ctx, map[string]any{"to": "a@b.c"}, &SendOptions{DelaySeconds: 90, DedupID: "d1"})
	if err != nil || res != (SendResult{ID: "msg_1"}) {
		t.Fatalf("send %+v %v", res, err)
	}
	r := f.last()
	if r.Auth != "Bearer "+testToken || r.ContentType != "application/json" {
		t.Fatalf("auth %q, content type %q", r.Auth, r.ContentType)
	}
	jsonEq(t, r.Body, `{"body":{"to":"a@b.c"},"delay_seconds":90,"dedup_id":"d1"}`)

	cases := []struct {
		body any
		opts *SendOptions
		want string
	}{
		{json.RawMessage(`[1,2]`), nil, `{"body":[1,2]}`},
		{"hi", nil, `{"body":"hi"}`},
		{"hi", &SendOptions{ContentType: ContentText}, `{"body":"hi","content_type":"text"}`},
		{[]byte{0, 1, 0xff}, nil, `{"body":"AAH/","content_type":"bytes"}`},
		{[]byte("hi"), &SendOptions{ContentType: ContentBytes}, `{"body":"aGk=","content_type":"bytes"}`},
		{[]byte("hi"), &SendOptions{ContentType: ContentText}, `{"body":"hi","content_type":"text"}`},
	}
	for _, tc := range cases {
		if _, err := q.Send(ctx, tc.body, tc.opts); err != nil {
			t.Fatal(err)
		}
		jsonEq(t, f.last().Body, tc.want)
	}
	for _, bad := range []*SendOptions{{ContentType: "v8"}} {
		if _, err := q.Send(ctx, 1, bad); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("content type %q: %v", bad.ContentType, err)
		}
	}
	if _, err := q.Send(ctx, 1, &SendOptions{ContentType: ContentText}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("text with a number: %v", err)
	}
}

func TestSendBatch(t *testing.T) {
	f, c := newFake(t)
	f.on("POST", "/v1/queues/q/messages/batch", 201, `{"items":[{"id":"m1","deduplicated":false},{"id":"m0","deduplicated":true}]}`)
	res, err := c.Queue("q").SendBatch(context.Background(), []BatchMessage{
		{Body: map[string]int{"n": 1}, DelaySeconds: 5},
		{Body: []byte("x"), DedupID: "k"},
	}, &SendBatchOptions{DelaySeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.IDs, ",") != "m1,m0" || !res.Items[1].Deduplicated {
		t.Fatalf("result %+v", res)
	}
	jsonEq(t, f.last().Body, `{"messages":[{"body":{"n":1},"delay_seconds":5},{"body":"eA==","content_type":"bytes","dedup_id":"k"}],"delay_seconds":30}`)
}

func TestPullAck(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	f.on("POST", "/v1/queues/jobs/messages/pull", 200, `{"messages":[
		{"id":"m1","lease_id":"l1","body":{"a":1},"content_type":"json","attempts":2,"timestamp_ms":1761470000000},
		{"id":"m2","lease_id":"l2","body":"AAE=","content_type":"bytes","attempts":1,"timestamp_ms":1761470000001},
		{"id":"m3","lease_id":"l3","body":"hi","content_type":"text","attempts":1,"timestamp_ms":1761470000002}]}`)
	q := c.Queue("jobs")
	msgs, err := q.Pull(ctx, PullOptions{BatchSize: 5, VisibilityTimeoutMs: 60000})
	if err != nil {
		t.Fatal(err)
	}
	jsonEq(t, f.last().Body, `{"batch_size":5,"visibility_timeout_ms":60000}`)
	if len(msgs) != 3 {
		t.Fatalf("got %d messages", len(msgs))
	}
	var v struct{ A int }
	if err := msgs[0].Decode(&v); err != nil || v.A != 1 || msgs[0].LeaseID != "l1" || msgs[0].Attempts != 2 {
		t.Fatalf("m1 %+v %v", msgs[0], err)
	}
	if !msgs[0].Timestamp.Equal(time.UnixMilli(1761470000000)) {
		t.Fatalf("timestamp %v", msgs[0].Timestamp)
	}
	if string(msgs[1].Body) != "\x00\x01" || msgs[1].Decode(&v) == nil {
		t.Fatalf("m2 %+v", msgs[1])
	}
	if string(msgs[2].Body) != "hi" {
		t.Fatalf("m3 %+v", msgs[2])
	}
	if _, err := q.Pull(ctx, PullOptions{}); err != nil {
		t.Fatal(err)
	}
	jsonEq(t, f.last().Body, `{}`)

	f.on("POST", "/v1/queues/jobs/messages/ack", 200, `{"acked":2,"retried":1,"dead":0}`)
	res, err := q.Ack(ctx, AckRequest{Acks: []string{"l1", "l3"}, Retries: []Retry{{LeaseID: "l2", DelaySeconds: 30}}})
	if err != nil || res != (AckResult{Acked: 2, Retried: 1}) {
		t.Fatalf("ack %+v %v", res, err)
	}
	jsonEq(t, f.last().Body, `{"acks":[{"lease_id":"l1"},{"lease_id":"l3"}],"retries":[{"lease_id":"l2","delay_seconds":30}]}`)
	if _, err := q.Ack(ctx, AckRequest{Acks: []string{"l1"}}); err != nil {
		t.Fatal(err)
	}
	jsonEq(t, f.last().Body, `{"acks":[{"lease_id":"l1"}],"retries":[]}`)
}

func TestAlarms(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	at := time.UnixMilli(1761470000000)
	f.on("PUT", "/v1/alarms/user:42", 200, `{"key":"user:42","scheduled_time":1761470000000,"replaced":false}`)
	a := c.Alarm("user:42")
	if err := a.Set(ctx, at, map[string]string{"kind": "trial"}); err != nil {
		t.Fatal(err)
	}
	jsonEq(t, f.last().Body, `{"scheduled_time":1761470000000,"data":{"kind":"trial"}}`)
	if err := a.Set(ctx, at, nil); err != nil {
		t.Fatal(err)
	}
	jsonEq(t, f.last().Body, `{"scheduled_time":1761470000000}`)

	f.on("GET", "/v1/alarms/user:42", 200, `{"key":"user:42","scheduled_time":1761470000000,"data":{"kind":"trial"}}`)
	got, ok, err := a.Get(ctx)
	if err != nil || !ok || !got.Equal(at) {
		t.Fatalf("get %v %v %v", got, ok, err)
	}
	s, err := a.State(ctx)
	if err != nil || string(s.Data) != `{"kind":"trial"}` {
		t.Fatalf("state %+v %v", s, err)
	}
	f.on("GET", "/v1/alarms/rfc", 200, `{"key":"rfc","scheduled_time":"2026-11-01T00:00:00Z","data":null}`)
	if got, ok, err := c.Alarm("rfc").Get(ctx); err != nil || !ok || !got.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("rfc %v %v %v", got, ok, err)
	}
	if _, ok, err := c.Alarm("gone").Get(ctx); err != nil || ok {
		t.Fatalf("missing: %v %v", ok, err)
	}
	f.on("GET", "/v1/alarms/off", 404, `{"error":{"code":"capability_disabled","message":"alarms are off"}}`)
	if _, _, err := c.Alarm("off").Get(ctx); !errors.Is(err, ErrCapabilityDisabled) {
		t.Fatalf("capability_disabled hidden: %v", err)
	}

	f.on("DELETE", "/v1/alarms/user:42", 204, "")
	if err := a.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	c.Alarm("a/b").Delete(ctx)
	if p := f.last().Path; p != "/v1/alarms/a%2Fb" {
		t.Fatalf("path %q", p)
	}
}

func TestErrors(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	cases := []struct {
		status int
		body   string
		want   error
		code   string
	}{
		{401, `{"error":{"code":"unauthorized","message":"bad token"}}`, ErrUnauthorized, "unauthorized"},
		{404, `{"error":{"code":"capability_disabled","message":"queues are off"}}`, ErrCapabilityDisabled, "capability_disabled"},
		{409, `{"error":{"code":"conflict","message":"push queue"}}`, ErrConflict, "conflict"},
		{413, `{"error":{"code":"too_large","message":"body"}}`, ErrTooLarge, "too_large"},
		{429, `{"error":{"code":"quota_exceeded","message":"daily"}}`, ErrQuotaExceeded, "quota_exceeded"},
		{429, ``, ErrRateLimited, "rate_limited"},
		{503, `{"error":{"code":"unavailable","message":"valkey"}}`, ErrUnavailable, "unavailable"},
		{507, `{"error":{"code":"queue_full","message":"memory"}}`, ErrQueueFull, "queue_full"},
		{502, `<html>bad gateway</html>`, ErrUnavailable, "unavailable"},
	}
	for _, tc := range cases {
		f.on("POST", "/v1/queues/q/messages", tc.status, tc.body)
		_, err := c.Queue("q").Send(ctx, 1, nil)
		var e *Error
		if !errors.As(err, &e) || !errors.Is(err, tc.want) || e.Status != tc.status || e.Code != tc.code {
			t.Errorf("%d %s: got %#v", tc.status, tc.body, err)
			continue
		}
		if tc.status == 429 && e.RetryAfter != 7*time.Second {
			t.Errorf("retry after %v", e.RetryAfter)
		}
	}
	f.on("POST", "/v1/queues/q/messages", 201, `not json`)
	if _, err := c.Queue("q").Send(ctx, 1, nil); err == nil || !strings.Contains(err.Error(), "invalid_response") {
		t.Fatalf("bad JSON: %v", err)
	}
}

func TestNetworkAndTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	c, _ := New(Options{URL: srv.URL, Token: testToken, Timeout: 50 * time.Millisecond})
	_, err := c.Queue("q").Send(context.Background(), 1, nil)
	var e *Error
	if !errors.As(err, &e) || e.Code != "timeout" {
		t.Fatalf("want timeout, got %v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Fatal("token in error")
	}
	c, _ = New(Options{URL: "http://127.0.0.1:1", Token: testToken})
	if _, err := c.Queue("q").Send(context.Background(), 1, nil); !errors.As(err, &e) || e.Code != "network" {
		t.Fatalf("want network, got %v", err)
	}
}

func TestDefaultClient(t *testing.T) {
	reset := func() { defaultMu.Lock(); defaultClient = nil; defaultMu.Unlock() }
	reset()
	t.Cleanup(reset)
	t.Setenv("BERTH_CONFIG_URL", "")
	t.Setenv("BERTH_CONFIG_TOKEN", "")
	emails := Queue("emails") // fine before the environment is there
	if _, err := emails.Send(context.Background(), 1, nil); !errors.Is(err, ErrMissingEnv) {
		t.Fatalf("want missing env, got %v", err)
	}
	if err := Alarm("k").Delete(context.Background()); !errors.Is(err, ErrMissingEnv) {
		t.Fatalf("want missing env, got %v", err)
	}

	f, u := startFake(t)
	f.on("POST", "/v1/queues/emails/messages", 201, `{"id":"m","deduplicated":false}`)
	f.on("DELETE", "/v1/alarms/k", 204, "")
	t.Setenv("BERTH_CONFIG_URL", u)
	t.Setenv("BERTH_CONFIG_TOKEN", testToken)
	if res, err := emails.Send(context.Background(), 1, nil); err != nil || res.ID != "m" {
		t.Fatalf("send %+v %v", res, err)
	}
	if err := Alarm("k").Delete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.last().Auth != "Bearer "+testToken {
		t.Fatal("token from env not used")
	}
}

// A regional project: a send names a region, may allow spill, and the answer says where the
// message went; a pull names a region; the lease comes back opaque and goes to Ack untouched.
func TestRegionalQueue(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	q := c.Queue("emails")

	f.on("POST", "/v1/queues/emails/messages", 201, `{"id":"m1","deduplicated":false,"region":"sgp","spilled_from":"nrt"}`)
	res, err := q.Send(ctx, map[string]int{"n": 1}, &SendOptions{Region: "sgp", Spill: true, DedupID: "d"})
	if err != nil || res != (SendResult{ID: "m1", Region: "sgp", SpilledFrom: "nrt"}) {
		t.Fatalf("send %+v %v", res, err)
	}
	jsonEq(t, f.last().Body, `{"body":{"n":1},"dedup_id":"d","region":"sgp","spill":true}`)
	// Without the options the request is what it always was.
	if _, err := q.Send(ctx, 1, &SendOptions{DelaySeconds: 3}); err != nil {
		t.Fatal(err)
	}
	jsonEq(t, f.last().Body, `{"body":1,"delay_seconds":3}`)

	f.on("POST", "/v1/queues/emails/messages/batch", 201, `{"items":[{"id":"b1","deduplicated":false,"region":"sgp"}]}`)
	br, err := q.SendBatch(ctx, []BatchMessage{{Body: 1}}, &SendBatchOptions{Region: "sgp", Spill: true})
	if err != nil || len(br.Items) != 1 || br.Items[0].Region != "sgp" {
		t.Fatalf("batch %+v %v", br, err)
	}
	jsonEq(t, f.last().Body, `{"messages":[{"body":1}],"region":"sgp","spill":true}`)

	f.on("POST", "/v1/queues/jobs/messages/pull", 200, `{"messages":[{"id":"m","lease_id":"sgp@m.1","body":1,"content_type":"json","attempts":1,"timestamp_ms":5}]}`)
	f.on("POST", "/v1/queues/jobs/messages/ack", 200, `{"acked":1,"retried":0,"dead":0}`)
	msgs, err := c.Queue("jobs").Pull(ctx, PullOptions{Region: "sgp", BatchSize: 5})
	if err != nil || len(msgs) != 1 || msgs[0].LeaseID != "sgp@m.1" {
		t.Fatalf("pull %+v %v", msgs, err)
	}
	jsonEq(t, f.last().Body, `{"batch_size":5,"region":"sgp"}`)
	if _, err := c.Queue("jobs").Ack(ctx, AckRequest{Acks: []string{msgs[0].LeaseID}}); err != nil {
		t.Fatal(err)
	}
	jsonEq(t, f.last().Body, `{"acks":[{"lease_id":"sgp@m.1"}],"retries":[]}`)
}
