package api

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
)

// Review 2026-10-26 (round 2): an open terminal outlived the access it was opened with. Each
// revocation path must end it at once with {"type":"error","code":"revoked"}, without waiting
// for the periodic check (left at 30 s here, so only the immediate hook can pass).

func openReady(t *testing.T, tw *termWorld, c *client) (*websocket.Conn, *fakeTerm) {
	t.Helper()
	conn, _, err := tw.dial(t, c, tw.orgA, tw.inst, "")
	if err != nil {
		t.Fatal(err)
	}
	if m := readText(t, conn); m["type"] != "ready" {
		t.Fatalf("not ready: %v", m)
	}
	ft, _ := tw.terms.last(t)
	return conn, ft
}

// stillOpen proves the socket still relays: input reaches the session.
func stillOpen(t *testing.T, conn *websocket.Conn, ft *fakeTerm) {
	t.Helper()
	if err := conn.Write(context.Background(), websocket.MessageBinary, []byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case <-ft.in:
	case <-time.After(3 * time.Second):
		t.Fatal("terminal no longer relays")
	}
}

func waitClosed(t *testing.T, ft *fakeTerm) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ft.mu.Lock()
		closed := ft.closed
		ft.mu.Unlock()
		if closed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent session was not hung up")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func memberTermWorld(t *testing.T, opts ...harnessOpt) *termWorld {
	tw := setupTermWorld(t, opts...)
	tw.owner.must(200, "PATCH", "/orgs/"+tw.orgA, map[string]any{"terminal_for_members": true}, nil)
	return tw
}

func memberID(t *testing.T, tw *termWorld) string {
	t.Helper()
	u, err := tw.h.db.System().UserByEmail(context.Background(), "member@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func TestTerminalRevokedOnMemberRemoval(t *testing.T) {
	tw := memberTermWorld(t)
	conn, ft := openReady(t, tw, tw.member)
	ownerConn, ownerFT := openReady(t, tw, tw.owner)
	tw.owner.must(204, "DELETE", "/orgs/"+tw.orgA+"/members/"+memberID(t, tw), nil, nil)
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)
	stillOpen(t, ownerConn, ownerFT)

	// the close is audited with the reason
	deadline := time.Now().Add(5 * time.Second)
	for {
		es, err := tw.h.db.Org(tw.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range es {
			var m map[string]any
			_ = json.Unmarshal([]byte(e.Meta), &m)
			if e.Action == "terminal.close" && m["reason"] == "revoked" {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no terminal.close with reason revoked")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTerminalRevokedOnRoleChange(t *testing.T) {
	tw := memberTermWorld(t)
	id := memberID(t, tw)
	// promotion keeps the terminal
	conn, ft := openReady(t, tw, tw.member)
	tw.owner.must(200, "PATCH", "/orgs/"+tw.orgA+"/members/"+id, map[string]string{"role": "owner"}, nil)
	stillOpen(t, conn, ft)
	// demotion to viewer ends it
	tw.owner.must(200, "PATCH", "/orgs/"+tw.orgA+"/members/"+id, map[string]string{"role": "viewer"}, nil)
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)
}

func TestTerminalRevokedWhenMembersSettingOff(t *testing.T) {
	tw := memberTermWorld(t)
	conn, ft := openReady(t, tw, tw.member)
	ownerConn, ownerFT := openReady(t, tw, tw.owner)
	// an unrelated change keeps it
	tw.owner.must(200, "PATCH", "/orgs/"+tw.orgA, map[string]any{"name": "Renamed"}, nil)
	stillOpen(t, conn, ft)
	tw.owner.must(200, "PATCH", "/orgs/"+tw.orgA, map[string]any{"terminal_for_members": false}, nil)
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)
	stillOpen(t, ownerConn, ownerFT) // owners do not need the setting
}

func TestTerminalRevokedOnLogout(t *testing.T) {
	tw := setupTermWorld(t)
	second := tw.h.login("owner@example.com", "correct horse battery")
	conn, ft := openReady(t, tw, tw.owner)
	otherConn, otherFT := openReady(t, tw, second)
	tw.owner.must(204, "POST", "/auth/logout", nil, nil)
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)
	stillOpen(t, otherConn, otherFT) // another session of the same user is not logged out
}

// Changes without a hook (session expiry, the instance going away, a membership removed
// behind the API's back) are caught by the periodic re-check.
func TestTerminalPeriodicRecheck(t *testing.T) {
	now := time.Now()
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	tw := setupTermWorld(t, func(d *Deps) { d.Clock = clock })
	cfg := *tw.h.s.termCfg.Load()
	cfg.check = 50 * time.Millisecond
	tw.h.s.termCfg.Store(&cfg)
	ctx := context.Background()

	// session expiry
	conn, ft := openReady(t, tw, tw.owner)
	time.Sleep(200 * time.Millisecond)
	stillOpen(t, conn, ft) // checks pass while access is valid
	mu.Lock()
	now = now.Add(auth.SessionTTL + time.Minute)
	mu.Unlock()
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)
	mu.Lock()
	now = time.Now()
	mu.Unlock()

	// the instance stops
	owner := tw.h.login("owner@example.com", "correct horse battery")
	conn, ft = openReady(t, tw, owner)
	in, err := tw.h.db.Org(tw.orgA).Instance(ctx, tw.inst)
	if err != nil {
		t.Fatal(err)
	}
	in.State = core.InstanceStopped
	if err := tw.h.db.Org(tw.orgA).UpdateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	expectTermError(t, conn, "not_found")
	waitClosed(t, ft)
	in.State = core.InstanceHealthy
	if err := tw.h.db.Org(tw.orgA).UpdateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}

	// membership removed directly in the store
	tw.owner = owner
	tw.owner.must(200, "PATCH", "/orgs/"+tw.orgA, map[string]any{"terminal_for_members": true}, nil)
	conn, ft = openReady(t, tw, tw.member)
	if err := tw.h.db.Org(tw.orgA).RemoveMember(ctx, memberID(t, tw)); err != nil {
		t.Fatal(err)
	}
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)
}

