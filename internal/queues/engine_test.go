package queues

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
)

// The engine tests run the scripts in a real Valkey: BERTH_TEST_VALKEY=host:port of a
// throwaway server whose default user has no password (e.g. docker run -p
// 127.0.0.1:28179:6379 valkey/valkey:9.0.6-alpine valkey-server --maxmemory 8mb
// --maxmemory-policy noeviction --appendonly yes --appendfsync always). Skipped without it.

type conn struct {
	addr, user, pw string
}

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

func testValkey(t *testing.T) conn {
	t.Helper()
	addr := os.Getenv("BERTH_TEST_VALKEY")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY not set")
	}
	return conn{addr: addr}
}

var envSeq int

// envUser creates an environment user like the panel does (the rules that matter here: keys
// and channels under the prefix, no admin or dangerous commands, no SCAN) and returns its
// connection and a fresh environment id.
func envUser(t *testing.T, admin conn) (conn, string) {
	t.Helper()
	envSeq++
	env := "envt" + time.Now().Format("150405.000000") + string(rune('a'+envSeq%26))
	env = strings.ReplaceAll(env, ".", "")
	p := Prefix(env)
	_, err := admin.Exec(context.Background(), valkey.Args("ACL", "SETUSER", "env-"+env, "reset", "on", ">pw-"+env, "~"+p+"*", "resetchannels", "&"+p+"*",
		"+@all", "-@admin", "-@dangerous", "-keys", "-scan", "-randomkey", "-dbsize", "-pubsub", "-function"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = admin.Exec(ctx, valkey.Args("ACL", "DELUSER", "env-"+env))
		_, _ = one(ctx, admin, eval(scriptDeleteQueue, nil, Prefix(env)))
	})
	return conn{addr: admin.addr, user: "env-" + env, pw: "pw-" + env}, env
}

var key = []byte("0123456789abcdef0123456789abcdef")

