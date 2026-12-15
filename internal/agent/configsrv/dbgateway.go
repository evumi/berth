package configsrv

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// Shared preview databases (ARCHITECTURE "Shared preview databases"): a project's preview
// environments reach one database instance in the project's capability scope through a TCP
// gateway on their own bridge's gateway address, one port per database. The bridge a
// connection arrives on names the environment and only the entries the panel pushed for that
// environment are served: production and other projects get none, so they have nothing to
// connect to, and the database's own credentials (generated for the scope, never production's)
// still apply. Nothing is parsed; the preview networks are never bridged together.

const (
	maxDBConnsPerEnv = 256
	maxDBEntries     = 64
	maxDBBackends    = 16
	mongoPrimaryTTL  = 2 * time.Second
)

type mongoPrimaryCache struct {
	primary bool
	until   time.Time
}

type dbBackend struct {
	addr netip.AddrPort
	node string
}

type dbRoute struct {
	service, scope string
	backends       []dbBackend
	// primaryOnly: forward only to the backend that reports itself the writable primary.
	primaryOnly bool
	// redis: backends are every member of a replicated Redis; connections follow the master
	// the route's tracker reports (masters.go).
	redis *redisProbe
}

func (a *dbRoute) same(b *dbRoute) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.service != b.service || a.scope != b.scope || a.primaryOnly != b.primaryOnly || (a.redis == nil) != (b.redis == nil) {
		return false
	}
	if a.redis != nil {
		// The tracker follows the master and closes a demoted member's sessions itself; new
		// probe credentials or another order of the same members change nothing for clients.
		return a.redis.sameMembers(b.redis)
	}
	if len(a.backends) != len(b.backends) {
		return false
	}
	for i := range a.backends {
		if a.backends[i] != b.backends[i] {
			return false
		}
	}
	return true
}

type dbConnKey struct {
	env  string
	port int
}

type dbListener struct {
	network string
	port    int
	ln      net.Listener
}

func validateDatabases(e *agentpb.EnvConfig, reserved ...int) error {
	dbs := e.GetDatabases()
	if len(dbs) > maxDBEntries {
		return fmt.Errorf("config: environment %s: too many databases", e.GetEnvId())
	}
	ports := map[int32]bool{}
	for _, d := range dbs {
		if !envIDRE.MatchString(d.GetServiceId()) || !envIDRE.MatchString(d.GetResourceEnvironmentId()) ||
			d.GetResourceEnvironmentId() == e.GetEnvId() {
			return fmt.Errorf("config: environment %s: invalid database scope", e.GetEnvId())
		}
		p := d.GetPort()
		if p < 1024 || p > 65535 || ports[p] {
			return fmt.Errorf("config: environment %s: invalid database gateway port", e.GetEnvId())
		}
		for _, r := range reserved {
			if r > 0 && int32(r) == p {
				return fmt.Errorf("config: environment %s: database gateway port is reserved", e.GetEnvId())
			}
		}
		ports[p] = true
		if len(d.GetBackends()) > maxDBBackends {
			return fmt.Errorf("config: environment %s: too many database backends", e.GetEnvId())
		}
		if len(d.GetRedisMembers()) > maxDBBackends {
			return fmt.Errorf("config: environment %s: too many database backends", e.GetEnvId())
		}
		for _, b := range append(append([]*agentpb.DatabaseBackend(nil), d.GetBackends()...), d.GetRedisMembers()...) {
			ap, err := netip.ParseAddrPort(b.GetAddr())
			if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() || b.GetNodeId() == "" {
				return fmt.Errorf("config: environment %s: invalid database backend", e.GetEnvId())
			}
		}
		if d.GetRedisProbe() != nil && d.GetWritablePrimaryOnly() {
			return fmt.Errorf("config: environment %s: a database entry is either MongoDB or Redis", e.GetEnvId())
		}
	}
	return nil
}

func newDBRoutes(e *agentpb.EnvConfig) map[int]*dbRoute {
	if len(e.GetDatabases()) == 0 {
		return nil
	}
	out := map[int]*dbRoute{}
	for _, d := range e.GetDatabases() {
		r := &dbRoute{service: d.GetServiceId(), scope: d.GetResourceEnvironmentId(), primaryOnly: d.GetWritablePrimaryOnly()}
		for _, b := range d.GetBackends() {
			ap, _ := netip.ParseAddrPort(b.GetAddr()) // validated
			r.backends = append(r.backends, dbBackend{addr: ap, node: b.GetNodeId()})
		}
		if p := d.GetRedisProbe(); p != nil {
			// The members (a panel that predates redis_members listed them as backends).
			members := d.GetRedisMembers()
			if len(members) == 0 {
				members = d.GetBackends()
			}
			r.redis = newRedisProbe(members, p)
			if r.redis == nil {
				r.redis = &redisProbe{user: p.GetUser(), pass: p.GetPassword()} // no member yet
			}
		}
		out[int(d.GetPort())] = r
	}
	return out
}

