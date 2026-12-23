package dataplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vipdns"
)

// Bundle names of the dataplane's sockets in a handover: an upgrade of the dataplane binary
// (Stash/Take across its own exec), the migration from an agent that forwarded in-process
// (OpAdopt; netfwd and vipdns are the names that agent stashed them under), and the release
// back to such an agent (OpRelease). The external TLS listeners travel on their own, so an
// agent that predates them never takes one for a plaintext route.
const (
	BundleForwarder = "netfwd"
	BundleDNS       = "vipdns"
	BundleExternal  = "netfwd-ext"
	BundlePublicTCP = "netfwd-pub"
)

// ServerConfig wires a Server.
type ServerConfig struct {
	Version string
	Log     *slog.Logger
	// DNS configures the gateway DNS (upstreams, port; tests use another port).
	DNS vipdns.Config
	// Timing tunes both forwarders (tests).
	Timing netfwd.Timing
	// NotReady, when set, is why the dataplane cannot serve: it still answers Hello (so the
	// agent learns why) and refuses configurations.
	NotReady string
	// Probe, when set and NotReady is not, checks at start that the dataplane can serve. An
	// error is why it cannot, as NotReady is. again says the cause passes on its own (an address
	// that is not configured yet on a node still booting): the probe then runs every ProbeEvery
	// until it passes, and the dataplane serves from then on without a restart.
	Probe func() (again bool, err error)
	// ProbeEvery is the pace of those further probes (default 2 s).
	ProbeEvery time.Duration
	// Stale reports whether the binary on disk differs from the running one (nil: never).
	Stale func() bool
	// Upgrade is called (once, after the answer went out) when the agent asks for an upgrade;
	// nil refuses the operation.
	Upgrade func()
}

// Server is the dataplane: two forwarders (east-west routes and external TLS routes) and the
// gateway DNS, configured over the control socket.
type Server struct {
	cfg     ServerConfig
	log     *slog.Logger
	started time.Time
	local   atomic.Pointer[map[netip.AddrPort]netip.AddrPort]

	// why is the reason the dataplane cannot serve now (nil: it can); probing is whether a
	// failed start-up probe is still being repeated. done ends that loop.
	why      atomic.Pointer[string]
	probing  atomic.Bool
	done     chan struct{}
	doneOnce sync.Once

	mu       sync.Mutex // serializes configuration changes
	fwd      *netfwd.Forwarder
	ext      *netfwd.Forwarder
	pub      *netfwd.Forwarder
	dns      *vipdns.Server
	gen      uint64
	routes   map[string]netfwd.RouteSpec // with credentials, memory only
	extSpecs map[string]netfwd.RouteSpec
	pubSpecs map[string]netfwd.RouteSpec
	nets     map[string]vipdns.Network
	errs     map[string]string // section -> error of its last apply
	restored int               // sessions taken over at start
	released bool
	closed   bool

	upgradeOnce sync.Once
	conns       sync.WaitGroup
	connMu      sync.Mutex
	open        map[*net.UnixConn]bool
}

// NewServer builds a Server. Handed-over sockets (Take) are restored with Restore before it
// serves.
func NewServer(cfg ServerConfig) *Server {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{cfg: cfg, log: cfg.Log, started: time.Now(), routes: map[string]netfwd.RouteSpec{}, extSpecs: map[string]netfwd.RouteSpec{},
		pubSpecs: map[string]netfwd.RouteSpec{}, nets: map[string]vipdns.Network{}, errs: map[string]string{}, open: map[*net.UnixConn]bool{}}
	s.local.Store(&map[netip.AddrPort]netip.AddrPort{})
	if cfg.DNS.Log == nil {
		s.cfg.DNS.Log = cfg.Log
	}
	s.fwd = netfwd.New(s.fwdConfig())
	s.ext = netfwd.New(s.fwdConfig())
	s.pub = netfwd.New(s.fwdConfig())
	s.dns = vipdns.New(s.cfg.DNS)
	s.done = make(chan struct{})
	switch {
	case cfg.NotReady != "":
		s.why.Store(&cfg.NotReady)
	case cfg.Probe != nil:
		if again, err := cfg.Probe(); err != nil {
			why := err.Error()
			s.why.Store(&why)
			if again {
				s.probing.Store(true)
				go s.probeAgain()
			}
		}
	}
	return s
}

// notReady is why the dataplane cannot serve now ("": it can).
func (s *Server) notReady() string {
	if p := s.why.Load(); p != nil {
		return *p
	}
	return ""
}

