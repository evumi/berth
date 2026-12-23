// Package configsrv is the agent's node-local project config service (ARCHITECTURE "Config"):
// an in-memory cache of the documents the panel pushes (only environments with instances on
// this node), served at /v1/config on the gateway address of each environment's bridge. The
// bridge a request arrives on names the environment; the Bearer token must be that
// environment's. Reads keep working while the panel is unreachable.
package configsrv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/invoke"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

// Net is one environment bridge network on this node.
type Net struct {
	Name     string
	Gateways []netip.Addr
}

// Docker is what the server needs from the container engine.
type Docker interface {
	// EnvNetworks lists the environment networks (berth-* bridges the agent created for
	// RunContainer, not buildkitd's).
	EnvNetworks(ctx context.Context) ([]Net, error)
	// EnvNetwork inspects one; ok=false when it does not exist or is not an environment network.
	EnvNetwork(ctx context.Context, name string) (Net, bool, error)
}

// Config wires a Server.
type Config struct {
	Port   int // listen port on every gateway; <= 0 disables the server
	Docker Docker
	// OnListen runs after a listener was added (the isolation rules let containers reach it).
	OnListen func(ctx context.Context) error
	Log      *slog.Logger
	Now      func() time.Time
	// Limiter bounds requests per environment (default 200/s, burst 200).
	Limiter *configdoc.Limiter
	// KVPort is the port of the project KV proxy on every gateway (kv.go); <= 0 disables it.
	KVPort int
	// KVReadPort is the port of the KV read endpoint on the same gateways (kvread.go); <= 0
	// disables it. It needs the KV proxy.
	KVReadPort int
	// KVDial connects the proxy and /v1/kv to a Valkey backend (tests). Default: TCP, 5 s.
	KVDial func(ctx context.Context, addr string) (net.Conn, error)
	// NodeID names this node in delivery records.
	NodeID string
	// Backends lists the running instances (backend addresses) of a service in an environment
	// on this node: queue and alarm deliveries go to them. nil: no push deliveries.
	Backends func(ctx context.Context, envID, serviceID string) ([]string, error)
	// Invoke makes the delivery requests (tests); nil: invoke.New().
	Invoke *invoke.Client
	// DBDial connects the database gateway to a backend (tests). Default: TCP, 5 s.
	DBDial func(ctx context.Context, addr string) (net.Conn, error)
	// RedisTiming tunes the Redis master trackers (tests); zero values are netfwd's defaults.
	RedisTiming netfwd.Timing
	// OtelGRPCPort is the optional OTLP/gRPC (h2c) port on every environment bridge gateway; <= 0 disables it.
	OtelGRPCPort int
	// OtelHandler serves container OTLP/HTTP requests arriving on /v1/otel/ for network.
	OtelHandler func(w http.ResponseWriter, r *http.Request, network string)
	// OtelGRPCHandler serves container OTLP/gRPC (h2c) requests arriving on OtelGRPCPort for network.
	OtelGRPCHandler func(w http.ResponseWriter, r *http.Request, network string)
	// S3Dial connects the S3 gateway to a storage member (tests). Default: TCP, 3 s.
	S3Dial func(ctx context.Context, addr string) (net.Conn, error)
	// S3Probe checks that a storage member serves (tests). Default: GET /ready, 3 s.
	S3Probe func(ctx context.Context, addr string) error
	// S3ProbeEvery is the member probe interval (default 2 s).
	S3ProbeEvery time.Duration
}

type tokenHash struct {
	sum     []byte
	expires time.Time // zero: none
}

type entry struct {
	network      string
	snap         configdoc.Snapshot
	flagsSnap    flags.Snapshot
	tokens       []tokenHash
	changed      chan struct{}
	flagsChanged chan struct{}
	kv           *kvEntry // nil: kv is not enabled for the project
	q            *qEntry  // nil: neither queues nor alarms is enabled for the project
	d2           *agentpb.EnvD2
	dbs          map[int]*dbRoute // shared preview database gateway port -> route (dbgateway.go)
	s3           *s3Route         // nil: the project has no object storage for this environment (s3gateway.go)
}

