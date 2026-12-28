// Package vipdns answers DNS for per-(environment, service) virtual IPs on each
// environment bridge gateway and forwards every other name to host resolvers.
//
// Containers list the gateway as their first nameserver, so Docker's embedded DNS
// sends names it cannot answer (services without a local container) here.
package vipdns

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/miekg/dns"
)

const (
	udpBufSize       = 4096
	tcpConnDeadline  = 10 * time.Second
	maxTCPConns      = 64
	defaultPort      = 53
	defaultTimeout   = 2 * time.Second
	defaultInflight  = 512
	defaultTTL       = 5
	shutdownDeadline = 5 * time.Second
)

// The socket side of a bridge binding, as variables so that a test can stand in for the
// kernel where there is no SO_BINDTODEVICE.
var (
	bindDevice    = bindToDevice
	socketIfIndex = boundIfIndex
	// deviceIndices snapshots every interface name -> ifindex in a single net.Interfaces call
	// (one Linux RTM_GETLINK dump) so Apply checks N bridges in O(N) instead of O(N^2).
	deviceIndices = func() (map[string]int, error) {
		ifs, err := net.Interfaces()
		if err != nil {
			return nil, err
		}
		out := make(map[string]int, len(ifs))
		for _, ifi := range ifs {
			if ifi.Name != "" {
				if _, exists := out[ifi.Name]; !exists {
					out[ifi.Name] = ifi.Index
				}
			}
		}
		return out, nil
	}
)

// maxPooledInflight bounds the forward pool that grows with the number of networks: each
// forward holds a socket and a goroutine, and the host resolvers see them all.
const maxPooledInflight = 2048

// tcpWriteTimeout bounds one answer written to a TCP client; a variable only for tests.
var tcpWriteTimeout = 2 * time.Second

// SearchDomain sends libc/c-ares lookups to the agent before Docker can answer
// a retired proxy's network alias with its 600-second TTL.
const SearchDomain = "agent.berth.internal"

// Network is one environment bridge network: where the server listens and the names it answers there.
type Network struct {
	// Gateways are the IPv4 addresses to listen on (others ignored): the bridge's gateways, or
	// the network's own DNS address where the engine's DNS holds the gateways (Podman).
	Gateways []netip.Addr
	// Device is the interface whose packets the listeners take ("" = any): the bridge, or the
	// interface that has the address when only the engine's DNS on the host asks it.
	Device string
	Names  map[string]netip.Addr // lower-case FQDN-less names ("redis", "redis.prod.berth.internal") -> IPv4 VIP
}

// Config configures a Server. Zero values select the documented defaults.
type Config struct {
	Port           int             // default 53
	Upstreams      func() []string // host:port resolvers for other names; nil/empty: SERVFAIL
	ForwardTimeout time.Duration   // per upstream attempt, default 2s
	// MaxInflight is the concurrent forwards, beyond which a query gets SERVFAIL at once. Unset
	// (the default), the limit is 512 or MaxInflightPerNetwork per applied network if that is
	// more, up to 2048: a listener knows its network, not the organization that owns it, so a
	// share per organization is not possible and every network instead keeps its own slots
	// whatever the others do. Set, it is a fixed limit.
	MaxInflight int
	// MaxInflightPerNetwork bounds one environment's concurrent forwards (default 64), so one
	// tenant flooding its gateway cannot use up the shared pool.
	MaxInflightPerNetwork int
	TTL                   uint32 // default 5
	Log                   *slog.Logger
}

// Server serves the VIP names of every applied network on its gateways.
type Server struct {
	cfg Config
	log *slog.Logger
	// active forwards and their limit (see Config.MaxInflight); poolGrows: the limit follows the
	// number of networks.
	active    atomic.Int64
	limit     atomic.Int64
	poolGrows bool
	udpClient *dns.Client
	tcpClient *dns.Client
	cache     *dnsCache
	udpPool   *udpConnPool

	ctx    context.Context // cancelled by Close so pending forwards stop
	cancel context.CancelFunc

	mu        sync.Mutex
	closed    bool
	listeners map[netip.AddrPort]*listener
	// netInflight: per-network forward slots (MaxInflightPerNetwork), by network name.
	netInflight map[string]chan struct{}
	// netSlotsSnap is an immutable read-mostly snapshot of netInflight for lock-free lookups.
	netSlotsSnap atomic.Pointer[map[string]chan struct{}]
}