func publish(t *testing.T, c conn, d Def, now time.Time, body string, delay time.Duration, dedup string) (string, bool) {
	t.Helper()
	id := NewID()
	sealed, err := Seal(key, AAD{Env: d.Env, Queue: d.Name, ID: id}, Payload{Body: []byte(body), ContentType: ContentJSON})
	if err != nil {
		t.Fatal(err)
	}
	got, dup, err := Publish(context.Background(), c, d, New{ID: id, Sealed: sealed, Size: len(body), Delay: delay, DedupID: dedup}, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	return got, dup
}

func claim(t *testing.T, c conn, d Def, now time.Time, max int, vis time.Duration, conc int) []Claimed {
	t.Helper()
	cl, err := Claim(context.Background(), c, d, now, max, vis, conc, 0, "node1")
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

func TestPublishClaimAck(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "emails", MaxAttempts: 5}
	now := time.UnixMilli(1761470000000)
	id, _ := publish(t, c, d, now, `{"to":"a@b"}`, 0, "")
	cl := claim(t, c, d, now, 10, 30*time.Second, 10)
	if len(cl) != 1 || cl[0].ID != id || cl[0].Attempt != 1 || !cl[0].Published.Equal(now) {
		t.Fatalf("claimed %+v", cl)
	}
	p, err := Open(key, AAD{Env: env, Queue: "emails", ID: id}, cl[0].Sealed)
	if err != nil || string(p.Body) != `{"to":"a@b"}` {
		t.Fatalf("payload %q %v", p.Body, err)
	}
	if _, err := Open(key, AAD{Env: env, Queue: "other", ID: id}, cl[0].Sealed); !errors.Is(err, ErrOpen) {
		t.Fatalf("payload opened under another queue's AAD: %v", err)
	}
	if again := claim(t, c, d, now, 10, 30*time.Second, 10); len(again) != 0 {
		t.Fatalf("claimed twice: %+v", again)
	}
	n, err := Ack(context.Background(), c, d, now, Outcome{Result: "ok", Status: 200, Duration: 12 * time.Millisecond, Node: "node1"}, id, "msg_unknown")
	if err != nil || n != 1 {
		t.Fatalf("ack %d %v", n, err)
	}
	st, series, err := ReadStats(context.Background(), admin, d, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.Ready != 0 || st.InFlight != 0 || st.Delivered1h != 1 || len(series) != 60 || series[59].Published != 1 || series[59].Delivered != 1 {
		t.Fatalf("stats %+v last %+v", st, series[59])
	}
	log, err := Deliveries(context.Background(), admin, d, 10)
	if err != nil || len(log) != 1 || log[0].MessageID != id || log[0].Status != 200 || log[0].Result != "ok" || log[0].DurationMS != 12 {
		t.Fatalf("log %+v %v", log, err)
	}
	if _, err := GetMessage(context.Background(), admin, d, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("acked message still stored: %v", err)
	}
}

func TestBackoffScheduleAndDLQ(t *testing.T) {
	for i, want := range []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second} {
		if got := Backoff(i + 1); got != want {
			t.Fatalf("Backoff(%d) = %v, want %v", i+1, got, want)
		}
	}
	if Backoff(10) != 3600*time.Second || Backoff(30) != time.Hour {
		t.Fatalf("backoff not capped: %v %v", Backoff(10), Backoff(30))
	}
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "jobs", MaxAttempts: 5}
	now := time.UnixMilli(1761470000000)
	id, _ := publish(t, c, d, now, `1`, 0, "")
	ctx := context.Background()
	for attempt := 1; attempt <= 5; attempt++ {
		cl := claim(t, c, d, now, 1, 30*time.Second, 0)
		if len(cl) != 1 || cl[0].Attempt != attempt {
			t.Fatalf("attempt %d: claimed %+v", attempt, cl)
		}
		// Not due yet one millisecond before the backoff (the 4xx case: any failure retries).
		retried, dead, err := Fail(ctx, c, d, now, Outcome{Result: "failed", Status: 404, Error: "HTTP 404"}, -1, id)
		if err != nil {
			t.Fatal(err)
		}
		if attempt < 5 {
			if retried != 1 || dead != 0 {
				t.Fatalf("attempt %d: retried %d dead %d", attempt, retried, dead)
			}
			wait := Backoff(attempt)
			if cl := claim(t, c, d, now.Add(wait-time.Millisecond), 1, 30*time.Second, 0); len(cl) != 0 {
				t.Fatalf("attempt %d: due before the backoff %v", attempt, wait)
			}
			now = now.Add(wait)
		} else if retried != 0 || dead != 1 {
			t.Fatalf("last attempt: retried %d dead %d", retried, dead)
		}
	}
	dl, _, err := DeadLetters(ctx, admin, d, 0, 10)
	if err != nil || len(dl) != 1 || dl[0].ID != id || dl[0].Attempts != 5 || dl[0].Reason != "max_attempts" || dl[0].LastStatus != 404 || dl[0].State != "dead" {
		t.Fatalf("dlq %+v %v", dl, err)
	}
	log, _ := Deliveries(ctx, admin, d, 10)
	if len(log) != 5 || log[0].Result != "dead" || log[1].Result != "failed" {
		t.Fatalf("log %+v", log)
	}
	n, err := Replay(ctx, admin, d, now, false, id)
	if err != nil || n != 1 {
		t.Fatalf("replay %d %v", n, err)
	}
	cl := claim(t, c, d, now, 1, 30*time.Second, 0)
	if len(cl) != 1 || cl[0].Attempt != 1 {
		t.Fatalf("replayed message %+v", cl)
	}
	_, _, _ = Fail(ctx, c, Def{Env: env, Name: "jobs", MaxAttempts: 1}, now, Outcome{Result: "failed", Status: 500}, -1, id)
	if n, err := Purge(ctx, admin, d, true); err != nil || n != 1 {
		t.Fatalf("purge %d %v", n, err)
	}
	if _, err := GetMessage(ctx, admin, d, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("purged message still stored: %v", err)
	}
}

