package queues

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestLeasesAndBatchWait(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "pulled", MaxAttempts: 5}
	ctx := context.Background()
	now := time.UnixMilli(1761470000000)
	id, _ := publish(t, c, d, now, `1`, 0, "")
	first := claim(t, c, d, now, 10, 10*time.Second, 0)
	if len(first) != 1 || first[0].Lease() != id+".1" {
		t.Fatalf("lease %+v", first)
	}
	// The visibility timeout passes: the message is handed out again with a new lease, and the
	// old lease no longer settles it.
	second := claim(t, c, d, now.Add(10*time.Second), 10, 10*time.Second, 0)
	if len(second) != 1 || second[0].Lease() != id+".2" {
		t.Fatalf("second lease %+v", second)
	}
	if n, _ := Ack(ctx, c, d, now, Outcome{Result: "ack"}, first[0].Lease()); n != 0 {
		t.Fatal("an expired lease acknowledged the message")
	}
	if r, _, _ := Fail(ctx, c, d, now, Outcome{Result: "retry"}, 0, first[0].Lease()); r != 0 {
		t.Fatal("an expired lease retried the message")
	}
	if n, _ := Ack(ctx, c, d, now, Outcome{Result: "ack"}, second[0].Lease()); n != 1 {
		t.Fatal("the current lease did not acknowledge")
	}
	if _, _, ok := ParseLease("msg_x.1"); ok {
		t.Fatal("bad lease parsed")
	}
	if pid, a, ok := ParseLease(second[0].Lease()); !ok || pid != id || a != 2 {
		t.Fatal("lease round trip")
	}

	// A partial batch waits for max_batch_timeout; a full one goes at once.
	b := Def{Env: env, Name: "batched"}
	for i := 0; i < 3; i++ {
		publish(t, c, b, now, `1`, 0, "")
	}
	cl, err := Claim(ctx, c, b, now.Add(4*time.Second), 5, time.Minute, 0, 5*time.Second, "n")
	if err != nil || len(cl) != 0 {
		t.Fatalf("partial batch went early: %d %v", len(cl), err)
	}
	cl, _ = Claim(ctx, c, b, now.Add(5*time.Second), 5, time.Minute, 0, 5*time.Second, "n")
	if len(cl) != 3 {
		t.Fatalf("partial batch after the wait: %d", len(cl))
	}
	for i := 0; i < 5; i++ {
		publish(t, c, b, now, `1`, 0, "")
	}
	if cl, _ = Claim(ctx, c, b, now, 5, time.Minute, 0, 5*time.Second, "n"); len(cl) != 5 {
		t.Fatalf("full batch: %d", len(cl))
	}
}