// probeAgain repeats a start-up probe whose failure passes on its own, until it passes (the
// dataplane is ready from then on), fails for a reason that does not, or the server closes.
// Nothing is configured meanwhile (apply refuses), so the probe has port 53 to itself.
func (s *Server) probeAgain() {
	every := s.cfg.ProbeEvery
	if every <= 0 {
		every = 2 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		again, err := s.cfg.Probe()
		if err == nil {
			s.probing.Store(false)
			s.why.Store(nil)
			s.log.Info("dataplane can serve now", "after", time.Since(s.started).Round(time.Second))
			return
		}
		why := err.Error()
		if s.notReady() != why {
			s.log.Warn("dataplane still cannot serve", "reason", why, "retrying", again)
		}
		s.why.Store(&why)
		if !again {
			s.probing.Store(false)
			return
		}
	}
}

func (s *Server) fwdConfig() netfwd.Config {
	return netfwd.Config{Timing: s.cfg.Timing, Log: s.log, Rewrite: s.rewrite}
}

func (s *Server) rewrite(ap netip.AddrPort) netip.AddrPort {
	if to, ok := (*s.local.Load())[ap]; ok {
		return to
	}
	return ap
}

// Restore takes over a handed-over bundle (BundleForwarder, BundleDNS, BundleExternal): it
// replaces the part with nothing configured yet. It owns files whatever happens.
func (s *Server) Restore(name string, files []*os.File, state []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	closeAll := func() {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}
	if s.closed || s.released {
		closeAll()
		return errors.New("dataplane: closed")
	}
	switch name {
	case BundleForwarder, BundleExternal, BundlePublicTCP:
		cur := s.fwd
		switch name {
		case BundleExternal:
			cur = s.ext
		case BundlePublicTCP:
			cur = s.pub
		}
		if len(cur.Stats()) > 0 {
			closeAll()
			return fmt.Errorf("dataplane: %s already serves routes", name)
		}
		f, err := netfwd.Restore(s.fwdConfig(), files, state)
		cur.Close()
		n := 0
		for _, st := range f.Stats() {
			n += int(st.Active)
		}
		s.restored += n
		switch name {
		case BundleExternal:
			s.ext = f
		case BundlePublicTCP:
			s.pub = f
		default:
			s.fwd = f
		}
		s.log.Info("dataplane: sockets taken over", "bundle", name, "routes", len(f.Stats()), "sessions", n)
		return err
	case BundleDNS:
		if len(s.nets) > 0 {
			closeAll()
			return errors.New("dataplane: DNS already configured")
		}
		d, err := vipdns.Restore(s.cfg.DNS, files, state)
		_ = s.dns.Close()
		s.dns = d
		return err
	}
	closeAll()
	return fmt.Errorf("dataplane: unknown bundle %q", name)
}

// Handoff stops serving without closing the sockets, for an exec of the next dataplane binary
// (Stash each bundle, then handover.Exec). External TLS sessions are closed (their state lives
// in this process); every listener and east-west session goes along.
func (s *Server) Handoff() (map[string][]*os.File, map[string][]byte, error) {
	s.doneOnce.Do(func() { close(s.done) })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	files := map[string][]*os.File{}
	states := map[string][]byte{}
	var errs []error
	for name, h := range map[string]interface {
		Handoff() ([]*os.File, []byte, error)
	}{BundleForwarder: s.fwd, BundleExternal: s.ext, BundlePublicTCP: s.pub, BundleDNS: s.dns} {
		fs, st, err := h.Handoff()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		files[name], states[name] = fs, st
	}
	return files, states, errors.Join(errs...)
}