func TestDedupWindow(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "orders"}
	now := time.UnixMilli(1761470000000)
	a, dupA := publish(t, c, d, now, `1`, 0, "order-1")
	b, dupB := publish(t, c, d, now, `2`, 0, "order-1")
	if dupA || !dupB || a != b {
		t.Fatalf("dedup: %s %v / %s %v", a, dupA, b, dupB)
	}
	other, dup := publish(t, c, Def{Env: env, Name: "other"}, now, `2`, 0, "order-1")
	if dup || other == a {
		t.Fatal("dedup ids are per queue")
	}
	r, err := admin.Exec(context.Background(), valkey.Args("PTTL", d.Base()+"dd:order-1"))
	if err != nil || r[0].GetInt() < (DedupWindow-time.Minute).Milliseconds() || r[0].GetInt() > DedupWindow.Milliseconds() {
		t.Fatalf("dedup key ttl %v %v", r[0].GetInt(), err)
	}
	_, _ = admin.Exec(context.Background(), valkey.Args("DEL", d.Base()+"dd:order-1")) // the window ended
	if c2, dup := publish(t, c, d, now, `3`, 0, "order-1"); dup || c2 == a {
		t.Fatal("dedup outlived its key")
	}
}

func TestDelayAndAlarms(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "reminders"}
	ctx := context.Background()
	now := time.UnixMilli(1761470000000)
	id, _ := publish(t, c, d, now, `"later"`, 30*time.Second, "")
	if cl := claim(t, c, d, now.Add(29*time.Second), 10, time.Minute, 0); len(cl) != 0 {
		t.Fatalf("delayed message early: %+v", cl)
	}
	if cl := claim(t, c, d, now.Add(30*time.Second), 10, time.Minute, 0); len(cl) != 1 || cl[0].ID != id {
		t.Fatalf("delayed message not due: %+v", cl)
	}
	if n, _ := Ack(ctx, c, d, now, Outcome{Result: "ok", Status: 200}, id); n != 1 {
		t.Fatal("ack")
	}

	set := func(at time.Time, body string) (string, bool) {
		id := NewID()
		sealed, _ := Seal(key, AAD{Env: env, Queue: d.Name, ID: id}, Payload{Body: []byte(body), ContentType: ContentJSON})
		replaced, err := SetAlarm(ctx, c, d, "trial:42", New{ID: id, Sealed: sealed, Size: len(body)}, at, now, 0)
		if err != nil {
			t.Fatal(err)
		}
		return id, replaced
	}
	first, replaced := set(now.Add(time.Minute), `1`)
	if replaced {
		t.Fatal("first alarm reported as replacing")
	}
	second, replaced := set(now.Add(2*time.Minute), `2`)
	if !replaced {
		t.Fatal("overwrite not reported")
	}
	al, err := GetAlarm(ctx, c, d, "trial:42")
	if err != nil || al.ID != second || !al.At.Equal(now.Add(2*time.Minute)) {
		t.Fatalf("alarm %+v %v", al, err)
	}
	if _, err := GetMessage(ctx, admin, d, first); !errors.Is(err, ErrNotFound) {
		t.Fatal("the replaced alarm's message is still stored")
	}
	list, _, err := Alarms(ctx, admin, d, 0, 10)
	if err != nil || len(list) != 1 || list[0].Key != "trial:42" || list[0].ID != second {
		t.Fatalf("alarms %+v %v", list, err)
	}
	if cl := claim(t, c, d, now.Add(61*time.Second), 10, time.Minute, 0); len(cl) != 0 {
		t.Fatalf("the replaced alarm fired: %+v", cl)
	}
	cl := claim(t, c, d, now.Add(2*time.Minute), 10, time.Minute, 0)
	if len(cl) != 1 || cl[0].ID != second || cl[0].AlarmKey != "trial:42" {
		t.Fatalf("alarm did not fire: %+v", cl)
	}
	if _, err := GetAlarm(ctx, c, d, "trial:42"); !errors.Is(err, ErrNotFound) {
		t.Fatal("a fired alarm is still pending")
	}
	if n, _ := Ack(ctx, c, d, now, Outcome{Result: "ok", Status: 200}, second); n != 1 {
		t.Fatal("ack")
	}
	// Cancel.
	set(now.Add(time.Hour), `3`)
	if err := CancelAlarm(ctx, c, d, "trial:42"); err != nil {
		t.Fatal(err)
	}
	if err := CancelAlarm(ctx, c, d, "trial:42"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second cancel: %v", err)
	}
	if cl := claim(t, c, d, now.Add(2*time.Hour), 10, time.Minute, 0); len(cl) != 0 {
		t.Fatalf("a cancelled alarm fired: %+v", cl)
	}
}

