// Package routing turns the route table (live instances, domains, certificates) into one
// Traefik v3 dynamic configuration document and pushes it to every ingress agent.
package routing

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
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
	// Passthrough routes TLS hosts untouched (SNI, no termination) to a TCP backend on the
	// websecure entrypoint, only in the control node's document: Headscale's control endpoint
	// and its embedded DERP, which terminate TLS themselves.
	Passthrough []Passthrough
	// SeqFile persists the route version sequence (data dir), so versions keep growing across
	// panel restarts and clock steps. Empty: kept in memory only.
	SeqFile string
	// DegradedAfter is the number of consecutive unconfirmed pushes after which an ingress node
	// is marked degraded (a node warning; default 3). DegradedGrace later (default 2 min) it no
	// longer counts as a node that must confirm before old instances are stopped. Pushes to it
	// continue, and the first confirmation clears it.
	DegradedAfter int
	DegradedGrace time.Duration

	// NoEdge renders the document of an ingress node whose edge proxy is not running (older
	// agent, --edge off, port busy; core.Node.EdgeProxy): protected hostnames fail closed (503,
	// EdgeUnavailableService), toolbar-only ones get direct routes without the toolbar, and no
	// edge table goes along. Set per node by the refresher.
	NoEdge bool
}

// ReservedHosts are the hostnames the platform itself serves (the panel, Headscale, DERP):
// tenant domains with these names are never routed.
func ReservedHosts(opt Options) map[string]bool {
	out := map[string]bool{}
	for _, h := range panelHosts(opt) {
		out[h] = true
	}
	for _, p := range opt.Passthrough {
		if h := strings.ToLower(strings.TrimSuffix(p.Host, ".")); h != "" {
			out[h] = true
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
		if h == "" || seen[h] || !validHost.MatchString(h) {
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
	// Edge lists the domains that go through the ingress nodes' edge proxy (preview protection
	// and toolbar); nil: none.
	Edge *EdgeInput
}

// Rendered is one dynamic config document plus what goes along with it.
type Rendered struct {
	YAML []byte
	// Hash covers the route document before its confirmation marker, certificate contents and
	// edge table. The final YAML includes a service named after it, so even certificate renewal
	// changes the file provider's document and can be confirmed through Traefik's API.
	Hash string
	// Certs are the certificates referenced from tls.certificates (file stem = cert id).
	Certs []core.Certificate
	// ExpectServices includes the document's unique marker: stable user-service names alone
	// cannot prove that Traefik applied a change to their backends or TLS certificates.
	ExpectServices []string
	// Edge is the edge proxy's host table (version set by the refresher); nil without Input.Edge.
	Edge *agentpb.ApplyEdge
}

// CertDirPlaceholder is substituted by the agent when it writes the dynamic config.
const CertDirPlaceholder = "${BERTH_CERT_DIR}"

const (
	panelService       = "berth-panel"
	redirectMW         = "berth-redirect-https"
	acmePathPrefix     = "/.well-known/acme-challenge/"
	configMarkerPrefix = "berth-config-"
)

// Names of Traefik objects. IDs are platform-generated, but sanitize anyway so a strange ID can
// never break the document.
var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

var validHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

func safe(s string) string { return unsafeName.ReplaceAllString(s, "_") }

// Router name prefixes. Traefik reports per-router request counts under these names (plus
// "@file"), which the preview sweeper maps back to domains.
const (
	DomainRouterPrefix = "dom-"
	WakeRouterPrefix   = "wake-"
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
	Routers     map[string]router     `yaml:"routers"`
	Middlewares map[string]middleware `yaml:"middlewares"`
	Services    map[string]service    `yaml:"services"`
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
}

type redirectScheme struct {
	Scheme    string `yaml:"scheme"`
	Permanent bool   `yaml:"permanent"`
}

type service struct {
	LoadBalancer *loadBalancer `yaml:"loadBalancer,omitempty"`
	Weighted     *weighted     `yaml:"weighted,omitempty"`
}

type loadBalancer struct {
	Servers        []server     `yaml:"servers"`
	PassHostHeader bool         `yaml:"passHostHeader"`
	HealthCheck    *healthCheck `yaml:"healthCheck,omitempty"`
}

type server struct {
	URL string `yaml:"url"`
}

type healthCheck struct {
	Path     string `yaml:"path"`
	Interval string `yaml:"interval"`
	Timeout  string `yaml:"timeout"`
}

type weighted struct {
	Services []weightedRef `yaml:"services"`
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

// Render builds the document. Output is deterministic for the same input.
func Render(in Input, opt Options) (*Rendered, error) {
	opt = opt.withDefaults()
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	if opt.NoEdge {
		in.Edge = in.Edge.protectedOnly()
	}
	d := doc{HTTP: httpConf{
		Routers:     map[string]router{},
		Middlewares: map[string]middleware{},
		Services:    map[string]service{},
	}}

	d.HTTP.Services[panelService] = service{LoadBalancer: &loadBalancer{
		Servers: []server{{URL: opt.PanelBackend}}, PassHostHeader: true,
	}}
	d.HTTP.Middlewares[redirectMW] = middleware{RedirectScheme: &redirectScheme{Scheme: "https", Permanent: true}}
	d.HTTP.Routers["berth-acme"] = router{
		EntryPoints: []string{"web"}, Rule: "PathPrefix(`" + acmePathPrefix + "`)",
		Priority: 1 << 30, Service: panelService,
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
		}
	}

	// Group routed instances per (service, env), then per weight.
	type key struct{ svc, env string }
	groups := map[key]map[int][]string{}
	storageEndpoints := map[key]bool{}
	for _, domain := range in.Domains {
		if domain.StorageEndpoint {
			storageEndpoints[key{domain.ServiceID, domain.EnvironmentID}] = true
		}
	}
	for _, i := range in.Instances {
		if i.Weight <= 0 || i.State != core.InstanceHealthy || i.BackendAddr == "" {
			continue
		}
		sv, ok := in.Services[i.ServiceID]
		if !ok || sv.Port == 0 || (!sv.Public && !storageEndpoints[key{i.ServiceID, i.EnvironmentID}]) {
			continue
		}
		k := key{i.ServiceID, i.EnvironmentID}
		if groups[k] == nil {
			groups[k] = map[int][]string{}
		}
		groups[k][i.Weight] = append(groups[k][i.Weight], "http://"+i.BackendAddr)
	}
	var expect []string
	viaEdge := edgeOnly(in)
	for k, byWeight := range groups {
		if viaEdge[[2]string{k.svc, k.env}] {
			continue // the edge proxy holds these backends
		}
		sv := in.Services[k.svc]
		hc := healthFor(sv, opt)
		name := ServiceName(k.svc, k.env)
		if len(byWeight) == 1 {
			for _, urls := range byWeight {
				d.HTTP.Services[name] = service{LoadBalancer: lb(urls, hc)}
			}
			expect = append(expect, name)
			continue
		}
		// Different weights mean a canary split: one pool per weight under a weighted service.
		w := &weighted{}
		for weight, urls := range byWeight {
			child := fmt.Sprintf("%s-w%d", name, weight)
			d.HTTP.Services[child] = service{LoadBalancer: lb(urls, hc)}
			w.Services = append(w.Services, weightedRef{Name: child, Weight: weight})
			expect = append(expect, child)
		}
		sort.Slice(w.Services, func(a, b int) bool { return w.Services[a].Weight > w.Services[b].Weight })
		d.HTTP.Services[name] = service{Weighted: w}
		expect = append(expect, name)
	}
	sort.Strings(expect)

	var ae *agentpb.ApplyEdge
	for _, dm := range in.Domains {
		host := strings.ToLower(dm.Hostname)
		if !validHost.MatchString(host) {
			continue // the API validates hostnames; never let one break the rule syntax
		}
		if reserved[host] {
			continue // the panel's and the mesh's names are never a tenant's (the API refuses them)
		}
		// TLS is selected before an HTTP router. A registered domain keeps its issued
		// certificate while its service has no healthy backend (e.g. a first build failed).
		// Without a router it still returns 404; do not substitute Traefik's default certificate.
		hosts[host] = true
		if dm.StorageBucket != "" {
			// The panel's narrow anonymous object proxy enforces bucket-only reads even on
			// older ingress agents. It preserves object paths and streams response bodies.
			d.HTTP.Routers[DomainRouterPrefix+safe(dm.ID)] = router{EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: panelService, TLS: &struct{}{}}
			continue
		}
		if _, ok := in.Edge.host(dm.ID); ok && opt.NoEdge {
			// Protected, and this node cannot check the gate: never the app, never the panel.
			d.HTTP.Services[EdgeUnavailableService] = service{LoadBalancer: &loadBalancer{Servers: []server{}}}
			d.HTTP.Routers[DomainRouterPrefix+safe(dm.ID)] = router{
				EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: EdgeUnavailableService, TLS: &struct{}{},
			}
			hosts[host] = true
			continue
		}
		if eh, ok := in.Edge.host(dm.ID); ok {
			if ae == nil {
				ae = newEdge(in.Edge)
			}
			h := &agentpb.EdgeHost{Host: host, OrgId: dm.OrgID, EnvId: dm.EnvironmentID, ServiceId: dm.ServiceID,
				Protected: eh.Protected, Toolbar: eh.Toolbar, ForwardUser: eh.ForwardUser, Deployment: eh.Deployment}
			byWeight, live := groups[key{dm.ServiceID, dm.EnvironmentID}]
			name := DomainRouterPrefix + safe(dm.ID)
			switch {
			case !live && in.Sleeping[dm.EnvironmentID]:
				// The wake page is the panel's; the gate still applies.
				name = WakeRouterPrefix + safe(dm.ID)
				h.Wake, h.Toolbar = true, false
				h.Backends = []*agentpb.EdgeBackend{{Url: opt.PanelBackend, Weight: 1}}
			case !live:
				continue // nothing to route to yet
			default:
				sv, ok := in.Services[dm.ServiceID]
				if !ok || !sv.Public {
					continue
				}
				h.Backends = edgeBackends(byWeight)
				h.HealthPath = sv.Health.Path
			}
			ae.Hosts = append(ae.Hosts, h)
			d.HTTP.Routers[name] = router{
				EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: EdgeService, TLS: &struct{}{},
			}
			hosts[host] = true
			continue
		}
		if _, live := groups[key{dm.ServiceID, dm.EnvironmentID}]; !live && in.Sleeping[dm.EnvironmentID] {
			d.HTTP.Routers[WakeRouterPrefix+safe(dm.ID)] = router{
				EntryPoints: []string{"websecure"}, Rule: hostRule(host), Service: panelService, TLS: &struct{}{},
			}
			hosts[host] = true
			continue
		}
		sv, ok := in.Services[dm.ServiceID]
		if !ok || (!sv.Public && !dm.StorageEndpoint) {
			continue
		}
		if _, ok := groups[key{dm.ServiceID, dm.EnvironmentID}]; !ok {
			continue // nothing to route to yet
		}
		d.HTTP.Routers[DomainRouterPrefix+safe(dm.ID)] = router{
			EntryPoints: []string{"websecure"}, Rule: hostRule(host),
			Service: ServiceName(dm.ServiceID, dm.EnvironmentID), TLS: &struct{}{},
		}
		hosts[host] = true
	}

	if ae != nil {
		sort.Slice(ae.Hosts, func(a, b int) bool { return ae.Hosts[a].Host < ae.Hosts[b].Host })
		d.HTTP.Services[EdgeService] = service{LoadBalancer: &loadBalancer{
			Servers: []server{{URL: EdgeURLToken}}, PassHostHeader: true,
		}}
		expect = append(expect, EdgeService)
		sort.Strings(expect)
	}

	for _, p := range opt.Passthrough {
		host := strings.ToLower(p.Host)
		if !validHost.MatchString(host) || !validBackend(p.Backend) || p.Name == "" {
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
			for _, domain := range in.Domains {
				if strings.EqualFold(domain.Hostname, host) {
					org = domain.OrgID
					for _, svc := range in.Services {
						if svc.ID == domain.ServiceID && svc.OrgID == org {
							project = svc.ProjectID
							break
						}
					}
					if domain.Generated || domain.StorageEndpoint {
						org, project = "", ""
					}
					break
				}
			}
		}
		if c := core.SelectCertificate(in.Certs, org, project, host, in.Now); c != nil && !selected[c.ID] {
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
	hash := hex.EncodeToString(h.Sum(nil))
	marker := configMarkerPrefix + hash
	// No router references this service, so it cannot expose an endpoint. The name changes
	// with the complete desired state and prevents the previous document from confirming it.
	d.HTTP.Services[marker] = service{LoadBalancer: &loadBalancer{Servers: []server{{URL: "http://127.0.0.1:1"}}}}
	expect = append(expect, marker)
	sort.Strings(expect)
	document, err = encodeDocument(d)
	if err != nil {
		return nil, err
	}
	return &Rendered{
		YAML:           document,
		Hash:           hash,
		Certs:          certs,
		ExpectServices: expect,
		Edge:           ae,
	}, nil
}

func encodeDocument(d doc) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(d); err != nil {
		return nil, fmt.Errorf("encode traefik config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("encode traefik config: %w", err)
	}
	return buf.Bytes(), nil
}

func lb(urls []string, hc *healthCheck) *loadBalancer {
	urls = append([]string(nil), urls...)
	sort.Strings(urls)
	l := &loadBalancer{PassHostHeader: true, HealthCheck: hc}
	for _, u := range urls {
		l.Servers = append(l.Servers, server{URL: u})
	}
	return l
}

func healthFor(sv core.Service, opt Options) *healthCheck {
	if sv.Health.Path == "" {
		return nil
	}
	timeout := sv.Health.TimeoutSeconds
	if timeout <= 0 {
		timeout = 2
	}
	return &healthCheck{
		Path:     sv.Health.Path,
		Interval: opt.HealthInterval.String(),
		Timeout:  (time.Duration(timeout) * time.Second).String(),
	}
}

func hostRule(h string) string { return "Host(`" + h + "`)" }

// validBackend accepts host:port with an IP or a DNS name.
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
