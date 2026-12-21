package agent

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/mesh"
)

const (
	// peerSilentIntervals is how many consecutive samples must show this node sending and
	// nothing coming back before the peer counts as silent: one is a quiet moment.
	peerSilentIntervals = 2
	// peerStaleHandshake is the age of the last handshake that flags an active peer. WireGuard
	// rekeys about every two minutes while traffic flows.
	peerStaleHandshake = 3 * time.Minute
	// peerSummaryMax bounds the one-line summary of all peers.
	peerSummaryMax = 32
)

// peerEvent is one transition the watcher wants logged.
type peerEvent struct {
	level slog.Level
	msg   string
	attrs []any
}

type peerState struct {
	name, ip string
	basePath string // "direct <addr>" or "derp <region>"; never "offline"
	online   bool
	at       time.Time // time of the previous sample
	rx, tx   int64
	dRx, dTx int64 // growth over the last interval
	hs       time.Time
	active   bool

	silent       int       // consecutive samples that sent and received nothing
	silentSince  time.Time // previous sample time of the first silent sample
	silentTx     int64     // tx growth during the silence so far
	silentLogged bool
	staleLogged  bool
}

// display is the path as logs show it.
func (s *peerState) display() string {
	if !s.online {
		return "offline"
	}
	return s.basePath
}

// peerWatch turns successive `tailscale status` samples into transition events. It is a pure
// state machine: no clock, logger or tailscale in it.
type peerWatch struct {
	peers map[string]*peerState
}

func peerPath(p mesh.Peer) string {
	if p.CurAddr != "" {
		return "direct " + p.CurAddr
	}
	relay := p.Relay
	if relay == "" {
		relay = "none"
	}
	return "derp " + relay
}

func hsAge(now, hs time.Time) string {
	if hs.IsZero() {
		return "none"
	}
	return now.Sub(hs).Round(time.Second).String()
}

// observe records one sample and returns the transitions since the previous one. A peer seen
// for the first time (or again after it vanished) is only baselined.
func (w *peerWatch) observe(now time.Time, st *mesh.Status) []peerEvent {
	if st == nil {
		return nil
	}
	if w.peers == nil {
		w.peers = map[string]*peerState{}
	}
	keys := make([]string, 0, len(st.Peer))
	for k := range st.Peer {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := st.Peer[keys[i]], st.Peer[keys[j]]
		if a.HostName != b.HostName {
			return a.HostName < b.HostName
		}
		return keys[i] < keys[j]
	})
	var evs []peerEvent
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		p := st.Peer[k]
		seen[k] = true
		path := peerPath(p)
		s := w.peers[k]
		if s == nil {
			w.peers[k] = &peerState{
				name: p.HostName, ip: p.IPv4(), basePath: path, online: p.Online, at: now,
				rx: p.RxBytes, tx: p.TxBytes, hs: p.LastHandshake, active: p.Active,
				staleLogged: p.Active && stale(now, p.LastHandshake),
			}
			continue
		}
		s.name, s.ip = p.HostName, p.IPv4()
		id := []any{"peer", s.name, "ip", s.ip}
		if path != s.basePath {
			evs = append(evs, peerEvent{slog.LevelInfo, "mesh peer path changed", append(id, "from", s.basePath, "to", path)})
			s.basePath = path
		}
		// Online is the coordination server's view of the peer, not a measurement of the path.
		if p.Online != s.online {
			if p.Online {
				evs = append(evs, peerEvent{slog.LevelInfo, "mesh peer online again", append(id, "path", path)})
			} else {
				evs = append(evs, peerEvent{slog.LevelWarn, "mesh peer offline", append(id, "path", s.basePath)})
			}
			s.online = p.Online
		}
		s.hs, s.active = p.LastHandshake, p.Active

		if p.RxBytes < s.rx || p.TxBytes < s.tx {
			// tailscaled restarted or the peer's key changed: counters start over.
			s.dRx, s.dTx = 0, 0
			s.silent, s.silentTx, s.silentLogged = 0, 0, false
		} else {
			s.dRx, s.dTx = p.RxBytes-s.rx, p.TxBytes-s.tx
			switch {
			case s.dRx > 0:
				if s.silentLogged {
					evs = append(evs, peerEvent{slog.LevelInfo, "mesh peer receiving again",
						append(id, "path", s.display(), "silent_for", now.Sub(s.silentSince).Round(time.Second))})
				}
				s.silent, s.silentTx, s.silentLogged = 0, 0, false
			case s.dTx > 0:
				if s.silent == 0 {
					s.silentSince, s.silentTx = s.at, 0
				}
				s.silent++
				s.silentTx += s.dTx
				if s.silent >= peerSilentIntervals && p.RxBytes > 0 && !s.silentLogged {
					s.silentLogged = true
					evs = append(evs, peerEvent{slog.LevelWarn, "mesh peer silent: sending, nothing received",
						append(id, "path", s.display(), "tx_bytes", s.silentTx,
							"last_handshake", hsAge(now, p.LastHandshake), "since", s.silentSince.UTC().Format(time.RFC3339Nano))})
				}
			case !s.silentLogged:
				s.silent, s.silentTx = 0, 0 // an idle interval breaks a streak not yet reported
			}
		}
		s.rx, s.tx, s.at = p.RxBytes, p.TxBytes, now

		isStale := p.Active && stale(now, p.LastHandshake)
		switch {
		case isStale && !s.staleLogged:
			evs = append(evs, peerEvent{slog.LevelWarn, "mesh peer handshake stale",
				append(id, "path", s.display(), "last_handshake", hsAge(now, p.LastHandshake))})
		case !isStale && s.staleLogged:
			evs = append(evs, peerEvent{slog.LevelInfo, "mesh peer handshake fresh again",
				append(id, "path", s.display(), "last_handshake", hsAge(now, p.LastHandshake))})
		}
		s.staleLogged = isStale
	}
	for k := range w.peers {
		if !seen[k] {
			delete(w.peers, k)
		}
	}
	return evs
}