func TestVisibilityTimeoutAndRestart(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "work", MaxAttempts: 3}
	ctx := context.Background()
	now := time.UnixMilli(1761470000000)
	id, _ := publish(t, c, d, now, `1`, 0, "")
	if cl := claim(t, c, d, now, 1, 10*time.Second, 0); len(cl) != 1 {
		t.Fatal("no claim")
	}
	// A crashed consumer (or agent) never answers: the message comes back after the deadline.
	if cl := claim(t, c, d, now.Add(9*time.Second), 1, 10*time.Second, 0); len(cl) != 0 {
		t.Fatal("visible again before its deadline")
	}
	cl := claim(t, c, d, now.Add(10*time.Second), 1, 10*time.Second, 0)
	if len(cl) != 1 || cl[0].ID != id || cl[0].Attempt != 2 {
		t.Fatalf("not redelivered: %+v", cl)
	}
	log, _ := Deliveries(ctx, admin, d, 5)
	if len(log) == 0 || log[0].Result != "expired" {
		t.Fatalf("expiry not logged: %+v", log)
	}
	// The third expiry uses the last attempt: DLQ, by the tick alone.
	claim(t, c, d, now.Add(20*time.Second), 1, 10*time.Second, 0)
	if err := Tick(ctx, c, d, now.Add(31*time.Second), "node2"); err != nil {
		t.Fatal(err)
	}
	if in, err := GetMessage(ctx, admin, d, id); err != nil || in.State != "dead" || in.Reason != "expired" {
		t.Fatalf("after the last expiry: %+v %v", in, err)
	}
	// Release does not use up an attempt.
	id2, _ := publish(t, c, d, now, `2`, 0, "")
	cl = claim(t, c, d, now.Add(40*time.Second), 1, 10*time.Second, 0)
	if len(cl) != 1 || cl[0].ID != id2 {
		t.Fatalf("%+v", cl)
	}
	if err := Release(ctx, c, d, now.Add(40*time.Second), 5*time.Second, "no instance answered", id2); err != nil {
		t.Fatal(err)
	}
	cl = claim(t, c, d, now.Add(45*time.Second), 1, 10*time.Second, 0)
	if len(cl) != 1 || cl[0].Attempt != 1 {
		t.Fatalf("release counted as an attempt: %+v", cl)
	}
	if _, err := Ack(ctx, c, d, now.Add(45*time.Second), Outcome{Result: "ok"}, cl[0].Lease()); err != nil {
		t.Fatal(err)
	}
	// A late release leaves the message to whoever claimed it since.
	publish(t, c, d, now, `3`, 0, "")
	first := claim(t, c, d, now.Add(50*time.Second), 1, 10*time.Second, 0)
	second := claim(t, c, d, now.Add(60*time.Second), 1, 10*time.Second, 0)
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("claims: %+v %+v", first, second)
	}
	if err := Release(ctx, c, d, now.Add(61*time.Second), 0, "no instance answered", first[0].Lease()); err != nil {
		t.Fatal(err)
	}
	if cl := claim(t, c, d, now.Add(62*time.Second), 1, 10*time.Second, 0); len(cl) != 0 {
		t.Fatalf("a late release gave away a held message: %+v", cl)
	}
	if n, err := Ack(ctx, c, d, now.Add(63*time.Second), Outcome{Result: "ok"}, second[0].Lease()); err != nil || n != 1 {
		t.Fatalf("the holder could not settle: %d %v", n, err)
	}
}

