package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// holdWorld is a PostgreSQL cluster whose proxies answer proxy_activity from act, on a clock the
// orchestrator's sleeps move.
type holdWorld struct {
	*tenv
	mu    sync.Mutex
	clock time.Time
	// act answers one proxy_activity: n counts them, since is the time since the first.
	act func(n int, since time.Duration, container string) (core.ProxyActivity, error)
	// fail returns an error for one operation on a proxy.
	fail  func(op, container string) error
	first time.Time
	asked int
}

func newHoldWorld(t *testing.T, members int) *holdWorld {
	w := &holdWorld{clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	w.tenv = newTestEnv(t, members, func(c *Config) {
		c.Now = func() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.clock }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			if d == holdPoll { // not the orchestrator's own loops
				w.mu.Lock()
				w.clock = w.clock.Add(d)
				w.mu.Unlock()
			}
			return ctx.Err()
		}
	})
	pgCluster(w.tenv, "svc_pg", members)
	w.wait(w.queue("svc_pg", nil).ID, core.DeployLive)
	w.agents.reset()
	w.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil {
			return nil, nil, false
		}
		refuse := func(err error) (*agentpb.CommandResult, error, bool) {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: err.Error()}, nil, true
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.fail != nil {
			if err := w.fail(q.GetOp(), q.GetContainerId()); err != nil {
				return refuse(err)
			}
		}
		if q.GetOp() != "proxy_activity" || w.act == nil {
			return nil, nil, false
		}
		if w.asked == 0 {
			w.first = w.clock
		}
		act, err := w.act(w.asked, w.clock.Sub(w.first), q.GetContainerId())
		w.asked++
		if err != nil {
			return refuse(err)
		}
		raw, _ := json.Marshal(act)
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Ready: true, Position: string(raw)}}}, nil, true
	})
	return w
}

func open(db, phase string, secs int64) core.ProxyActivity {
	return core.ProxyActivity{Transactions: []core.ProxyTransactions{{Database: db, Phase: phase, Count: 1, OldestSeconds: secs}}}
}

const idleTx = "idle in transaction"

// untouched fails the test unless the running members are the ones of before.
func (w *holdWorld) untouched(before map[int][]core.Instance) {
	w.t.Helper()
	after := w.live("svc_pg")
	if len(after[0]) != 1 || after[0][0].ID != before[0][0].ID {
		w.t.Fatalf("the primary was replaced: %+v", after[0])
	}
}

// wantPerProxy fails the test unless n proxies got ops, each in this order; the proxies are handled
// at the same time, so the order between them is open.
func (w *holdWorld) wantPerProxy(n int, ops ...string) {
	w.t.Helper()
	got := map[string][]string{}
	for _, s := range w.agents.cmds("dbcontrol") {
		q := s.msg.GetDatabaseControl()
		switch q.GetOp() {
		case "proxy_pause", "proxy_resume":
			got[q.GetContainerId()] = append(got[q.GetContainerId()], q.GetOp())
		case "proxy_primary":
			got[q.GetContainerId()] = append(got[q.GetContainerId()], q.GetOp()+">"+q.GetTarget())
		}
	}
	for id, list := range got {
		if !slices.Equal(list, ops) {
			w.t.Errorf("proxy %s got %v, want %v", id, list, ops)
		}
	}
	if len(got) != n {
		w.t.Errorf("%d proxies got commands, want %d", len(got), n)
	}
}

// A transaction somebody keeps open (a lease, with a heartbeat or not) refuses the restart before
// any proxy pauses, however often it is retried.
func TestHoldRefusedByOpenTransaction(t *testing.T) {
	for _, members := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d members", members), func(t *testing.T) {
			w := newHoldWorld(t, members)
			before := w.live("svc_pg")
			w.act = func(_ int, since time.Duration, _ string) (core.ProxyActivity, error) {
				return open("tenant_b", idleTx, 86400+int64(since/time.Second)), nil
			}
			for range 2 {
				d := w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
				for _, want := range []string{fmt.Sprintf(`database "tenant_b" has %d open for up to 24h`, members), idleTx, "was not paused or restarted", "deploy again"} {
					if !strings.Contains(d.Error, want) {
						t.Errorf("error %q lacks %q", d.Error, want)
					}
				}
			}
			if got := w.controls(); len(got) != 0 && members == 1 {
				t.Fatalf("a refused restart ran %v", got)
			}
			for _, op := range w.controls() {
				if strings.HasPrefix(op, "proxy_") || op == "fence" || op == "promote" {
					t.Fatalf("a refused switchover ran %v", w.controls())
				}
			}
			w.untouched(before)
		})
	}
}