// Review 2026-10-26 (round 2): browser input reached the node's shared control stream as fast
// as the browser could send it. It is paced by a token bucket now.
func TestTerminalInputIsRateLimited(t *testing.T) {
	tw := setupTermWorld(t)
	tw.h.s.termCfg.Store(&terminalConfig{check: terminalPing, rate: 8 << 10, burst: 1 << 10})
	conn, ft := openReady(t, tw, tw.owner)
	chunk := make([]byte, 1<<10)
	start := time.Now()
	go func() {
		for i := 0; i < 9; i++ {
			if conn.Write(context.Background(), websocket.MessageBinary, chunk) != nil {
				return
			}
		}
	}()
	for i := 0; i < 9; i++ {
		select {
		case <-ft.in:
		case <-time.After(5 * time.Second):
			t.Fatalf("input %d never arrived", i)
		}
	}
	// 1 KiB burst, then 8 KiB at 8 KiB/s
	if el := time.Since(start); el < 800*time.Millisecond {
		t.Fatalf("9 KiB went through in %v; not rate-limited", el)
	}
}

func TestTokenBucket(t *testing.T) {
	b := &tokenBucket{rate: 1000, burst: 500}
	t0 := time.Unix(100, 0)
	if d := b.take(500, t0); d != 0 {
		t.Fatalf("burst: %v", d)
	}
	if d := b.take(250, t0); d != 250*time.Millisecond {
		t.Fatalf("over burst: %v", d)
	}
	if d := b.take(100, t0.Add(350*time.Millisecond)); d != 0 {
		t.Fatalf("after refill: %v", d)
	}
	if d := b.take(0, t0.Add(time.Hour)); d != 0 || b.tokens != 500 {
		t.Fatalf("refill capped at burst: %v %v", d, b.tokens)
	}
}
