package vipdns

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sort"
	"sync"
)

// handoffState is what Handoff passes to Restore besides the sockets: per gateway:port the
// network, its name table (VIPs, not secret) and the indexes of its UDP and TCP sockets.
type handoffState struct {
	V         int               `json:"v"`
	Listeners []listenerHandoff `json:"listeners"`
}

type listenerHandoff struct {
	Addr    netip.AddrPort        `json:"addr"`
	Network string                `json:"network"`
	Device  string                `json:"device,omitempty"` // absent from older processes: not bound
	Names   map[string]netip.Addr `json:"names"`
	UDP     int                   `json:"udp"`
	TCP     int                   `json:"tcp"`
}

type fileConn interface {
	File() (*os.File, error)
}

// Handoff stops s without closing its sockets, for an in-place restart (handover.Stash, then
// handover.Exec) that Restore picks up in the next process. Queries that arrive meanwhile wait
// in the sockets' kernel queues (datagrams up to the receive buffer, TCP connections in the
// accept queue) and are answered by the next process. Queries already being answered finish;
// open TCP query connections are closed (clients retry). The returned files are duplicates
// (close-on-exec) the caller owns. s is closed afterwards whatever happens.
func (s *Server) Handoff() (files []*os.File, state []byte, err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, nil, errors.New("vipdns: server closed")
	}
	s.closed = true
	ls := make([]*listener, 0, len(s.listeners))
	for _, l := range s.listeners {
		ls = append(ls, l)
	}
	s.listeners = map[netip.AddrPort]*listener{}
	s.mu.Unlock()
	sort.Slice(ls, func(i, j int) bool { return ls[i].addr.Compare(ls[j].addr) < 0 })

	st := handoffState{V: 1}
	for _, l := range ls {
		uc, ok1 := l.pc.(fileConn)
		tc, ok2 := l.tl.(fileConn)
		if !ok1 || !ok2 {
			continue
		}
		uf, err := uc.File()
		if err != nil {
			s.log.Warn("dns handoff: socket not passed on", "addr", l.addr.String(), "err", err)
			continue
		}
		tf, err := tc.File()
		if err != nil {
			_ = uf.Close()
			s.log.Warn("dns handoff: socket not passed on", "addr", l.addr.String(), "err", err)
			continue
		}
		st.Listeners = append(st.Listeners, listenerHandoff{Addr: l.addr, Device: l.device, Network: *l.network.Load(), Names: *l.names.Load(), UDP: len(files), TCP: len(files) + 1})
		files = append(files, uf, tf)
	}
	// The duplicates keep the sockets open; the servers let go of theirs.
	var wg sync.WaitGroup
	for _, l := range ls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.shutdown()
		}()
	}
	wg.Wait()
	s.cancel()
	state, err = json.Marshal(st)
	if err != nil {
		for _, f := range files {
			_ = f.Close()
		}
		return nil, nil, err
	}
	return files, state, nil
}

// Restore builds a Server from what Handoff passed on (handover.Take): every gateway:port
// answers again on its inherited sockets with the name table it had, until Apply replaces it as
// usual. It takes ownership of files; unused ones are closed. On a malformed state the returned
// Server is empty but usable, and the error says why.
func Restore(cfg Config, files []*os.File, state []byte) (*Server, error) {
	s := New(cfg)
	used := make([]bool, len(files))
	take := func(i int) *os.File {
		if i < 0 || i >= len(files) || used[i] || files[i] == nil {
			return nil
		}
		used[i] = true
		return files[i]
	}
	defer func() {
		for i, f := range files {
			if !used[i] && f != nil {
				_ = f.Close()
			}
		}
	}()
	var st handoffState
	if err := json.Unmarshal(state, &st); err != nil {
		return s, fmt.Errorf("vipdns: restore: %w", err)
	}
	if st.V != 1 {
		return s, fmt.Errorf("vipdns: restore: state version %d", st.V)
	}
	var errs []error
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, lh := range st.Listeners {
		uf, tf := take(lh.UDP), take(lh.TCP)
		var pc net.PacketConn
		var tl net.Listener
		if uf != nil && tf != nil {
			if c, err := net.FilePacketConn(uf); err == nil {
				pc = c
			}
			if l, err := net.FileListener(tf); err == nil {
				tl = l
			}
		}
		for _, f := range []*os.File{uf, tf} {
			if f != nil {
				_ = f.Close()
			}
		}
		ok := pc != nil && tl != nil && s.listeners[lh.Addr] == nil
		if ok {
			ua, uok := pc.LocalAddr().(*net.UDPAddr)
			ta, tok := tl.Addr().(*net.TCPAddr)
			ok = uok && tok && ua.AddrPort() == lh.Addr && ta.AddrPort() == lh.Addr
		}
		if !ok {
			if pc != nil {
				_ = pc.Close()
			}
			if tl != nil {
				_ = tl.Close()
			}
			errs = append(errs, fmt.Errorf("vipdns: restore %s: unusable sockets", lh.Addr))
			continue
		}
		l := s.serve(lh.Addr, lh.Network, normalizeNames(lh.Names), pc, tl)
		l.device = lh.Device // the inherited sockets keep their binding
		s.listeners[lh.Addr] = l
	}
	return s, errors.Join(errs...)
}