// Ordinary traffic never holds up a deployment; a transaction that ends in time only delays it.
func TestHoldWaitsForTransactionsToEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(n int, since time.Duration) core.ProxyActivity
		asks int // proxy_activity calls until the pause
	}{
		{"no transactions", func(int, time.Duration) core.ProxyActivity { return core.ProxyActivity{} }, 1},
		{"short ones", func(int, time.Duration) core.ProxyActivity { return open("app", "active", 1) }, 2},
		{"a long one that ends", func(_ int, since time.Duration) core.ProxyActivity {
			if since >= 6*time.Second {
				return core.ProxyActivity{}
			}
			return open("app", "active", 300)
		}, 4},
		// Always one of 5 s: each is new, so none is kept open. Known after one budget.
		{"steady medium ones", func(int, time.Duration) core.ProxyActivity { return open("app", "active", 5) }, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newHoldWorld(t, 1)
			w.act = func(n int, since time.Duration, _ string) (core.ProxyActivity, error) { return tc.act(n, since), nil }
			w.wait(w.queue("svc_pg", nil).ID, core.DeployLive)
			if got, want := w.controls(), []string{"proxy_pause", "unfence", "proxy_primary>pg--m0", "proxy_resume"}; !slices.Equal(got, want) {
				t.Fatalf("controls %v", got)
			}
			if w.asked != tc.asks {
				t.Fatalf("asked %d times, want %d", w.asked, tc.asks)
			}
		})
	}
}

// A lease taken a moment before the check looks like ordinary traffic at first.
func TestHoldRecognizesAYoungLease(t *testing.T) {
	for _, age := range []int64{0, 1, 3} {
		t.Run(fmt.Sprintf("%d s", age), func(t *testing.T) {
			w := newHoldWorld(t, 1)
			w.act = func(_ int, since time.Duration, _ string) (core.ProxyActivity, error) {
				return open("tenant_b", idleTx, age+int64(since/time.Second)), nil
			}
			d := w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
			if !strings.Contains(d.Error, "tenant_b") || len(w.controls()) != 0 {
				t.Fatalf("error %q, controls %v", d.Error, w.controls())
			}
		})
	}
}

// What cannot be seen is not taken for "nothing open".
func TestHoldFailsClosedWithoutVisibility(t *testing.T) {
	for name, act := range map[string]func() (core.ProxyActivity, error){
		"hidden": func() (core.ProxyActivity, error) { return core.ProxyActivity{Hidden: 2}, nil },
		"error": func() (core.ProxyActivity, error) {
			return core.ProxyActivity{}, errors.New("postgres proxy_activity: timed out")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newHoldWorld(t, 1)
			w.act = func(int, time.Duration, string) (core.ProxyActivity, error) { return act() }
			before := w.live("svc_pg")
			w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
			if len(w.controls()) != 0 {
				t.Fatalf("controls %v", w.controls())
			}
			if name == "error" && w.asked != askTries {
				t.Fatalf("asked %d times", w.asked)
			}
			w.untouched(before)
		})
	}
}

// An agent without the check keeps today's behavior, and the deployment says so.
func TestHoldWithAnOlderAgent(t *testing.T) {
	w := newHoldWorld(t, 1)
	w.act = func(int, time.Duration, string) (core.ProxyActivity, error) {
		return core.ProxyActivity{}, errors.New("postgres does not support proxy_activity")
	}
	d := w.wait(w.queue("svc_pg", nil).ID, core.DeployLive)
	if !strings.Contains(w.events(d.ID), "too old to look for open transactions") || w.asked != 1 {
		t.Fatalf("asked %d, events %s", w.asked, w.events(d.ID))
	}
}