// closeDBConnsLocked closes the environment's proxied database connections on the given ports
// (all ports when none are given): the client reconnects and reaches the current backend.
func (s *Server) closeDBConnsLocked(env string, ports ...int) {
	for k, conns := range s.dbConns {
		if k.env != env {
			continue
		}
		if len(ports) > 0 && !containsInt(ports, k.port) {
			continue
		}
		for c := range conns {
			_ = c.Close()
		}
		delete(s.dbConns, k) // a client still dialling sees it is gone and gives up
	}
}

func containsInt(xs []int, x int) bool {
	return slices.Contains(xs, x)
}

// changedDBPorts lists the ports whose route differs between two route sets.
func changedDBPorts(old, cur map[int]*dbRoute) []int {
	var out []int
	for p, r := range old {
		if !r.same(cur[p]) {
			out = append(out, p)
		}
	}
	for p := range cur {
		if old[p] == nil {
			out = append(out, p)
		}
	}
	return out
}

// syncDBListenersLocked opens a listener for every (gateway, port) a cached environment needs
// and closes the others. It reports whether the set changed (the isolation rules follow it).
func (s *Server) syncDBListenersLocked() bool {
	if s.closed {
		return false
	}
	want := map[string]dbListener{}
	for _, e := range s.envs {
		for p := range e.dbs {
			for _, gw := range s.netGWs[e.network] {
				want[net.JoinHostPort(gw, strconv.Itoa(p))] = dbListener{network: e.network, port: p}
			}
		}
	}
	changed := false
	for k, l := range s.dbListeners {
		if w, ok := want[k]; ok && w.network == l.network {
			continue
		}
		_ = l.ln.Close()
		delete(s.dbListeners, k)
		changed = true
	}
	dbFailed := map[string]bool{}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s.dbListeners[k] != nil {
			continue
		}
		w := want[k]
		ln, err := net.Listen("tcp", k)
		if err != nil {
			s.failed[w.network] = "database gateway: " + err.Error()
			dbFailed[w.network] = true
			s.cfg.Log.Warn("database gateway listener", "network", w.network, "addr", k, "err", err)
			continue
		}
		l := &dbListener{network: w.network, port: w.port, ln: ln}
		s.dbListeners[k] = l
		changed = true
		go s.acceptDB(l)
	}
	// A database gateway failure that healed (or whose environment left) is no longer reported;
	// other failures of the network are left to their own code.
	for n, msg := range s.failed {
		if strings.HasPrefix(msg, "database gateway: ") && !dbFailed[n] {
			delete(s.failed, n)
		}
	}
	return changed
}

func (s *Server) acceptDB(l *dbListener) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.cfg.Log.Warn("database gateway accept", "network", l.network, "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go s.proxyDB(c, l.network, l.port)
	}
}

func (s *Server) dialDB(ctx context.Context, addr string) (net.Conn, error) {
	if s.cfg.DBDial != nil {
		return s.cfg.DBDial(ctx, addr)
	}
	d := net.Dialer{Timeout: 5 * time.Second, KeepAliveConfig: tcpKeepAlive}
	return d.DialContext(ctx, "tcp", addr)
}

