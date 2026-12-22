package alerts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

var operator = &core.User{ID: "usr_op", Name: "Op", Email: "op@example.com"}

func (w *world) ack(id string) *Incident {
	w.t.Helper()
	i, changed, err := w.m.AcknowledgeIncident(context.Background(), w.org, id, operator, time.Time{})
	must(w.t, err)
	if !changed || i.State != store.IncidentAcknowledged {
		w.t.Fatalf("acknowledge: changed %v, %+v", changed, i)
	}
	return i
}

func (w *world) listed(state string) []Incident {
	w.t.Helper()
	l, err := w.m.Incidents(context.Background(), w.org, state, 50, time.Time{}, "")
	must(w.t, err)
	return l
}

// states checks what each filter of the incident list returns.
func (w *world) states(firing, acked, resolved int) {
	w.t.Helper()
	f, a, r := len(w.listed("firing")), len(w.listed("acknowledged")), len(w.listed("resolved"))
	if f != firing || a != acked || r != resolved || len(w.listed("")) != f+a+r {
		w.t.Fatalf("firing %d acknowledged %d resolved %d of %d, want %d %d %d", f, a, r, len(w.listed("")), firing, acked, resolved)
	}
}

// flappingWorld has a node that is online and dropped n times, an hour apart, the last one an
// hour ago, and its open node_flapping incident.
func flappingWorld(t *testing.T, n int) (*world, Incident) {
	w := newWorld(t)
	w.clk.Add(48 * time.Hour)
	w.node(core.Node{ID: "nod_a", Name: "edge-a", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	w.setRule(KindNodeOffline, func(r *store.AlertRule) { r.Enabled = false })
	for i := range n {
		w.drop("nod_a", time.Duration(i+1)*time.Hour, 50*time.Second, false)
	}
	expect(t, w.eval(), "node.flapping/firing")
	l := w.listed("firing")
	if len(l) != 1 || l[0].Value != float64(n) || l[0].EvidenceAt == nil || !l[0].EvidenceAt.Equal(w.clk.since(time.Hour)) {
		t.Fatalf("incident %+v", l)
	}
	return w, l[0]
}

// The node moved and has been steady since, but its old drops stay in the 24 h window. Once
// acknowledged they never bring the incident back, across rounds and a panel restart, and it
// ends by itself when they leave the window.
func TestAckHoldsForTheSameDrops(t *testing.T) {
	w, inc := flappingWorld(t, 14)
	acked := w.ack(inc.ID)
	if a := acked.Acknowledgement; a == nil || a.UserID != "usr_op" || a.UserName != "Op" || !a.At.Equal(w.clk.Now()) || a.ReopenedAt != nil {
		t.Fatalf("acknowledgement %+v", a)
	}
	expect(t, w.sink.take()) // acknowledging is not a recovery: nobody is told anything
	w.states(0, 1, 0)
	for range 5 {
		w.clk.Add(30 * time.Second)
		expect(t, w.eval())
	}
	w.m = w.manager() // the panel restarts
	w.clk.Add(30 * time.Second)
	w.drop("nod_a", time.Second, 5*time.Second, true) // an orderly close is not a drop
	expect(t, w.eval())
	w.states(0, 1, 0)
	if l := w.listed(""); l[0].Value != 14 || l[0].Threshold != 3 || !l[0].StartedAt.Equal(inc.StartedAt) {
		t.Fatalf("record %+v", l[0])
	}
	if r := w.rule(KindNodeFlapping); !r.Enabled || r.Threshold != 3 {
		t.Fatalf("rule changed: %+v", r)
	}

	w.clk.Add(22 * time.Hour) // two drops are left: a real recovery
	expect(t, w.eval(), "node.flapping/resolved")
	w.states(0, 0, 1)
	l := w.listed("resolved")
	if a := l[0].Acknowledgement; l[0].ResolvedAt == nil || a == nil || a.UserName != "Op" || a.ReopenedAt != nil {
		t.Fatalf("resolved %+v", l[0])
	}
	// Later trouble is a new incident with nothing acknowledged.
	for i := range 3 {
		w.drop("nod_a", time.Duration(i+1)*time.Second, 0, false)
	}
	expect(t, w.eval(), "node.flapping/firing")
	w.states(1, 0, 1)
	if n := w.listed("firing")[0]; n.ID == inc.ID || n.Acknowledgement != nil {
		t.Fatalf("new incident %+v", n)
	}
}

func TestAckReopenedByANewDrop(t *testing.T) {
	w, inc := flappingWorld(t, 14)
	w.ack(inc.ID)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	w.drop("nod_a", 10*time.Second, 5*time.Second, false)
	got := w.eval()
	expect(t, got, "node.flapping/firing")
	if got[0].Count != 15 || got[0].IncidentID != inc.ID || got[0].Reopens != 1 {
		t.Fatalf("event %+v", got[0])
	}
	w.states(1, 0, 0)
	if a := w.listed("firing")[0].Acknowledgement; a == nil || a.UserName != "Op" || a.ReopenedAt == nil || !a.ReopenedAt.Equal(w.clk.Now()) {
		t.Fatalf("acknowledgement %+v", a)
	}
	w.clk.Add(30 * time.Second)
	expect(t, w.eval()) // told once
	w.m = w.manager()
	expect(t, w.eval()) // also across a restart

	// It can be acknowledged again, by someone else, and that covers the new drop too.
	other := &core.User{ID: "usr_2", Email: "second@example.com"}
	i, changed, err := w.m.AcknowledgeIncident(context.Background(), w.org, inc.ID, other, time.Time{})
	must(t, err)
	if a := i.Acknowledgement; !changed || a.UserID != "usr_2" || a.UserName != "second@example.com" || a.ReopenedAt != nil {
		t.Fatalf("second acknowledgement %+v", a)
	}
	w.clk.Add(30 * time.Second)
	expect(t, w.eval())
	w.states(0, 1, 0)

	// Every reopening is counted, and the recovery knows of all of them.
	w.drop("nod_a", time.Second, 0, false)
	if got = w.eval(); len(got) != 1 || got[0].Reopens != 2 {
		t.Fatalf("second reopening %+v", got)
	}
	w.clk.Add(30 * time.Hour)
	if got = w.eval(); len(got) != 1 || got[0].State != notify.StateResolved || got[0].Reopens != 2 {
		t.Fatalf("recovery %+v", got)
	}
}

// Old drops leave the window as a new one enters: the count is the same, the news is not.
func TestAckReopenedWhenTheCountStaysTheSame(t *testing.T) {
	w, inc := flappingWorld(t, 5)
	w.ack(inc.ID)
	w.clk.Add(19*time.Hour + 30*time.Minute) // the oldest of five (5 h) has left the window
	w.drop("nod_a", time.Second, 0, false)
	got := w.eval()
	expect(t, got, "node.flapping/firing")
	if got[0].Count != 5 {
		t.Fatalf("count %d, want the acknowledged 5", got[0].Count)
	}
	w.states(1, 0, 0)
}

// A new drop alone does not reopen: the rule has to hold as well.
func TestAckNewDropBelowTheThresholdResolves(t *testing.T) {
	w, inc := flappingWorld(t, 3)
	w.ack(inc.ID)
	w.clk.Add(22*time.Hour + 30*time.Minute) // one of three is left
	w.drop("nod_a", time.Second, 0, false)
	expect(t, w.eval(), "node.flapping/resolved")
	w.states(0, 0, 1)
	w.drop("nod_a", 0, 0, false)
	expect(t, w.eval(), "node.flapping/firing")
}

// A drop nobody had seen when the button was pressed is not acknowledged with the rest: one
// the evaluator had not counted yet, or one it counted after the page was loaded.
func TestAckDoesNotCoverUnseenDrops(t *testing.T) {
	t.Run("not evaluated yet", func(t *testing.T) {
		w, inc := flappingWorld(t, 4)
		w.clk.Add(10 * time.Second)
		w.drop("nod_a", 5*time.Second, 0, false)
		w.ack(inc.ID)
		w.clk.Add(20 * time.Second)
		expect(t, w.eval(), "node.flapping/firing")
		w.states(1, 0, 0)
	})
	t.Run("evaluated after the page was loaded", func(t *testing.T) {
		w, inc := flappingWorld(t, 4)
		w.clk.Add(10 * time.Second)
		w.drop("nod_a", 5*time.Second, 0, false)
		expect(t, w.eval()) // still firing, one more: no notice of its own
		_, _, err := w.m.AcknowledgeIncident(context.Background(), w.org, inc.ID, operator, *inc.EvidenceAt)
		must(t, err)
		w.clk.Add(20 * time.Second)
		expect(t, w.eval(), "node.flapping/firing")
	})
	t.Run("a made-up later time covers no more than what is stored", func(t *testing.T) {
		w, inc := flappingWorld(t, 4)
		_, _, err := w.m.AcknowledgeIncident(context.Background(), w.org, inc.ID, operator, w.clk.Now().Add(1000*time.Hour))
		must(t, err)
		w.clk.Add(30 * time.Second)
		w.drop("nod_a", time.Second, 0, false)
		expect(t, w.eval(), "node.flapping/firing")
	})
}

// An incident opened by a panel that did not store its evidence, acknowledged before the first
// round of this one: the old drops are covered, one that came since the start is not.
func TestAckOfAnIncidentWithoutStoredEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop bool
		want []string
	}{{"only old drops", false, nil}, {"a drop since the start", true, []string{"node.flapping/firing"}}} {
		t.Run(tc.name, func(t *testing.T) {
			w, inc := flappingWorld(t, 4)
			os := w.ms.Org(w.org)
			old, err := os.AlertIncident(context.Background(), inc.ID)
			must(t, err)
			old.EvidenceAt = time.Time{}
			must(t, os.PutAlertIncident(context.Background(), old))
			w.m = w.manager()
			w.clk.Add(10 * time.Second)
			if tc.drop {
				w.drop("nod_a", 5*time.Second, 0, false)
			}
			w.ack(inc.ID)
			w.clk.Add(20 * time.Second)
			expect(t, w.eval(), tc.want...)
		})
	}
}