func TestConcurrencyAndBudget(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "bulk"}
	now := time.UnixMilli(1761470000000)
	for range 5 {
		publish(t, c, d, now, `1`, 0, "")
	}
	if cl := claim(t, c, d, now, 10, time.Minute, 2); len(cl) != 2 {
		t.Fatalf("concurrency 2 claimed %d", len(cl))
	}
	if cl := claim(t, c, d, now, 10, time.Minute, 2); len(cl) != 0 {
		t.Fatalf("over the concurrency: %d", len(cl))
	}
	// Two big messages: the byte budget stops a claim after the first (and never at zero).
	big := `"` + strings.Repeat("x", 200<<10) + `"`
	d2 := Def{Env: env, Name: "big"}
	for range 12 {
		publish(t, c, d2, now, big, 0, "")
	}
	cl := claim(t, c, d2, now, 100, time.Minute, 0)
	if len(cl) == 0 || len(cl) > ClaimBudget/(200<<10) {
		t.Fatalf("budget: claimed %d", len(cl))
	}
}

func TestEnvironmentIsolation(t *testing.T) {
	admin := testValkey(t)
	a, envA := envUser(t, admin)
	_, envB := envUser(t, admin)
	now := time.Now()
	publish(t, a, Def{Env: envA, Name: "q"}, now, `1`, 0, "")
	// A's user cannot touch B's queue: the scripts' keys are outside its pattern.
	id := NewID()
	_, _, err := Publish(context.Background(), a, Def{Env: envB, Name: "q"}, New{ID: id, Sealed: []byte("x")}, now, 0)
	if err == nil || !strings.Contains(err.Error(), "NOPERM") && !strings.Contains(strings.ToLower(err.Error()), "no permissions") {
		t.Fatalf("publish into another environment: %v", err)
	}
	if _, err := Claim(context.Background(), a, Def{Env: envB, Name: "q"}, now, 1, time.Minute, 0, 0, "n"); err == nil {
		t.Fatal("claimed from another environment")
	}
	// Deleting a queue's data is the admin's (it scans).
	if err := DeleteData(context.Background(), a, Def{Env: envA, Name: "q"}); err == nil {
		t.Fatal("an environment user ran the delete scan")
	}
	if err := DeleteData(context.Background(), admin, Def{Env: envA, Name: "q"}); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := ReadStats(context.Background(), admin, Def{Env: envA, Name: "q"}, now); st.Ready != 0 {
		t.Fatalf("data left after delete: %+v", st)
	}
}

func TestQuotaAndFull(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "q"}
	now := time.Now()
	ctx := context.Background()
	for range 2 {
		if _, _, err := Publish(ctx, c, d, New{ID: NewID(), Sealed: []byte("x")}, now, 2); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := Publish(ctx, c, d, New{ID: NewID(), Sealed: []byte("x")}, now, 2); !errors.Is(err, ErrQuota) {
		t.Fatalf("over the daily limit: %v", err)
	}
	// Fill the server (8 MB maxmemory in the test container), then: publish is refused,
	// consumers still drain.
	big := strings.Repeat("y", 200<<10)
	var full error
	for i := 0; i < 200 && full == nil; i++ {
		_, _, full = Publish(ctx, c, d, New{ID: NewID(), Sealed: []byte(big), Size: len(big)}, now, 0)
	}
	if !errors.Is(full, ErrFull) {
		t.Skipf("the server did not fill (maxmemory too large?): %v", full)
	}
	cl, err := Claim(ctx, c, d, now, 3, time.Minute, 0, 0, "n")
	if err != nil || len(cl) == 0 {
		t.Fatalf("claim at OOM: %d %v", len(cl), err)
	}
	if n, err := Ack(ctx, c, d, now, Outcome{Result: "ok", Status: 200}, cl[0].ID); err != nil || n != 1 {
		t.Fatalf("ack at OOM: %d %v", n, err)
	}
	if err := DeleteData(ctx, admin, d); err != nil {
		t.Fatal(err)
	}
}