type listener struct {
	network string
	ln      net.Listener
}

// Server is safe for concurrent use.
type Server struct {
	cfg  Config
	http *http.Server

	mu        sync.RWMutex
	envs      map[string]*entry    // env id
	byNet     map[string]string    // network -> env id
	listeners map[string]*listener // gateway address -> listener
	netGWs    map[string][]string  // network -> gateway addresses listened on
	failed    map[string]string    // network -> listen error
	notReady  map[string]time.Time // gateway address -> first EADDRNOTAVAIL, while the bridge is not up
	closed    bool

	kvListeners map[string]net.Listener // gateway address -> KV proxy listener
	// kvReadListeners are the read endpoint's; a read member that did not answer a dial is in
	// readDown until its time (kvread.go).
	kvReadListeners map[string]net.Listener
	readDown        map[string]time.Time
	kvConns         map[string]map[net.Conn]struct{} // env id -> open proxied client connections

	otelGRPCListeners map[string]*listener // gateway address -> OTLP/gRPC listener
	otelGRPCServer    *http.Server

	dbListeners    map[string]*dbListener              // gateway:port -> database gateway listener
	dbConns        map[dbConnKey]map[net.Conn]struct{} // open proxied database connections
	mongoPrimaryMu sync.Mutex
	mongoPrimary   map[string]mongoPrimaryCache // addr -> cached writable primary result (dbgateway.go)
	trackers       map[string]*masterTracker    // replicated Redis master trackers by consumer (masters.go)

	s3Listeners map[string]*s3Listener             // gateway:port -> S3 gateway listener (s3gateway.go)
	s3Conns     map[string]map[*s3Session]struct{} // env id -> open proxied client connections
	s3Kept      map[string]*atomic.Int64           // env id -> bytes those keep for a replay
	s3probing   bool
	s3stop      context.CancelFunc
	s3rot       atomic.Uint64
	hmu         sync.Mutex                       // guards s3h; taken after mu and a session's mu
	s3h         map[string]*s3Health             // member address -> health (s3health.go)
	s3counts    map[string]map[string]*s3Counter // env id -> member address -> counters, guarded by hmu

	vpool      pool          // Valkey connections of /v1/queues, /v1/alarms and the dispatcher
	wakeCh     chan struct{} // a message was sent on this node
	pulledAt   sync.Map      // env|queue|region -> time a pull marker was last written (regional.go)
	disp       dispatcher
	invokeOnce sync.Once
	defInvoke  *invoke.Client
}

