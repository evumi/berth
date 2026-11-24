package configsrv

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"time"
)

// The KV read port (BERTH_KV_READ_URL, docs/PLATFORM-SERVICES.md "Nearby reads"): a second TCP
// listener on every environment gateway that forwards a new connection to a member of the node's
// KV cell, nearest the node first, whatever its role. Nothing is parsed and no probe runs: the
// client authenticates as its environment's ACL user, a replica refuses writes itself
// (READONLY), and a read may lag the primary. A member that does not answer a dial is skipped
// for readDownFor so the next connection does not wait for it again; a member that stops
// answering later ends the connections it holds like any TCP peer (the client reconnects to the
// next one). The primary is among the members and answers writes if the nearest member is the
// primary, which is why the endpoint is documented as read-only by convention, not enforced.

const (
	readDialTimeout = 3 * time.Second
	readDownFor     = 5 * time.Second
)

func (s *Server) listenKVReadLocked(network, gw string) {
	if s.cfg.KVReadPort <= 0 || s.kvReadListeners[gw] != nil {
		return
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(gw, strconv.Itoa(s.cfg.KVReadPort)))
	if err != nil {
		s.failed[network] = "kv read proxy: " + err.Error()
		s.cfg.Log.Warn("kv read listener", "network", network, "addr", gw, "err", err)
		return
	}
	s.kvReadListeners[gw] = ln
	go s.acceptKV(ln, network, true)
}

// KVReadURL is host:port of the KV read port on a network ("" when nothing listens there).
func (s *Server) KVReadURL(network string) string {
	if s.cfg.KVReadPort <= 0 {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, g := range s.netGWs[network] {
		if a, err := netip.ParseAddr(g); err == nil && a.Is4() && s.kvReadListeners[g] != nil {
			return net.JoinHostPort(g, strconv.Itoa(s.cfg.KVReadPort))
		}
	}
	for _, g := range s.netGWs[network] {
		if s.kvReadListeners[g] != nil {
			return net.JoinHostPort(g, strconv.Itoa(s.cfg.KVReadPort))
		}
	}
	return ""
}

// readAddrs are the addresses a read connection may use, in order: the members dialable from
// this node (a loopback address only on its own node), else the read backend alone.
func (a *kvEntry) readAddrs(nodeID string) []string {
	var out []string
	for _, m := range a.readMembers {
		if m.addr.Addr().IsLoopback() && m.node != nodeID {
			continue
		}
		out = append(out, m.addr.String())
	}
	if len(out) == 0 && len(a.readMembers) == 0 && a.readBackend != "" {
		out = append(out, a.readBackend)
	}
	return out
}

func (a *kvEntry) sameRead(b *kvEntry) bool {
	if len(a.readMembers) != len(b.readMembers) {
		return false
	}
	if len(a.readMembers) == 0 {
		return a.readBackend == b.readBackend
	}
	// Order is the panel's nearness ranking: a different order alone changes nothing for the
	// connections that are open, only for the next one.
	set := map[redisMember]int{}
	for _, m := range a.readMembers {
		set[m]++
	}
	for _, m := range b.readMembers {
		if set[m] == 0 {
			return false
		}
		set[m]--
	}
	return true
}

// connectRead dials the first member that answers.
func (s *Server) connectRead(kv *kvEntry) (net.Conn, bool) {
	addrs := kv.readAddrs(s.cfg.NodeID)
	now := time.Now()
	s.mu.Lock()
	if s.readDown == nil {
		s.readDown = map[string]time.Time{}
	}
	var live []string
	for _, a := range addrs {
		if until, ok := s.readDown[a]; !ok || !now.Before(until) {
			live = append(live, a)
		}
	}
	s.mu.Unlock()
	if len(live) == 0 {
		live = addrs // all of them failed recently: try again rather than refuse
	}
	for _, a := range live {
		ctx, cancel := context.WithTimeout(context.Background(), readDialTimeout)
		c, err := s.dialKV(ctx, a)
		cancel()
		if err == nil {
			s.mu.Lock()
			delete(s.readDown, a)
			s.mu.Unlock()
			return c, true
		}
		s.cfg.Log.Debug("kv read dial", "member", a, "err", err)
		s.mu.Lock()
		s.readDown[a] = time.Now().Add(readDownFor)
		s.mu.Unlock()
	}
	return nil, false
}