func TestAlarmQueueBackoff(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := AlarmDef(env, 30*time.Second)
	ctx := context.Background()
	now := time.UnixMilli(1761470000000)
	id := NewID()
	sealed, _ := Seal(key, AAD{Env: env, Queue: d.Name, ID: id}, Payload{Body: []byte(`{"n":1}`), ContentType: ContentJSON})
	if _, err := SetAlarm(ctx, c, d, "user-42", New{ID: id, Sealed: sealed}, now, now, 0); err != nil {
		t.Fatal(err)
	}
	// 1 attempt + 6 retries, 2 s doubling.
	for attempt := 1; attempt <= AlarmAttempts; attempt++ {
		cl := claim(t, c, d, now, 1, time.Minute, 0)
		if len(cl) != 1 || cl[0].Attempt != attempt || cl[0].AlarmKey != "user-42" {
			t.Fatalf("attempt %d: %+v", attempt, cl)
		}
		_, dead, err := Fail(ctx, c, d, now, Outcome{Result: "failed", Status: 500}, -1, cl[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if attempt == AlarmAttempts {
			if dead != 1 {
				t.Fatal("not dead after the last retry")
			}
			break
		}
		wait := BackoffFrom(AlarmBackoffBase, attempt)
		if want := AlarmBackoffBase << (attempt - 1); wait != want {
			t.Fatalf("alarm backoff %d: %v want %v", attempt, wait, want)
		}
		if cl := claim(t, c, d, now.Add(wait-time.Millisecond), 1, time.Minute, 0); len(cl) != 0 {
			t.Fatalf("alarm retry %d early", attempt)
		}
		now = now.Add(wait)
	}
	log, _ := Deliveries(ctx, admin, d, 1)
	if len(log) != 1 || log[0].Source != SourceAlarm || log[0].Result != "dead" {
		t.Fatalf("alarm log %+v", log)
	}
}

func TestParseInput(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	cases := []struct {
		in    MessageInput
		ct    string
		body  string
		field string
	}{
		{MessageInput{Body: json.RawMessage(`{"a": 1}`)}, ContentJSON, `{"a":1}`, ""},
		{MessageInput{Body: json.RawMessage(`"hi"`), ContentType: "text"}, ContentText, "hi", ""},
		{MessageInput{Body: json.RawMessage(`"AAH/"`), ContentType: "bytes"}, ContentBytes, "\x00\x01\xff", ""},
		{MessageInput{Body: json.RawMessage(`1`), ContentType: "v8"}, "", "", "content_type"},
		{MessageInput{Body: json.RawMessage(`1`), ContentType: "text"}, "", "", "body"},
		{MessageInput{Body: json.RawMessage(`{`)}, "", "", "body"},
		{MessageInput{}, "", "", "body"},
		{MessageInput{Body: json.RawMessage(`1`), DelaySeconds: f(-1)}, "", "", "delay_seconds"},
		{MessageInput{Body: json.RawMessage(`1`), DelaySeconds: f(604801)}, "", "", "delay_seconds"},
	}
	for i, c := range cases {
		m, err := ParseMessage(c.in, nil, "")
		if c.field != "" {
			if err == nil || err.Field != c.field {
				t.Fatalf("%d: want error on %s, got %v", i, c.field, err)
			}
			continue
		}
		if err != nil || m.Payload.ContentType != c.ct || string(m.Payload.Body) != c.body {
			t.Fatalf("%d: %+v %v", i, m, err)
		}
		if got := string(Body(m.Payload)); c.ct == ContentBytes && got != `"AAH/"` {
			t.Fatalf("bytes body shown as %s", got)
		}
	}
	m, _ := ParseMessage(MessageInput{Body: json.RawMessage(`1`)}, f(30), "")
	if m.Delay != 30*time.Second {
		t.Fatal("batch delay not applied")
	}
	now := time.UnixMilli(1761470000000)
	p, at, err := ParseAlarm(AlarmInput{ScheduledTime: json.RawMessage(`1761470060000`), Data: json.RawMessage(`{"x":1}`)}, now)
	if err != nil || !at.Equal(now.Add(time.Minute)) || string(p.Body) != `{"x":1}` {
		t.Fatalf("alarm %v %v %v", p, at, err)
	}
	if _, _, err := ParseAlarm(AlarmInput{ScheduledTime: json.RawMessage(`"2026-10-26T09:00:00Z"`)}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ParseAlarm(AlarmInput{ScheduledTime: json.RawMessage(`99999999999999`)}, now); err == nil {
		t.Fatal("alarm far in the future accepted")
	}
	if _, _, err := ParseAlarm(AlarmInput{}, now); err == nil {
		t.Fatal("alarm without a time accepted")
	}
	// Seal binds the payload to its place.
	k, _ := NewKey()
	s, _ := Seal(k, AAD{Org: "o", Env: "e", Queue: "q", ID: "m"}, Payload{Body: []byte("x"), ContentType: ContentText})
	if p, err := Open(k, AAD{Org: "o", Env: "e", Queue: "q", ID: "m"}, s); err != nil || p.ContentType != ContentText {
		t.Fatal("open")
	}
	if _, err := Open(k, AAD{Org: "o", Env: "e2", Queue: "q", ID: "m"}, s); err == nil {
		t.Fatal("opened under another environment")
	}
}