// New builds a server; call Reconcile to start listening.
func New(cfg Config) *Server {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Limiter == nil {
		cfg.Limiter = &configdoc.Limiter{}
	}
	s := &Server{cfg: cfg, envs: map[string]*entry{}, byNet: map[string]string{}, listeners: map[string]*listener{},
		netGWs: map[string][]string{}, failed: map[string]string{}, notReady: map[string]time.Time{}, kvListeners: map[string]net.Listener{}, kvReadListeners: map[string]net.Listener{}, kvConns: map[string]map[net.Conn]struct{}{},
		otelGRPCListeners: map[string]*listener{},
		dbListeners:       map[string]*dbListener{}, dbConns: map[dbConnKey]map[net.Conn]struct{}{}, trackers: map[string]*masterTracker{},
		s3Listeners: map[string]*s3Listener{}, s3Conns: map[string]map[*s3Session]struct{}{}, s3Kept: map[string]*atomic.Int64{}, s3h: map[string]*s3Health{}, s3counts: map[string]map[string]*s3Counter{},
		wakeCh: make(chan struct{}, 1)}
	if cfg.OtelGRPCPort > 0 {
		s.otelGRPCServer = s.newOtelGRPCServer()
	}
	s.vpool.dial = s.dialValkey
	s.http = &http.Server{
		Handler:           s.mux(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       90 * time.Second,
		WriteTimeout:      90 * time.Second, // above the longest wait (60 s)
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(cfg.Log.Handler(), slog.LevelDebug),
	}
	return s
}

func (s *Server) mux() http.Handler {
	h := &configdoc.Handler{Source: s, Limiter: s.cfg.Limiter}
	fh := &flags.Handler{Source: s, Limiter: s.cfg.Limiter}
	m := http.NewServeMux()
	m.Handle("/v1/config", h)
	m.Handle("/v1/config/", h)
	m.Handle("/v1/flags", fh)
	m.Handle("/v1/flags/", fh)
	m.Handle("/v1/kv/", http.HandlerFunc(s.serveKV))
	m.Handle("/v1/queues/", http.HandlerFunc(s.serveQueues))
	m.Handle("/v1/alarms/", http.HandlerFunc(s.serveAlarms))
	m.Handle("/v1/d2/", http.HandlerFunc(s.serveD2))
	m.Handle("/v1/otel/", http.HandlerFunc(s.serveOtel))
	m.Handle(cfcompat.Prefix+"/", s.cfHandler())
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	return m
}

// Handler serves the protocol (tests).
func (s *Server) Handler() http.Handler { return s.http.Handler }

// Enabled reports whether the server listens at all.
func (s *Server) Enabled() bool { return s.cfg.Port > 0 }

// Status is what Hello reports.
func (s *Server) Status() *agentpb.ConfigStatus {
	if !s.Enabled() {
		return &agentpb.ConfigStatus{Error: "the config listener is off (--config-port off)"}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := &agentpb.ConfigStatus{Running: true, Port: int32(s.cfg.Port), Queues: s.cfg.Backends != nil,
		DatabaseGateway: true}
	if s.cfg.KVPort > 0 {
		st.KvPort = int32(s.cfg.KVPort)
		if s.cfg.KVReadPort > 0 {
			st.KvReadPort = int32(s.cfg.KVReadPort)
		}
	}
	if s.cfg.OtelGRPCPort > 0 {
		st.OtelGrpcPort = int32(s.cfg.OtelGRPCPort)
	}
	if len(s.failed) > 0 {
		nets := make([]string, 0, len(s.failed))
		for n := range s.failed {
			nets = append(nets, n)
		}
		sort.Strings(nets)
		st.Error = fmt.Sprintf("not listening on %d network(s), e.g. %s: %s", len(nets), nets[0], s.failed[nets[0]])
	}
	return st
}

// ---- cache ----

var envIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,120}$`)

func validate(e *agentpb.EnvConfig) error {
	if !envIDRE.MatchString(e.GetEnvId()) {
		return fmt.Errorf("config: bad environment id %q", e.GetEnvId())
	}
	if e.GetNetwork() != "berth-"+strings.ToLower(e.GetEnvId()) {
		return fmt.Errorf("config: environment %s: network must be berth-<env id>", e.GetEnvId())
	}
	if len(e.GetDocument()) > configdoc.MaxDocumentBytes {
		return fmt.Errorf("config: environment %s: document too large", e.GetEnvId())
	}
	if _, err := configdoc.TopLevel(e.GetDocument()); err != nil {
		return fmt.Errorf("config: environment %s: document is not a JSON object", e.GetEnvId())
	}
	if configdoc.Digest(e.GetDocument()) != e.GetDigest() {
		return fmt.Errorf("config: environment %s: digest does not match the document", e.GetEnvId())
	}
	if len(e.GetFlagsDocument()) == 0 {
		if e.GetFlagsVersion() != 0 || e.GetFlagsDigest() != "" {
			return fmt.Errorf("config: environment %s: flags version/digest set with empty document", e.GetEnvId())
		}
	} else {
		if len(e.GetFlagsDocument()) > flags.MaxDocumentBytes {
			return fmt.Errorf("config: environment %s: flags document too large", e.GetEnvId())
		}
		if _, err := flags.Parse(e.GetFlagsDocument()); err != nil {
			return fmt.Errorf("config: environment %s: bad flags document: %w", e.GetEnvId(), err)
		}
		if flags.Digest(e.GetFlagsDocument()) != e.GetFlagsDigest() {
			return fmt.Errorf("config: environment %s: flags digest does not match the document", e.GetEnvId())
		}
	}
	for _, t := range e.GetTokens() {
		if len(t.GetSha256()) != 32 {
			return fmt.Errorf("config: environment %s: bad token hash", e.GetEnvId())
		}
	}
	if err := validateKV(e); err != nil {
		return err
	}
	if err := validateD2(e.GetD2()); err != nil {
		return err
	}
	return validateQueues(e)
}

// Apply updates the cache (agentpb.SetConfig). The whole message is refused if any entry is
// invalid, so the cache never holds half of a push.
func (s *Server) Apply(ctx context.Context, req *agentpb.SetConfig) error {
	for _, e := range req.GetUpsert() {
		if err := validate(e); err != nil {
			return err
		}
		if err := validateDatabases(e, s.cfg.Port, s.cfg.KVPort, s.cfg.KVReadPort, s.cfg.OtelGRPCPort, int(e.GetStorage().GetGatewayPort())); err != nil {
			return err
		}
		if err := validateStorage(e, s.cfg.Port, s.cfg.KVPort, s.cfg.KVReadPort, s.cfg.OtelGRPCPort); err != nil {
			return err
		}
	}
	s.mu.Lock()
	keep := map[string]bool{}
	for _, id := range req.GetKeepEnvIds() {
		keep[id] = true
	}
	for _, e := range req.GetUpsert() {
		keep[e.GetEnvId()] = true
	}
	drop := func(id string) {
		if e, ok := s.envs[id]; ok {
			s.closeKVConnsLocked(id)
			s.closeDBConnsLocked(id)
			s.closeAllS3ConnsLocked(id)
			close(e.changed) // long polls re-check and find the environment gone
			close(e.flagsChanged)
			delete(s.byNet, e.network)
			delete(s.envs, id)
		}
	}
	if req.GetPrune() {
		for id := range s.envs {
			if !keep[id] {
				drop(id)
			}
		}
	}
	for _, id := range req.GetRemoveEnvIds() {
		drop(id)
	}
	var nets []string
	dropPooled := map[poolKey]bool{}
	for _, u := range req.GetUpsert() {
		fdoc := u.GetFlagsDocument()
		fdig := u.GetFlagsDigest()
		fver := u.GetFlagsVersion()
		if len(fdoc) == 0 {
			fdoc = flags.Empty
			fdig = flags.Digest(flags.Empty)
			fver = 0
		}
		ne := &entry{
			network:   u.GetNetwork(),
			snap:      configdoc.Snapshot{Version: u.GetVersion(), Digest: u.GetDigest(), Doc: append([]byte(nil), u.GetDocument()...)},
			flagsSnap: flags.Snapshot{Version: fver, Digest: fdig, Doc: append([]byte(nil), fdoc...)},
		}
		for _, t := range u.GetTokens() {
			th := tokenHash{sum: append([]byte(nil), t.GetSha256()...)}
			if t.GetExpiresUnix() > 0 {
				th.expires = time.Unix(t.GetExpiresUnix(), 0)
			}
			ne.tokens = append(ne.tokens, th)
		}
		ne.kv = newKVEntry(u.GetKv())
		ne.q = newQEntry(u)
		if d := u.GetD2(); d != nil {
			ne.d2 = &agentpb.EnvD2{Backend: d.GetBackend(), NodeId: d.GetNodeId(), ResourceEnvironmentId: d.GetResourceEnvironmentId()}
		}
		ne.dbs = newDBRoutes(u)
		ne.s3 = newS3Route(u)
		old := s.envs[u.GetEnvId()]
		if old != nil && !old.kv.same(ne.kv) {
			s.closeKVConnsLocked(u.GetEnvId()) // a new backend or user, or kv turned off
			if old.kv != nil {
				if old.kv.backend != "" {
					dropPooled[poolKey{backend: old.kv.backend, user: old.kv.user, password: old.kv.password}] = true
				}
				if old.kv.redis != nil {
					for _, m := range old.kv.redis.members {
						dropPooled[poolKey{backend: m.addr.String(), user: old.kv.user, password: old.kv.password}] = true
					}
				}
			}
		}
		if old != nil && !old.q.same(ne.q) {
			if old.q != nil {
				for _, c := range old.q.allCells() {
					if c.backend != "" {
						dropPooled[poolKey{backend: c.backend, user: old.q.user, password: old.q.password}] = true
					}
					if c.redis != nil {
						for _, m := range c.redis.members {
							dropPooled[poolKey{backend: m.addr.String(), user: old.q.user, password: old.q.password}] = true
						}
					}
				}
			}
		}
		if old != nil {
			s.closeS3ConnsLocked(u.GetEnvId(), old.s3, ne.s3) // a member left, the gateway moved or was turned off
		}
		if old != nil {
			// A new primary or proxy set, or a database switched back to per-environment mode.
			if ports := changedDBPorts(old.dbs, ne.dbs); len(ports) > 0 {
				s.closeDBConnsLocked(u.GetEnvId(), ports...)
				s.clearMongoPrimaryCache()
			}
		}
		switch {
		case old == nil:
			ne.changed = make(chan struct{})
			ne.flagsChanged = make(chan struct{})
		default:
			if old.snap.Digest != ne.snap.Digest || old.network != ne.network {
				close(old.changed)
				ne.changed = make(chan struct{})
			} else {
				ne.changed = old.changed
			}
			if old.flagsSnap.Digest != ne.flagsSnap.Digest || old.network != ne.network {
				close(old.flagsChanged)
				ne.flagsChanged = make(chan struct{})
			} else {
				ne.flagsChanged = old.flagsChanged
			}
			if old.network != ne.network {
				delete(s.byNet, old.network)
			}
		}
		s.envs[u.GetEnvId()] = ne
		s.byNet[ne.network] = u.GetEnvId()
		if _, ok := s.netGWs[ne.network]; !ok {
			nets = append(nets, ne.network)
		}
	}
	pooled := map[poolKey]bool{}
	for _, e := range s.envs {
		if e.kv != nil {
			if e.kv.backend != "" {
				pooled[poolKey{backend: e.kv.backend, user: e.kv.user, password: e.kv.password}] = true
			}
			if e.kv.redis != nil {
				for _, m := range e.kv.redis.members {
					pooled[poolKey{backend: m.addr.String(), user: e.kv.user, password: e.kv.password}] = true
				}
			}
		}
		if e.q != nil {
			for _, c := range e.q.allCells() {
				if c.backend != "" {
					pooled[poolKey{backend: c.backend, user: e.q.user, password: e.q.password}] = true
				}
				if c.redis != nil {
					for _, m := range c.redis.members {
						pooled[poolKey{backend: m.addr.String(), user: e.q.user, password: e.q.password}] = true
					}
				}
			}
		}
	}
	s.syncTrackersLocked()
	dbChanged := s.syncDBListenersLocked()
	dbChanged = s.syncS3ListenersLocked() || dbChanged
	s.startS3ProberLocked()
	s.mu.Unlock()
	s.vpool.drop(func(k poolKey) bool { return pooled[k] && !dropPooled[k] })
	s.wake() // new or changed queues are polled at once
	// Environments whose network exists here but has no listener yet (an agent restart before
	// the reconcile) get one now.
	for _, n := range nets {
		s.Network(ctx, n)
	}
	if dbChanged {
		s.onListen(ctx)
	}
	return nil
}

// Lookup implements configdoc.Source: the request's local address names the bridge, so the
// environment; the token must be one of that environment's.
func (s *Server) Lookup(r *http.Request, tok string) (string, configdoc.Snapshot, <-chan struct{}, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, e, err := s.authLocked(r, tok)
	if err != nil {
		return "", configdoc.Snapshot{}, nil, err
	}
	return id, e.snap, e.changed, nil
}

// LookupFlags implements flags.Source on the same per-environment bridge listener and token.
func (s *Server) LookupFlags(r *http.Request, tok string) (string, flags.Snapshot, <-chan struct{}, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, e, err := s.authLocked(r, tok)
	if err != nil {
		return "", flags.Snapshot{}, nil, err
	}
	return id, e.flagsSnap, e.flagsChanged, nil
}

// authLocked finds the environment of the request's bridge and checks the token against it.
func (s *Server) authLocked(r *http.Request, tok string) (string, *entry, error) {
	la, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	ta, ok := la.(*net.TCPAddr)
	if !ok {
		return "", nil, configdoc.ErrUnauthorized
	}
	ip, _ := netip.AddrFromSlice(ta.IP)
	key := ip.Unmap().String()
	l := s.listeners[key]
	if l == nil {
		return "", nil, configdoc.ErrUnauthorized
	}
	id, ok := s.byNet[l.network]
	if !ok {
		return "", nil, configdoc.ErrUnavailable
	}
	e := s.envs[id]
	sum := configdoc.HashToken(tok)
	now := s.cfg.Now()
	for _, t := range e.tokens {
		if configdoc.HashEqual(t.sum, sum) && (t.expires.IsZero() || now.Before(t.expires)) {
			return id, e, nil
		}
	}
	return "", nil, configdoc.ErrUnauthorized
}

// Cached lists the cached environment ids (tests, debugging).
func (s *Server) Cached() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.envs))
	for id := range s.envs {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ---- listeners ----

// URL is the config URL of a network ("" when nothing listens on it).
func (s *Server) URL(network string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.urlLocked(network)
}

func (s *Server) urlLocked(network string) string {
	gws := s.netGWs[network]
	if len(gws) == 0 {
		return ""
	}
	// IPv4 first: every container of an env network has IPv4, not all have IPv6.
	best := gws[0]
	for _, g := range gws {
		if a, err := netip.ParseAddr(g); err == nil && a.Is4() {
			best = g
			break
		}
	}
	return "http://" + net.JoinHostPort(best, strconv.Itoa(s.cfg.Port))
}

// Network makes sure the network's gateways are listened on and returns its config URL ("":
// disabled, not an environment network, or every listen failed).
func (s *Server) Network(ctx context.Context, name string) string {
	if !s.Enabled() || s.cfg.Docker == nil {
		return ""
	}
	if u := s.URL(name); u != "" {
		return u
	}
	n, ok, err := s.cfg.Docker.EnvNetwork(ctx, name)
	if err != nil || !ok {
		if err != nil {
			s.cfg.Log.Warn("config listener: inspect network", "network", name, "err", err)
		}
		return ""
	}
	if s.listen([]Net{n}) {
		s.onListen(ctx)
	}
	return s.URL(name)
}

// Reconcile listens on every environment network and closes listeners of networks that are
// gone. Run it at start and periodically.
func (s *Server) Reconcile(ctx context.Context) error {
	if !s.Enabled() || s.cfg.Docker == nil {
		return nil
	}
	nets, err := s.cfg.Docker.EnvNetworks(ctx)
	if err != nil {
		return err
	}
	added := s.listen(nets)
	have := map[string]bool{}
	for _, n := range nets {
		have[n.Name] = true
	}
	s.mu.Lock()
	for name, gws := range s.netGWs {
		if have[name] {
			continue
		}
		for _, g := range gws {
			if l := s.listeners[g]; l != nil {
				_ = l.ln.Close()
				delete(s.listeners, g)
			}
			if l := s.kvListeners[g]; l != nil {
				_ = l.Close()
				delete(s.kvListeners, g)
			}
			if l := s.kvReadListeners[g]; l != nil {
				_ = l.Close()
				delete(s.kvReadListeners, g)
			}
			if l := s.otelGRPCListeners[g]; l != nil {
				_ = l.ln.Close()
				delete(s.otelGRPCListeners, g)
			}
		}
		delete(s.netGWs, name)
		delete(s.failed, name)
	}
	for name := range s.failed {
		if !have[name] {
			delete(s.failed, name)
		}
	}
	added = s.syncDBListenersLocked() || added
	added = s.syncS3ListenersLocked() || added
	s.mu.Unlock()
	if added {
		s.onListen(ctx)
	}
	return nil
}

func (s *Server) onListen(ctx context.Context) {
	if s.cfg.OnListen == nil {
		return
	}
	if err := s.cfg.OnListen(ctx); err != nil {
		s.cfg.Log.Warn("config listener: isolation rules", "err", err)
	}
}

// listen opens listeners for the networks' gateways that have none; it reports whether one
// was added.
func (s *Server) listen(nets []Net) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	added := false
	for _, n := range nets {
		for _, gw := range n.Gateways {
			gw = gw.Unmap().WithZone("")
			key := gw.String()
			if !gw.IsValid() || gw.IsLinkLocalUnicast() || s.listeners[key] != nil {
				continue
			}
			ln, err := net.Listen("tcp", net.JoinHostPort(key, strconv.Itoa(s.cfg.Port)))
			if err != nil {
				s.failed[n.Name] = err.Error()
				s.logListenErrLocked(n.Name, key, err)
				continue
			}
			delete(s.notReady, key)
			delete(s.failed, n.Name)
			s.listeners[key] = &listener{network: n.Name, ln: ln}
			s.netGWs[n.Name] = append(s.netGWs[n.Name], key)
			added = true
			s.listenKVLocked(n.Name, key)
			s.listenOtelGRPCLocked(n.Name, key)
			s.syncDBListenersLocked()
			s.syncS3ListenersLocked()
			go func() {
				if err := s.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
					s.cfg.Log.Warn("config listener stopped", "addr", key, "err", err)
				}
			}()
		}
	}
	return added
}

// bridgeGrace is how long a gateway address may be missing (the engine has not recreated the
// bridge yet after a reboot) before failing to bind it is worth a warning.
const bridgeGrace = 2 * time.Minute

// logListenErrLocked logs a failed bind. EADDRNOTAVAIL right after a reboot is expected and
// retried by Reconcile, so it stays at Debug until it has lasted bridgeGrace.
func (s *Server) logListenErrLocked(network, addr string, err error) {
	if errors.Is(err, syscall.EADDRNOTAVAIL) {
		first, ok := s.notReady[addr]
		if !ok {
			first = time.Now()
			s.notReady[addr] = first
		}
		if time.Since(first) < bridgeGrace {
			s.cfg.Log.Debug("config listener waiting for the network bridge", "network", network, "addr", addr, "err", err)
			return
		}
	}
	s.cfg.Log.Warn("config listener", "network", network, "addr", addr, "err", err)
}

// Run reconciles every interval until ctx ends, then closes every listener.
func (s *Server) Run(ctx context.Context, every time.Duration) {
	if !s.Enabled() {
		return
	}
	if every <= 0 {
		every = 30 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.Close()
			return
		case <-t.C:
		}
		if err := s.Reconcile(ctx); err != nil && ctx.Err() == nil {
			s.cfg.Log.Warn("config listeners", "err", err)
		}
	}
}

// Close stops every listener and open connection.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	for g, l := range s.kvListeners {
		_ = l.Close()
		delete(s.kvListeners, g)
	}
	for g, l := range s.kvReadListeners {
		_ = l.Close()
		delete(s.kvReadListeners, g)
	}
	for g, l := range s.otelGRPCListeners {
		_ = l.ln.Close()
		delete(s.otelGRPCListeners, g)
	}
	for k, l := range s.dbListeners {
		_ = l.ln.Close()
		delete(s.dbListeners, k)
	}
	for _, conns := range s.dbConns {
		for c := range conns {
			_ = c.Close()
		}
	}
	for k, l := range s.s3Listeners {
		_ = l.ln.Close()
		delete(s.s3Listeners, k)
	}
	for id := range s.s3Conns {
		s.closeAllS3ConnsLocked(id)
	}
	if s.s3stop != nil {
		s.s3stop()
	}
	s.syncTrackersLocked() // closed: stops them all
	s.mu.Unlock()
	if s.otelGRPCServer != nil {
		_ = s.otelGRPCServer.Close()
	}
	_ = s.http.Close()
}
