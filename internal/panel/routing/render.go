// Package routing turns the route table (live instances, domains, certificates) into one
// Traefik v3 dynamic configuration document and pushes it to every ingress agent.
package routing

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
	"google.golang.org/protobuf/proto"
)

// Options configures rendering. Zero values get the defaults below.
type Options struct {
	// CertDir prefixes cert file paths in tls.certificates. The default is the literal
	// placeholder ${BERTH_CERT_DIR}, which the agent replaces with the directory as Traefik sees
	// it (the agent writes <CertFile.name>.crt/.key there).
	CertDir string // default ${BERTH_CERT_DIR}
	// PanelBackend is the URL Traefik uses to reach the panel (UI + ACME HTTP-01 answers).
	PanelBackend string // default http://127.0.0.1:7000
	// PanelHost, when set, routes https://<PanelHost> to the panel.
	PanelHost string
	// PanelHosts adds panel hostnames evaluated at every render (the panel domain set from the
	// UI and one waiting for its switch, panelurl.Provider.Hosts). They are routed and reserved
	// like PanelHost.
	PanelHosts func() []string
	// HealthInterval is Traefik's active health check period for user services.
	HealthInterval time.Duration // default 10s

	// Multi-ingress (P1). The control node's Traefik uses PanelBackend; the others use
	// RemotePanelBackend, or, when that is empty and RemotePanelPort is set, the control
	// node's backend (mesh) IP on that port. Both empty: PanelBackend everywhere (one node).
	RemotePanelBackend string
	RemotePanelPort    int
	// StandbyPanelBackends are further panel origins after PanelBackend (the panel_http_backends
	// setting). Without a relay, Traefik balances over all backends with a health check.
	StandbyPanelBackends []string
	// PanelRelay: the node's agent serves the panel relay on loopback, so the panel service points
	// at PanelRelayURLToken and the relay gets every backend (ApplyRoutes.panel_relay).
	PanelRelay bool
	// Passthrough routes TLS hosts untouched (SNI, no termination) to a TCP backend on the
	// websecure entrypoint: Headscale's control endpoint and its embedded DERP, which
	// terminate TLS themselves. These are the control node's routes; the other ingress nodes
	// send the same names to the control node's ingress (Refresher.relayedPassthrough).
	Passthrough []Passthrough
	// AgentPassthrough adds passthrough routes read at every render: the names agents dial on
	// 443 to reach the panel's gRPC listener through the ingress (agent endpoints of the form
	// name:443, which change at runtime). They are routes like Passthrough in every respect:
	// reserved, and passed on by the other ingress nodes. A name Passthrough already has is
	// left to it.
	AgentPassthrough func() []Passthrough
	// SeqFile persists the route version sequence (data dir), so versions keep growing across
	// panel restarts and clock steps. Empty: kept in memory only.
	SeqFile string
	// DegradedAfter is the number of consecutive unconfirmed pushes after which an ingress node
	// is marked degraded (a node warning; default 3). DegradedGrace later (default 2 min) it no
	// longer counts as a node that must confirm before old instances are stopped. Pushes to it
	// continue, and the first confirmation clears it.
	DegradedAfter int
	DegradedGrace time.Duration
	// DisconnectGrace is how long a node that dropped its agent stream keeps its backends in
	// the routes (presence.Clock; default 2 min, the orchestrator's OfflineGrace). Its running
	// containers are still there; Traefik's health checks cover the ones that are not.
	DisconnectGrace time.Duration

	// NoEdge renders the document of an ingress node whose edge proxy is not running (older
	// agent, --edge off, port busy; core.Node.EdgeProxy): protected hostnames fail closed (503,
	// EdgeUnavailableService), toolbar-only ones get direct routes without the toolbar, and no
	// edge table goes along. Set per node by the refresher.
	NoEdge bool
	NoMoe  bool
	NoWAF  bool // agent cannot interpret WAF profiles; closed policies use a static 503
	// NoWAFRules: the agent interprets WAF profiles but not their custom rules. The rules are
	// not sent; a fail-closed profile that carries rules gets the static 503 instead, since the
	// agent would otherwise enforce a weaker policy than the one configured.
	NoWAFRules bool
	// NoWAFRate: the agent evaluates custom rules but does not count requests, so it would skip
	// rules that carry a rate. Those are not sent; a fail-closed profile that carries one gets
	// the static 503, for the same reason as NoWAFRules.
	NoWAFRate bool
	// NoWAFAPIRoutes: the agent does not understand exact exclusion paths, API routes and gateway
	// keys. It gets the profile without them: it would read the first as wider than they are.
	NoWAFAPIRoutes bool
	// NoEdgeStorage: the agent does not serve EdgeHost.storage (Hello.edge_storage), so a public
	// bucket's domain keeps going to the panel's anonymous storage proxy on this node.
	NoEdgeStorage bool
	// NoStaticEdge: the agent does not serve EdgeHost.static (Hello.static_edge), so static site
	// domains fail closed with 503 EdgeUnavailable on this node.
	NoStaticEdge bool
	// Legacy agents skip a host altogether if the bundle ID is empty.
	NoStaticWaiting bool
	// NodeTag is the ingress node's errorpage.NodeTag, sent in X-Berth-Id. Empty: no X-Berth-Id.
	NodeTag string
	// NodeID is the ingress node this document is for. An instance published on a loopback
	// address (core.LoopbackBackend) is reachable only from its own node, so it is left out of
	// every other node's document: Traefik servers and the edge backend table alike. A hostname
	// whose every backend is left out gets no router on that node (the catch-all 404), never a
	// backend it cannot dial. Empty: no instance is left out (a single-node panel).
	NodeID string
}

// ReservedHosts are the hostnames the platform itself serves (the panel, Headscale, DERP):
// tenant domains with these names are never routed.
func ReservedHosts(opt Options) map[string]bool {
	out := map[string]bool{}
	for _, h := range panelHosts(opt) {
		out[h] = true
	}
	for _, p := range opt.passthrough() {
		if h := strings.ToLower(strings.TrimSuffix(p.Host, ".")); h != "" {
			out[h] = true
		}
	}
	return out
}

// passthrough is Passthrough followed by what AgentPassthrough returns now.
func (o Options) passthrough() []Passthrough {
	if o.AgentPassthrough == nil {
		return o.Passthrough
	}
	out := slices.Clone(o.Passthrough)
	for _, p := range o.AgentPassthrough() {
		host := strings.ToLower(strings.TrimSuffix(p.Host, "."))
		if !slices.ContainsFunc(out, func(q Passthrough) bool { return strings.EqualFold(strings.TrimSuffix(q.Host, "."), host) }) {
			out = append(out, p)
		}
	}
	return out
}

