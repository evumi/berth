// Package edge is the ingress agent's HTTP proxy for protected and toolbar hostnames
// (ARCHITECTURE "Preview protection and toolbar"). Traefik terminates TLS and routes those
// hostnames to it on loopback; the edge checks the gate cookie or share token, serves
// /_berth/* (login callback, logout, toolbar assets and metadata), proxies to the backends and
// injects the toolbar into HTML pages.
//
// The host table comes from the panel in ApplyRoutes.edge and is restored from local state.
package edge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/handover"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/gatetoken"
	"google.golang.org/protobuf/proto"
)

// URLToken is replaced in the Traefik document with the edge's URL (see traefik.Writer).
const URLToken = "${BERTH_EDGE_URL}"

// defaultUpstreamIdleConnTimeout closes idle backend keep-alive connections before common
// app servers (Node.js/uvicorn 5 s, Bun 10 s) send TCP FIN, avoiding stale-connection
// EOF/RST 502s on non-replayable POST requests (especially across cross-region mesh links).
const defaultUpstreamIdleConnTimeout = 4 * time.Second

// backendErrWarnInterval bounds WARN-level backend error logs to prevent journald log
// amplification during an upstream outage or 502/503 storm; burst errors fall back to Debug.
const backendErrWarnInterval = time.Second

// Config configures the edge. Zero values get defaults.
type Config struct {
	Geo  GeoLocator
	Moe  Moe
	WAF  WAF
	OTel OTelRUM
	// Addr is the loopback listen address (default 127.0.0.1:18090; install.sh uses :8090).
	Addr string
	// StateFile keeps the applied table across restarts (protojson, 0600). Empty: not persisted.
	StateFile string
	Log       *slog.Logger
	Now       func() time.Time
	// Transport reaches the backends (tests). Default: a dedicated http.Transport.
	Transport http.RoundTripper
	// IdleConnTimeout bounds how long idle keep-alive connections to backends stay pooled
	// (default 4 s, below Node.js/uvicorn 5 s and Bun 10 s defaults).
	IdleConnTimeout time.Duration
	// HealthInterval is the active health check period for hosts with a health path (10 s).
	HealthInterval time.Duration
	// AssetsDir serves toolbar.js/css from disk instead of the embedded copies (development).
	AssetsDir string
	// InjectHold is the most an injected page may send after its last </body> before the
	// edge stops waiting for the end to inject there (64 KiB; see injectPage).
	InjectHold int
	// MaxInjecting bounds the pages being injected at once, edge-wide (256); past it pages go
	// out without the toolbar. Memory for injection is about MaxInjecting × (InjectHold + 32 KiB).
	MaxInjecting int
	// HealthConcurrency bounds the active health checks running at once (16).
	HealthConcurrency int
	// HealthRetry is how soon a backend is checked again after a failed check, and while it
	// is out of the pool (1 s, at most HealthInterval).
	HealthRetry time.Duration
	// HealthFailures is how many consecutive failed checks take a backend out of the pool (3).
	// One success puts it back.
	HealthFailures int
	// NodeID is hashed into X-Berth-Id (errorpage.NodeTag); the id itself never leaves the node.
	NodeID string
	// AnalyticsTransport reaches the analytics provider (tests). Default: a transport that
	// refuses internal addresses.
	AnalyticsTransport http.RoundTripper
	// CacheDir is the response cache's disk tier (docs/EDGE-CACHE.md). Empty: memory only.
	CacheDir string
	// SitesDir holds staged zero-container .site packfiles (<agent-data>/edge/sites).
	SitesDir string
	// FetchStatic recovers a missing local .site bundle from the panel in the background.
	FetchStatic func(ctx context.Context, bundleID, expectedSHA256, destPath string) error
	// ArtifactState hands an authenticated host binding to the panel over mTLS.
	ArtifactState func(context.Context, *agentpb.ArtifactStateRequest) (*agentpb.ArtifactStateResponse, error)
	// RawSpoolDir holds crash-safe micro-batch Parquet spools for 100% full-fidelity raw edge
	// event ingest (<agent-data>/edge/raw-spool). Empty: in-memory batching only.
	RawSpoolDir string
	// RawBatchSink uploads encoded Zstd Parquet micro-batches to S3 (via presigned PUT) or panel.
	RawBatchSink RawParquetSink
}

// proxyBufferPool reuses 32 KiB copy buffers across httputil.ReverseProxy requests to eliminate
// per-request heap churn under high QPS.
type proxyBufferPool struct {
	pool sync.Pool
}