// listener is one gateway:port with its UDP and TCP servers.
type listener struct {
	addr    netip.AddrPort
	device  string // SO_BINDTODEVICE of both sockets; guarded by Server.mu
	network atomic.Pointer[string]
	names   atomic.Pointer[map[string]netip.Addr]
	udp     *dns.Server
	tcp     *dns.Server
	pc      net.PacketConn // the sockets under udp and tcp, for Handoff
	tl      net.Listener
}

// New returns a Server with nothing listening until Apply.
func New(cfg Config) *Server {
	if cfg.Port == 0 {
		cfg.Port = defaultPort
	}
	if cfg.ForwardTimeout <= 0 {
		cfg.ForwardTimeout = defaultTimeout
	}
	poolGrows := cfg.MaxInflight <= 0
	if poolGrows {
		cfg.MaxInflight = defaultInflight
	}
	if cfg.MaxInflightPerNetwork <= 0 {
		cfg.MaxInflightPerNetwork = min(64, cfg.MaxInflight)
	}
	if cfg.TTL == 0 {
		cfg.TTL = defaultTTL
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:       cfg,
		log:       log.With("component", "vipdns"),
		poolGrows: poolGrows,
		udpClient: &dns.Client{Net: "udp", Timeout: cfg.ForwardTimeout, UDPSize: udpBufSize},
		tcpClient: &dns.Client{Net: "tcp", Timeout: cfg.ForwardTimeout},
		cache:     newDNSCache(nil),
		udpPool:   newUDPConnPool(),
		ctx:       ctx,
		cancel:    cancel,
		listeners: map[netip.AddrPort]*listener{},
	}
	s.limit.Store(int64(cfg.MaxInflight))
	return s
}

// sizePoolLocked sets the forward limit for the applied networks, so that one network using
// all of its own slots never leaves another without any.
func (s *Server) sizePoolLocked(networks int) {
	if s.poolGrows {
		s.limit.Store(int64(min(maxPooledInflight, max(s.cfg.MaxInflight, networks*s.cfg.MaxInflightPerNetwork))))
	}
}

// Apply replaces the served set: it opens UDP and TCP listeners on every
// gateway:Port of every network and closes the ones no longer wanted. Name
// tables are swapped atomically per listener. The returned error names the
// listeners that failed; the others keep working.
func (s *Server) Apply(nets map[string]Network) error {
	type want struct {
		network string
		device  string
		names   map[string]netip.Addr
	}
	wanted := map[netip.AddrPort]want{}
	var errs []error
	// Sorted so a gateway claimed by two networks fails deterministically.
	netNames := make([]string, 0, len(nets))
	for n := range nets {
		netNames = append(netNames, n)
	}
	sort.Strings(netNames)
	for _, netName := range netNames {
		n := nets[netName]
		names := normalizeNames(n.Names)
		for _, gw := range n.Gateways {
			gw = gw.Unmap()
			if !gw.Is4() {
				continue
			}
			ap := netip.AddrPortFrom(gw, uint16(s.cfg.Port))
			if prev, dup := wanted[ap]; dup && prev.network != netName {
				errs = append(errs, fmt.Errorf("vipdns: %s claimed by networks %q and %q", ap, prev.network, netName))
				continue
			}
			wanted[ap] = want{network: netName, device: n.Device, names: names}
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("vipdns: server closed")
	}
	var stale []*listener
	for ap, l := range s.listeners {
		if _, ok := wanted[ap]; !ok {
			stale = append(stale, l)
			delete(s.listeners, ap)
		}
	}
	var ifaces ifIndexSnapshot // lazy single net.Interfaces snapshot per Apply pass
	for ap, w := range wanted {
		if l, ok := s.listeners[ap]; ok {
			if l.device != w.device || l.movedTo(w.device, &ifaces) {
				// Restored from a process that did not bind, the bridge name changed, or the
				// bridge was recreated: rebinding in place keeps the sockets and their queued
				// queries.
				if err := l.bind(w.device); err != nil {
					errs = append(errs, fmt.Errorf("vipdns: bind %s to %q (network %q): %w", ap, w.device, w.network, err))
				}
			}
			l.network.Store(&w.network)
			l.names.Store(&w.names)
			continue
		}
		l, err := s.open(ap, w.device, w.network, w.names)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s.listeners[ap] = l
	}
	// Slots of networks that are gone (preview environments come and go); a forward still
	// running releases into the dropped channel.
	if s.netInflight == nil && len(nets) > 0 {
		s.netInflight = map[string]chan struct{}{}
	}
	slotsChanged := false
	for name := range nets {
		if _, ok := s.netInflight[name]; !ok {
			s.netInflight[name] = make(chan struct{}, s.cfg.MaxInflightPerNetwork)
			slotsChanged = true
		}
	}
	for name := range s.netInflight {
		if _, ok := nets[name]; !ok {
			delete(s.netInflight, name)
			slotsChanged = true
		}
	}
	if slotsChanged {
		s.publishNetSlotsLocked()
	}
	s.sizePoolLocked(len(nets))
	s.mu.Unlock()

	for _, l := range stale {
		l.shutdown()
	}
	return errors.Join(errs...)
}

// Close stops every listener and waits for in-flight queries to finish.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ls := s.listeners
	s.listeners = map[netip.AddrPort]*listener{}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, l := range ls {
		wg.Go(func() {
			l.shutdown()
		})
	}
	// Give answered-locally queries their chance first, then abort forwards.
	wg.Wait()
	s.cancel()
	s.udpPool.close()
	return nil
}