// panelHosts are the valid panel hostnames, lowercase, sorted, without duplicates.
func panelHosts(opt Options) []string {
	all := []string{opt.PanelHost}
	if opt.PanelHosts != nil {
		all = append(all, opt.PanelHosts()...)
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range all {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if h == "" || seen[h] || !isValidHost(h) {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// Passthrough is one SNI passthrough route.
type Passthrough struct {
	Name    string // router/service name suffix, e.g. headscale, derp
	Host    string // SNI hostname
	Backend string // host:port Traefik dials
}

func (o Options) withDefaults() Options {
	if o.CertDir == "" {
		o.CertDir = CertDirPlaceholder
	}
	o.CertDir = strings.TrimRight(o.CertDir, "/")
	if o.PanelBackend == "" {
		o.PanelBackend = "http://127.0.0.1:7000"
	}
	if o.HealthInterval == 0 {
		o.HealthInterval = 10 * time.Second
	}
	return o
}

// Input is the route table. Instances should be healthy ones; instances with Weight 0 or a
// state other than healthy are ignored.
type Input struct {
	Instances []core.Instance
	Services  map[string]core.Service // by service id
	Domains   []core.Domain
	Certs     []core.Certificate
	Now       time.Time
	// Sleeping are ids of preview environments that are asleep or starting (P1): their
	// hostnames with no routed instance go to the panel, which shows a wake page (and wakes
	// the environment when it is asleep).
	Sleeping map[string]bool
	// SleepingServices are ids of Scale-to-Zero services whose production containers are
	// sleeping or waking: their production hostnames with no routed instance go to the panel's
	// auto-wake handler (EdgeHost.AutoWake = true) instead of the not-ready page.
	SleepingServices map[string]bool
	// Edge lists the domains that go through the ingress nodes' edge proxy (preview protection
	// and toolbar); nil: none.
	Edge *EdgeInput
	// Previews are the ids of all preview environments; their hostnames get X-Robots-Tag noindex.
	Previews map[string]bool
	// Storage holds the public bucket domains (by domain id) the ingress edge may serve as
	// storage hosts; nil: none.
	Storage map[string]core.StorageEdgeHost
	// StorageMembers maps the head service of a storage cluster (the one that owns the storage
	// domains) to its other members. Their routable instances are pooled behind the head's
	// domains: any member serves any request, since the cluster shares keys and metadata. Only a
	// storage service of the head's organization and project joins; nil: no cluster.
	StorageMembers map[string][]string
	// NodeRegions is the region of each node (missing or empty: none). A cluster's pool prefers the
	// members in the region of the ingress node this document is for (Options.NodeID).
	NodeRegions map[string]string
	// StatusPageHosts are enabled custom domains bound to public status pages. Each routes on
	// websecure to the panel (which enforces strict read-only status-page-only dispatch) and
	// receives platform certificate selection.
	StatusPageHosts []string
	// StaticDeployments holds live zero-container static site deployments keyed by [serviceID, envID].
	StaticDeployments map[[2]string]core.LiveStaticDeployment
	// SandboxPreviewRoutes holds active P1a temporary HTTPS preview ports on running sandboxes.
	SandboxPreviewRoutes []core.SandboxPreviewRoute
	// SandboxDataDomain is the single direct sandbox data-plane hostname (e.g. sbx.<baseDomain>).
	SandboxDataDomain string
	// SandboxDataNodes lists online worker nodes with active direct sandbox data-plane listeners.
	SandboxDataNodes []SandboxDataNode
}

// Rendered is one dynamic config document plus what goes along with it.
type Rendered struct {
	YAML []byte
	// Hash covers the route document before its confirmation marker, certificate contents and
	// edge table and client IP policy. The final YAML includes a service named after it, so even certificate renewal
	// changes the file provider's document and can be confirmed through Traefik's API.
	Hash string
	// Certs are the certificates referenced from tls.certificates (file stem = cert id).
	Certs []core.Certificate
	// ExpectServices includes the document's unique marker: stable user-service names alone
	// cannot prove that Traefik applied a change to their backends or TLS certificates.
	ExpectServices []string
	// Edge is the edge proxy's host table (version set by the refresher); nil without Input.Edge.
	Edge *agentpb.ApplyEdge
	// PanelRelay is the relay's backends and health path; nil without Options.PanelRelay.
	PanelRelay *agentpb.PanelRelay
	// ClientIPPolicy is the independent platform policy JSON, or nil for legacy semantics.
	ClientIPPolicy []byte
}

// CertDirPlaceholder is substituted by the agent when it writes the dynamic config.
const CertDirPlaceholder = "${BERTH_CERT_DIR}"

// PanelRelayURLToken is the panel service's server URL on a node with the panel relay; the agent
// replaces it with its loopback relay.
const PanelRelayURLToken = "${BERTH_PANEL_RELAY_URL}"

const (
	panelService       = "berth-panel"
	panelHealthPath    = "/api/v1/healthz"
	redirectMW         = "berth-redirect-https"
	errorsMiddleware   = "berth-errors"
	retryMiddleware    = "berth-retry"
	restartMiddleware  = "berth-restart-wait"
	compressMiddleware = "berth-compress"
	tenantTransport    = "berth-backends"
	grpcTransport      = "berth-backends-grpc"
	nodeHeadersMW      = "berth-node-hdr"
	robotsMW           = "berth-robots-nx"
	notFoundRouter     = "berth-not-found"
	acmePathPrefix     = "/.well-known/acme-challenge/"
	configMarkerPrefix = "berth-config-"
)

// Names of Traefik objects. IDs are platform-generated, but sanitize anyway so a strange ID can
// never break the document.
var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

var validHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func safe(s string) string {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return unsafeName.ReplaceAllString(s, "_")
		}
	}
	return s
}

func isValidHost(s string) bool {
	if len(s) == 0 {
		return false
	}
	labelStart := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if i == labelStart || s[i-1] == '-' {
				return false
			}
			labelStart = i + 1
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		if c == '-' && i > labelStart {
			continue
		}
		return false
	}
	return labelStart < len(s) && s[len(s)-1] != '-'
}

// Router name prefixes. Traefik reports per-router request counts under these names (plus
// "@file"), which the preview sweeper maps back to domains.
const (
	DomainRouterPrefix = "dom-"
	WakeRouterPrefix   = "wake-"
	// NotReadyRouterPrefix is not DomainRouterPrefix: these routes answer with the platform
	// page, so they must not count as application traffic for the preview sweeper.
	NotReadyRouterPrefix = "notready-"
)

// ServiceName is the Traefik service for a (service, environment).
func ServiceName(serviceID, envID string) string {
	return "svc-" + safe(serviceID) + "-" + safe(envID)
}

// Traefik document types. Field order is fixed by the structs; maps are sorted by yaml.v3.
type doc struct {
	HTTP httpConf `yaml:"http"`
	TCP  *tcpConf `yaml:"tcp,omitempty"`
	TLS  *tlsConf `yaml:"tls,omitempty"`
}

type tcpConf struct {
	Routers  map[string]tcpRouter  `yaml:"routers"`
	Services map[string]tcpService `yaml:"services"`
}

type tcpRouter struct {
	EntryPoints []string `yaml:"entryPoints"`
	Rule        string   `yaml:"rule"`
	Service     string   `yaml:"service"`
	TLS         tcpTLS   `yaml:"tls"`
}

type tcpTLS struct {
	Passthrough bool `yaml:"passthrough"`
}

type tcpService struct {
	LoadBalancer tcpLB `yaml:"loadBalancer"`
}

type tcpLB struct {
	Servers []tcpServer `yaml:"servers"`
}

type tcpServer struct {
	Address string `yaml:"address"`
}

type httpConf struct {
	Routers           map[string]router           `yaml:"routers"`
	Middlewares       map[string]middleware       `yaml:"middlewares"`
	Services          map[string]service          `yaml:"services"`
	ServersTransports map[string]serversTransport `yaml:"serversTransports,omitempty"`
}

type serversTransport struct {
	MaxIdleConnsPerHost int                `yaml:"maxIdleConnsPerHost,omitempty"`
	ForwardingTimeouts  forwardingTimeouts `yaml:"forwardingTimeouts"`
}

type forwardingTimeouts struct {
	DialTimeout     string `yaml:"dialTimeout"`
	IdleConnTimeout string `yaml:"idleConnTimeout,omitempty"`
}

type router struct {
	EntryPoints []string  `yaml:"entryPoints"`
	Rule        string    `yaml:"rule"`
	Priority    int       `yaml:"priority,omitempty"`
	Middlewares []string  `yaml:"middlewares,omitempty"`
	Service     string    `yaml:"service"`
	TLS         *struct{} `yaml:"tls,omitempty"`
}

type middleware struct {
	RedirectScheme *redirectScheme `yaml:"redirectScheme,omitempty"`
	Headers        *headersMW      `yaml:"headers,omitempty"`
	ReplacePath    *replacePathMW  `yaml:"replacePath,omitempty"`
	Errors         *errorsMW       `yaml:"errors,omitempty"`
	Retry          *retryMW        `yaml:"retry,omitempty"`
	Compress       *compressMW     `yaml:"compress,omitempty"`
}

// compressMW is Traefik v3's response compression (gzip/Brotli/zstd, chosen by the client's
// Accept-Encoding). It is attached to every router this package renders for a tenant host, an
// edge-fronted host and the panel itself, ordered after the headers middleware and before retry
// (render's tenantMiddleware/pageRouter/edge-router call sites) so it compresses the one response
// that is actually settled on, not an individual retried attempt. It only ever rewrites the
// Traefik-to-client leg of a response; the agent's loopback hop to the Edge proxy or the
// application (where WAF inspects the plain body) is untouched (ARCHITECTURE.md §6).
type compressMW struct {
	Encodings            []string `yaml:"encodings"`
	MinResponseBodyBytes int      `yaml:"minResponseBodyBytes"`
	// ExcludedContentTypes only adds to Traefik's own defaults (grpc is hardcoded, never
	// compressed, regardless of this list): text/event-stream must stay uncompressed too, or
	// Traefik buffers it and breaks streaming.
	ExcludedContentTypes []string `yaml:"excludedContentTypes,omitempty"`
}

// CompressionEnabled: every router this package renders carries the compress middleware, so
// an ingress node that holds the table compresses responses (the edge overview reports it).
const CompressionEnabled = true

var compressSettings = middleware{Compress: &compressMW{
	// Keep br alongside zstd and gzip: when the edge already returns Content-Encoding: br
	// (static bundles and warmed cache hits), Traefik passes it through without re-compressing,
	// while cache misses, dynamic/SSR/injected responses, br-only clients, and older agents
	// during rolling upgrades still get Brotli.
	Encodings:            []string{"zstd", "br", "gzip"},
	MinResponseBodyBytes: 1024,
	// Traefik has no default exclusions but application/grpc: without this list every image,
	// font, video and archive is compressed again on every request and comes out no smaller.
	ExcludedContentTypes: []string{"text/event-stream", "application/grpc",
		"image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/heic", "image/jxl",
		"font/woff", "font/woff2", "application/font-woff", "application/font-woff2",
		"video/mp4", "video/webm", "video/quicktime", "video/ogg", "audio/mpeg", "audio/mp4", "audio/aac", "audio/ogg", "audio/webm", "audio/flac",
		"application/zip", "application/gzip", "application/x-gzip", "application/zstd", "application/x-7z-compressed", "application/x-rar-compressed",
		"application/x-bzip2", "application/x-xz", "application/pdf"},
}}

// retryMW is attached to an application's GET/HEAD routes only: no response does not prove that
// a write never reached it. restartMiddleware is on every method (addRestartWait).
type retryMW struct {
	Attempts        int    `yaml:"attempts"`
	InitialInterval string `yaml:"initialInterval"`
}

type redirectScheme struct {
	Scheme    string `yaml:"scheme"`
	Permanent bool   `yaml:"permanent"`
}

// headersMW sets response headers; an empty value removes the header, so an application cannot
// forge X-Berth-Error.
type headersMW struct {
	CustomResponseHeaders map[string]string `yaml:"customResponseHeaders"`
}

type replacePathMW struct {
	Path string `yaml:"path"`
}

// errorsMW replaces an upstream 502 or 504 with the panel's page.
type errorsMW struct {
	Status  []string `yaml:"status"`
	Service string   `yaml:"service"`
	Query   string   `yaml:"query"`
}

type service struct {
	LoadBalancer *loadBalancer `yaml:"loadBalancer,omitempty"`
	Weighted     *weighted     `yaml:"weighted,omitempty"`
	Failover     *failover     `yaml:"failover,omitempty"`
}

// failover sends everything to Service while it is healthy and to Fallback only while it
// is not. HealthCheck (empty) makes the failover itself report health, which a failover
// nested as another one's fallback needs.
type failover struct {
	Service     string    `yaml:"service"`
	Fallback    string    `yaml:"fallback"`
	HealthCheck *struct{} `yaml:"healthCheck,omitempty"`
}

type loadBalancer struct {
	Servers          []server     `yaml:"servers"`
	PassHostHeader   bool         `yaml:"passHostHeader"`
	HealthCheck      *healthCheck `yaml:"healthCheck,omitempty"`
	ServersTransport string       `yaml:"serversTransport,omitempty"`
}

type server struct {
	URL string `yaml:"url"`
}

type healthCheck struct {
	Mode     string `yaml:"mode,omitempty"` // "grpc": grpc.health.v1 instead of an HTTP GET
	Path     string `yaml:"path"`
	Interval string `yaml:"interval"`
	Timeout  string `yaml:"timeout"`
	// Hostname is sent as Host (empty: the backend address).
	Hostname string `yaml:"hostname,omitempty"`
	// FollowRedirects is false on HTTP checks (omitted on gRPC checks): a 3xx answer is healthy,
	// as for the agent's and the edge proxy's checks. Followed, a redirect to https://<public host>/
	// would send the check out through the public ingress instead of to the backend.
	FollowRedirects *bool `yaml:"followRedirects,omitempty"`
	// Headers are sent with every HTTP check: the fixed probe User-Agent, so an app can leave
	// Traefik's checks out of its access log.
	Headers map[string]string `yaml:"headers,omitempty"`
}

type weighted struct {
	Services []weightedRef `yaml:"services"`
	// HealthCheck (empty) makes the weighted service skip a child whose servers are all down, so a
	// region with no healthy member sends nothing to it.
	HealthCheck *struct{} `yaml:"healthCheck,omitempty"`
}

type weightedRef struct {
	Name   string `yaml:"name"`
	Weight int    `yaml:"weight"`
}

type tlsConf struct {
	Certificates []certRef `yaml:"certificates"`
}

type certRef struct {
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
}

type svcEnvKey struct{ svc, env string }

type certEntry struct {
	cert    *core.Certificate
	rawName string
}

// certIndex indexes non-expired HTTP certificates by exact hostname and single-label wildcard
// suffix so host certificate selection runs in O(1) per host instead of O(H*C).
type certIndex struct {
	exact map[string][]certEntry
	wild  map[string][]certEntry
}

func newCertIndex(certs []core.Certificate, now time.Time) certIndex {
	idx := certIndex{}
	for i := range certs {
		c := &certs[i]
		if len(c.CertPEM) == 0 || !c.NotAfter.After(now) || c.Purpose != "" {
			continue
		}
		for _, name := range c.Domains {
			lower := strings.ToLower(name)
			if strings.HasPrefix(lower, "*.") {
				if idx.wild == nil {
					idx.wild = make(map[string][]certEntry, len(certs))
				}
				suffix := lower[1:]
				idx.wild[suffix] = append(idx.wild[suffix], certEntry{cert: c, rawName: name})
			} else {
				if idx.exact == nil {
					idx.exact = make(map[string][]certEntry, len(certs))
				}
				idx.exact[lower] = append(idx.exact[lower], certEntry{cert: c, rawName: name})
			}
		}
	}
	return idx
}

func (idx certIndex) selectCert(org, project, host string) *core.Certificate {
	var best *core.Certificate
	score := -1
	consider := func(entries []certEntry) {
		for _, e := range entries {
			c := e.cert
			if c.ProjectID != "" {
				if c.OrgID != org || c.ProjectID != project {
					continue
				}
			} else if c.OrgID != "" {
				if c.OrgID != org {
					continue
				}
			}
			v := 0
			if e.rawName == host {
				v++
			}
			if c.DNSManaged {
				v += 2
			}
			if c.ProjectID != "" {
				v += 4
			}
			if v > score || (v == score && (best == nil || c.NotAfter.After(best.NotAfter))) {
				best = c
				score = v
			}
		}
	}
	if len(idx.exact) > 0 {
		consider(idx.exact[host])
	}
	if len(idx.wild) > 0 {
		if dot := strings.IndexByte(host, '.'); dot > 0 {
			consider(idx.wild[host[dot:]])
		}
	}
	return best
}

// preparedRender holds input-derived indexes shared across every ingress node variant rendered
// in a single Refresher snapshot.
type preparedRender struct {
	in               Input
	domainsBySvcEnv  map[svcEnvKey][]core.Domain
	domainByHost     map[string]core.Domain
	storageEndpoints map[svcEnvKey]bool
	heads            map[string]string
	clusterHeads     map[string]bool
	certs            certIndex
	instsBySvcEnv    map[svcEnvKey][]core.Instance
}

func prepareRender(in Input) *preparedRender {
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	p := &preparedRender{
		in:               in,
		domainsBySvcEnv:  make(map[svcEnvKey][]core.Domain, len(in.Services)),
		domainByHost:     make(map[string]core.Domain, len(in.Domains)),
		storageEndpoints: map[svcEnvKey]bool{},
		heads:            memberHeads(in),
		clusterHeads:     map[string]bool{},
		certs:            newCertIndex(in.Certs, in.Now),
	}
	for _, domain := range in.Domains {
		k := svcEnvKey{domain.ServiceID, domain.EnvironmentID}
		p.domainsBySvcEnv[k] = append(p.domainsBySvcEnv[k], domain)
		if domain.StorageEndpoint || domain.StorageBucket != "" {
			p.storageEndpoints[k] = true
		}
		if domain.Hostname != "" {
			lh := strings.ToLower(domain.Hostname)
			if _, exists := p.domainByHost[lh]; !exists {
				p.domainByHost[lh] = domain
			}
		}
	}
	for head, members := range in.StorageMembers {
		if len(members) > 0 {
			p.clusterHeads[head] = true
		}
	}
	return p
}

func (p *preparedRender) instancesFor(svcID, envID string) []core.Instance {
	if p.instsBySvcEnv == nil {
		p.instsBySvcEnv = make(map[svcEnvKey][]core.Instance, len(p.in.Services))
		for _, i := range p.in.Instances {
			k := svcEnvKey{i.ServiceID, i.EnvironmentID}
			p.instsBySvcEnv[k] = append(p.instsBySvcEnv[k], i)
		}
	}
	return p.instsBySvcEnv[svcEnvKey{svcID, envID}]
}

// Render builds the document. Output is deterministic for the same input.
func Render(in Input, opt Options) (*Rendered, error) {
	return prepareRender(in).render(opt)
}

func (pr *preparedRender) render(opt Options) (*Rendered, error) {
	opt = opt.withDefaults()
	in := pr.in
	// guards is the unfiltered edge table: whether a gRPC host must fail closed does not depend
	// on whether this node runs an edge.
	guards := in.Edge
	if opt.NoEdge {
		in.Edge = in.Edge.protectedOnly()
	}
	d := doc{HTTP: httpConf{
		Routers:     make(map[string]router, len(in.Domains)*2+8),
		Middlewares: make(map[string]middleware, len(in.Services)+8),
		Services:    make(map[string]service, len(in.Services)+4),
	}}

	backends := panelBackends(opt)
	var relay *agentpb.PanelRelay
	switch {
	case opt.PanelRelay:
		relay = &agentpb.PanelRelay{Backends: backends, HealthPath: panelHealthPath}
		d.HTTP.Services[panelService] = service{LoadBalancer: &loadBalancer{
			Servers: []server{{URL: PanelRelayURLToken}}, PassHostHeader: true,
		}}
	case len(backends) > 1:
		// Without the relay: a failover chain in list order, never a balancer. Two healthy
		// panels are two SQLite writers, so a standby takes requests only while every
		// backend before it is down (the relay's pick, in Traefik's terms).
		maps.Copy(d.HTTP.Services, panelFailoverChain(backends))
	default:
		d.HTTP.Services[panelService] = service{LoadBalancer: &loadBalancer{
			Servers: []server{{URL: opt.PanelBackend}}, PassHostHeader: true,
		}}
	}
	// IdleConnTimeout 4s sits below Node.js/uvicorn (5s) and Bun (10s) keep-alive defaults so
	// Traefik closes idle HTTP/1.1 sockets before upstream containers send TCP FIN, preventing
	// stale-connection 502s on non-replayable POST requests. gRPC (h2c) services use grpcTransport
	// without this short idle timeout so long-lived HTTP/2 connections stay warm.
	d.HTTP.ServersTransports = map[string]serversTransport{
		tenantTransport: {MaxIdleConnsPerHost: 256, ForwardingTimeouts: forwardingTimeouts{DialTimeout: "3s", IdleConnTimeout: "4s"}},
	}
	d.HTTP.Middlewares[retryMiddleware] = middleware{Retry: &retryMW{Attempts: 2, InitialInterval: "100ms"}}
	d.HTTP.Middlewares[restartMiddleware] = middleware{Retry: &restartWait}
	d.HTTP.Middlewares[redirectMW] = middleware{RedirectScheme: &redirectScheme{Scheme: "https", Permanent: true}}
	d.HTTP.Middlewares[errorsMiddleware] = middleware{Errors: &errorsMW{
		Status: []string{"502", "504"}, Service: panelService, Query: errorpage.Prefix + "{status}",
	}}
	d.HTTP.Middlewares[robotsMW] = middleware{Headers: &headersMW{CustomResponseHeaders: map[string]string{"X-Robots-Tag": "noindex"}}}
	d.HTTP.Middlewares[compressMiddleware] = compressSettings
	if opt.NodeTag != "" {
		d.HTTP.Middlewares[nodeHeadersMW] = middleware{Headers: &headersMW{CustomResponseHeaders: map[string]string{
			"X-Berth-Id": errorpage.ID(opt.NodeTag, "", ""),
		}}}
	}
	d.HTTP.Routers[notFoundRouter] = pageRouter(d, opt, errorpage.NotFound, "PathPrefix(`/`)", 1)
	d.HTTP.Routers["berth-acme"] = router{
		EntryPoints: []string{"web"}, Rule: "PathPrefix(`" + acmePathPrefix + "`)",
		Priority: 1 << 30, Service: panelService,
	}
	// A proxy or CDN in front of a custom domain may redirect the challenge to HTTPS (e.g.
	// Cloudflare "Always Use HTTPS"). The CA follows that redirect, so the path must reach the
	// panel on websecure too; certificate errors there are ignored by the CA.
	d.HTTP.Routers["berth-acme-tls"] = router{
		EntryPoints: []string{"websecure"}, Rule: "PathPrefix(`" + acmePathPrefix + "`)",
		Priority: 1 << 30, Service: panelService, TLS: &struct{}{},
	}
	d.HTTP.Routers["berth-http-redirect"] = router{
		EntryPoints: []string{"web"}, Rule: "PathPrefix(`/`)", Priority: 1,
		Middlewares: []string{redirectMW}, Service: "noop@internal",
	}
	hosts := map[string]bool{}
	reserved := ReservedHosts(opt)
	if ph := panelHosts(opt); len(ph) > 0 {
		// Explicit top priority: a tenant router for the same host must never win. One router
		// for all panel names (--panel-url's, the active panel domain, one waiting for its
		// switch), so the name of the router stays "berth-panel".
		rules := make([]string, len(ph))
		for i, h := range ph {
			rules[i] = hostRule(h)
			hosts[h] = true
		}
		d.HTTP.Routers["berth-panel"] = router{
			EntryPoints: []string{"websecure"}, Rule: strings.Join(rules, " || "),
			Priority: 1 << 30, Service: panelService, TLS: &struct{}{},
			// The panel is ordinary HTTP content (the SPA, JSON API) with no WAF/edge path to
			// keep plain, so it gets the same compression as a tenant host.
			Middlewares: []string{compressMiddleware},
		}
	}

	// Group routed instances per (service, env), then per weight and the kind each instance was
	// created as: the running containers decide the protocol, not a later edit of the service.
	groups := map[svcEnvKey]map[pool][]string{}
	// grpc: the group serves gRPC (some routed instance was created as a grpc service). Its
	// routers are gRPC-safe, which an HTTP instance in the same group survives as well.
	grpc := map[svcEnvKey]bool{}
	backendNodes := map[svcEnvKey]map[string]string{}
	// A canary group has one X-Berth-Id: the deployment of its highest-weight instance.
	deployOf := map[svcEnvKey]string{}
	topWeight := map[svcEnvKey]int{}
	// earliestInst tracks the oldest serving instance per group so Traefik health checks do not
	// switch Host to a brand-new custom domain added after the live instances started (before a
	// redeploy) when an older concrete domain exists.
	earliestInst := map[svcEnvKey]time.Time{}
	storageEndpoints := pr.storageEndpoints
	// elsewhere: (service, env) pairs with routed instances this node cannot dial (loopback on
	// another node). One it can dial as well keeps its routers; none at all means no router.
	elsewhere := map[svcEnvKey]bool{}
	heads := pr.heads
	// cluster: groups that pool a storage cluster's members behind the head's domains.
	cluster := map[svcEnvKey]bool{}
	for _, i := range in.Instances {
		if !Routable(i) {
			continue
		}
		// A storage cluster member's instances join the head's group: the domains are the head's.
		svcID := i.ServiceID
		if head, ok := heads[svcID]; ok {
			svcID = head
		}
		sv, ok := in.Services[svcID]
		if !ok || sv.Port == 0 || (!sv.Public && !storageEndpoints[svcEnvKey{svcID, i.EnvironmentID}]) {
			continue
		}
		if svcID != i.ServiceID && sv.OrgID != i.OrgID {
			continue
		}
		k := svcEnvKey{svcID, i.EnvironmentID}
		if pr.clusterHeads[svcID] {
			cluster[k] = true
		}
		if !ReachableFrom(i, opt.NodeID) {
			elsewhere[k] = true
			continue
		}
		if groups[k] == nil {
			groups[k] = map[pool][]string{}
			backendNodes[k] = map[string]string{}
		}
		p := pool{i.Weight, i.ServiceKind()}
		u := backendScheme(p.kind) + i.BackendAddr
		groups[k][p] = append(groups[k][p], u)
		grpc[k] = grpc[k] || p.kind == core.ServiceGRPC
		backendNodes[k][u] = i.NodeID
		if i.Weight > topWeight[k] {
			topWeight[k], deployOf[k] = i.Weight, i.DeploymentID
		}
		if !i.CreatedAt.IsZero() && (earliestInst[k].IsZero() || i.CreatedAt.Before(earliestInst[k])) {
			earliestInst[k] = i.CreatedAt
		}
	}
	var expect []string
	hasGRPCBackend := false
	transportFor := func(kind core.ServiceKind) string {
		if kind == core.ServiceGRPC {
			hasGRPCBackend = true
			return grpcTransport
		}
		return tenantTransport
	}
	viaEdge := edgeOnly(in, func(svc, env string) bool { return grpc[svcEnvKey{svc, env}] })
	for k, pools := range groups {
		if viaEdge[[2]string{k.svc, k.env}] {
			continue // the edge proxy holds these backends
		}
		sv := in.Services[k.svc]
		name := ServiceName(k.svc, k.env)
		svcDomains := pr.domainsBySvcEnv[k]
		if len(pools) == 1 {
			for p, urls := range pools {
				tr := transportFor(p.kind)
				if near, far := nearFar(in, in.NodeRegions[opt.NodeID], urls, backendNodes[k]); cluster[k] && len(near) > 0 && len(far) > 0 {
					// A storage cluster pool with members in the ingress node's region and elsewhere:
					// prefer the region, and cross it only for the share a weight leaves or when it is down.
					hc := healthFor(sv, p.kind, opt, probeHost(svcDomains, sv, k.env, earliestInst[k]))
					d.HTTP.Services[name+"-near"] = service{LoadBalancer: lbWithTransport(near, hc, tr)}
					d.HTTP.Services[name+"-far"] = service{LoadBalancer: lbWithTransport(far, hc, tr)}
					d.HTTP.Services[name] = service{Weighted: &weighted{HealthCheck: &struct{}{}, Services: []weightedRef{
						{Name: name + "-near", Weight: storageNearWeight}, {Name: name + "-far", Weight: storageFarWeight}}}}
					expect = append(expect, name+"-far", name+"-near")
				} else {
					d.HTTP.Services[name] = service{LoadBalancer: lbWithTransport(urls, healthFor(sv, p.kind, opt, probeHost(svcDomains, sv, k.env, earliestInst[k])), tr)}
				}
			}
			expect = append(expect, name)
			continue
		}
		// Different weights mean a canary split: one pool per weight under a weighted service.
		// A kind change mid-rollout splits one weight into an http and a grpc pool (each needs
		// its own scheme and health check); those share the weight per instance.
		// Each weight keeps its share; a split one is divided by instance count. Scaling every
		// pool by m/len(weight's instances) (m: the lcm of those counts) keeps both integral.
		kinds, count := map[int]int{}, map[int]int{}
		for p, urls := range pools {
			kinds[p.weight]++
			count[p.weight] += len(urls)
		}
		split, m := false, 1
		for wt, n := range kinds {
			if n > 1 {
				split = true
			}
			m = lcm(m, count[wt])
		}
		ph := probeHost(svcDomains, sv, k.env, earliestInst[k])
		w := &weighted{}
		for p, urls := range pools {
			child := fmt.Sprintf("%s-w%d", name, p.weight)
			if p.kind == core.ServiceGRPC {
				child += "-h2c"
			}
			weight := p.weight
			if split {
				weight = p.weight * len(urls) * (m / count[p.weight])
			}
			d.HTTP.Services[child] = service{LoadBalancer: lbWithTransport(urls, healthFor(sv, p.kind, opt, ph), transportFor(p.kind))}
			w.Services = append(w.Services, weightedRef{Name: child, Weight: weight})
			expect = append(expect, child)
		}
		sort.Slice(w.Services, func(a, b int) bool {
			if w.Services[a].Weight != w.Services[b].Weight {
				return w.Services[a].Weight > w.Services[b].Weight
			}
			return w.Services[a].Name < w.Services[b].Name
		})
		d.HTTP.Services[name] = service{Weighted: w}
		expect = append(expect, name)
	}
	if hasGRPCBackend {
		d.HTTP.ServersTransports[grpcTransport] = serversTransport{
			MaxIdleConnsPerHost: 256,
			ForwardingTimeouts:  forwardingTimeouts{DialTimeout: "3s"},
		}
	}
	sort.Strings(expect)

	var ae *agentpb.ApplyEdge
	var geoJSON map[*core.GeoProfile][]byte
	marshalGeo := func(p *core.GeoProfile) []byte {
		if b, ok := geoJSON[p]; ok {
			return b
		}
		b, _ := json.Marshal(p)
		if geoJSON == nil {
			geoJSON = map[*core.GeoProfile][]byte{}
		}
		geoJSON[p] = b
		return b
	}
	for _, dm := range in.Domains {
		host := strings.ToLower(dm.Hostname)
		if !isValidHost(host) {
			continue // the API validates hostnames; never let one break the rule syntax
		}
		if reserved[host] {
			continue // the panel's and the mesh's names are never a tenant's (the API refuses them)
		}
		// TLS is selected before an HTTP router. A registered domain keeps its issued
		// certificate while its service has no healthy backend (e.g. a first build failed), so
		// its router answers with the panel's not-ready page rather than Traefik's default one.
		hosts[host] = true
		k := svcEnvKey{dm.ServiceID, dm.EnvironmentID}
		pools, live := groups[k]
		if !live && elsewhere[k] && dm.StorageBucket == "" {
			// Every backend runs on another node and is published on loopback there: this node
			// cannot serve the hostname at all. No router, so the catch-all answers 404 instead
			// of a 503 from a backend that was never reachable. The certificate stays selected.
			continue
		}
		noindex := dm.Generated || in.Previews[dm.EnvironmentID]
		name := DomainRouterPrefix + safe(dm.ID)
		if dm.StorageBucket != "" {
			// A public bucket is served by this node's edge when the agent can (storage hosts:
			// the request allow-list, the bucket's cache, no hop through the panel).
			if h := storageEdgeHost(in, opt, dm, host, in.Services[dm.ServiceID], pools, backendNodes[k]); h != nil && live {
				if ae == nil {
					ae = newEdge(in.Edge)
				}
				ae.Hosts = append(ae.Hosts, h)
				d.HTTP.Routers[name] = router{EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: EdgeService, TLS: &struct{}{}, Middlewares: []string{compressMiddleware}}
				continue
			}
			// The panel's narrow anonymous object proxy enforces bucket-only reads even on
			// older ingress agents (and for a private bucket, where it answers 404). It
			// preserves object paths and streams response bodies.
			d.HTTP.Routers[name] = router{EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: panelService, TLS: &struct{}{}, Middlewares: []string{compressMiddleware}}
			continue
		}
		if sv := in.Services[dm.ServiceID]; sv.Kind == core.ServiceKindStatic {
			if !sv.Public || sv.Deleting {
				continue
			}
			if sv.Paused {
				d.HTTP.Routers[NotReadyRouterPrefix+safe(dm.ID)] = pageRouter(d, opt, errorpage.ServicePaused, hostRule(host), 0)
				continue
			}
			sd, hasStatic := in.StaticDeployments[[2]string{dm.ServiceID, dm.EnvironmentID}]
			waiting := !hasStatic || sd.BundleID == ""
			if waiting && opt.NoStaticWaiting {
				d.HTTP.Routers[NotReadyRouterPrefix+safe(dm.ID)] = pageRouter(d, opt, errorpage.DeploymentNotReady, hostRule(host), 0)
				continue
			}
			// Static sites require the ingress edge proxy with Hello.static_edge; fail closed otherwise.
			if opt.NoEdge || opt.NoStaticEdge {
				d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.EdgeUnavailable, hostRule(host), 0)
				continue
			}
			eh, onEdge := guards.host(dm.ID)
			if onEdge {
				if opt.NoMoe && eh.Script != nil && eh.Script.FailClosed {
					d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
					continue
				}
				if opt.NoWAF && eh.WAF != nil && eh.WAF.FailClosed {
					d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
					continue
				}
				if opt.NoWAFRules && eh.WAF != nil && eh.WAF.FailClosed && len(eh.WAF.Rules) > 0 {
					d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
					continue
				}
				if opt.NoWAFRate && eh.WAF != nil && eh.WAF.FailClosed && slices.ContainsFunc(eh.WAF.Rules, func(r core.WAFRule) bool { return r.Rate != nil }) {
					d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
					continue
				}
			}
			if ae == nil {
				ae = newEdge(in.Edge)
			}
			sc := sd.Static
			if sc == nil {
				sc = sv.Static
			}
			if sc == nil {
				sc = core.DefaultStaticConfig()
			}
			dep := eh.Deployment
			if dep == nil {
				dep = &agentpb.EdgeDeployment{DeploymentId: sd.DeploymentID}
			}
			h := &agentpb.EdgeHost{
				Host: host, OrgId: dm.OrgID, EnvId: dm.EnvironmentID, ServiceId: dm.ServiceID,
				Protected: eh.Protected, Toolbar: eh.Toolbar, ForwardUser: eh.ForwardUser,
				CacheOff: eh.CacheOff, Deployment: dep,
				Static: &agentpb.EdgeStatic{
					Waiting:          waiting,
					ArtifactKind:     sc.ArtifactKind,
					Title:            sc.Title,
					Description:      sc.Description,
					StateEnabled:     sc.StateEnabled && !waiting,
					StatePublicWrite: sc.StateEnabled && sc.StatePublicWrite && !waiting,
					DirectoryListing: sc.DirectoryListing,
					AutoViewer:       sc.AutoViewer,
					ServiceName:      sv.Name,
					BundleId:         sd.BundleID,
					Sha256:           sd.SHA256,
					SpaFallback:      sc.SPAFallback,
					CleanUrls:        sc.CleanURLs,
					NotFoundPage:     sc.NotFoundPage,
					RulesJson:        []byte(sd.RulesJSON),
				},
			}
			if !waiting && len(sc.ProxyRoutes) > 0 {
				h.Static.ProxyRoutes = artifactProxiesPrepared(pr, in, opt, sv, dm.EnvironmentID, sc.ProxyRoutes)
			}
			if onEdge {
				if eh.Geo != nil {
					h.GeoProfileJson = marshalGeo(eh.Geo)
				}
				if eh.Script != nil && !opt.NoMoe {
					h.ScriptProfileJson, _ = json.Marshal(eh.Script)
				}
				rulesOnly := opt.NoWAF && eh.WAF != nil && !eh.WAF.FailClosed && !opt.NoWAFRules && len(eh.WAF.Rules) > 0
				if eh.WAF != nil && (!opt.NoWAF || rulesOnly) {
					prof := eh.WAF
					if opt.NoWAFRules && len(prof.Rules) > 0 {
						c := *prof
						c.Rules = nil
						prof = &c
					} else if opt.NoWAFRate {
						c := *prof
						c.Rules = slices.DeleteFunc(slices.Clone(prof.Rules), func(r core.WAFRule) bool { return r.Rate != nil })
						if len(c.Rules) == 0 {
							c.Rules = nil
						}
						prof = &c
					}
					if opt.NoWAFAPIRoutes && prof.NeedsPathMatch() {
						c := prof.WithoutPathMatch()
						prof = &c
					}
					h.WafProfileJson, _ = json.Marshal(prof)
				}
				if eh.AttackMode != nil && (eh.AttackMode.Enabled || eh.AttackMode.AutoTriggerRPS > 0) {
					h.AttackModeJson, _ = json.Marshal(eh.AttackMode)
				}
				if eh.Detection != nil {
					h.WafDetectionJson, _ = json.Marshal(eh.Detection)
				}
				if eh.Gateway != nil && !opt.NoWAFAPIRoutes {
					h.WafGatewayJson, _ = json.Marshal(eh.Gateway)
				}
				if a := eh.Analytics; a != nil && !in.Previews[dm.EnvironmentID] {
					h.Analytics = &agentpb.EdgeAnalytics{ScriptUrl: a.ScriptURL, DataDomain: a.DataDomain, DataApi: a.DataAPI, Version: a.Version}
				}
				h.Redirects = edgeRedirectsPB(eh.Redirects)
				if !waiting && len(eh.FlagsJSON) > 0 {
					h.FlagsJson = eh.FlagsJSON
				}
			}
			ae.Hosts = append(ae.Hosts, h)
			r := router{EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: EdgeService, TLS: &struct{}{}}
			if noindex {
				r.Middlewares = []string{robotsMW, compressMiddleware}
			} else {
				r.Middlewares = []string{compressMiddleware}
			}
			d.HTTP.Routers[name] = r
			continue
		}
		if sv := in.Services[dm.ServiceID]; !live && sv.Paused && sv.Public {
			// Stopped on purpose: say so, rather than "not ready" (or a preview's wake page,
			// which could not start it). A service that is not public has no page, as before.
			d.HTTP.Routers[NotReadyRouterPrefix+safe(dm.ID)] = pageRouter(d, opt, errorpage.ServicePaused, hostRule(host), 0)
			continue
		}
		eh, onEdge := in.Edge.host(dm.ID)
		isGRPC := grpc[k] || !live && in.Services[dm.ServiceID].Kind == core.ServiceGRPC
		if isGRPC {
			// The edge proxy speaks HTTP/1.1 to backends, so gRPC goes straight to the app. A
			// host whose edge enforces anything (protection, a blocking WAF, a script) stays
			// closed rather than silently unguarded, on every node alike.
			if gh, ok := guards.host(dm.ID); ok && gh.guarded() {
				d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.EdgeUnavailable, hostRule(host), 0)
				continue
			}
			onEdge = false
		}
		if onEdge && opt.NoEdge {
			// Protected, and this node cannot check the gate: never the app.
			d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.EdgeUnavailable, hostRule(host), 0)
			continue
		}
		if onEdge {
			if opt.NoMoe && eh.Script != nil && eh.Script.FailClosed {
				d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
				continue
			}
			if opt.NoWAF && eh.WAF != nil && eh.WAF.FailClosed {
				d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
				continue
			}
			if opt.NoWAFRules && eh.WAF != nil && eh.WAF.FailClosed && len(eh.WAF.Rules) > 0 {
				d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
				continue
			}
			if opt.NoWAFRate && eh.WAF != nil && eh.WAF.FailClosed && slices.ContainsFunc(eh.WAF.Rules, func(r core.WAFRule) bool { return r.Rate != nil }) {
				d.HTTP.Routers[name] = pageRouter(d, opt, errorpage.WAFUnavailable, hostRule(host), 0)
				continue
			}
			if ae == nil {
				ae = newEdge(in.Edge)
			}
			h := &agentpb.EdgeHost{Host: host, OrgId: dm.OrgID, EnvId: dm.EnvironmentID, ServiceId: dm.ServiceID,
				Protected: eh.Protected, Toolbar: eh.Toolbar, ForwardUser: eh.ForwardUser, CacheOff: eh.CacheOff, Deployment: eh.Deployment}
			if eh.Geo != nil {
				h.GeoProfileJson = marshalGeo(eh.Geo)
			}
			if eh.Script != nil && !opt.NoMoe {
				h.ScriptProfileJson, _ = json.Marshal(eh.Script)
			}
			// A node without the WAF plugin (not installed yet, or its install failed) still gets
			// the custom rules of a fail-open host: the edge judges them itself before it would ask
			// the plugin, and without one the CRS part fails open as the profile says. A fail-closed
			// host was answered with the unavailable page above.
			rulesOnly := opt.NoWAF && eh.WAF != nil && !eh.WAF.FailClosed && !opt.NoWAFRules && len(eh.WAF.Rules) > 0
			if eh.WAF != nil && (!opt.NoWAF || rulesOnly) {
				prof := eh.WAF
				if opt.NoWAFRules && len(prof.Rules) > 0 {
					c := *prof
					c.Rules = nil
					prof = &c
				} else if opt.NoWAFRate {
					// Dropping them is what the agent would do anyway; sending them to an agent
					// that does not count would only make the table look enforceable.
					c := *prof
					c.Rules = slices.DeleteFunc(slices.Clone(prof.Rules), func(r core.WAFRule) bool { return r.Rate != nil })
					if len(c.Rules) == 0 {
						c.Rules = nil
					}
					prof = &c
				}
				if opt.NoWAFAPIRoutes && prof.NeedsPathMatch() {
					c := prof.WithoutPathMatch()
					prof = &c
				}
				h.WafProfileJson, _ = json.Marshal(prof)
			}
			if eh.AttackMode != nil && (eh.AttackMode.Enabled || eh.AttackMode.AutoTriggerRPS > 0) {
				h.AttackModeJson, _ = json.Marshal(eh.AttackMode)
			}
			if eh.Detection != nil {
				h.WafDetectionJson, _ = json.Marshal(eh.Detection)
			}
			if eh.Gateway != nil && !opt.NoWAFAPIRoutes {
				h.WafGatewayJson, _ = json.Marshal(eh.Gateway)
			}
			if a := eh.Analytics; a != nil && !in.Previews[dm.EnvironmentID] {
				h.Analytics = &agentpb.EdgeAnalytics{ScriptUrl: a.ScriptURL, DataDomain: a.DataDomain, DataApi: a.DataAPI, Version: a.Version}
			}
			if eh.OTelRUM != nil {
				h.OtelRumJson, _ = json.Marshal(eh.OTelRUM)
			}
			h.Redirects = edgeRedirectsPB(eh.Redirects)
			if len(eh.FlagsJSON) > 0 {
				h.FlagsJson = eh.FlagsJSON
			}
			svcAutoWake := !in.Previews[dm.EnvironmentID] && in.SleepingServices[dm.ServiceID] && in.Services[dm.ServiceID].Public
			switch {
			case !live && (in.Sleeping[dm.EnvironmentID] || svcAutoWake):
				// The wake page is the panel's; the gate still applies.
				name = WakeRouterPrefix + safe(dm.ID)
				h.Wake, h.AutoWake, h.Toolbar, h.Analytics, h.OtelRumJson, h.Redirects, h.FlagsJson = true, svcAutoWake, false, nil, nil, nil, nil
				wake := opt.PanelBackend
				if opt.PanelRelay {
					wake = PanelRelayURLToken
				}
				h.Backends = []*agentpb.EdgeBackend{{Url: wake, Weight: 1}}
			case !live:
				d.HTTP.Routers[NotReadyRouterPrefix+safe(dm.ID)] = pageRouter(d, opt, errorpage.DeploymentNotReady, hostRule(host), 0)
				continue
			default:
				sv, ok := in.Services[dm.ServiceID]
				if !ok || !sv.Public {
					continue
				}
				h.Backends = edgeBackends(byWeightOf(pools))
				if eh.Geo != nil {
					for _, b := range h.Backends {
						b.NodeId = backendNodes[k][b.Url]
						b.Region = in.Edge.NodeRegions[b.NodeId]
					}
				}
				h.HealthPath = sv.Health.Path
				if sv.Health.Path != "" {
					h.HealthHost = probeHost(pr.domainsBySvcEnv[k], sv, dm.EnvironmentID, earliestInst[k])
				}
				// The same timeout Traefik's check gets (healthFor); the agent defaults 0 to 2 s.
				if sv.Health.Path != "" {
					h.HealthTimeoutSeconds = int32(sv.Health.TimeoutSeconds)
				}
			}
			ae.Hosts = append(ae.Hosts, h)
			r := router{EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: EdgeService, TLS: &struct{}{}}
			if noindex {
				r.Middlewares = []string{robotsMW, compressMiddleware}
			} else {
				r.Middlewares = []string{compressMiddleware}
			}
			d.HTTP.Routers[name] = r
			continue
		}
		if !live && (in.Sleeping[dm.EnvironmentID] || (!in.Previews[dm.EnvironmentID] && in.SleepingServices[dm.ServiceID] && in.Services[dm.ServiceID].Public)) {
			d.HTTP.Routers[WakeRouterPrefix+safe(dm.ID)] = router{
				EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: panelService, TLS: &struct{}{},
				Middlewares: []string{compressMiddleware},
			}
			continue
		}
		sv, ok := in.Services[dm.ServiceID]
		if !ok || (!sv.Public && !dm.StorageEndpoint) {
			continue
		}
		if !live {
			d.HTTP.Routers[NotReadyRouterPrefix+safe(dm.ID)] = pageRouter(d, opt, errorpage.DeploymentNotReady, hostRule(host), 0)
			continue
		}
		hdr := tenantMiddleware(d, opt, dm.ServiceID, dm.EnvironmentID, deployOf[k], noindex)
		rt := router{
			EntryPoints: []string{"websecure"}, Rule: hostRule(host), TLS: &struct{}{},
			Service:     ServiceName(dm.ServiceID, dm.EnvironmentID),
			Middlewares: []string{errorsMiddleware, hdr, compressMiddleware},
		}
		if isGRPC {
			// gRPC carries its status in trailers: an HTML error page, response compression or
			// a replayed request would corrupt the stream. Only the response headers apply.
			rt.Middlewares = []string{hdr}
			d.HTTP.Routers[name] = rt
			continue
		}
		d.HTTP.Routers[name] = rt
		read := rt
		read.Rule += " && (Method(`GET`) || Method(`HEAD`))"
		// compress sits after the headers middleware and before retry, so it compresses the one
		// response retry settles on rather than running again per retried attempt.
		read.Middlewares = []string{errorsMiddleware, hdr, compressMiddleware, retryMiddleware}
		d.HTTP.Routers[name+"-read"] = read
	}

	// Custom domains bound to enabled public status pages route to the panel (which isolates them
	// strictly to the bound page) and receive platform TLS certificates.
	for _, raw := range in.StatusPageHosts {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
		if !isValidHost(host) || reserved[host] || hosts[host] {
			continue
		}
		hosts[host] = true
		d.HTTP.Routers["berth-status-"+safe(host)] = router{
			EntryPoints: []string{"websecure"},
			Rule:        hostRule(host),
			Service:     panelService,
			TLS:         &struct{}{},
			Middlewares: []string{compressMiddleware},
		}
	}

	ae, expect = renderSandboxPreviewRoutes(in, opt, d, reserved, hosts, ae, expect)
	expect = renderSandboxDataRoutes(in, opt, d, reserved, hosts, expect)
	addRestartWait(d, opt)

	if ae != nil {
		sort.Slice(ae.Hosts, func(a, b int) bool { return ae.Hosts[a].Host < ae.Hosts[b].Host })
		d.HTTP.Services[EdgeService] = service{LoadBalancer: &loadBalancer{
			Servers: []server{{URL: EdgeURLToken}}, PassHostHeader: true,
		}}
		expect = append(expect, EdgeService)
		sort.Strings(expect)
	}

	for _, p := range opt.passthrough() {
		host := strings.ToLower(p.Host)
		if !isValidHost(host) || !validBackend(p.Backend) || p.Name == "" {
			continue // flags are validated at startup; never let one break the document
		}
		if d.TCP == nil {
			d.TCP = &tcpConf{Routers: map[string]tcpRouter{}, Services: map[string]tcpService{}}
		}
		name := "berth-" + safe(p.Name)
		d.TCP.Routers[name] = tcpRouter{
			EntryPoints: []string{"websecure"}, Rule: "HostSNI(`" + host + "`)", Service: name,
			TLS: tcpTLS{Passthrough: true},
		}
		d.TCP.Services[name] = tcpService{LoadBalancer: tcpLB{Servers: []tcpServer{{Address: p.Backend}}}}
	}

	var certs []core.Certificate
	selected := map[string]bool{}
	for host := range hosts {
		org, project := "", ""
		if !reserved[host] {
			if domain, ok := pr.domainByHost[host]; ok {
				org = domain.OrgID
				if svc, ok := in.Services[domain.ServiceID]; ok && svc.OrgID == org {
					project = svc.ProjectID
				}
				if domain.UsesPlatformCertificate() {
					org, project = "", ""
				}
			}
		}
		if c := pr.certs.selectCert(org, project, host); c != nil && !selected[c.ID] {
			certs = append(certs, *c)
			selected[c.ID] = true
		}
	}

	sort.Slice(certs, func(a, b int) bool { return certs[a].ID < certs[b].ID })
	if len(certs) > 0 {
		d.TLS = &tlsConf{}
		for _, c := range certs {
			stem := opt.CertDir + "/" + safe(c.ID)
			d.TLS.Certificates = append(d.TLS.Certificates, certRef{CertFile: stem + ".crt", KeyFile: stem + ".key"})
		}
	}

	document, err := encodeDocument(d)
	if err != nil {
		return nil, err
	}
	var clientIPPolicy []byte
	// Agents reject a whole route push with an invalid policy; drop it like an old panel.
	if in.Edge != nil && in.Edge.ClientIPPolicy != nil && in.Edge.ClientIPPolicy.Validate() == nil {
		clientIPPolicy, err = json.Marshal(in.Edge.ClientIPPolicy)
		if err != nil {
			return nil, fmt.Errorf("encode client IP policy: %w", err)
		}
	}
	h := sha256.New()
	h.Write(document)
	for _, c := range certs {
		h.Write([]byte{0})
		h.Write([]byte(c.ID))
		h.Write([]byte{0})
		h.Write(c.CertPEM)
	}
	if ae != nil {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(ae)
		if err != nil {
			return nil, fmt.Errorf("encode edge table: %w", err)
		}
		h.Write([]byte("\x00edge\x00"))
		h.Write(b)
	}
	if clientIPPolicy != nil {
		h.Write([]byte("\x00client-ip-policy\x00"))
		h.Write(clientIPPolicy)
	}
	if relay != nil {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(relay)
		if err != nil {
			return nil, fmt.Errorf("encode panel relay: %w", err)
		}
		h.Write([]byte("\x00relay\x00"))
		h.Write(b)
	}
	hash := hex.EncodeToString(h.Sum(nil))
	marker := configMarkerPrefix + hash
	expect = append(expect, marker)
	sort.Strings(expect)
	// No router references this service, so it cannot expose an endpoint. The name changes
	// with the complete desired state and prevents the previous document from confirming it.
	// Splice the marker directly into http.services when it sorts first (always true for
	// berth-edge, berth-panel, berth-sbx-*, svc-*) to avoid a second full yaml.v3 encode.
	if spliced, ok := spliceMarkerService(document, d.HTTP.Services, marker); ok {
		document = spliced
	} else {
		d.HTTP.Services[marker] = service{LoadBalancer: &loadBalancer{Servers: []server{{URL: "http://127.0.0.1:1"}}}}
		document, err = encodeDocument(d)
		if err != nil {
			return nil, err
		}
	}
	return &Rendered{
		YAML:           document,
		Hash:           hash,
		Certs:          certs,
		ExpectServices: expect,
		Edge:           ae,
		PanelRelay:     relay,
		ClientIPPolicy: clientIPPolicy,
	}, nil
}