func TestAckIsIdempotentAndRefusesEndedIncidents(t *testing.T) {
	ctx := context.Background()
	w, inc := flappingWorld(t, 3)
	first := w.ack(inc.ID)
	w.clk.Add(time.Minute)
	again, changed, err := w.m.AcknowledgeIncident(ctx, w.org, inc.ID, &core.User{ID: "usr_2", Name: "Late"}, time.Time{})
	must(t, err)
	if changed || again.Acknowledgement.UserID != "usr_op" || !again.Acknowledgement.At.Equal(first.Acknowledgement.At) {
		t.Fatalf("second request changed it: %+v", again.Acknowledgement)
	}
	if _, _, err := w.m.AcknowledgeIncident(ctx, w.other, inc.ID, operator, time.Time{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org: %v", err)
	}
	w.clk.Add(30 * time.Hour)
	expect(t, w.eval(), "node.flapping/resolved")
	// A repeat of a request that worked still works; it does not touch the ended incident.
	if i, changed, err := w.m.AcknowledgeIncident(ctx, w.org, inc.ID, operator, time.Time{}); err != nil || changed || i.State != store.IncidentResolved {
		t.Fatalf("repeat after the end: %+v %v %v", i, changed, err)
	}
	for i := range 3 {
		w.drop("nod_a", time.Duration(i)*time.Second, time.Second, false)
	}
	expect(t, w.eval(), "node.flapping/firing")
	id := w.listed("firing")[0].ID
	w.clk.Add(30 * time.Hour)
	expect(t, w.eval(), "node.flapping/resolved")
	if _, _, err := w.m.AcknowledgeIncident(ctx, w.org, id, operator, time.Time{}); !errors.Is(err, ErrIncidentEnded) {
		t.Fatalf("ended incident: %v", err)
	}
}

func TestAckLeavesOtherNodesAndRulesAlone(t *testing.T) {
	w, inc := flappingWorld(t, 4)
	w.node(core.Node{ID: "nod_b", Name: "edge-b", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	w.ack(inc.ID)
	for i := range 3 {
		w.drop("nod_b", time.Duration(i+1)*time.Minute, time.Second, false)
	}
	w.disk["nod_a"] = 95
	w.setRule(KindNodeDisk, func(r *store.AlertRule) { r.Enabled = true })
	expect(t, w.eval(), "node.disk_high/firing", "node.flapping/firing")
	w.states(2, 1, 0)
}

// A kind without stored events: the acknowledgement holds while the condition does, however
// its value moves, and the next incident starts afresh.
func TestAckOfACrashLoopHoldsUntilItResolves(t *testing.T) {
	w := newWorld(t)
	w.setRule(KindCrashLoop, func(r *store.AlertRule) { r.RepeatSeconds = 300 })
	w.die(3, w.inst.ID)
	expect(t, w.eval(), "container.crash_loop/firing")
	w.ack(w.listed("firing")[0].ID)
	w.clk.Add(4 * time.Minute)
	w.die(4, w.inst.ID)
	expect(t, w.eval())
	w.clk.Add(4 * time.Minute)
	expect(t, w.eval()) // a reminder was due
	w.states(0, 1, 0)
	w.clk.Add(6 * time.Minute)
	expect(t, w.eval(), "container.crash_loop/resolved")
	w.die(3, w.inst.ID)
	expect(t, w.eval(), "container.crash_loop/firing")
	w.states(1, 0, 1)
}

// A silence holds back notices, not the state: the incident reopens at once, its notice goes
// out when the silence ends, and its end is still announced to who was told it began.
func TestAckReopenedDuringASilence(t *testing.T) {
	ctx := context.Background()
	w, inc := flappingWorld(t, 4)
	w.ack(inc.ID)
	ends := w.clk.Now().Add(time.Hour)
	_, err := w.m.CreateSilence(ctx, w.org, SilenceInput{Kind: KindNodeFlapping, EndsAt: &ends}, "usr_op")
	must(t, err)
	w.clk.Add(time.Minute)
	w.drop("nod_a", time.Second, 0, false)
	expect(t, w.eval())
	w.states(1, 0, 0)
	if i := w.listed("firing")[0]; !i.Silenced {
		t.Fatalf("incident %+v", i)
	}
	w.m = w.manager()
	w.clk.Add(time.Hour)
	expect(t, w.eval(), "node.flapping/firing")
	expect(t, w.eval())
}

// midRound returns a manager that runs f while a round is under way: after it read the open
// incidents and before it writes them.
func (w *world) midRound(f func()) *Manager {
	return New(Config{Store: w.ms, Notify: w.sink.Notify, Now: w.clk.Now, Log: slog.New(slog.DiscardHandler),
		NodeDisk: func(string) (float64, bool) { f(); return 0, true }})
}

func TestAckDuringARoundIsKept(t *testing.T) {
	w, inc := flappingWorld(t, 4)
	w.setRule(KindNodeDisk, func(r *store.AlertRule) { r.Enabled = true })
	w.setRule(KindNodeFlapping, func(r *store.AlertRule) { r.RepeatSeconds = 300 })
	w.clk.Add(10 * time.Minute) // a reminder is due in this round
	w.m = w.midRound(sync.OnceFunc(func() { w.ack(inc.ID) }))
	expect(t, w.eval())
	w.states(0, 1, 0)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())

	// The same with a drop this round is the first to count: kept now, reopened by the next.
	w.drop("nod_a", time.Second, 0, false)
	expect(t, w.eval(), "node.flapping/firing")
	w.clk.Add(time.Minute)
	w.drop("nod_a", time.Second, 0, false)
	w.m = w.midRound(sync.OnceFunc(func() { w.ack(inc.ID) }))
	expect(t, w.eval())
	w.states(0, 1, 0)
	w.clk.Add(30 * time.Second)
	expect(t, w.eval(), "node.flapping/firing")
	w.states(1, 0, 0)
}

// The first notice after a silence is due in the round the acknowledgement lands in: it is not
// sent, and with nobody told of the start the end is not announced either.
func TestAckDuringTheRoundThatWouldNotify(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.node(core.Node{ID: "nod_a", Name: "edge-a", Status: core.NodeOnline, LastSeen: w.clk.Now()})
	w.setRule(KindNodeDisk, func(r *store.AlertRule) { r.Enabled = true })
	ends := w.clk.Now().Add(time.Minute)
	_, err := w.m.CreateSilence(ctx, w.org, SilenceInput{Kind: KindCrashLoop, EndsAt: &ends}, "usr_op")
	must(t, err)
	w.die(3, w.inst.ID)
	expect(t, w.eval())
	id := w.listed("firing")[0].ID
	if i, err := w.m.Incident(ctx, w.org, id); err != nil || !i.Silenced {
		t.Fatalf("incident %+v: %v", i, err)
	}
	w.clk.Add(2 * time.Minute)
	ack := sync.OnceFunc(func() { w.ack(id) })
	w.m.cfg.NodeDisk = func(string) (float64, bool) { ack(); return 0, true }
	expect(t, w.eval())
	w.states(0, 1, 0)
	w.clk.Add(10 * time.Minute)
	expect(t, w.eval())
	w.states(0, 0, 1)
}

// Rounds and acknowledgements at the same time (go test -race): exactly one request wins, and
// the drops of the first batch stay acknowledged.
func TestAckConcurrentWithEvaluation(t *testing.T) {
	ctx := context.Background()
	w, inc := flappingWorld(t, 6)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 8 {
		wg.Go(func() {
			_, changed, err := w.m.AcknowledgeIncident(ctx, w.org, inc.ID, &core.User{ID: fmt.Sprintf("usr_%d", i)}, time.Time{})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			if changed {
				won++
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			if err := w.m.Evaluate(ctx); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d requests recorded an acknowledgement", won)
	}
	expect(t, w.eval())
	w.states(0, 1, 0)
	w.drop("nod_a", 0, 0, false)
	var sent []notify.Event
	for range 3 {
		w.clk.Add(30 * time.Second)
		sent = append(sent, w.eval()...)
	}
	expect(t, sent, "node.flapping/firing")
}
