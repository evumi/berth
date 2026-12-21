package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/mesh"
)

var peerT0 = time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

type peerOpt func(*mesh.Peer)

func mkPeer(host, ip string, opts ...peerOpt) mesh.Peer {
	p := mesh.Peer{HostName: host, TailscaleIPs: []string{ip}, Online: true, Active: true, CurAddr: "198.51.100.4:41641"}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func traffic(rx, tx int64) peerOpt { return func(p *mesh.Peer) { p.RxBytes, p.TxBytes = rx, tx } }
func handshake(at time.Time) peerOpt {
	return func(p *mesh.Peer) { p.LastHandshake = at }
}
func derp(region string) peerOpt { return func(p *mesh.Peer) { p.CurAddr, p.Relay = "", region } }
func offline() peerOpt           { return func(p *mesh.Peer) { p.Online = false } }

func mkStatus(peers ...mesh.Peer) *mesh.Status {
	st := &mesh.Status{Peer: map[string]mesh.Peer{}}
	for i, p := range peers {
		st.Peer[fmt.Sprintf("nodekey:%d", i)] = p
	}
	return st
}

func msgs(evs []peerEvent) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.msg)
	}
	return out
}

func attr(e peerEvent, key string) any {
	for i := 0; i+1 < len(e.attrs); i += 2 {
		if e.attrs[i] == key {
			return e.attrs[i+1]
		}
	}
	return nil
}

func wantMsgs(t *testing.T, step string, evs []peerEvent, want ...string) {
	t.Helper()
	got := msgs(evs)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%s: events %q, want %q", step, got, want)
	}
}

func TestPeerWatchPathAndOnline(t *testing.T) {
	var w peerWatch
	b := "berth-node-b"
	wantMsgs(t, "baseline", w.observe(peerT0, mkStatus(mkPeer(b, "100.64.0.1"))))
	evs := w.observe(peerT0.Add(10*time.Second), mkStatus(mkPeer(b, "100.64.0.1", derp("berth"))))
	wantMsgs(t, "path", evs, "mesh peer path changed")
	if attr(evs[0], "from") != "direct 198.51.100.4:41641" || attr(evs[0], "to") != "derp berth" || attr(evs[0], "ip") != "100.64.0.1" {
		t.Fatalf("attrs %v", evs[0].attrs)
	}
	evs = w.observe(peerT0.Add(20*time.Second), mkStatus(mkPeer(b, "100.64.0.1", derp("berth"), offline())))
	wantMsgs(t, "offline", evs, "mesh peer offline")
	if evs[0].level != slog.LevelWarn {
		t.Fatalf("level %v", evs[0].level)
	}
	evs = w.observe(peerT0.Add(30*time.Second), mkStatus(mkPeer(b, "100.64.0.1", derp("berth"))))
	wantMsgs(t, "online", evs, "mesh peer online again")
	// A peer that vanishes and returns is baselined, not reported.
	w.observe(peerT0.Add(40*time.Second), mkStatus())
	wantMsgs(t, "returns", w.observe(peerT0.Add(50*time.Second), mkStatus(mkPeer(b, "100.64.0.1", offline()))))
}

func TestPeerWatchSilence(t *testing.T) {
	var w peerWatch
	b := "berth-node-b"
	at := func(i int) time.Time { return peerT0.Add(time.Duration(i) * 10 * time.Second) }
	sample := func(i int, rx, tx int64) []peerEvent {
		return w.observe(at(i), mkStatus(mkPeer(b, "100.64.0.1", traffic(rx, tx), handshake(at(i).Add(-42*time.Second)))))
	}
	wantMsgs(t, "baseline", sample(0, 1000, 1000))
	wantMsgs(t, "healthy", sample(1, 1500, 1600))
	wantMsgs(t, "one silent interval", sample(2, 1500, 2000))
	evs := sample(3, 1500, 2300)
	wantMsgs(t, "two silent intervals", evs, "mesh peer silent: sending, nothing received")
	if evs[0].level != slog.LevelWarn || attr(evs[0], "tx_bytes") != int64(700) ||
		attr(evs[0], "last_handshake") != "42s" || attr(evs[0], "since") != at(1).Format(time.RFC3339Nano) {
		t.Fatalf("attrs %v", evs[0].attrs)
	}
	wantMsgs(t, "still silent: no repeat", sample(4, 1500, 2500))
	evs = sample(5, 1900, 2600)
	wantMsgs(t, "recovery", evs, "mesh peer receiving again")
	if attr(evs[0], "silent_for") != 40*time.Second {
		t.Fatalf("attrs %v", evs[0].attrs)
	}
	wantMsgs(t, "quiet again", sample(6, 1900, 2600))
}

func TestPeerWatchSilenceNeedsEarlierReceive(t *testing.T) {
	var w peerWatch
	step := func(i int, rx, tx int64) []peerEvent {
		return w.observe(peerT0.Add(time.Duration(i)*10*time.Second), mkStatus(mkPeer("berth-node-c", "100.64.0.2", traffic(rx, tx))))
	}
	step(0, 0, 0)
	step(1, 0, 100)
	wantMsgs(t, "never received", step(2, 0, 200))
}