func newProxyBufferPool() *proxyBufferPool {
	return &proxyBufferPool{
		pool: sync.Pool{
			New: func() any {
				b := make([]byte, 32<<10)
				return &b
			},
		},
	}
}

func (p *proxyBufferPool) Get() []byte {
	return *p.pool.Get().(*[]byte)
}

func (p *proxyBufferPool) Put(b []byte) {
	if cap(b) >= 32<<10 {
		b = b[:32<<10]
		p.pool.Put(&b)
	}
}

// Server is the edge proxy. Create it with New; it is safe for concurrent use.
type Server struct {
	cfg           Config
	log           *slog.Logger
	tag           string
	ingressTiming string
	tab           atomic.Pointer[table]
	applyMu       sync.Mutex // serializes Apply; held while the WAF engine compiles its profiles
	// mu guards pools for the health checks, which must not wait for an Apply. Only Apply
	// writes pools, so it reads them under applyMu alone.
	mu    sync.Mutex
	pools map[string]*pool
	// outages survives pool rebuilds: it is keyed by host (outage.go).
	outages *outageTracker
	// scripts are the decoded request scripts of the applied table, by profile bytes (moe.go).
	scripts map[string]*scriptProfile
	tr      http.RoundTripper
	poolTr  *poolTransport
	rp      *httputil.ReverseProxy

	injecting   chan struct{} // MaxInjecting slots
	analytics   analyticsStats
	analyticsUp *analyticsUpstream
	rum         *otelRUMState

	gateways gatewayNonces

	// wafSlots bounds concurrent WAF inspections. Its limit is the plugin's advertised slot count
	// (wafCapacityReporter), wafCapacity (32) without a plugin, so the edge does not admit more
	// inspections than the engine has room for. Short bursts above it wait in a bounded FIFO
	// queue (wafQueueMax) until a slot opens or the inspection budget expires. wafLarge keeps
	// large bodies from taking all of them.
	wafSlots  wafGate
	wafLarge  wafGate
	wafKnown  wafVerdicts
	wafCost   wafCost
	wafHealth wafHealth
	// wafBuffering counts requests receiving their body prefix for inspection (waf.go).
	wafBufferMu         sync.Mutex
	wafBuffering        atomic.Int64
	wafBufferingOrgs    map[string]int // guarded by wafBufferMu
	wafBufferingRefused atomic.Uint64
	wafCapacity         atomic.Int64
	// wafResponseHeld counts requests holding a transaction the engine keeps for response
	// inspection (waf.go wafResponseLimit); wafResponseOverflow those that found no room.
	wafResponseHeld     atomic.Int64
	wafResponseOverflow atomic.Uint64
	wafResponseWarned   atomic.Int64 // unix time of the last "at capacity" log line
	backendErrWarned    atomic.Int64 // unix nanos of the last WARN-level backend error log line
	// wafDropped lists profile ids beyond the 32-active-profile cap (see apply): their hosts
	// stay routed under their declared failure policy but are not inspected on this node.
	wafDropped atomic.Pointer[[]string]
	// wafRate counts requests for custom rules with a rate limit. It lives here, not in a
	// table, so a count survives route-table updates (wafrate.go).
	wafRate *wafRateLimiter
	// State uses a separate, fail-closed budget across all site aliases.
	stateRate *wafRateLimiter
	// Feature flags (/_berth/flags) use a dedicated fail-closed per-IP/host rate & concurrency cap.
	flagsRate     *wafRateLimiter
	flagsInflight chan struct{}

	// Attack Mode Proof-of-Work fallback key (used only before panel pushes PowKey), auto-trigger state, and counters.
	localPowKey          []byte
	powAuto              *powAutoTracker
	checks               checkTally
	detect               *detector
	banSave              sync.Mutex
	powIssued            atomic.Uint64
	powPassed            atomic.Uint64
	powFailed            atomic.Uint64
	powBlockedNonBrowser atomic.Uint64
	powAutoTriggered     atomic.Uint64

	running atomic.Bool
	stopErr atomic.Pointer[string]

	cache      *edgeCache
	staticPool *staticBundlePool
	latency    *edgeLatencyTracker
	traffic    *edgeTrafficCollector
	rawIngest  *edgeRawIngestor
	proxyPool  *proxyBufferPool
}

type serviceHostKey struct {
	orgID     string
	serviceID string
}

