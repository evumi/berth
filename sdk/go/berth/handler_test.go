package berth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const handlerSecret = "bsk_handler_test"

func signedRequest(source, body, secret string, at time.Time) *http.Request {
	r := httptest.NewRequest("POST", "/berth", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Berth-Source", source)
	r.Header.Set(SignatureHeader, SignatureHeaderValue(secret, at, []byte(body)))
	return r
}

func serve(h Handlers, r *http.Request) (int, string) {
	if h.Secret == "" {
		h.Secret = handlerSecret
	}
	rec := httptest.NewRecorder()
	Handler(h).ServeHTTP(rec, r)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

const testBatch = `{"queue":"emails","messages":[
	{"id":"m1","timestamp":1761470000000,"body":{"to":"a"},"attempts":1,"contentType":"json"},
	{"id":"m2","timestamp":1761470000001,"body":"AAE=","attempts":2,"contentType":"bytes"},
	{"id":"m3","timestamp":1761470000002,"body":"hi","attempts":1,"contentType":"text"}]}`

func TestHandlerQueue(t *testing.T) {
	cases := []struct {
		name string
		fn   func(b *MessageBatch)
		want string
	}{
		{"implicit ack", func(b *MessageBatch) {}, `{"acks":[],"retries":[]}`},
		{"per message, first call wins", func(b *MessageBatch) {
			b.Messages[0].Ack()
			b.Messages[0].Retry(RetryOptions{})
			b.Messages[1].Retry(RetryOptions{DelaySeconds: 30})
			b.Messages[2].Retry(RetryOptions{})
		}, `{"acks":["m1"],"retries":[{"id":"m2","delaySeconds":30},{"id":"m3"}]}`},
		{"ackAll", func(b *MessageBatch) { b.AckAll() }, `{"acks":[],"retries":[],"ackAll":true}`},
		{"retryAll after ackAll wins", func(b *MessageBatch) {
			b.AckAll()
			b.RetryAll(RetryOptions{DelaySeconds: 60})
			b.Messages[0].Ack()
		}, `{"acks":["m1"],"retries":[],"retryAll":{"delaySeconds":60}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got *MessageBatch
			code, body := serve(Handlers{Queue: func(ctx context.Context, b *MessageBatch) error {
				got = b
				tc.fn(b)
				return nil
			}}, signedRequest("queue", testBatch, handlerSecret, time.Now()))
			if code != 200 {
				t.Fatalf("status %d %s", code, body)
			}
			var a, b any
			json.Unmarshal([]byte(body), &a)
			json.Unmarshal([]byte(tc.want), &b)
			ja, _ := json.Marshal(a)
			jb, _ := json.Marshal(b)
			if string(ja) != string(jb) {
				t.Fatalf("got %s want %s", ja, jb)
			}
			if got.Queue != "emails" || len(got.Messages) != 3 {
				t.Fatalf("batch %+v", got)
			}
			m1, m2, m3 := got.Messages[0], got.Messages[1], got.Messages[2]
			var v struct{ To string }
			if err := m1.Decode(&v); err != nil || v.To != "a" || !m1.Timestamp.Equal(time.UnixMilli(1761470000000)) || m1.Attempts != 1 {
				t.Fatalf("m1 %+v %v", m1, err)
			}
			if string(m2.Body) != "\x00\x01" || m2.ContentType != "bytes" || m2.Attempts != 2 || string(m3.Body) != "hi" {
				t.Fatalf("m2 %+v m3 %+v", m2, m3)
			}
		})
	}
}

func TestFailedBatchKeepsAcks(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(b *MessageBatch)
		code int
		body string
	}{
		{"acknowledged messages", func(b *MessageBatch) {
			b.Messages[0].Ack()
			b.Messages[1].Retry(RetryOptions{DelaySeconds: 30})
		}, 200, `{"acks":["m1"],"retries":[{"id":"m2","delaySeconds":30}],"retryAll":{},"failed":true}`},
		{"the whole batch", func(b *MessageBatch) { b.AckAll() }, 200, `{"acks":[],"retries":[],"ackAll":true,"failed":true}`},
		{"nothing acknowledged", func(b *MessageBatch) { b.Messages[0].Retry(RetryOptions{}) }, 500, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			defer log.SetOutput(log.Writer()) // SetDefault redirects it
			defer slog.SetDefault(slog.Default())
			slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
			code, body := serve(Handlers{Queue: func(_ context.Context, b *MessageBatch) error {
				tc.do(b)
				return errors.New("smtp down")
			}}, signedRequest("queue", testBatch, handlerSecret, time.Now()))
			if strings.Contains(logged.String(), "smtp down") == (tc.code == 500) {
				t.Fatalf("the error has to be logged when the answer does not carry it: %d, log %q", code, logged.String())
			}
			if code != tc.code || tc.body != "" && strings.TrimSpace(body) != tc.body {
				t.Fatalf("%d %s, want %d %s", code, body, tc.code, tc.body)
			}
		})
	}
}

func TestHandlerFailures(t *testing.T) {
	fail := Handlers{
		Queue:     func(context.Context, *MessageBatch) error { return errors.New("smtp down") },
		Alarm:     func(context.Context, *AlarmInfo) error { panic("boom") },
		Scheduled: func(context.Context, *ScheduledController) error { return errors.New("nope") },
	}
	for _, src := range []string{"queue", "alarm", "cron"} {
		body := testBatch
		if src != "queue" {
			body = `{}`
		}
		if code, msg := serve(fail, signedRequest(src, body, handlerSecret, time.Now())); code != 500 {
			t.Fatalf("%s: status %d %s", src, code, msg)
		}
	}
	for _, src := range []string{"queue", "alarm", "cron", "other"} {
		if code, _ := serve(Handlers{}, signedRequest(src, `{}`, handlerSecret, time.Now())); code != 404 {
			t.Fatalf("%s without a handler: status %d", src, code)
		}
	}
}

func TestHandlerAlarmAndCron(t *testing.T) {
	var info *AlarmInfo
	code, _ := serve(Handlers{Alarm: func(ctx context.Context, a *AlarmInfo) error { info = a; return nil }},
		signedRequest("alarm", `{"key":"user-42","scheduledTime":1761470000000,"data":{"kind":"trial"},"retryCount":1,"isRetry":true}`, handlerSecret, time.Now()))
	if code != 204 {
		t.Fatalf("status %d", code)
	}
	var d struct{ Kind string }
	if info.Key != "user-42" || !info.ScheduledTime.Equal(time.UnixMilli(1761470000000)) || info.RetryCount != 1 || !info.IsRetry || info.DecodeData(&d) != nil || d.Kind != "trial" {
		t.Fatalf("alarm %+v", info)
	}
	serve(Handlers{Alarm: func(ctx context.Context, a *AlarmInfo) error { info = a; return nil }},
		signedRequest("alarm", `{"key":"k","scheduledTime":1}`, handlerSecret, time.Now()))
	if string(info.Data) != "null" {
		t.Fatalf("no data: %q", info.Data)
	}

	var ctl *ScheduledController
	code, _ = serve(Handlers{Scheduled: func(ctx context.Context, c *ScheduledController) error { ctl = c; c.NoRetry(); return nil }},
		signedRequest("cron", `{"cron":"*/5 * * * *","scheduledTime":1761470000000,"name":"cleanup"}`, handlerSecret, time.Now()))
	if code != 204 || ctl.Cron != "*/5 * * * *" || ctl.Name != "cleanup" || !ctl.ScheduledTime.Equal(time.UnixMilli(1761470000000)) {
		t.Fatalf("cron %d %+v", code, ctl)
	}
}

func TestHandlerVerification(t *testing.T) {
	called := false
	h := Handlers{Queue: func(context.Context, *MessageBatch) error { called = true; return nil }}
	bad := []*http.Request{
		signedRequest("queue", testBatch, "bsk_other", time.Now()),
		signedRequest("queue", testBatch, handlerSecret, time.Now().Add(-6*time.Minute)),
	}
	unsigned := httptest.NewRequest("POST", "/", strings.NewReader(testBatch))
	unsigned.Header.Set("Berth-Source", "queue")
	tampered := signedRequest("queue", testBatch, handlerSecret, time.Now())
	tampered.Body = io.NopCloser(strings.NewReader(strings.Replace(testBatch, "emails", "other", 1)))
	bad = append(bad, unsigned, tampered)
	for i, r := range bad {
		if code, _ := serve(h, r); code != 401 {
			t.Fatalf("case %d: status %d", i, code)
		}
	}
	if called {
		t.Fatal("handler ran for a rejected request")
	}

	t.Setenv("BERTH_SIGNING_SECRET", "bsk_env")
	rec := httptest.NewRecorder()
	Handler(h).ServeHTTP(rec, signedRequest("queue", testBatch, "bsk_env", time.Now()))
	if rec.Code != 200 {
		t.Fatalf("env secret: status %d", rec.Code)
	}
	t.Setenv("BERTH_SIGNING_SECRET", "")
	rec = httptest.NewRecorder()
	Handler(h).ServeHTTP(rec, signedRequest("queue", testBatch, "bsk_env", time.Now()))
	if rec.Code != 401 {
		t.Fatalf("no secret: status %d", rec.Code)
	}
}