var (
	httpServicesHeader = []byte("\n  services:\n")
	tcpSectionHeader   = []byte("\ntcp:\n")
	tlsSectionHeader   = []byte("\ntls:\n")
)

func spliceMarkerService(document []byte, services map[string]service, marker string) ([]byte, bool) {
	if len(services) == 0 {
		return nil, false
	}
	for k := range services {
		if k <= marker {
			return nil, false
		}
	}
	// Restrict the search strictly to the top-level http: block so we never splice into tcp.services.
	httpBlock := document
	if end := bytes.Index(httpBlock, tcpSectionHeader); end >= 0 {
		httpBlock = httpBlock[:end]
	}
	if end := bytes.Index(httpBlock, tlsSectionHeader); end >= 0 {
		httpBlock = httpBlock[:end]
	}
	idx := bytes.Index(httpBlock, httpServicesHeader)
	if idx < 0 {
		return nil, false
	}
	pos := idx + len(httpServicesHeader)
	const (
		prefix = "    "
		suffix = ":\n      loadBalancer:\n        servers:\n          - url: http://127.0.0.1:1\n        passHostHeader: false\n"
	)
	out := make([]byte, 0, len(document)+len(prefix)+len(marker)+len(suffix))
	out = append(out, document[:pos]...)
	out = append(out, prefix...)
	out = append(out, marker...)
	out = append(out, suffix...)
	out = append(out, document[pos:]...)
	return out, true
}