type table struct {
	version      string
	hosts        map[string]*hostEntry
	serviceHosts map[serviceHostKey]map[string]struct{} // (org, service) -> canonical bound hostnames for self-referrer filtering
	keys         gatetoken.Keys
	revoked      map[string]bool
	panelURL     string
	purged       map[string]bool // cache purge ids this table carried (executed once)
	powKeys      [][]byte        // current and previous HMAC keys for Attack Mode PoW
	flagsKey     []byte          // persistent 32-byte HMAC key for signing /_berth/flags cookies
}

type hostEntry struct {
	clientIP      *clientPolicy // the platform policy, parsed once per Apply; nil: none
	wafIP         clientPolicy  // waf.ClientIP, parsed once at decode
	geo           *geoPolicy
	waf           *core.WAFProfile
	attackMode    *core.AttackModeProfile
	checks        *checkCounts   // nil without attackMode
	detect        *hostDetect    // attack detection policy (detect.go); nil: off
	gateway       *hostGateway   // whose signed visitor addresses count (gateway.go)
	guard         *hostGuard     // whose IP blocks count here (ipblocks.go)
	rateScope     string         // whose rate counts this host's requests belong to (rateScope)
	rules         *wafRuleSet    // custom WAF rules of waf, compiled; nil: none
	wafBroken     bool           // the host's WAF profile was rejected and asked for fail_closed: refuse requests
	script        *scriptProfile // nil: no request script
	cfg           *agentpb.EdgeHost
	pool          *pool
	toolbar       []byte // toolbar.json for visitors past the gate
	toolbarPublic []byte // toolbar.json on unprotected hosts: environment kind and status only
	analytics     *analyticsSnippet
	otelRUM       *core.OTelRUMProfile
	cache         bool                    // responses may be cached: not protected, not asleep, not cache_off
	storage       *storageHost            // a public bucket's domain: anonymous, read-only (storage.go)
	static        *staticHost             // a zero-container static site backed by a .site packfile (static.go)
	redirects     map[string]redirectRule // normalized exact-path redirect rules (redirects.go)
	flags         *flags.EdgePayload      // client-exposed feature flags served at /_berth/flags (flags.go)
}

// clientPolicy is the policy that decides this host's visitor address for everything but the
// WAF's own inspection: the platform's, else the WAF profile's, else the geo profile's, else
// direct.
func (e *hostEntry) clientPolicy() *clientPolicy {
	switch {
	case e.clientIP != nil:
		return e.clientIP
	case e.waf != nil:
		return &e.wafIP
	case e.geo != nil:
		return &e.geo.clientIP
	}
	return &directPolicy
}

// New restores the saved host table, or starts empty (every host answers 404).
func New(cfg Config) *Server {
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:18090"
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.HealthInterval <= 0 {
		cfg.HealthInterval = 10 * time.Second
	}
	if cfg.InjectHold <= 0 {
		cfg.InjectHold = 64 << 10
	}
	if cfg.MaxInjecting <= 0 {
		cfg.MaxInjecting = 256
	}
	if cfg.HealthConcurrency <= 0 {
		cfg.HealthConcurrency = 16
	}
	if cfg.HealthRetry <= 0 {
		cfg.HealthRetry = time.Second
	}
	cfg.HealthRetry = min(cfg.HealthRetry, cfg.HealthInterval)
	if cfg.HealthFailures <= 0 {
		cfg.HealthFailures = 3
	}
	if cfg.IdleConnTimeout <= 0 {
		cfg.IdleConnTimeout = defaultUpstreamIdleConnTimeout
	}
	tag := errorpage.NodeTag(cfg.NodeID)
	s := &Server{cfg: cfg, log: cfg.Log, tag: tag, ingressTiming: ingressTiming(tag), pools: map[string]*pool{}, outages: newOutageTracker(), injecting: make(chan struct{}, cfg.MaxInjecting),
		analyticsUp: newAnalyticsUpstream(cfg.Now, cfg.AnalyticsTransport), rum: newOTelRUMState(cfg.Now), wafRate: newWAFRateLimiter(cfg.Now),
		latency: newEdgeLatencyTracker(cfg.Now), traffic: newEdgeTrafficCollector(cfg.Now), proxyPool: newProxyBufferPool()}
	s.rawIngest = newEdgeRawIngestor(edgeRawIngestConfig{
		NodeID:   cfg.NodeID,
		SpoolDir: cfg.RawSpoolDir,
		Sink:     cfg.RawBatchSink,
		Now:      cfg.Now,
		Log:      cfg.Log,
	})
	s.wafCapacity.Store(32)
	s.tr = cfg.Transport
	if s.tr == nil {
		s.tr = &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:          4096,
			MaxIdleConnsPerHost:   1024,
			IdleConnTimeout:       cfg.IdleConnTimeout,
			ExpectContinueTimeout: time.Second,
			ReadBufferSize:        32 << 10,
			WriteBufferSize:       32 << 10,
		}
	}
	s.poolTr = &poolTransport{srv: s}
	s.rp = s.newReverseProxy()
	s.tab.Store(&table{hosts: map[string]*hostEntry{}, serviceHosts: map[serviceHostKey]map[string]struct{}{}, keys: gatetoken.Keys{}, revoked: map[string]bool{}})
	s.cache = newEdgeCache(cfg.CacheDir, s.log, cfg.Now)
	s.staticPool = newStaticBundlePool(cfg.SitesDir, cfg.FetchStatic, s.log)
	s.stateRate = newWAFRateLimiter(cfg.Now)
	s.stateRate.denyOverflow = true
	s.flagsRate = newWAFRateLimiter(cfg.Now)
	s.flagsRate.denyOverflow = true
	s.flagsInflight = make(chan struct{}, 64)
	s.localPowKey = make([]byte, 32)
	_, _ = rand.Read(s.localPowKey)
	s.powAuto = newPoWAutoTracker()
	s.detect = newDetector(cfg.Now)
	s.gateways.init(cfg.Now())
	s.wafSlots.limit, s.wafLarge.limit = s.wafSlotLimit, s.wafLargeLimit
	s.loadBans()
	s.loadState()
	s.loadAnalytics()
	return s
}