// Close stops everything and closes every connection (a stop of the dataplane).
func (s *Server) Close() {
	s.doneOnce.Do(func() { close(s.done) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.fwd.Close()
	s.ext.Close()
	s.pub.Close()
	_ = s.dns.Close()
}

// Serve answers control connections on ln until it is closed.
func (s *Server) Serve(ln *net.UnixListener) error {
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				s.conns.Wait()
				return nil
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if err := peerOK(c); err != nil {
			s.log.Warn("dataplane: control connection refused", "err", err)
			_ = c.Close()
			continue
		}
		s.connMu.Lock()
		s.open[c] = true
		s.connMu.Unlock()
		s.conns.Add(1)
		go s.handle(c)
	}
}

// CloseConns ends every control connection (before an exec).
func (s *Server) CloseConns() {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	for c := range s.open {
		_ = c.Close()
	}
}

func (s *Server) handle(c *net.UnixConn) {
	defer s.conns.Done()
	defer func() {
		s.connMu.Lock()
		delete(s.open, c)
		s.connMu.Unlock()
		_ = c.Close()
	}()
	for {
		var req Request
		if err := readFrame(c, &req); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				s.log.Debug("dataplane: control connection", "err", err)
			}
			return
		}
		res := Response{ID: req.ID}
		var after func()
		var send []*os.File
		switch req.Op {
		case OpHello:
			h := s.hello()
			res.Hello = &h
		case OpStatus:
			st := s.status()
			res.Status = &st
		case OpApply:
			if req.Apply == nil {
				res.Err = "apply without a configuration"
				break
			}
			if err := s.apply(req.Apply); err != nil {
				res.Err = err.Error()
			}
		case OpAdopt:
			a := req.Adopt
			if a == nil || a.Files < 0 || a.Files > 2*netfwd.MaxHandoffSessions+4096 || len(a.Present) != a.Files {
				res.Err = "invalid adopt"
				_ = writeFrame(c, res)
				return // the descriptors that may follow cannot be framed any more
			}
			n := 0
			for _, p := range a.Present {
				if p {
					n++
				}
			}
			got, err := recvFiles(c, n, a.Name)
			if err != nil {
				res.Err = err.Error()
				_ = writeFrame(c, res)
				return
			}
			files := make([]*os.File, a.Files)
			k := 0
			for i, p := range a.Present {
				if p {
					files[i] = got[k]
					k++
				}
			}
			if why := s.notReady(); why != "" {
				// The agent keeps HAProxy envproxies on a node whose dataplane cannot serve: the
				// sockets must not be served here behind its back.
				for _, f := range files {
					if f != nil {
						_ = f.Close()
					}
				}
				res.Err = fmt.Errorf("%w: %s", errNotReady, why).Error()
			} else if err := s.Restore(a.Name, files, a.State); err != nil {
				res.Err = err.Error()
			}
		case OpUpgrade:
			if s.cfg.Upgrade == nil {
				res.Err = "upgrade is not available"
				break
			}
			after = func() { s.upgradeOnce.Do(s.cfg.Upgrade) }
		case OpRelease:
			rel, files, err := s.release()
			if err != nil {
				res.Err = err.Error()
				break
			}
			res.Release, send = rel, files
		default:
			res.Err = fmt.Sprintf("unknown op %q", req.Op)
		}
		if err := writeFrame(c, res); err != nil {
			closeFiles(send)
			return
		}
		if len(send) > 0 {
			err := sendFiles(c, send)
			if err == nil && runtime.GOOS == "darwin" {
				// Darwin can reset TCP sessions whose last descriptors are still
				// in transit via SCM_RIGHTS. Release succeeds only once. Keep our
				// copies until the agent closes this channel after taking them.
				_ = c.SetReadDeadline(time.Now().Add(requestTimeout))
				defer closeFiles(send)
				continue
			}
			closeFiles(send)
			if err != nil {
				s.log.Warn("dataplane: release: descriptors not passed on", "err", err)
				return
			}
		}
		if after != nil {
			after()
			return
		}
	}
}

func closeFiles(files []*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}

func (s *Server) hello() Hello {
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	why := s.notReady()
	h := Hello{Protocol: Protocol, Version: s.cfg.Version, PID: os.Getpid(), Ready: why == "", Reason: why,
		Retrying: why != "" && s.probing.Load(), Started: s.started, Generation: gen, PublicTCP: true}
	if s.cfg.Stale != nil {
		h.Stale = s.cfg.Stale()
	}
	return h
}

func (s *Server) status() Status {
	st := Status{Hello: s.hello()}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.fwd.Stats() {
		st.Routes++
		st.Sessions += r.Active
	}
	for _, r := range s.ext.Stats() {
		st.External++
		st.Sessions += r.Active
		st.ExtActive += r.Active
	}
	for _, r := range s.pub.Stats() {
		st.PublicTCP++
		st.Sessions += r.Active
		st.PublicTCPActive += r.Active
	}
	st.Networks = len(s.nets)
	for _, k := range []string{"routes", "dns", "external", "public_tcp"} {
		if e := s.errs[k]; e != "" {
			st.Errors = append(st.Errors, k+": "+e)
		}
	}
	st.Restored = s.restored
	return st
}