// The check is not the drain: a transaction that begins after it makes a PAUSE time out. Every
// proxy is resumed, the ones already holding included, and the primary is not touched. The queries
// wait for one shortened PAUSE, not for one per proxy, and the error names what was in the way.
func TestHoldTimesOutAfterThePreflight(t *testing.T) {
	w := newHoldWorld(t, 3)
	before := w.live("svc_pg")
	pauses := 0
	w.fail = func(op, _ string) error {
		if op == "proxy_pause" {
			if pauses++; pauses == 2 {
				return errors.New("postgres proxy_pause: timed out")
			}
		}
		return nil
	}
	w.act = func(n int, _ time.Duration, _ string) (core.ProxyActivity, error) {
		if n < 3 { // the check, one answer per proxy
			return core.ProxyActivity{}, nil
		}
		return open("tenant_b", idleTx, 12), nil
	}
	d := w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
	for _, want := range []string{"timed out", "began after the check", `database "tenant_b" has`, "given up after 12s", "queries run again", "then deploy again"} {
		if !strings.Contains(d.Error, want) {
			t.Errorf("error %q lacks %q", d.Error, want)
		}
	}
	if strings.Contains(d.Error, "still be paused") {
		t.Fatalf("error %q", d.Error)
	}
	for _, s := range w.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == "proxy_pause" && q.GetPosition() != "12" {
			t.Fatalf("PAUSE limit %q", q.GetPosition())
		}
	}
	w.wantPerProxy(3, "proxy_pause", "proxy_primary>pg--m0", "proxy_resume")
	w.untouched(before)
}

// After a hold that failed, a proxy whose node hangs does not keep the others waiting for their
// own resume.
func TestAbandonedHoldResumesAtOnce(t *testing.T) {
	w := newHoldWorld(t, 3)
	hung := w.live("svc_pg")[databases.ProxyMember][0].ContainerID
	others := make(chan struct{}, 2)
	var once sync.Once
	inner := w.agents.hook
	w.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		switch {
		case q.GetContainerId() == hung && q.GetOp() == "proxy_pause":
			return nil, errors.New("node away"), true
		case q.GetContainerId() == hung && q.GetOp() == "proxy_primary":
			once.Do(func() {
				for range 2 {
					select {
					case <-others:
					case <-time.After(5 * time.Second):
						t.Error("the other proxies wait for the one that hangs")
					}
				}
			})
			return nil, errors.New("node away"), true
		case q.GetOp() == "proxy_resume":
			select {
			case others <- struct{}{}:
			default:
			}
		}
		return inner(node, m)
	})
	w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
}

// A proxy that cannot be asked does not keep the check from releasing the next one.
func TestCheckReleasesBehindAFailingProxy(t *testing.T) {
	w := newHoldWorld(t, 2)
	proxies := w.live("svc_pg")[databases.ProxyMember]
	resumed := map[string]bool{}
	w.fail = func(op, container string) error {
		if op == "proxy_resume" {
			resumed[container] = true
		}
		return nil
	}
	w.act = func(_ int, _ time.Duration, container string) (core.ProxyActivity, error) {
		if container == proxies[0].ContainerID {
			return core.ProxyActivity{}, errors.New("timed out")
		}
		return core.ProxyActivity{Paused: !resumed[container]}, nil
	}
	w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !resumed[proxies[1].ContainerID] {
		t.Error("the second proxy stays paused")
	}
}

// A proxy that cannot be resumed is reported in the error and the events, the others are resumed,
// and the next deployment releases it even when it is refused itself.
func TestHoldReportsAProxyLeftPaused(t *testing.T) {
	w := newHoldWorld(t, 2)
	proxies := w.live("svc_pg")[databases.ProxyMember]
	stuck, broken := "", true
	w.fail = func(op, container string) error {
		switch {
		case op == "proxy_pause" && stuck == "":
			stuck = container
		case op == "proxy_pause":
			return errors.New("postgres proxy_pause: timed out")
		case op == "proxy_resume" && container == stuck && broken:
			return errors.New("postgres proxy_resume: timed out")
		}
		return nil
	}
	d := w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "timed out") || !strings.Contains(d.Error, "may still be paused") || !strings.Contains(w.events(d.ID), "could not be resumed") {
		t.Fatalf("error %q\nevents %s", d.Error, w.events(d.ID))
	}
	resumed := map[string]int{}
	for _, s := range w.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == "proxy_resume" {
			resumed[q.GetContainerId()]++
		}
	}
	if len(resumed) != len(proxies) || resumed[stuck] != resumeTries {
		t.Fatalf("resumed %v, stuck %s", resumed, stuck)
	}

	w.agents.reset()
	w.mu.Lock()
	broken = false
	paused := true
	w.act = func(_ int, _ time.Duration, container string) (core.ProxyActivity, error) {
		a := open("tenant_b", idleTx, 500)
		if container == stuck {
			a.Paused, paused = paused, false
		}
		return a, nil
	}
	w.mu.Unlock()
	d = w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
	if got, want := w.controls(), []string{"proxy_primary>pg--m0", "proxy_resume"}; !slices.Equal(got, want) {
		t.Fatalf("controls %v", got)
	}
	if !strings.Contains(d.Error, "tenant_b") || !strings.Contains(w.events(d.ID), "still paused by an earlier operation") {
		t.Fatalf("error %q", d.Error)
	}
}