// CacheStatus is the response cache's counters and sizes (EdgeStatus.cache).
func (s *Server) CacheStatus() *agentpb.EdgeCacheStatus { return s.cache.status() }

// LatencySnapshot returns per-service 30s latency histograms and in-flight counts (EdgeStatus tags 25-28).
func (s *Server) LatencySnapshot() ([]*agentpb.EdgeServiceLatency, int64, int64, []int32) {
	return s.latency.snapshot()
}

// URL is what Traefik dials ("http://" + Addr).
func (s *Server) URL() string { return "http://" + s.cfg.Addr }

// Version is the applied table version ("" before the first Apply).
func (s *Server) Version() string { return s.tab.Load().version }

// DroppedWAFProfiles lists the profile ids that exceed this node's 32-active-profile capacity
// as of the last Apply: their hosts remain routed and use their declared WAF failure policy,
// but are not actually inspected on this node until capacity frees up. Chosen deterministically
// (the 32 lowest profile id strings are kept; see apply), never measured by memory use.
func (s *Server) DroppedWAFProfiles() []string {
	if p := s.wafDropped.Load(); p != nil {
		return append([]string(nil), (*p)...)
	}
	return nil
}

var validHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// ErrStale: the table is older than the applied one and was ignored.
var ErrStale = errors.New("stale edge version ignored")

// Apply replaces the host table. A nil message clears it. Invalid hosts and backends are
// skipped (the panel validates them; one bad entry must not take the others down).
func (s *Server) Apply(ae *agentpb.ApplyEdge) error {
	return s.ApplyWithClientIP(ae, nil)
}

