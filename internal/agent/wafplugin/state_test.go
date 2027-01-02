package wafplugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// An agent restarts at every upgrade. The events the panel had not collected yet and the
// counters behind the Edge overview used to live in that process only: each restart dropped
// the pending blocks and showed the node as if it had blocked nothing in the last 24 hours.
func TestEventsAndCountersSurviveAnAgentRestart(t *testing.T) {
	dir := t.TempDir()
	m := New(context.Background(), Config{DataDir: dir, Version: "v1.0.0"})
	now := time.Now()
	for i := range 3 {
		m.Event(core.WAFEvent{At: now, RequestID: "req", Host: "app.example.com", ClientIP: fmt.Sprintf("203.0.113.%d", i), Action: "block", Matches: []core.WAFMatch{{RuleID: 942100}}})
		m.blocked.Add(1)
		m.blocks.add(now)
	}
	m.inspections.Add(40)
	m.logged.Add(2)
	m.timeouts.Add(1)
	m.Close() // what an upgrade does to the old process

	next := New(context.Background(), Config{DataDir: dir, Version: "v1.0.1"}) // the upgraded agent
	defer next.Close()
	st := next.Status()
	if st.Inspections != 40 || st.Blocked != 3 || st.Logged != 2 || st.Timeouts != 1 || st.Blocked24h == nil || *st.Blocked24h != 3 {
		t.Fatalf("counters after the restart: %+v (blocked in 24 h: %v)", st, st.Blocked24h)
	}
	events := next.Events()
	if len(events) != 3 || events[0].Host != "app.example.com" || events[0].Matches[0].RuleID != 942100 || !events[0].At.Equal(now) {
		t.Fatalf("pending events after the restart: %+v", events)
	}
	if st, err := os.Stat(filepath.Join(dir, stateFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", st, err)
	}
	// Collected events are not kept for the restart after that one.
	next.Close()
	third := New(context.Background(), Config{DataDir: dir, Version: "v1.0.1"})
	defer third.Close()
	if left := third.Events(); len(left) != 0 {
		t.Fatalf("events the panel already collected came back: %d", len(left))
	}
	if st := third.Status(); st.Blocked != 3 || *st.Blocked24h != 3 {
		t.Fatalf("counters after a second restart: %+v", st)
	}
}

func TestDamagedStateFileStartsFromZero(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := New(context.Background(), Config{DataDir: dir, Version: "v1.0.0"})
	defer m.Close()
	if st := m.Status(); st.Blocked != 0 || len(m.Events()) != 0 {
		t.Fatalf("%+v", st)
	}
}

// Events handed out for a heartbeat that could not be sent (the panel went away in between)
// go back to the front of the queue instead of being lost; what no longer fits is counted.
func TestRequeueKeepsUnsentEventsInOrder(t *testing.T) {
	m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	for _, id := range []string{"a", "b", "c"} {
		m.Event(core.WAFEvent{RequestID: id, ClientIP: id})
	}
	out := m.Events()
	m.Event(core.WAFEvent{RequestID: "d", ClientIP: "d"})
	m.Requeue(out)
	got := m.Events()
	if len(got) != 4 || got[0].RequestID != "a" || got[2].RequestID != "c" || got[3].RequestID != "d" {
		t.Fatalf("order after requeue: %+v", got)
	}
	for i := range maxQueuedEvents {
		m.Event(core.WAFEvent{RequestID: "x", OrgID: fmt.Sprint(i % 3), ClientIP: fmt.Sprintf("x%d", i)})
	}
	before := m.dropped.Load()
	m.Requeue([]core.WAFEvent{{RequestID: "late1"}, {RequestID: "late2"}})
	if m.dropped.Load() != before+2 {
		t.Fatalf("events that did not fit were not counted as dropped: %d", m.dropped.Load()-before)
	}
	m.mu.Lock()
	n := len(m.events)
	m.mu.Unlock()
	if n != maxQueuedEvents {
		t.Fatalf("queue grew past its bound: %d", n)
	}
}

// Routes are the client's choice: one client takes a few places in the queue, and one
// organization never the last quarter of it.
func TestOneOrganizationDoesNotFillTheQueue(t *testing.T) {
	m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	t0 := time.Now()
	for i := range 2000 {
		m.Event(core.WAFEvent{At: t0, OrgID: "a", ClientIP: "203.0.113.5", Host: "a.example", Action: "block", Method: "PUT", Route: fmt.Sprintf("/r%d", i), Matches: []core.WAFMatch{{RuleID: 911100}}})
	}
	if n := len(m.events); n != maxEventRoutes+1 || m.Status().Dropped != 0 || m.events[n-1].Count != 2000-maxEventRoutes || m.events[n-1].Route != "*" {
		t.Fatalf("%d events, %d dropped, last %+v", n, m.Status().Dropped, m.events[n-1])
	}
	for i := range 2000 {
		m.Event(core.WAFEvent{At: t0, OrgID: "a", ClientIP: fmt.Sprintf("203.0.%d.%d", i>>8, i&255), Host: "a.example", Action: "block", Matches: []core.WAFMatch{{RuleID: 942100}}})
	}
	before := len(m.events)
	m.Event(core.WAFEvent{At: t0, OrgID: "b", ClientIP: "198.51.100.1", Host: "b.example", Action: "block"})
	if before != maxQueuedEvents*3/4 || len(m.events) != before+1 {
		t.Errorf("%d then %d events", before, len(m.events))
	}
}
