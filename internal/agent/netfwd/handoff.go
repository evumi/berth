package netfwd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sort"
	"time"
)

// MaxHandoffSessions bounds the sessions Handoff passes on; the rest are closed.
const MaxHandoffSessions = 50000

// handoffFDReserve is kept free of handed-over sockets under the descriptor limit, for
// everything else the next process opens before it serves.
const handoffFDReserve = 1024

// handoffState is what Handoff passes to Restore besides the sockets. It never carries Redis
// credentials (RedisSpec.User/Password are not serialized).
type handoffState struct {
	V        int              `json:"v"`
	Routes   []routeHandoff   `json:"routes"`
	Sessions []sessionHandoff `json:"sessions"`
}

type routeHandoff struct {
	Spec     RouteSpec `json:"spec"`
	Listener int       `json:"listener"` // index into the files
	// Master is the Redis master the route was using.
	Master *netip.AddrPort `json:"master,omitempty"`
}

type sessionHandoff struct {
	Route   string          `json:"route"`
	Member  *netip.AddrPort `json:"member,omitempty"`  // Redis: the member it was sent to
	Backend *netip.AddrPort `json:"backend,omitempty"` // ordinary: the backend it was sent to (least_conn)
	Client  int             `json:"client"`
	Server  int             `json:"server"`
	// UpDone: the client's FIN was passed on (client->server ended); DownDone: the server's.
	UpDone   bool `json:"up_done,omitempty"`
	DownDone bool `json:"down_done,omitempty"`
}

type fileListener interface {
	File() (*os.File, error)
}