// A batch the quota rejects whole stored nothing and says so; one it cuts short is uncertain
// but still a quota answer, so a spilling send does not take it to another cell.
func TestBatchOverQuota(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "q"}
	now := time.Now()
	ctx := context.Background()
	batch := func() []New {
		return []New{{ID: NewID(), Sealed: []byte("x")}, {ID: NewID(), Sealed: []byte("x")}}
	}
	_, err := PublishBatch(ctx, c, d, batch(), now, 3)
	if err != nil {
		t.Fatal(err)
	}
	_, err = PublishBatch(ctx, c, d, batch(), now, 3)
	if !errors.Is(err, ErrQuota) || !errors.Is(err, ErrDurabilityUnknown) {
		t.Fatalf("partly over the limit: %v", err)
	}
	_, err = PublishBatch(ctx, c, d, batch(), now, 3)
	if !errors.Is(err, ErrQuota) || errors.Is(err, ErrDurabilityUnknown) {
		t.Fatalf("wholly over the limit: %v", err)
	}
}

// A dead letter whose message expired with the retention is neither counted nor kept.
func TestExpiredDeadLetters(t *testing.T) {
	admin := testValkey(t)
	c, env := envUser(t, admin)
	d := Def{Env: env, Name: "q", MaxAttempts: 1, Retention: time.Hour}
	ctx := context.Background()
	now := time.Now()
	die := func(at time.Time) {
		t.Helper()
		if _, _, err := Publish(ctx, c, d, New{ID: NewID(), Sealed: []byte("x")}, at, 0); err != nil {
			t.Fatal(err)
		}
		cl, err := Claim(ctx, c, d, at, 1, time.Minute, 0, 0, "n")
		if err != nil || len(cl) != 1 {
			t.Fatalf("claim: %v %v", cl, err)
		}
		if _, dead, err := Fail(ctx, c, d, at, Outcome{Result: "failed"}, -1, cl[0].Lease()); err != nil || dead != 1 {
			t.Fatalf("fail: %d %v", dead, err)
		}
	}
	dead := func(at time.Time) int64 {
		t.Helper()
		st, _, err := ReadStats(ctx, c, d, at)
		if err != nil {
			t.Fatal(err)
		}
		return st.Dead
	}
	// The stream is trimmed against the server's clock, so the older death is in the past.
	die(now.Add(-d.Retention - time.Second))
	if n := dead(now); n != 0 {
		t.Fatalf("%d dead letters counted after they expired", n)
	}
	die(now)
	r, err := one(ctx, c, [][]byte{[]byte("ZCARD"), []byte(d.Base() + "dlq")})
	if err != nil || r.GetInt() != 1 || dead(now) != 1 {
		t.Fatalf("dead letter set holds %d entries: %v", r.GetInt(), err)
	}
	// Tick alone trims expired DLQ entries without requiring another failure.
	if err := Tick(ctx, c, d, now.Add(d.Retention+time.Second), "n"); err != nil {
		t.Fatal(err)
	}
	r, err = one(ctx, c, [][]byte{[]byte("ZCARD"), []byte(d.Base() + "dlq")})
	if err != nil || r.GetInt() != 0 {
		t.Fatalf("tick left %d expired entries in dlq: %v", r.GetInt(), err)
	}
}