func encodeDocument(d doc) ([]byte, error) {
	b, err := encodeDocumentFast(d)
	if err != nil {
		return nil, fmt.Errorf("encode traefik config: %w", err)
	}
	return b, nil
}

// Storage cluster pools: a request goes to a member in the ingress node's region about
// storageNearWeight times in storageNearWeight+storageFarWeight, and to the other regions' members
// otherwise; with no member left in the region (all down) it goes to the others.
const (
	storageNearWeight = 10
	storageFarWeight  = 1
)

// memberHeads maps each member of a storage cluster to its head service. The map is built by the
// panel from org-scoped documents; the renderer still admits only storage services of one
// organization and project, so a wrong map can never pool another tenant's backends.
func memberHeads(in Input) map[string]string {
	out := map[string]string{}
	for head, members := range in.StorageMembers {
		h, ok := in.Services[head]
		if !ok || h.Platform != core.PlatformStorage {
			continue
		}
		for _, id := range members {
			m, ok := in.Services[id]
			if !ok || id == head || m.Platform != core.PlatformStorage || m.OrgID != h.OrgID || m.ProjectID != h.ProjectID {
				continue
			}
			if _, isHead := in.StorageMembers[id]; isHead {
				continue
			}
			out[id] = head
		}
	}
	return out
}