// ApplyWithClientIP installs the platform policy with the same version as the host table.
func (s *Server) ApplyWithClientIP(ae *agentpb.ApplyEdge, policy *core.WAFClientIP) error {
	if policy != nil {
		if err := policy.Validate(); err != nil {
			return fmt.Errorf("invalid client IP policy: %w", err)
		}
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if err := s.apply(ae, policy); err != nil {
		return err
	}
	// The table serves from memory. A state file that cannot be written (full or read-only
	// disk) costs the next restart its head start, never this push: the Routes command it
	// belongs to must still apply the tenant routes.
	s.log.Info("edge: routes applied")
	if err := s.persist(ae, policy); err != nil {
		s.log.Warn("edge: table applied but not persisted", "err", err)
	}
	return nil
}

// apply is Apply without persistence (loadState). The stale check lives here so both paths share it.
func (s *Server) apply(ae *agentpb.ApplyEdge, policy *core.WAFClientIP) error {
	cur := s.tab.Load()
	if ae.GetVersion() != "" && cur.version != "" && versionLess(ae.GetVersion(), cur.version) {
		return fmt.Errorf("%w: %s < %s", ErrStale, ae.GetVersion(), cur.version)
	}
	t := &table{
		version:      ae.GetVersion(),
		hosts:        map[string]*hostEntry{},
		serviceHosts: map[serviceHostKey]map[string]struct{}{},
		keys:         gatetoken.NewKeys(ae.GetGatePublicKeys()...),
		revoked:      map[string]bool{},
		panelURL:     strings.TrimRight(ae.GetPanelUrl(), "/"),
		purged:       map[string]bool{},
	}
	for _, id := range ae.GetRevokedShareIds() {
		t.revoked[id] = true
	}
	for _, p := range ae.GetPurge() {
		t.purged[p.GetId()] = true
	}
	if k := ae.GetPowKey(); len(k) >= 16 {
		t.powKeys = append(t.powKeys, append([]byte(nil), k...))
	}
	if k := ae.GetPrevPowKey(); len(k) >= 16 {
		t.powKeys = append(t.powKeys, append([]byte(nil), k...))
	}
	if k := ae.GetNextPowKey(); len(k) >= 16 {
		t.powKeys = append(t.powKeys, append([]byte(nil), k...))
	}
	if len(t.powKeys) == 0 && len(s.localPowKey) > 0 {
		t.powKeys = [][]byte{s.localPowKey}
	}
	if k := ae.GetFlagsKey(); len(k) >= 16 {
		t.flagsKey = append([]byte(nil), k...)
	} else if len(s.localPowKey) > 0 {
		t.flagsKey = append([]byte(nil), s.localPowKey...)
	}
	var platformIP *clientPolicy
	if policy != nil {
		v := newClientPolicy(*policy)
		platformIP = &v
	}
	pools := map[string]*pool{}
	profiles := map[string]core.WAFProfile{}
	decoded := map[string]*scriptProfile{}
	geoDecoded := map[string]*geoPolicy{}
	type detectKey struct{ scope, raw string }
	detects := map[detectKey]*hostDetect{}
	guards := map[detectKey]*hostGuard{}
	for _, h := range ae.GetHosts() {
		host := strings.ToLower(strings.TrimSuffix(h.GetHost(), "."))
		if !validHost.MatchString(host) {
			s.log.Warn("edge: invalid host skipped", "host", h.GetHost())
			continue
		}
		var bs []*backend
		for _, b := range h.GetBackends() {
			u, err := url.Parse(b.GetUrl())
			if err != nil || u.Scheme != "http" || u.Host == "" || u.Path != "" && u.Path != "/" || u.User != nil {
				s.log.Warn("edge: invalid backend skipped", "host", host, "backend", b.GetUrl())
				continue
			}
			w := int(b.GetWeight())
			if w <= 0 {
				w = 1
			}
			nodeTag := "unknown"
			if nid := b.GetNodeId(); nid != "" {
				nodeTag = errorpage.NodeTag(nid)
			}
			bs = append(bs, &backend{addr: u.Host, weight: w, node: b.GetNodeId(), nodeTag: nodeTag, region: b.GetRegion()})
		}
		healthHost := strings.ToLower(strings.TrimSuffix(h.GetHealthHost(), "."))
		if healthHost != "" && !validHost.MatchString(healthHost) {
			s.log.Warn("edge: invalid health host skipped", "host", host, "health_host", h.GetHealthHost())
			healthHost = ""
		}
		p := s.pools[host]
		if p == nil || !p.same(bs, h.GetHealthPath(), healthHost) {
			old := p
			p = newPool(bs, h.GetHealthPath())
			p.host = healthHost
			if old != nil {
				p.inherit(old)
			}
		}
		p.setTimeout(healthTimeout(h.GetHealthTimeoutSeconds()))
		pools[host] = p
		if h.GetStorage() != nil {
			// A storage host is anonymous and read-only whatever else the entry says: the gate,
			// toolbar, WAF, scripts, geo routing and analytics do not apply to it.
			sh, err := newStorageHost(h.GetStorage())
			if err != nil {
				s.log.Warn("edge: invalid storage host skipped", "host", host, "err", err)
				delete(pools, host)
				continue
			}
			c := proto.Clone(h).(*agentpb.EdgeHost)
			c.Protected, c.Toolbar, c.ForwardUser, c.Wake, c.CacheOff = false, false, false, false, false
			c.SandboxTokenHash = ""
			c.WafProfileJson, c.ScriptProfileJson, c.GeoProfileJson, c.Analytics, c.OtelRumJson, c.AttackModeJson, c.FlagsJson, c.WafDetectionJson, c.WafGatewayJson = nil, nil, nil, nil, nil, nil, nil, nil, nil
			t.hosts[host] = &hostEntry{cfg: c, pool: p, clientIP: platformIP, storage: sh, guard: guardOf(h.GetWafDetectionJson(), h.GetOrgId(), h.GetEnvId()), cache: sh.mode != core.StorageCacheOff}
			continue
		}
		// A decode failure here used to fail the whole Apply (ErrStale aside, nothing else in
		// this loop returns an error), so one host with a WAF/geo profile outside this agent's
		// limits (e.g. a newer panel talking to an older agent) took every other host on the
		// table down with it. Log and serve that one host without the offending profile
		// (plain routing for geo, no WAF for that host) instead (G6).
		wp, err := decodeWAF(h.GetWafProfileJson())
		wafBroken := false
		if err != nil {
			// The profile's own failure policy still applies: a fail_closed host with a
			// profile this agent cannot use is refused, not served unguarded.
			wafBroken = wafFailClosedHint(h.GetWafProfileJson())
			s.log.Warn("edge: waf profile rejected", "host", host, "err", err, "fail_closed", wafBroken)
			wp = nil
		} else if wp != nil {
			// The engine compiles the profile without the custom rules (the edge judges
			// those), so it never sees them: editing a rule recompiles nothing.
			ep := *wp
			ep.Rules = nil
			profiles[wp.ID] = ep
		}
		var gp *geoPolicy
		if rawGeo := h.GetGeoProfileJson(); len(rawGeo) > 0 {
			if cached, ok := geoDecoded[string(rawGeo)]; ok {
				gp = cached
			} else if gp, err = decodeGeo(rawGeo); err != nil {
				s.log.Warn("edge: geo profile rejected; host served without geo routing", "host", host)
				gp = nil
			} else {
				geoDecoded[string(rawGeo)] = gp
			}
		}
		am, err := decodeAttackMode(h.GetAttackModeJson())
		if err != nil {
			s.log.Warn("edge: attack mode profile rejected; host served without PoW gate", "host", host, "err", err)
			am = nil
		}
		e := &hostEntry{cfg: h, pool: p, waf: wp, attackMode: am, rateScope: rateScope(h, host), rules: wafRulesOf(wp), wafBroken: wafBroken, geo: gp, script: s.scriptFor(h.GetScriptProfileJson(), decoded), clientIP: platformIP, cache: !h.GetProtected() && !h.GetWake() && !h.GetCacheOff(), redirects: compileRedirects(h.GetRedirects())}
		if am != nil {
			e.checks = s.checks.of(h.GetOrgId(), h.GetEnvId())
		}
		gk := detectKey{h.GetOrgId() + "/" + h.GetEnvId(), string(h.GetWafDetectionJson())}
		if e.guard = guards[gk]; e.guard == nil {
			e.guard = guardOf(h.GetWafDetectionJson(), h.GetOrgId(), h.GetEnvId())
			guards[gk] = e.guard
		}
		if raw := h.GetWafDetectionJson(); len(raw) > 0 {
			k := detectKey{e.rateScope, string(raw)}
			hd, seen := detects[k]
			if !seen {
				if hd, err = s.detect.decodeDetection(raw, h.GetOrgId(), h.GetEnvId(), e.rateScope); err != nil {
					s.log.Warn("edge: detection profile rejected; host served without attack detection", "host", host, "err", err)
				}
				detects[k] = hd
			}
			e.detect = hd
		}
		if e.gateway, err = decodeGateway(h.GetWafGatewayJson()); err != nil {
			s.log.Warn("edge: gateway keys rejected; the host trusts no gateway", "host", host, "err", err)
		}
		if wp != nil {
			e.wafIP = newClientPolicy(wp.ClientIP)
		}
		if h.GetToolbar() && !h.GetWake() {
			e.toolbar = toolbarJSON(host, h)
			e.toolbarPublic = toolbarPublicJSON(h)
		}
		if a := h.GetAnalytics(); a != nil && !h.GetWake() && a.GetScriptUrl() != "" && a.GetDataApi() != "" {
			e.analytics = newAnalyticsSnippet(a.GetScriptUrl(), a.GetDataDomain(), a.GetDataApi())
		}
		if !h.GetWake() {
			if rp, err := decodeOTelRUM(h.GetOtelRumJson()); err != nil {
				s.log.Warn("edge: otel RUM profile rejected; host served without browser RUM", "host", host)
			} else {
				e.otelRUM = rp
			}
			if fp, err := decodeEdgeFlags(h.GetFlagsJson()); err != nil {
				s.log.Warn("edge: feature flags payload rejected; host served without edge flags", "host", host, "err", err)
			} else {
				e.flags = fp
			}
		}
		if h.GetStatic() != nil {
			sh, err := newStaticHost(h.GetStatic())
			if err == nil {
				err = sh.compileProxies(h)
			}
			if err != nil {
				s.log.Warn("edge: invalid static host skipped", "host", host, "err", err)
				delete(pools, host)
				continue
			}
			e.static = sh
		}
		t.hosts[host] = e
		if orgID, svcID := h.GetOrgId(), h.GetServiceId(); orgID != "" && svcID != "" {
			if canon := core.CanonicalTrafficHost(host); canon != "" {
				sk := serviceHostKey{orgID: orgID, serviceID: svcID}
				set := t.serviceHosts[sk]
				if set == nil {
					set = map[string]struct{}{}
					t.serviceHosts[sk] = set
				}
				set[canon] = struct{}{}
			}
		}
	}

	if s.cfg.WAF != nil {
		ps := make([]core.WAFProfile, 0, len(profiles))
		keys := make([]string, 0, len(profiles))
		for key := range profiles {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys[:min(len(keys), 32)] {
			ps = append(ps, profiles[key])
		}
		// Excess profiles remain in the routing table and use their declared failure policy,
		// invisibly to anyone who didn't already know the 32-profile cap. Record which ones so
		// the platform/project views can say which hosts are not actually inspected.
		dropped := append([]string(nil), keys[min(len(keys), 32):]...)
		s.wafDropped.Store(&dropped)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := s.cfg.WAF.Configure(ctx, ps)
		cancel()
		if err != nil {
			s.log.Warn("WAF profiles pending; affected hosts use their failure policy", "err", err)
		}
		// Keep admission aligned with what the plugin can actually run concurrently, rather than
		// a fixed guess that can be well below (503 storms under load) or above (false WAF-busy
		// rejections while slots sit idle) the engine's real slot count.
		if cw, ok := s.cfg.WAF.(wafCapacityReporter); ok {
			if c := cw.Capacity(); c > 0 {
				s.setWAFCapacity(int64(min(max(c, 1), 1024)))
			}
		}
	}
	s.mu.Lock()
	s.pools = pools
	s.mu.Unlock()
	s.linkOutages(t, pools)
	s.scripts = decoded
	s.tab.Store(t)
	s.detect.dropScopes(t)
	s.checks.keep(t)
	var routed []latencyKey
	scripts := map[string]bool{}
	for _, e := range t.hosts {
		if e.storage == nil && e.cfg.GetServiceId() != "" && e.cfg.GetEnvId() != "" {
			routed = append(routed, latencyKey{serviceID: e.cfg.GetServiceId(), envID: e.cfg.GetEnvId()})
		}
		if e.analytics != nil {
			scripts[e.analytics.ScriptURL] = true
		}
	}
	s.latency.setRouted(routed)
	s.traffic.setVisitorSalts(ae.GetVisitorSaltDay(), ae.GetVisitorSalt(), ae.GetNextVisitorSaltDay(), ae.GetNextVisitorSalt())
	s.analyticsUp.retain(scripts)
	s.cache.configure(ae.GetCache())
	s.cache.sync(t, cur.purged, ae.GetPurge())
	return nil
}

// versionLess orders route versions (zero-padded "<seq>-<hash>", or plain integers).
func versionLess(a, b string) bool {
	ai, aerr := strconv.ParseUint(a, 10, 64)
	bi, berr := strconv.ParseUint(b, 10, 64)
	if aerr == nil && berr == nil {
		return ai < bi
	}
	return a < b
}

type toolbarMeta struct {
	Host      string        `json:"host"`
	Env       toolbarEnv    `json:"env"`
	Service   string        `json:"service"`
	Branch    string        `json:"branch"`
	Commit    toolbarCommit `json:"commit"`
	PR        *toolbarPR    `json:"pr"`
	Status    string        `json:"status"`
	Protected bool          `json:"protected"`
	Links     toolbarLinks  `json:"links"`
	Logout    string        `json:"logout"`
}

type toolbarEnv struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}
type toolbarCommit struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
}
type toolbarPR struct {
	Number int32  `json:"number"`
	URL    string `json:"url"`
}
type toolbarLinks struct {
	Open  string `json:"open"`
	Logs  string `json:"logs"`
	Share string `json:"share"`
	PR    string `json:"pr"`
}

