package wafplugin

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func hit(at time.Time, client, host, action string, rules ...int) core.WAFEvent {
	e := core.WAFEvent{At: at, RequestID: fmt.Sprintf("r%d", at.UnixNano()), Host: host, ClientIP: client, Action: action, OrgID: "o", EnvironmentID: "e", ServiceID: "s", Method: "GET"}
	for _, r := range rules {
		e.Matches = append(e.Matches, core.WAFMatch{RuleID: r})
	}
	return e
}

// A scanner's burst of the same hit is one event with a count, so it neither fills the node
// queue nor is counted as dropped (finding W3).
func TestEventsMergeABurst(t *testing.T) {
	m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	t0 := time.Now()
	for i := range 5000 {
		m.Event(hit(t0.Add(time.Duration(i)*time.Millisecond), "203.0.113.5", "app.example.com", "block", 970001))
	}
	if d := m.Status().Dropped; d != 0 {
		t.Fatalf("a burst was counted as dropped: %d", d)
	}
	got := m.Events()
	if len(got) != 1 || got[0].Count != 5000 {
		t.Fatalf("got %d events, first %+v", len(got), got)
	}
	if !got[0].At.Equal(t0) || got[0].RequestID != fmt.Sprintf("r%d", t0.UnixNano()) {
		t.Fatalf("the merged event is not the first request's: %+v", got[0])
	}
}

func TestEventsMergeKeys(t *testing.T) {
	t0 := time.Now()
	base := hit(t0, "203.0.113.5", "app.example.com", "block", 970001, 942100)
	vary := map[string]func(*core.WAFEvent){
		"client":      func(e *core.WAFEvent) { e.ClientIP = "203.0.113.6" },
		"host":        func(e *core.WAFEvent) { e.Host = "other.example.com" },
		"action":      func(e *core.WAFEvent) { e.Action = "log" },
		"rules":       func(e *core.WAFEvent) { e.Matches = e.Matches[:1] },
		"rule order":  func(e *core.WAFEvent) { e.Matches = []core.WAFMatch{{RuleID: 942100}, {RuleID: 970001}} },
		"environment": func(e *core.WAFEvent) { e.EnvironmentID = "e2" },
		"service":     func(e *core.WAFEvent) { e.ServiceID = "s2" },
		"org":         func(e *core.WAFEvent) { e.OrgID = "o2" },
	}
	for name, f := range vary {
		t.Run(name, func(t *testing.T) {
			m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
			defer m.Close()
			other := base
			other.Matches = append([]core.WAFMatch(nil), base.Matches...)
			other.At = t0.Add(time.Second)
			f(&other)
			m.Event(base)
			m.Event(other)
			if got := m.Events(); len(got) != 2 {
				t.Fatalf("events that differ in %s were merged: %+v", name, got)
			}
		})
	}
	t.Run("same", func(t *testing.T) {
		m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
		defer m.Close()
		other := base
		other.At = t0.Add(time.Second)
		other.RequestID = "later"
		m.Event(base)
		m.Event(other)
		if got := m.Events(); len(got) != 1 || got[0].Count != 2 {
			t.Fatalf("%+v", got)
		}
	})
}

func TestEventsMergeWindow(t *testing.T) {
	m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	t0 := time.Now()
	m.Event(hit(t0, "c", "h", "block", 1))
	m.Event(hit(t0.Add(eventMergeWindow-time.Millisecond), "c", "h", "block", 1)) // inside
	m.Event(hit(t0.Add(eventMergeWindow), "c", "h", "block", 1))                  // starts a new event
	m.Event(hit(t0.Add(eventMergeWindow+time.Second), "c", "h", "block", 1))      // merges into that one
	got := m.Events()
	if len(got) != 2 || got[0].Count != 2 || got[1].Count != 2 {
		t.Fatalf("%+v", got)
	}
}

// Only events still waiting on the node absorb new ones: what was handed to the panel is
// final, so the next hit of the burst is a new event.
func TestEventsMergeStopsAtHandover(t *testing.T) {
	m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	t0 := time.Now()
	m.Event(hit(t0, "c", "h", "block", 1))
	m.Event(hit(t0.Add(time.Second), "c", "h", "block", 1))
	first := m.Events()
	if len(first) != 1 || first[0].Count != 2 {
		t.Fatalf("%+v", first)
	}
	m.Event(hit(t0.Add(2*time.Second), "c", "h", "block", 1))
	if second := m.Events(); len(second) != 1 || second[0].Count != 0 {
		t.Fatalf("an event already handed over was changed or the new one lost: %+v", second)
	}
	if len(m.eventSeq) != 0 {
		t.Fatalf("merge index leaks after a drain: %d", len(m.eventSeq))
	}
}

// Requeued events sit in front; queued ones keep merging and the sequence numbers stay right.
func TestEventsMergeAcrossRequeue(t *testing.T) {
	m := New(context.Background(), Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	t0 := time.Now()
	m.Event(hit(t0, "a", "h", "block", 1))
	m.Event(hit(t0, "b", "h", "block", 1))
	out := m.Events()
	m.Event(hit(t0, "c", "h", "block", 1))
	m.Requeue(out)
	m.Event(hit(t0.Add(time.Second), "c", "h", "block", 1)) // merges into c, not into a requeued one
	m.Event(hit(t0.Add(time.Second), "a", "h", "block", 1)) // a requeued event is not a target: new event
	got := m.Events()
	if len(got) != 4 || got[0].ClientIP != "a" || got[2].ClientIP != "c" || got[2].Count != 2 || got[3].ClientIP != "a" {
		t.Fatalf("%+v", got)
	}
}

// Merging survives the restart: the count is part of the saved event.
func TestMergedEventsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	m := New(context.Background(), Config{DataDir: dir, Version: "v1.0.0"})
	t0 := time.Now()
	for range 7 {
		m.Event(hit(t0, "c", "h", "block", 1))
	}
	m.Close()
	next := New(context.Background(), Config{DataDir: dir, Version: "v1.0.1"})
	defer next.Close()
	if got := next.Events(); len(got) != 1 || got[0].Count != 7 {
		t.Fatalf("%+v", got)
	}
}