func TestPeerWatchCounterResetIsIgnored(t *testing.T) {
	var w peerWatch
	step := func(i int, rx, tx int64) []peerEvent {
		return w.observe(peerT0.Add(time.Duration(i)*10*time.Second), mkStatus(mkPeer("berth-node-b", "100.64.0.1", traffic(rx, tx))))
	}
	step(0, 5000, 5000)
	step(1, 5000, 5100) // one silent interval
	wantMsgs(t, "restart", step(2, 10, 20))
	// The pre-reset interval no longer counts: two fresh silent ones are needed.
	wantMsgs(t, "first after reset", step(3, 10, 120))
	wantMsgs(t, "second after reset", step(4, 10, 220), "mesh peer silent: sending, nothing received")
}

func TestPeerWatchStaleHandshake(t *testing.T) {
	var w peerWatch
	step := func(i int, age time.Duration, opts ...peerOpt) []peerEvent {
		now := peerT0.Add(time.Duration(i) * 10 * time.Second)
		return w.observe(now, mkStatus(mkPeer("berth-node-b", "100.64.0.1", append(opts, handshake(now.Add(-age)))...)))
	}
	step(0, 30*time.Second)
	wantMsgs(t, "fresh", step(1, 100*time.Second))
	evs := step(2, 4*time.Minute)
	wantMsgs(t, "stale", evs, "mesh peer handshake stale")
	if evs[0].level != slog.LevelWarn || attr(evs[0], "last_handshake") != "4m0s" {
		t.Fatalf("attrs %v", evs[0].attrs)
	}
	wantMsgs(t, "once", step(3, 5*time.Minute))
	wantMsgs(t, "fresh again", step(4, 5*time.Second), "mesh peer handshake fresh again")
	// An idle peer (not active) with an old handshake, or none at all, is normal.
	idle := func(p *mesh.Peer) { p.Active = false }
	wantMsgs(t, "idle", step(5, time.Hour, idle))
	wantMsgs(t, "never shook hands", w.observe(peerT0.Add(time.Hour), mkStatus(mkPeer("berth-node-b", "100.64.0.1"))))
}

func TestPeerWatchSummary(t *testing.T) {
	var w peerWatch
	mk := func(rxb, txb int64) *mesh.Status {
		return mkStatus(
			mkPeer("berth-node-c", "100.64.0.2", derp("berth"), traffic(rxb*0, txb*0)),
			mkPeer("berth-node-b", "100.64.0.1", traffic(10000+rxb, 20000+txb), handshake(peerT0.Add(-42*time.Second))),
		)
	}
	if got := w.summary(peerT0); got != "" {
		t.Fatalf("empty watcher: %q", got)
	}
	w.observe(peerT0, mk(0, 0))
	w.observe(peerT0.Add(10*time.Second), mk(12<<10, 3<<10))
	want := "berth-node-b direct 198.51.100.4:41641 hs=52s rx+12KB tx+3KB; berth-node-c derp berth hs=none rx+0B tx+0B"
	if got := w.summary(peerT0.Add(10 * time.Second)); got != want {
		t.Fatalf("summary\n got %q\nwant %q", got, want)
	}
}

func TestPeerWatchSummaryIsBounded(t *testing.T) {
	var w peerWatch
	var ps []mesh.Peer
	for i := range peerSummaryMax + 5 {
		ps = append(ps, mkPeer(fmt.Sprintf("berth-node-%03d", i), fmt.Sprintf("100.64.1.%d", i)))
	}
	w.observe(peerT0, mkStatus(ps...))
	got := w.summary(peerT0)
	if n := strings.Count(got, ";"); n != peerSummaryMax || !strings.HasSuffix(got, "; +5 more") {
		t.Fatalf("%d separators, tail %q", n, got[len(got)-20:])
	}
}

func TestMeshPeersLoopLogsOnceOnErrors(t *testing.T) {
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var m meshPeers
	go func() {
		defer close(done)
		m.loop(ctx, log, 5*time.Millisecond, func(context.Context) (*mesh.Status, error) {
			if calls.Add(1) == 6 {
				cancel()
			}
			return nil, errors.New("tailscaled down")
		})
	}()
	<-done
	if n := strings.Count(logs.String(), "mesh peer watch: status"); n != 1 {
		t.Fatalf("%d error records in %d calls:\n%s", n, calls.Load(), logs.String())
	}
}

func TestMeshPeersLoopFeedsSummary(t *testing.T) {
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var m meshPeers
	go m.loop(ctx, log, 5*time.Millisecond, func(context.Context) (*mesh.Status, error) {
		return mkStatus(mkPeer("berth-node-b", "100.64.0.1")), nil
	})
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(m.summary(), "berth-node-b direct") {
		if time.Now().After(deadline) {
			t.Fatal("summary never filled")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestMeshPeerStatusWithoutMesh(t *testing.T) {
	a := &agent{}
	if st, err := a.meshPeerStatus(context.Background()); st != nil || err != nil {
		t.Fatalf("st=%v err=%v", st, err)
	}
}