func normalizeNames(in map[string]netip.Addr) map[string]netip.Addr {
	out := make(map[string]netip.Addr, len(in))
	for name, ip := range in {
		ip = ip.Unmap()
		if !ip.Is4() {
			continue
		}
		out[canonical(name)] = ip
	}
	return out
}

func canonical(name string) string {
	if len(name) > 0 && name[len(name)-1] == '.' {
		name = name[:len(name)-1]
	}
	for i := 0; i < len(name); i++ {
		if name[i] >= 'A' && name[i] <= 'Z' {
			return strings.ToLower(name)
		}
	}
	return name
}

func (s *Server) open(ap netip.AddrPort, device, network string, names map[string]netip.Addr) (*listener, error) {
	addr := ap.String()
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		if device == "" {
			return nil
		}
		return bindDevice(c, device)
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", addr)
	if err != nil {
		return nil, fmt.Errorf("vipdns: listen udp %s (network %q): %w", addr, network, err)
	}
	tl, err := lc.Listen(context.Background(), "tcp4", addr)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("vipdns: listen tcp %s (network %q): %w", addr, network, err)
	}
	l := s.serve(ap, network, names, pc, tl)
	l.device = device
	return l, nil
}

// ifIndexSnapshot loads the host's interface table at most once per Apply pass.
type ifIndexSnapshot struct {
	loaded bool
	byName map[string]int
}

func (snap *ifIndexSnapshot) lookup(device string) (int, bool) {
	if !snap.loaded {
		snap.loaded = true
		if byName, err := deviceIndices(); err == nil {
			snap.byName = byName
		}
	}
	idx, ok := snap.byName[device]
	return idx, ok
}

// movedTo reports whether l's sockets are bound to something other than the interface device
// has now. A bridge removed and recreated under the same name (the engine names it after the
// network) gets a new index, and a socket still bound to the old one never sees a packet again.
// A socket whose binding cannot be read counts as moved: binding again is harmless.
func (l *listener) movedTo(device string, snap *ifIndexSnapshot) bool {
	if device == "" {
		return false
	}
	want, ok := snap.lookup(device)
	if !ok {
		return false // no such bridge now; the reconcile that sees it come back binds
	}
	for _, c := range []any{l.pc, l.tl} {
		sc, ok := c.(syscall.Conn)
		if !ok {
			return false
		}
		raw, err := sc.SyscallConn()
		if err != nil {
			return false
		}
		if got, err := socketIfIndex(raw); err != nil || got != want {
			return true
		}
	}
	return false
}

// bind sets SO_BINDTODEVICE on both sockets of l.
func (l *listener) bind(device string) error {
	for _, c := range []any{l.pc, l.tl} {
		sc, ok := c.(syscall.Conn)
		if !ok {
			return errors.New("not a socket")
		}
		raw, err := sc.SyscallConn()
		if err != nil {
			return err
		}
		if err := bindDevice(raw, device); err != nil {
			return err
		}
	}
	l.device = device
	return nil
}