// nearFar splits a cluster group's backend URLs into those in the ingress node's region and the
// rest. A node without a region (or an ingress node without one) has no near set.
func nearFar(in Input, region string, urls []string, nodes map[string]string) (near, far []string) {
	for _, u := range urls {
		if region != "" && in.NodeRegions[nodes[u]] == region {
			near = append(near, u)
		} else {
			far = append(far, u)
		}
	}
	return near, far
}

func lb(urls []string, hc *healthCheck) *loadBalancer {
	return lbWithTransport(urls, hc, tenantTransport)
}

func lbWithTransport(urls []string, hc *healthCheck, transport string) *loadBalancer {
	urls = append([]string(nil), urls...)
	sort.Strings(urls)
	l := &loadBalancer{PassHostHeader: true, HealthCheck: hc, ServersTransport: transport}
	for _, u := range urls {
		l.Servers = append(l.Servers, server{URL: u})
	}
	return l
}

// panelBackends are the panel origins a document routes to: the primary first, then the
// standbys, without repeats.
// panelFailoverChain is the panel service for a node without the relay: one health-checked
// service per backend, chained so that backends[i+1] serves only while backends[0..i] are
// all down. The chain's head is panelService.
func panelFailoverChain(backends []string) map[string]service {
	out := map[string]service{}
	backend := func(i int) string { return fmt.Sprintf("%s-%d", panelService, i) }
	noFollow := false
	for i, u := range backends {
		out[backend(i)] = service{LoadBalancer: &loadBalancer{
			Servers:        []server{{URL: u}},
			PassHostHeader: true,
			HealthCheck:    &healthCheck{Path: panelHealthPath, Interval: "2s", Timeout: "1s", FollowRedirects: &noFollow},
		}}
	}
	// Built from the tail: the last failover's fallback is the last backend itself.
	fallback := backend(len(backends) - 1)
	for i := len(backends) - 2; i >= 0; i-- {
		name := panelService
		if i > 0 {
			name = fmt.Sprintf("%s-failover-%d", panelService, i)
		}
		f := &failover{Service: backend(i), Fallback: fallback}
		if i > 0 {
			f.HealthCheck = &struct{}{}
		}
		out[name] = service{Failover: f}
		fallback = name
	}
	return out
}