// apply replaces the sections the request carries.
func (s *Server) apply(a *ApplyRequest) error {
	if why := s.notReady(); why != "" {
		return fmt.Errorf("%w: %s", errNotReady, why)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.released {
		return errors.New("dataplane: stopping")
	}
	if a.Generation < s.gen {
		return nil // an older agent process: the newer configuration stays
	}
	s.gen = a.Generation
	var errs []error
	note := func(section string, err error) {
		if err != nil {
			s.errs[section] = err.Error()
			errs = append(errs, err)
		} else {
			delete(s.errs, section)
		}
	}
	if a.Local != nil {
		m := map[netip.AddrPort]netip.AddrPort{}
		for k, v := range *a.Local {
			if k.IsValid() && v.IsValid() {
				m[k] = v
			}
		}
		s.local.Store(&m)
	}
	if a.Routes != nil {
		specs := mergeSecrets(*a.Routes, s.routes)
		note("routes", s.fwd.Apply(specs))
		s.routes = byKey(specs)
	}
	if a.DNS != nil {
		nets := toNets(*a.DNS)
		note("dns", s.dns.Apply(nets))
		s.nets = nets
	}
	if a.External != nil {
		specs := mergeSecrets(*a.External, s.extSpecs)
		for i := range specs {
			if specs[i].TLS == nil {
				specs[i].TLS = &netfwd.TLSSpec{} // an external route always terminates TLS
			}
		}
		note("external", s.ext.Apply(specs))
		s.extSpecs = byKey(specs)
	}
	if a.PublicTCP != nil {
		specs := make([]netfwd.RouteSpec, 0, len(*a.PublicTCP))
		for _, r := range *a.PublicTCP {
			sp := toSpec(r)
			sp.TLS = nil
			sp.Redis = nil
			sp.CloseSessionsOnRemove = true
			specs = append(specs, sp)
		}
		note("public_tcp", s.pub.Apply(specs))
		s.pubSpecs = byKey(specs)
	}
	return errors.Join(errs...)
}

// mergeSecrets converts routes, keeping the Redis credentials and TLS certificate a route
// already has when the request carries none (an agent restarted from its stripped state).
func mergeSecrets(in []Route, prev map[string]netfwd.RouteSpec) []netfwd.RouteSpec {
	out := make([]netfwd.RouteSpec, 0, len(in))
	for _, r := range in {
		sp := toSpec(r)
		p, ok := prev[sp.Key]
		if ok && sp.Redis != nil && p.Redis != nil && sp.Redis.Password == "" && p.Redis.Password != "" {
			sp.Redis.User, sp.Redis.Password = p.Redis.User, p.Redis.Password
		}
		if ok && sp.TLS != nil && p.TLS != nil && len(sp.TLS.KeyPEM) == 0 && len(p.TLS.KeyPEM) > 0 {
			sp.TLS.CertPEM, sp.TLS.KeyPEM = p.TLS.CertPEM, p.TLS.KeyPEM
		}
		out = append(out, sp)
	}
	return out
}

func byKey(specs []netfwd.RouteSpec) map[string]netfwd.RouteSpec {
	m := make(map[string]netfwd.RouteSpec, len(specs))
	for _, sp := range specs {
		m[sp.Key] = sp
	}
	return m
}

// release hands the east-west listeners, sessions and DNS sockets back for an agent that
// forwards in-process (a rollback): it stops serving them and returns the bundles whose
// descriptors follow the answer. The external TLS routes close: such an agent serves the port
// through HAProxy again.
func (s *Server) release() ([]AdoptRequest, []*os.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.released {
		return nil, nil, errors.New("dataplane: stopping")
	}
	s.released = true
	s.ext.Close()
	s.pub.Close()
	var out []AdoptRequest
	var all []*os.File
	for _, part := range []struct {
		name string
		h    interface {
			Handoff() ([]*os.File, []byte, error)
		}
	}{{BundleForwarder, s.fwd}, {BundleDNS, s.dns}} {
		fs, st, err := part.h.Handoff()
		if err != nil {
			s.log.Warn("dataplane: release", "bundle", part.name, "err", err)
			continue
		}
		a := AdoptRequest{Name: part.name, State: st, Files: len(fs), Present: make([]bool, len(fs))}
		for i, f := range fs {
			if f != nil {
				a.Present[i] = true
				all = append(all, f)
			}
		}
		out = append(out, a)
	}
	return out, all, nil
}

// RouteKeys lists the served route keys (tests, logs).
func (s *Server) RouteKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, st := range append(append(s.fwd.Stats(), s.ext.Stats()...), s.pub.Stats()...) {
		out = append(out, st.Key)
	}
	sort.Strings(out)
	return out
}

// ListenSocket opens the control socket at path (mode 0600). A socket file left by a dataplane
// that is gone is replaced; one that still answers means a dataplane runs already.
func ListenSocket(path string) (*net.UnixListener, error) {
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = c.Close()
		return nil, fmt.Errorf("dataplane: another dataplane answers on %s", path)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("dataplane: %s exists and is not a socket", path)
		}
		_ = os.Remove(path)
	}
	old := umask(0o177)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// wait for a context or a channel.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func joinLines(es []string) string { return strings.Join(es, "; ") }