// serve answers on sockets opened by open or handed over by the previous process (Restore).
func (s *Server) serve(ap netip.AddrPort, network string, names map[string]netip.Addr, pc net.PacketConn, tl net.Listener) *listener {
	addr := ap.String()
	l := &listener{addr: ap, pc: pc, tl: tl}
	l.network.Store(&network)
	l.names.Store(&names)

	accept := func(dh dns.Header) dns.MsgAcceptAction {
		// Responses are never valid input; everything else is answered or forwarded.
		if dh.Bits&(1<<15) != 0 {
			return dns.MsgIgnore
		}
		return dns.MsgAccept
	}
	l.udp = &dns.Server{
		PacketConn:    pc,
		Handler:       s.handler(l, false),
		UDPSize:       udpBufSize,
		MsgAcceptFunc: accept,
	}
	l.tcp = &dns.Server{
		Listener:      newLimitListener(tl, maxTCPConns),
		Handler:       s.handler(l, true),
		ReadTimeout:   tcpConnDeadline,
		IdleTimeout:   func() time.Duration { return tcpConnDeadline },
		MsgAcceptFunc: accept,
	}
	// Wait until both servers are marked started, otherwise an early Shutdown fails.
	for _, srv := range []*dns.Server{l.udp, l.tcp} {
		started := make(chan struct{})
		srv.NotifyStartedFunc = func() { close(started) }
		go func() {
			if err := srv.ActivateAndServe(); err != nil {
				s.log.Warn("dns listener stopped", "addr", addr, "err", err)
			}
		}()
		<-started
	}
	s.log.Info("dns listener started", "addr", addr, "network", network)
	return l
}

func (l *listener) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownDeadline)
	defer cancel()
	_ = l.udp.ShutdownContext(ctx)
	_ = l.tcp.ShutdownContext(ctx)
}

func (s *Server) handler(l *listener, tcp bool) dns.Handler {
	return dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		resp := s.resolve(l, req, tcp)
		if !tcp {
			resp.Truncate(clientUDPSize(req))
		}
		if err := w.WriteMsg(resp); err != nil {
			if s.log.Enabled(s.ctx, slog.LevelDebug) {
				s.log.Debug("dns write failed", "addr", l.addr.String(), "err", err)
			}
		}
	})
}

func clientUDPSize(req *dns.Msg) int {
	if opt := req.IsEdns0(); opt != nil && int(opt.UDPSize()) > dns.MinMsgSize {
		return min(int(opt.UDPSize()), udpBufSize)
	}
	return dns.MinMsgSize
}

func (s *Server) resolve(l *listener, req *dns.Msg, tcp bool) *dns.Msg {
	// Only plain queries with one question are answered or relayed: an UPDATE, NOTIFY or a
	// message with several questions from a container never reaches the host's resolvers.
	if req.Opcode != dns.OpcodeQuery {
		return refuse(req, dns.RcodeNotImplemented)
	}
	if len(req.Question) != 1 {
		return refuse(req, dns.RcodeFormatError)
	}
	network := *l.network.Load()
	q := req.Question[0]
	name := canonical(q.Name)
	lookup, searched := strings.CutSuffix(name, "."+SearchDomain)
	if !searched {
		lookup = name
	}
	if q.Qclass == dns.ClassINET {
		names := *l.names.Load()
		// A name registered in its search-domain form answers that form only: the bare name
		// stays the engine's (a sibling with a container on this node).
		ip, ok := names[name]
		if !ok && searched {
			ip, ok = names[lookup]
		}
		if ok {
			if s.log.Enabled(s.ctx, slog.LevelDebug) {
				s.log.Debug("dns answer", "network", network, "name", q.Name, "type", dns.TypeToString[q.Qtype])
			}
			return s.answer(req, ip)
		}
	}
	if searched || name == SearchDomain {
		// An unknown search candidate must fall back to its original name. Never send
		// these private names to public resolvers or accept an upstream wildcard answer.
		r := refuse(req, dns.RcodeNameError)
		r.Authoritative, r.RecursionAvailable = true, true
		return r
	}
	if s.log.Enabled(s.ctx, slog.LevelDebug) {
		s.log.Debug("dns forward", "network", network, "name", q.Name)
	}
	return s.forwardCanonical(req, name, tcp, network)
}

func refuse(req *dns.Msg, rcode int) *dns.Msg {
	m := new(dns.Msg)
	m.SetRcode(req, rcode)
	return m
}

func (s *Server) publishNetSlotsLocked() {
	snap := make(map[string]chan struct{}, len(s.netInflight))
	for k, v := range s.netInflight {
		snap[k] = v
	}
	s.netSlotsSnap.Store(&snap)
}