func panelBackends(opt Options) []string {
	out := []string{opt.PanelBackend}
	for _, b := range opt.StandbyPanelBackends {
		if !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	return out
}

// Routable reports whether an instance belongs in the route table, before node presence and
// per-node reachability are applied. Runtime health and the ingress view share it so they
// agree with what is rendered.
func Routable(i core.Instance) bool {
	return i.Weight > 0 && i.State == core.InstanceHealthy && i.BackendAddr != ""
}

// pool is one Traefik load balancer of a (service, env): instances of one weight created as
// one kind.
type pool struct {
	weight int
	kind   core.ServiceKind
}

func lcm(a, b int) int {
	x, y := a, b
	for y != 0 {
		x, y = y, x%y
	}
	return a / x * b
}

// byWeightOf flattens pools to their weights (edge backends: http instances only).
func byWeightOf(pools map[pool][]string) map[int][]string {
	out := map[int][]string{}
	for p, urls := range pools {
		out[p.weight] = append(out[p.weight], urls...)
	}
	return out
}

// backendScheme is how Traefik talks to an instance: h2c (cleartext HTTP/2) for gRPC.
func backendScheme(kind core.ServiceKind) string {
	if kind == core.ServiceGRPC {
		return "h2c://"
	}
	return "http://"
}

// healthFor is the Traefik health check of a pool of instances created as kind.
//
// host is the service's public hostname in the environment ("" for none): Traefik's check sends
// it as Host, as the agent's probe does, so an app that validates Host keeps its backends.
func healthFor(sv core.Service, kind core.ServiceKind, opt Options, host string) *healthCheck {
	timeout := sv.Health.TimeoutSeconds
	if timeout <= 0 {
		timeout = 2
	}
	if kind == core.ServiceGRPC {
		// Traefik asks grpc.health.v1 about the whole server (it cannot name a service); the
		// agent's checks ask about health.grpc_service.
		return &healthCheck{Mode: "grpc", Path: "/", Interval: opt.HealthInterval.String(),
			Timeout: (time.Duration(timeout) * time.Second).String()}
	}
	if sv.Health.Path == "" {
		return nil
	}
	noFollow := false
	return &healthCheck{
		Path:            sv.Health.Path,
		Interval:        opt.HealthInterval.String(),
		Timeout:         (time.Duration(timeout) * time.Second).String(),
		Hostname:        host,
		FollowRedirects: &noFollow,
		Headers:         map[string]string{"User-Agent": core.HealthUserAgent},
	}
}

// probeHost is the Host health checks of sv send in env: the same choice as the agent's probe
// (core.PublicHostname), lowercased before validation. When instCreated is non-zero (live
// instances carry timestamps), domains created after the earliest live instance are skipped if
// an older concrete domain exists, so adding a new custom domain before redeploying never
// breaks Traefik's health checks on already-running containers. Empty without a domain there,
// so such a check keeps the backend address.
func probeHost(domains []core.Domain, sv core.Service, envID string, instCreated time.Time) string {
	if len(domains) == 0 {
		return ""
	}
	if !instCreated.IsZero() {
		allOlder := true
		for _, d := range domains {
			if !d.CreatedAt.IsZero() && d.CreatedAt.After(instCreated) {
				allOlder = false
				break
			}
		}
		if !allOlder {
			older := make([]core.Domain, 0, len(domains))
			for _, d := range domains {
				if d.CreatedAt.IsZero() || !d.CreatedAt.After(instCreated) {
					older = append(older, d)
				}
			}
			if h := strings.ToLower(core.PublicHostname(&sv, envID, older)); isValidHost(h) {
				return h
			}
		}
	}
	h := strings.ToLower(core.PublicHostname(&sv, envID, domains))
	if !isValidHost(h) {
		return "" // routers skip such a host too; never put it in the document
	}
	return h
}

func hostRule(h string) string { return "Host(`" + h + "`)" }

// restartWait keeps asking the node's own agent for about 10 s (Traefik waits 100 to 200 ms
// between attempts): longer than an agent takes to finish its requests and start again.
var restartWait = retryMW{Attempts: 70, InitialInterval: "100ms"}

// addRestartWait makes requests wait while the agent restarts: its edge proxy and panel relay
// listen on this node's loopback, and an upgrade closes both for a moment. Traefik retries only
// while nothing of the request was sent, so writes are safe, and a refused loopback connection
// costs nothing. Backends elsewhere never get it: each attempt could take a whole dial timeout.
// It is the last middleware, so the others see one response.
func addRestartWait(d doc, opt Options) {
	for name, r := range d.HTTP.Routers {
		if r.Service == EdgeService || r.Service == panelService && opt.PanelRelay {
			r.Middlewares = append(slices.Clone(r.Middlewares), restartMiddleware)
			d.HTTP.Routers[name] = r
		}
	}
}

// pageRouter answers with a platform page the panel serves under errorpage.Prefix.
func pageRouter(d doc, opt Options, k errorpage.Kind, rule string, priority int) router {
	mw := "berth-page-" + k.Path
	d.HTTP.Middlewares[mw] = middleware{ReplacePath: &replacePathMW{Path: errorpage.Path(k)}}
	r := router{EntryPoints: []string{"websecure"}, Rule: rule, Priority: priority, Service: panelService,
		TLS: &struct{}{}, Middlewares: []string{mw}}
	if opt.NodeTag != "" {
		r.Middlewares = append(r.Middlewares, nodeHeadersMW)
	}
	r.Middlewares = append(r.Middlewares, compressMiddleware)
	return r
}

// tenantMiddleware sets the response headers of an application route. The empty X-Berth-Error
// drops whatever the application sent; X-Robots-Tag is only added to platform and preview hosts.
func tenantMiddleware(d doc, opt Options, svc, env, deployment string, noindex bool) string {
	name := "berth-hdr-" + safe(svc) + "-" + safe(env)
	headers := map[string]string{"Server": errorpage.ServerName, "X-Berth-Error": ""}
	if opt.NodeTag != "" {
		headers["X-Berth-Id"] = errorpage.ID(opt.NodeTag, deployment, "")
	}
	if noindex {
		name += "-nx"
		headers["X-Robots-Tag"] = "noindex"
	}
	d.HTTP.Middlewares[name] = middleware{Headers: &headersMW{CustomResponseHeaders: headers}}
	return name
}

// validBackend accepts host:port with an IP or a DNS name.
// ReachableFrom reports whether an ingress node may dial an instance: everything on the same
// node, and on other nodes everything but a loopback-published backend (core.LoopbackBackend).
// An empty node id (a single-node render) reaches everything, and an instance without a node
// id (nothing to compare with) is kept as it always was.
func ReachableFrom(i core.Instance, nodeID string) bool {
	return nodeID == "" || i.NodeID == "" || i.NodeID == nodeID || !core.LoopbackBackend(i.BackendAddr)
}

func validBackend(addr string) bool {
	h, p, err := net.SplitHostPort(addr)
	if err != nil || h == "" {
		return false
	}
	if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
		return false
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	return validHost.MatchString(strings.ToLower(h))
}

// ValidatePassthrough checks the configured passthrough routes (startup flags).
func ValidatePassthrough(ps []Passthrough) error {
	for _, p := range ps {
		if !validHost.MatchString(strings.ToLower(p.Host)) {
			return fmt.Errorf("passthrough %s: invalid hostname %q", p.Name, p.Host)
		}
		if !validBackend(p.Backend) {
			return fmt.Errorf("passthrough %s: backend must be host:port, got %q", p.Name, p.Backend)
		}
	}
	return nil
}

// coversAny reports whether a certificate for names serves at least one host.
func coversAny(names []string, hosts map[string]bool) bool {
	for h := range hosts {
		for _, n := range names {
			if Matches(n, h) {
				return true
			}
		}
	}
	return false
}

// Matches reports whether certificate name n (possibly "*.example.com") covers host.
func Matches(n, host string) bool {
	n, host = strings.ToLower(n), strings.ToLower(host)
	if n == host {
		return true
	}
	if strings.HasPrefix(n, "*.") {
		i := strings.IndexByte(host, '.')
		return i > 0 && host[i+1:] == n[2:]
	}
	return false
}