// Session pooling disconnects its clients by contract: nothing there waits for a transaction.
func TestHoldSessionPoolingSkipsTheCheck(t *testing.T) {
	w := newHoldWorld(t, 1)
	svc, err := w.st.Org(w.org).Service(context.Background(), "svc_pg")
	if err != nil {
		t.Fatal(err)
	}
	svc.Source.DatabasePoolMode = "session"
	if err := w.st.Org(w.org).UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	w.act = func(int, time.Duration, string) (core.ProxyActivity, error) { return open("app", idleTx, 500), nil }
	w.wait(w.queue("svc_pg", nil).ID, core.DeployLive)
	if w.asked != 0 || !slices.Contains(w.controls(), "proxy_kill") {
		t.Fatalf("asked %d, controls %v", w.asked, w.controls())
	}
}

// The deployment's own end stops the wait, and a hold under way is undone.
func TestHoldInterrupted(t *testing.T) {
	stopped := errors.New("the service was paused")
	for _, during := range []string{"proxy_activity", "proxy_pause"} {
		t.Run(during, func(t *testing.T) {
			w := newHoldWorld(t, 2)
			wait, cancel := context.WithCancelCause(context.Background())
			svc, _ := w.st.Org(w.org).Service(context.Background(), "svc_pg")
			live := w.live("svc_pg")
			c := &cluster{r: &run{o: w.o, os: w.st.Org(w.org), svc: svc, dep: &core.Deployment{ID: "dep_x", OrgID: w.org}, red: NewRedactor()},
				kind: "postgres", eng: pgEngine{}, wait: wait, members: map[int]*core.DBMember{}, inst: map[int]*core.Instance{},
				proxies: map[string]*core.Instance{}, nodes: map[string]core.Node{}}
			for _, m := range w.members("svc_pg") {
				c.members[m.Ordinal] = &m
			}
			for i := range live[databases.ProxyMember] {
				p := live[databases.ProxyMember][i]
				c.proxies[p.NodeID] = &p
			}
			w.act = func(int, time.Duration, string) (core.ProxyActivity, error) {
				if during == "proxy_activity" {
					cancel(stopped)
					return open("app", idleTx, 500), nil
				}
				return core.ProxyActivity{}, nil
			}
			w.fail = func(op, _ string) error {
				if op == during && op == "proxy_pause" {
					cancel(stopped)
				}
				return nil
			}
			if err := c.eng.hold(context.WithoutCancel(wait), c); !errors.Is(err, stopped) {
				t.Fatalf("hold = %v", err)
			}
			if during == "proxy_pause" {
				w.wantPerProxy(2, "proxy_pause", "proxy_primary>pg--m0", "proxy_resume")
			} else if got := w.controls(); len(got) != 0 {
				t.Fatalf("controls %v, want none", got)
			}
		})
	}
}

// A database that restarted but whose proxies stay paused is an outage: the release is tried
// again, and a restart that failed as well does not hide it.
func TestSingleRestartRetriesTheRelease(t *testing.T) {
	w := newHoldWorld(t, 1)
	left := 1
	w.fail = func(op, _ string) error {
		if op == "proxy_resume" && left > 0 {
			left--
			return errors.New("postgres proxy_resume: timed out")
		}
		return nil
	}
	w.wait(w.queue("svc_pg", nil).ID, core.DeployLive)
	w.mu.Lock()
	left = 100
	w.mu.Unlock()
	d := w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "could not be released") {
		t.Fatalf("error %q", d.Error)
	}
}