// netSlots is network's forward semaphore.
func (s *Server) netSlots(network string) chan struct{} {
	if snap := s.netSlotsSnap.Load(); snap != nil {
		if ch := (*snap)[network]; ch != nil {
			return ch
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.netInflight == nil {
		s.netInflight = map[string]chan struct{}{}
	}
	ch := s.netInflight[network]
	if ch == nil {
		ch = make(chan struct{}, s.cfg.MaxInflightPerNetwork)
		s.netInflight[network] = ch
		s.publishNetSlotsLocked()
	}
	return ch
}

func (s *Server) answer(req *dns.Msg, ip netip.Addr) *dns.Msg {
	m := new(dns.Msg)
	m.SetReply(req)
	m.Authoritative = true
	m.RecursionAvailable = true
	if opt := req.IsEdns0(); opt != nil {
		if opt.Version() != 0 {
			m.SetRcode(req, dns.RcodeBadVers)
			m.SetEdns0(udpBufSize, opt.Do())
			return m
		}
		m.SetEdns0(udpBufSize, opt.Do())
	}
	q := req.Question[0]
	// Other types get NOERROR/NODATA so clients do not fall through to a server that says NXDOMAIN.
	if q.Qtype == dns.TypeA {
		m.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: s.cfg.TTL},
			A:   ip.AsSlice(),
		}}
	}
	return m
}

func (s *Server) forward(req *dns.Msg, tcp bool, network string) *dns.Msg {
	name := ""
	if len(req.Question) > 0 {
		name = canonical(req.Question[0].Name)
	}
	return s.forwardCanonical(req, name, tcp, network)
}

func (s *Server) forwardCanonical(req *dns.Msg, canonicalName string, tcp bool, network string) *dns.Msg {
	var upstreams []string
	if s.cfg.Upstreams != nil {
		upstreams = s.cfg.Upstreams()
	}
	if len(upstreams) == 0 {
		return servfail(req)
	}
	cacheable := s.cache != nil && len(req.Question) == 1 && !req.CheckingDisabled
	var key dnsCacheKey
	if cacheable {
		q := req.Question[0]
		do := false
		if opt := req.IsEdns0(); opt != nil {
			do = opt.Do()
		}
		key = dnsCacheKey{
			qname:       canonicalName,
			qtype:       q.Qtype,
			qclass:      q.Qclass,
			do:          do,
			upstreamsFP: fingerprintUpstreams(upstreams),
		}
		if hit := s.cache.get(key, req); hit != nil {
			return hit
		}
		s.cache.misses.Add(1)
		f, lead := s.cache.joinFlight(key)
		if !lead {
			timer := time.NewTimer(s.cfg.ForwardTimeout)
			select {
			case <-f.done:
				timer.Stop()
				if f.msg != nil {
					return adaptCachedMsg(f.msg, req, 0)
				}
			case <-s.ctx.Done():
				timer.Stop()
				return servfail(req)
			case <-timer.C:
				return servfail(req)
			}
			// Leader failed or returned non-cacheable/truncated reply: fall through to own attempt.
			return s.forwardUpstream(req, tcp, network, upstreams)
		}
		var leaderResp *dns.Msg
		defer func() { s.cache.finishFlight(key, f, leaderResp) }()
		resp := s.forwardUpstream(req, tcp, network, upstreams)
		if resp != nil && !resp.Truncated && (resp.Rcode == dns.RcodeSuccess || resp.Rcode == dns.RcodeNameError) {
			leaderResp = resp
			s.cache.put(key, resp)
		}
		return resp
	}
	return s.forwardUpstream(req, tcp, network, upstreams)
}

func (s *Server) forwardUpstream(req *dns.Msg, tcp bool, network string, upstreams []string) *dns.Msg {
	per := s.netSlots(network)
	select {
	case per <- struct{}{}:
		defer func() { <-per }()
	default:
		if s.log.Enabled(s.ctx, slog.LevelDebug) {
			s.log.Debug("dns forward limit of the network reached", "network", network)
		}
		return servfail(req)
	}
	if s.active.Add(1) > s.limit.Load() {
		s.active.Add(-1)
		if s.log.Enabled(s.ctx, slog.LevelDebug) {
			s.log.Debug("dns forward limit reached")
		}
		return servfail(req)
	}
	defer s.active.Add(-1)
	var truncated *dns.Msg
	for _, up := range upstreams {
		if s.ctx.Err() != nil {
			break
		}
		resp, err := s.exchange(req, up, tcp)
		if err != nil {
			if s.log.Enabled(s.ctx, slog.LevelDebug) {
				s.log.Debug("dns upstream failed", "upstream", up, "err", err)
			}
			continue
		}
		if resp.Truncated && !tcp {
			// UDP was truncated and TCP failed; keep it in case nothing better comes.
			if truncated == nil {
				truncated = resp
			}
			continue
		}
		if resp.Rcode == dns.RcodeServerFailure || resp.Rcode == dns.RcodeRefused {
			continue
		}
		resp.Id = req.Id
		return resp
	}
	if truncated != nil {
		truncated.Id = req.Id
		return truncated
	}
	return servfail(req)
}