func toolbarJSON(host string, h *agentpb.EdgeHost) []byte {
	d := h.GetDeployment()
	m := toolbarMeta{
		Host:      host,
		Env:       toolbarEnv{Name: d.GetEnvName(), Kind: d.GetEnvKind()},
		Service:   d.GetServiceName(),
		Branch:    d.GetBranch(),
		Commit:    toolbarCommit{SHA: d.GetCommitSha(), Message: d.GetCommitMessage()},
		Status:    d.GetStatus(),
		Protected: h.GetProtected(),
		Links:     toolbarLinks{Open: safeLink(d.GetOpenUrl()), Logs: safeLink(d.GetLogsUrl()), PR: safeLink(d.GetPrUrl())},
		Logout:    "/_berth/logout",
	}
	if h.GetProtected() {
		m.Links.Share = safeLink(d.GetShareUrl())
	}
	if d.GetPrNumber() > 0 {
		m.PR = &toolbarPR{Number: d.GetPrNumber(), URL: m.Links.PR}
	}
	b, _ := json.Marshal(m)
	return b
}

// ToolbarJSON is the toolbar.json a visitor past the gate gets for h (the demo serves it on its
// unprotected hosts too, to show the full toolbar).
func ToolbarJSON(h *agentpb.EdgeHost) []byte {
	return toolbarJSON(strings.ToLower(h.GetHost()), h)
}