// proxyDB forwards one client connection to the first reachable backend of its environment's
// route on that port. Backends are ordered by the panel (proxy instances or the primary only,
// never a read-only replica); a loopback backend is only reachable on its own node. A replicated
// Redis route goes to the master its tracker caches instead, and the connection is closed when
// that member stops being the master.
func (s *Server) proxyDB(c net.Conn, network string, port int) {
	s.mu.Lock()
	id, ok := s.byNet[network]
	var r *dbRoute
	if ok {
		r = s.envs[id].dbs[port]
	}
	k := dbConnKey{env: id, port: port}
	n := 0
	for kk, conns := range s.dbConns {
		if kk.env == id {
			n += len(conns)
		}
	}
	if s.closed || r == nil || n >= maxDBConnsPerEnv {
		s.mu.Unlock()
		_ = c.Close()
		return
	}
	if s.dbConns[k] == nil {
		s.dbConns[k] = map[net.Conn]struct{}{}
	}
	s.dbConns[k][c] = struct{}{}
	backends := append([]dbBackend(nil), r.backends...)
	primaryOnly := r.primaryOnly
	redis := r.redis != nil
	var mt *masterTracker
	if redis {
		mt = s.trackers[dbTrackerKey(id, port)]
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.dbConns[k], c)
		if len(s.dbConns[k]) == 0 {
			delete(s.dbConns, k)
		}
		s.mu.Unlock()
		_ = c.Close()
	}()
	tuneTCP(c)
	var b net.Conn
	if redis {
		if mt == nil {
			return
		}
		// The cached master, never a probe on accept; with none, wait up to the hold.
		conn, a, ok := s.connectMaster(mt, s.dialDB)
		if !ok {
			return
		}
		if !mt.register(c, a) {
			_ = conn.Close()
			return
		}
		defer mt.unregister(c, a)
		b = conn
		backends = nil
	}
	for _, be := range backends {
		if be.addr.Addr().IsLoopback() && be.node != s.cfg.NodeID {
			continue
		}
		addr := be.addr.String()
		if primaryOnly && !s.writablePrimary(addr) {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := s.dialDB(ctx, addr)
		cancel()
		if err == nil {
			b = conn
			break
		}
		if primaryOnly {
			s.invalidateMongoPrimary(addr)
		}
		s.cfg.Log.Debug("database gateway dial", "environment", id, "service", r.service, "err", err)
	}
	if b == nil {
		return
	}
	defer b.Close()
	tuneTCP(b)
	// The route may have changed while dialling: Apply closed the registered client then.
	s.mu.Lock()
	_, still := s.dbConns[k][c]
	s.mu.Unlock()
	if !still {
		return
	}
	pipe(c, b)
}

// writablePrimary probes addr on a connection of its own, caching positive results briefly
// (2 s, invalidated on dial failure or route change) so MongoDB clients do not double-dial on
// every connection burst.
func (s *Server) writablePrimary(addr string) bool {
	now := s.cfg.Now()
	s.mongoPrimaryMu.Lock()
	if c, ok := s.mongoPrimary[addr]; ok && c.primary && now.Before(c.until) {
		s.mongoPrimaryMu.Unlock()
		return true
	}
	s.mongoPrimaryMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), mongoProbeWait)
	defer cancel()
	c, err := s.dialDB(ctx, addr)
	if err != nil {
		s.invalidateMongoPrimary(addr)
		return false
	}
	defer c.Close()
	ok, err := mongoWritablePrimary(c)
	isPrimary := err == nil && ok
	s.mongoPrimaryMu.Lock()
	if isPrimary {
		if s.mongoPrimary == nil {
			s.mongoPrimary = map[string]mongoPrimaryCache{}
		}
		s.mongoPrimary[addr] = mongoPrimaryCache{primary: true, until: s.cfg.Now().Add(mongoPrimaryTTL)}
	} else {
		delete(s.mongoPrimary, addr)
	}
	s.mongoPrimaryMu.Unlock()
	return isPrimary
}

func (s *Server) invalidateMongoPrimary(addr string) {
	s.mongoPrimaryMu.Lock()
	delete(s.mongoPrimary, addr)
	s.mongoPrimaryMu.Unlock()
}

func (s *Server) clearMongoPrimaryCache() {
	s.mongoPrimaryMu.Lock()
	clear(s.mongoPrimary)
	s.mongoPrimaryMu.Unlock()
}

// DatabasePorts lists the database gateway ports listened on per network (the isolation rules
// let a container reach exactly these on its own bridge's gateway).
func (s *Server) DatabasePorts() map[string][]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string][]int{}
	seen := map[string]bool{}
	for _, l := range s.dbListeners {
		key := l.network + "|" + strconv.Itoa(l.port)
		if seen[key] {
			continue
		}
		seen[key] = true
		out[l.network] = append(out[l.network], l.port)
	}
	for n := range out {
		sort.Ints(out[n])
	}
	return out
}

// Gateway is the network's gateway address containers resolve database hostnames to (IPv4
// first; "" when nothing listens on the network).
func (s *Server) Gateway(network string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	gws := s.netGWs[network]
	for _, g := range gws {
		if a, err := netip.ParseAddr(g); err == nil && a.Is4() {
			return g
		}
	}
	return ""
}