// exchange asks one upstream: pooled UDP first, TCP for TCP clients and truncated UDP replies.
func (s *Server) exchange(req *dns.Msg, upstream string, tcp bool) (*dns.Msg, error) {
	if !tcp {
		resp, err := s.exchangeUDP(req, upstream)
		if err != nil || !resp.Truncated {
			return resp, err
		}
		if full, err := s.exchangeOnce(s.tcpClient, req, upstream); err == nil {
			return full, nil
		}
		return resp, nil
	}
	return s.exchangeOnce(s.tcpClient, req, upstream)
}

func (s *Server) exchangeUDP(req *dns.Msg, upstream string) (*dns.Msg, error) {
	ctx, cancel := context.WithTimeout(s.ctx, s.cfg.ForwardTimeout)
	defer cancel()
	conn, err := s.udpPool.get(ctx, s.udpClient, upstream)
	if err != nil {
		return nil, err
	}
	resp, _, err := s.udpClient.ExchangeWithConnContext(ctx, req, conn)
	if err != nil || resp == nil {
		_ = conn.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("empty reply")
	}
	if resp.Id != req.Id || resp.Truncated {
		_ = conn.Close()
	} else {
		s.udpPool.put(upstream, conn)
	}
	return resp, nil
}

func (s *Server) exchangeOnce(c *dns.Client, req *dns.Msg, upstream string) (*dns.Msg, error) {
	ctx, cancel := context.WithTimeout(s.ctx, s.cfg.ForwardTimeout)
	defer cancel()
	resp, _, err := c.ExchangeContext(ctx, req, upstream)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("empty reply")
	}
	return resp, nil
}

func servfail(req *dns.Msg) *dns.Msg {
	m := new(dns.Msg)
	m.SetRcode(req, dns.RcodeServerFailure)
	m.RecursionAvailable = true
	if opt := req.IsEdns0(); opt != nil {
		m.SetEdns0(udpBufSize, opt.Do())
	}
	return m
}

// limitListener caps concurrent TCP connections; extra ones are closed at once
// rather than queued so a flood cannot stall Accept or Shutdown.
type limitListener struct {
	net.Listener
	sem chan struct{}
}

func newLimitListener(l net.Listener, n int) *limitListener {
	return &limitListener{Listener: l, sem: make(chan struct{}, n)}
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.sem <- struct{}{}:
			return &limitConn{Conn: c, release: func() { <-l.sem }, deadline: time.Now().Add(tcpConnDeadline)}, nil
		default:
			c.Close()
		}
	}
}

// limitConn releases its slot on Close and never lets a read or write deadline extend past
// the per-connection limit, which the dns server would otherwise renew per query. The server
// sets no write deadline of its own, so a client that sends queries and never reads the
// answers would block the handler in Write, out of reach of the read deadline, and keep the slot.
type limitConn struct {
	net.Conn
	once     sync.Once
	release  func()
	deadline time.Time
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

func (c *limitConn) clamp(t time.Time) time.Time {
	if t.IsZero() || t.After(c.deadline) {
		return c.deadline
	}
	return t
}

func (c *limitConn) SetReadDeadline(t time.Time) error { return c.Conn.SetReadDeadline(c.clamp(t)) }

func (c *limitConn) SetWriteDeadline(t time.Time) error { return c.Conn.SetWriteDeadline(c.clamp(t)) }

func (c *limitConn) SetDeadline(t time.Time) error {
	if err := c.SetWriteDeadline(t); err != nil {
		return err
	}
	return c.SetReadDeadline(t)
}

// Write gives one answer tcpWriteTimeout to leave. A failed write may have left half a message
// on the stream and the server would only try the next query, so the connection ends there.
func (c *limitConn) Write(p []byte) (int, error) {
	err := c.SetWriteDeadline(time.Now().Add(tcpWriteTimeout))
	n := 0
	if err == nil {
		n, err = c.Conn.Write(p)
	}
	if err != nil {
		_ = c.Close()
	}
	return n, err
}

// hostPort53 formats a resolver address for forwarding.
func hostPort53(a netip.Addr) string {
	return net.JoinHostPort(a.String(), strconv.Itoa(defaultPort))
}