// Handoff stops f without closing its sockets, for an in-place restart (handover.Stash, then
// handover.Exec) that Restore picks up in the next process. Each route stops accepting (the
// listening socket stays open, so new connections wait in the kernel's accept queue), Redis
// probes stop, and every established session is paused between two reads, with nothing lost
// in between, and passed on with both of its sockets and its half-close state.
//
// The returned files are duplicates (close-on-exec) the caller owns; state indexes into them.
// f is closed afterwards whatever happens: connections that could not be passed on (a route
// whose listener has no File method, a session that did not pause within HandoffWait because
// its peer stopped reading, sessions beyond MaxHandoffSessions or the descriptor limit) are
// closed as Close would.
func (f *Forwarder) Handoff() (files []*os.File, state []byte, err error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, nil, errors.New("netfwd: closed")
	}
	f.closed = true
	routes := make([]*route, 0, len(f.routes))
	for k, r := range f.routes {
		routes = append(routes, r)
		delete(f.routes, k)
	}
	f.mu.Unlock()
	sort.Slice(routes, func(i, j int) bool { return routes[i].key < routes[j].key })

	budget := min(MaxHandoffSessions, max(0, (fdLimit()-handoffFDReserve-len(routes))/2))
	st := handoffState{V: 1}
	lnFile := map[*route]int{}
	for _, r := range routes {
		// Duplicate before closing: the socket outlives the listener's Close.
		if fl, ok := r.ln.(fileListener); ok {
			if lf, err := fl.File(); err == nil {
				lnFile[r] = len(files)
				files = append(files, lf)
			} else {
				f.cfg.Log.Warn("forwarder handoff: listener not passed on", "route", r.key, "err", err)
			}
		}
		r.stopAccepting()
		<-r.serveDone
	}
	// Connections accepted just before are still dialling (or held for a Redis master).
	waitAll(routes, f.t.HandoffWait, func(r *route) { r.setup.Wait() })

	var all []*session
	for _, r := range routes {
		rh := routeHandoff{Spec: r.spec(), Listener: -1}
		if r.redis != nil {
			if a, ok := r.redis.rt.Master(); ok {
				rh.Master = &a
			}
			r.redis.stop()
			spec := *rh.Spec.Redis
			spec.User, spec.Password = "", ""
			rh.Spec.Redis = &spec
		}
		r.mu.Lock()
		r.closed = true // a late registration fails and closes its connection
		for s := range r.sessions {
			all = append(all, s)
		}
		r.mu.Unlock()
		if i, ok := lnFile[r]; ok {
			rh.Listener = i
			st.Routes = append(st.Routes, rh)
		}
	}
	for _, s := range all {
		if _, plain := s.client.(*net.TCPConn); !plain {
			// A TLS session's keys live in this process: it cannot move.
			s.close()
			continue
		}
		s.pause()
	}
	deadline := time.NewTimer(f.t.HandoffWait)
	defer deadline.Stop()
	expired := false
	for _, s := range all {
		if !expired {
			select {
			case <-s.halted:
				continue
			case <-deadline.C:
				expired = true
			}
		}
		select {
		case <-s.halted:
		default:
			// Its peer is not reading: bytes are in flight inside the copy. Closing ends it.
			s.close()
			<-s.halted
		}
	}

	routeOf := map[*session]*route{}
	for _, r := range routes {
		r.mu.Lock()
		for s := range r.sessions {
			routeOf[s] = r
		}
		r.mu.Unlock()
	}
	passed, dropped := 0, 0
	for _, s := range all {
		r := routeOf[s]
		_, hasLn := lnFile[r]
		s.mu.Lock()
		if s.closed || r == nil {
			s.mu.Unlock() // it ended on its own meanwhile
			continue
		}
		_, plain := s.client.(*net.TCPConn)
		ok := hasLn && plain && passed < budget && !(s.upDone && s.downDone)
		var cf, sf *os.File
		if ok {
			var err error
			if cf, err = s.client.(*net.TCPConn).File(); err == nil {
				if sf, err = s.server.File(); err != nil {
					_ = cf.Close()
				}
			}
			ok = err == nil
		}
		up, down := s.upDone, s.downDone
		s.mu.Unlock()
		if !ok {
			dropped++
			s.close()
			continue
		}
		// The duplicates keep the connection open; the originals go.
		s.once.Do(func() {
			_ = s.client.Close()
			_ = s.server.Close()
		})
		sh := sessionHandoff{Route: r.key, Client: len(files), Server: len(files) + 1, UpDone: up, DownDone: down}
		if s.member != nil {
			a := s.member.addr
			sh.Member = &a
		}
		if s.backend.IsValid() {
			a := s.backend
			sh.Backend = &a
		}
		files = append(files, cf, sf)
		st.Sessions = append(st.Sessions, sh)
		passed++
	}
	if dropped > 0 {
		f.cfg.Log.Warn("forwarder handoff: connections closed", "count", dropped)
	}
	state, err = json.Marshal(st)
	if err != nil {
		for _, fl := range files {
			_ = fl.Close()
		}
		return nil, nil, err
	}
	return files, state, nil
}

func waitAll(routes []*route, d time.Duration, wait func(*route)) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, r := range routes {
			wait(r)
		}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