// toolbarPublicJSON is what anyone may read on an unprotected toolbar host: no commit message,
// branch, pull request (the repository name), panel links or ids.
func toolbarPublicJSON(h *agentpb.EdgeHost) []byte {
	d := h.GetDeployment()
	b, _ := json.Marshal(map[string]any{
		"env":       map[string]string{"kind": d.GetEnvKind()},
		"status":    d.GetStatus(),
		"protected": false,
		"reduced":   true,
	})
	return b
}

// safeLink keeps only absolute http(s) URLs, so the toolbar never renders a javascript: link.
func safeLink(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return ""
	}
	return u.String()
}

// Listen binds cfg.Addr. The address must be loopback: the edge trusts X-Forwarded-* from its
// peer, which must be the node's own Traefik.
func (s *Server) Listen() (net.Listener, error) {
	ap, err := netip.ParseAddrPort(s.cfg.Addr)
	if err != nil || !ap.Addr().IsLoopback() {
		return nil, fmt.Errorf("edge: listen address must be a loopback ip:port, got %q", s.cfg.Addr)
	}
	ln, err := handover.Listen("edge", s.cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("edge: %w", err)
	}
	return ln, nil
}

// Port is the listen port of cfg.Addr (0 when unparsable).
func (s *Server) Port() int {
	ap, err := netip.ParseAddrPort(s.cfg.Addr)
	if err != nil {
		return 0
	}
	return int(ap.Port())
}