func stale(now, hs time.Time) bool {
	return !hs.IsZero() && now.Sub(hs) > peerStaleHandshake
}

func peerBytes(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%dB", n)
	case n < 1<<20:
		return fmt.Sprintf("%dKB", n>>10)
	default:
		return fmt.Sprintf("%dMB", n>>20)
	}
}

// summary is one line for all peers: path, handshake age and the traffic of the last interval.
func (w *peerWatch) summary(now time.Time) string {
	list := make([]*peerState, 0, len(w.peers))
	for _, s := range w.peers {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].name != list[j].name {
			return list[i].name < list[j].name
		}
		return list[i].ip < list[j].ip
	})
	var parts []string
	for i, s := range list {
		if i == peerSummaryMax {
			parts = append(parts, fmt.Sprintf("+%d more", len(list)-peerSummaryMax))
			break
		}
		parts = append(parts, fmt.Sprintf("%s %s hs=%s rx+%s tx+%s",
			s.name, s.display(), hsAge(now, s.hs), peerBytes(s.dRx), peerBytes(s.dTx)))
	}
	return strings.Join(parts, "; ")
}

// meshPeers owns the watcher so the loop that feeds it and the outage diagnostics that read
// it share one value. The zero value is ready to use.
type meshPeers struct {
	mu sync.Mutex
	w  peerWatch
}

// summary is the current one-line view; empty before the first sample.
func (m *meshPeers) summary() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.w.summary(time.Now())
}

// loop samples status every interval until ctx ends and logs the transitions. status returns
// (nil, nil) when there is nothing to sample (no mesh address yet). An error is logged once
// per streak, not every tick.
func (m *meshPeers) loop(ctx context.Context, log *slog.Logger, interval time.Duration, status func(context.Context) (*mesh.Status, error)) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	failing := false
	for {
		sctx, cancel := context.WithTimeout(ctx, interval)
		st, err := status(sctx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			if !failing {
				log.Warn("mesh peer watch: status", "err", err)
			}
			failing = true
		case st != nil:
			failing = false
			now := time.Now()
			m.mu.Lock()
			evs := m.w.observe(now, st)
			m.mu.Unlock()
			for _, e := range evs {
				log.Log(ctx, e.level, e.msg, e.attrs...)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// meshPeerStatus is the loop's status source: tailscaled's view, once this node has a mesh IP.
func (a *agent) meshPeerStatus(ctx context.Context) (*mesh.Status, error) {
	if a.mesh == nil {
		return nil, nil
	}
	if _, ip, _ := a.mesh.snapshot(); ip == "" {
		return nil, nil
	}
	return a.mesh.joiner.Status(ctx)
}