// Restore builds a Forwarder from what Handoff passed on (handover.Take): every route serves
// again on its inherited listener, a Redis route starts from the master in use before (new
// connections are not held while its probes have no credentials yet), and every session
// resumes copying where it paused. It takes ownership of files: those not used are closed, as
// are sessions whose route did not come back. Apply afterwards behaves as usual. On a
// malformed state the returned Forwarder is empty but usable, and the error says why.
func Restore(cfg Config, files []*os.File, state []byte) (*Forwarder, error) {
	f := New(cfg)
	used := make([]bool, len(files))
	take := func(i int) *os.File {
		if i < 0 || i >= len(files) || used[i] || files[i] == nil {
			return nil
		}
		used[i] = true
		return files[i]
	}
	defer func() {
		for i, fl := range files {
			if !used[i] && fl != nil {
				_ = fl.Close()
			}
		}
	}()
	var st handoffState
	if err := json.Unmarshal(state, &st); err != nil {
		return f, fmt.Errorf("netfwd: restore: %w", err)
	}
	if st.V != 1 {
		return f, fmt.Errorf("netfwd: restore: state version %d", st.V)
	}
	var errs []error
	f.mu.Lock()
	listen := map[netip.AddrPort]bool{}
	for _, rh := range st.Routes {
		s := rh.Spec
		lf := take(rh.Listener)
		if lf == nil {
			continue
		}
		ln, err := net.FileListener(lf)
		_ = lf.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("netfwd: restore route %s: %w", s.Key, err))
			continue
		}
		if err := s.validate(); err != nil || f.routes[s.Key] != nil || listen[s.Listen] || !listensOn(ln, s.Listen) {
			_ = ln.Close()
			errs = append(errs, fmt.Errorf("netfwd: restore route %q: unusable", s.Key))
			continue
		}
		listen[s.Listen] = true
		var seed netip.AddrPort
		if rh.Master != nil {
			seed = *rh.Master
		}
		f.routes[s.Key] = f.start(s, ln, seed, nil)
	}
	routes := f.routes
	f.mu.Unlock()

	dropped := 0
	for i, sh := range st.Sessions {
		cf, sf := take(sh.Client), take(sh.Server)
		r := routes[sh.Route]
		var client, server *net.TCPConn
		if cf != nil && sf != nil && r != nil && i < MaxHandoffSessions && !(sh.UpDone && sh.DownDone) &&
			(r.redis == nil) == (sh.Member == nil) {
			client, server = tcpFromFile(cf), tcpFromFile(sf)
		}
		for _, fl := range []*os.File{cf, sf} {
			if fl != nil {
				_ = fl.Close()
			}
		}
		if client == nil || server == nil {
			dropped++
			for _, c := range []*net.TCPConn{client, server} {
				if c != nil {
					_ = c.Close()
				}
			}
			continue
		}
		if !r.resume(client, server, sh) {
			dropped++
		}
	}
	if dropped > 0 {
		f.cfg.Log.Warn("forwarder restore: connections closed", "count", dropped)
	}
	return f, errors.Join(errs...)
}

// resume serves a session handed over by the previous process.
func (r *route) resume(client, server *net.TCPConn, sh sessionHandoff) bool {
	var m *member
	if sh.Member != nil {
		m = &member{addr: *sh.Member}
	}
	s := newSession(client, server, m)
	if sh.Backend != nil && sh.Backend.IsValid() {
		s.backend = *sh.Backend
	}
	s.upDone, s.downDone = sh.UpDone, sh.DownDone
	maxConns := r.spec().MaxConns
	if maxConns <= 0 {
		maxConns = r.f.cfg.MaxConns
	}
	if n := r.active.Add(1); n > int64(maxConns) {
		r.active.Add(-1)
		s.close()
		return false
	}
	if !r.register(s) {
		r.active.Add(-1)
		s.close()
		return false
	}
	if s.upDone || s.downDone {
		// What is left is bounded by FinTimeout again, from now.
		s.closing = true
		src := server
		if s.downDone {
			src = client
		}
		_ = src.SetReadDeadline(time.Now().Add(r.f.t.FinTimeout))
	}
	go func() {
		defer r.active.Add(-1)
		r.run(s)
	}()
	return true
}

func tcpFromFile(fl *os.File) *net.TCPConn {
	c, err := net.FileConn(fl)
	if err != nil {
		return nil
	}
	tc, ok := c.(*net.TCPConn)
	if !ok {
		_ = c.Close()
		return nil
	}
	return tc
}

func listensOn(ln net.Listener, want netip.AddrPort) bool {
	ta, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return false
	}
	got := ta.AddrPort().Addr().Unmap()
	if got.IsUnspecified() && want.Addr().IsUnspecified() {
		return ta.AddrPort().Port() == want.Port() // [::] falls back to 0.0.0.0 without IPv6
	}
	return got == want.Addr().Unmap() && ta.AddrPort().Port() == want.Port()
}