// ListenAndServe serves on cfg.Addr until ctx ends.
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := s.Listen()
	if err != nil {
		s.setStopped(err.Error())
		return err
	}
	return s.Serve(ctx, ln)
}

// Running reports whether the edge serves, and why not (Hello and Heartbeat).
func (s *Server) Running() (bool, string) {
	if s.running.Load() {
		return true, ""
	}
	if p := s.stopErr.Load(); p != nil {
		return false, *p
	}
	return false, "edge proxy is not listening"
}

func (s *Server) setStopped(why string) {
	s.running.Store(false)
	s.stopErr.Store(&why)
}

// Serve serves on ln until ctx ends, and runs the active health checks.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	hs := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, Protocols: &protocols}
	go s.healthLoop(ctx)
	// The counters are saved while serving too: a crash or a kill loses a minute of them, not
	// everything since the agent started.
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		bans := time.NewTicker(5 * time.Second)
		defer bans.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-bans.C:
				s.saveBans()
			case <-t.C:
				s.cache.saveCounters()
				s.saveAnalytics()
				s.detect.sweep()
			}
		}
	}()
	s.running.Store(true)
	err := handover.Serve(ctx, hs, ln)
	cancel()
	// After the last request: what a restart would lose goes to the cache directory.
	s.rum.close()
	s.cache.close()
	s.staticPool.close()
	s.saveAnalytics()
	s.saveBans()
	if err == nil {
		s.setStopped("edge proxy stopped")
		return nil
	}
	s.setStopped("edge proxy stopped: " + err.Error())
	return err
}

// linkOutages points every pool at the outage tracker and ends outages of hosts that left, lost
// their backends or became wake hosts (their backends are the panel's wake page).
func (s *Server) linkOutages(t *table, pools map[string]*pool) {
	wake := map[string]bool{}
	for host, p := range pools {
		e := t.hosts[host]
		if e == nil {
			continue
		}
		w := e.cfg.GetWake()
		wake[host] = w
		p.out.Store(&outageRef{tr: s.outages, host: host, service: e.cfg.GetServiceId(), env: e.cfg.GetEnvId(), wake: w})
	}
	s.outages.sync(pools, wake, s.cfg.Now())
}
