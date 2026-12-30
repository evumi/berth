package certs

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// orderTimeout bounds one ACME order (account, order, DNS propagation wait, validation,
// finalize). Provider propagation timeouts must leave room inside it (see baiduMaxPropagation).
const orderTimeout = 10 * time.Minute

// Keys seals certificate private keys with the master key (*secrets.Box satisfies it).
type Keys interface {
	SealCertKey(certID string, keyPEM []byte) (cipherText, nonce []byte, err error)
	OpenCertKey(certID string, cipherText, nonce []byte) ([]byte, error)
}

// TenantExtraHost is a non-service tenant custom hostname (e.g. a status page custom domain)
// that receives HTTP-01 TLS issuance with normal custom-domain DNS verification and per-org ACME
// quotas, without being treated as a platform panel hostname.
type TenantExtraHost struct {
	OrgID    string
	Hostname string
}

// Config configures ACME. Zero values get the defaults noted.
type Config struct {
	// DataDir is the panel data dir; the ACME account goes in <DataDir>/acme.
	DataDir string
	// Email is the ACME account contact (optional).
	Email string
	// DirectoryURL: LetsEncrypt (default), LetsEncryptStaging, or PebbleLocal for development.
	DirectoryURL string
	// CACertsPEM are extra roots trusted for the ACME server's TLS (pebble's minica).
	CACertsPEM []byte
	// InsecureSkipVerify skips the ACME server's TLS check; refused unless DirectoryURL is on
	// a loopback address (local pebble only).
	InsecureSkipVerify bool
	// BaseDomain is the platform base domain of generated hostnames ("" when sslip.io is used).
	BaseDomain string
	// ExtraHosts get certificates too (the panel hostname).
	ExtraHosts []string
	// ExtraHostsFunc adds names evaluated at every sync (the panel domain set from the UI,
	// panelurl.Provider.Hosts). A name that leaves it is no longer renewed.
	ExtraHostsFunc func() []string
	// TenantExtraHostsFunc adds org-attributed non-service custom hostnames (such as public status
	// page custom domains). Unlike ExtraHostsFunc, these go through custom-domain DNS verification
	// and MaxOrdersPerOrgPerHour, and never report through OnHostStatus.
	TenantExtraHostsFunc func(ctx context.Context) ([]TenantExtraHost, error)
	// MeshHostsFunc names the hosts whose certificate Headscale serves itself (a Headscale that
	// Berth manages). Their certificates have the purpose PurposeMesh: they go to the control
	// node with MeshCertificate, never into the ingress nodes' routes.
	MeshHostsFunc func() []string
	// OnHostStatus, when set, receives the outcome for every panel name (ExtraHosts and
	// ExtraHostsFunc) after each sync: issued, pending or failed with the CA's error and the
	// next retry. Tenant names report through their domain rows instead.
	OnHostStatus func(host string, st HostStatus)
	// CloudflareToken enables DNS-01, so generated names under BaseDomain share a wildcard
	// certificate per parent name (e.g. *.<org>.preview.<base>) instead of one cert each.
	CloudflareToken string
	// SlowOrder is how long an order may run before the certificates the same sync already
	// obtained are activated without waiting for it (default 5 s).
	SlowOrder time.Duration
	// MaxOrdersPerHour caps new orders across all names (default 20; LE allows 300/3h).
	MaxOrdersPerHour int
	// MaxOrdersPerOrgPerHour caps first issuances of one org's names (default half of
	// MaxOrdersPerHour, at least 1), so one org adding many domains cannot use up the global
	// cap. Renewals and the panel's own names do not count against it.
	MaxOrdersPerOrgPerHour int
	// DomainDNS checks a custom hostname's DNS (DomainDNSChecker.Check). New supplies the
	// production checker; tests may inject one. Nil (NewWithIssuer without it): no DNS
	// verification and no gate, as before custom domain DNS checks existed.
	DomainDNS func(context.Context, string) core.DomainDNS
	// ProxyAddress recognizes proxy networks (Cloudflare) for guidance; an HTTP proof is
	// still required.
	ProxyAddress func(netip.Addr) bool
	// DNSResolver answers domain DNS checks (default: public resolvers, ResolverFromSpec("")).
	DNSResolver DNSResolver
	// IngressAddresses are extra IPs or hostnames that reach an ingress (NAT, load balancer).
	IngressAddresses []string
	// CNAMETarget is the hostname custom subdomains may CNAME to ("": A/AAAA only).
	CNAMETarget string
	// Interval between renewal checks and retries (default 10 min).
	Interval time.Duration
	Now      func() time.Time
	Log      *slog.Logger

	// DBCertificateNeeded, asked at every certificate sync, reports whether any database
	// external access currently wants the shared *.db.<BaseDomain> wildcard certificate.
	// Combined with the platform admin's explicit store.HTTPSConfig.DBCertificate toggle:
	// either one being true keeps the platform request; both being false never creates one,
	// but an existing request/certificate is never removed (same as turning off any other
	// auto-issuance). May be nil (no database-external integration wired up).
	DBCertificateNeeded func(ctx context.Context) bool
	// OnDBCertificate runs after every issuance and renewal of the *.db.<BaseDomain>
	// certificate (core.Certificate.Purpose == "db-external"): the orchestrator (T4) uses it
	// to hot-reload database external-access proxies. Its error is only logged; it never
	// fails or blocks issuance.
	OnDBCertificate func(ctx context.Context, cert core.Certificate) error
	// DBRecordsWanted, when set, returns the full map of DNS A records (hostname under
	// db.<BaseDomain> -> IPv4) that database external access currently wants. Sync
	// reconciles the platform's default DNS provider to match it. nil: no reconciliation.
	DBRecordsWanted func(ctx context.Context) (map[string]string, error)
	// TCPRecordsWanted, when set, returns the full map of DNS A records (hostname under
	// tcp.<BaseDomain> -> IPv4) that service public TCP/UDP ports currently want. Sync
	// reconciles the platform's default DNS provider to match it. nil: no reconciliation.
	TCPRecordsWanted func(ctx context.Context) (map[string]string, error)
}

func (c *Config) defaults() {
	if c.DirectoryURL == "" {
		c.DirectoryURL = LetsEncrypt
	}
	if c.SlowOrder <= 0 {
		c.SlowOrder = 5 * time.Second
	}
	if c.MaxOrdersPerHour == 0 {
		c.MaxOrdersPerHour = 20
	}
	if c.MaxOrdersPerOrgPerHour == 0 {
		c.MaxOrdersPerOrgPerHour = max(1, c.MaxOrdersPerHour/2)
	}
	if c.Interval == 0 {
		c.Interval = 10 * time.Minute
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	c.BaseDomain = strings.ToLower(strings.TrimSuffix(c.BaseDomain, "."))
}

// Manager keeps a certificate for every domain. It implements core.CertRequester.
type Manager struct {
	cfg    Config
	st     store.Store
	keys   Keys
	routes core.RouteRefresher
	issuer Issuer
	http   *HTTPChallenges
	log    *slog.Logger
	kick   chan struct{}
	// zones fetches a DNS provider's zone list; nil in tests that do not exercise zone
	// matching (New sets it to the real fetchZones; tests that do set it directly).
	zones func(context.Context, DNSCredentials) ([]string, error)
	// newRecords builds a providerRecords (A-record API) client for credentials; nil in tests
	// that do not exercise DNSRecords (New sets it to the real newProviderRecords; tests that
	// do set it directly, often to an in-memory fake).
	newRecords func(DNSCredentials) (providerRecords, error)
	// customRecords builds the record client that writes custom domains' records
	// (domain_records.go); nil turns that off (tests that do not exercise it).
	customRecords func(DNSCredentials) (recordAPI, error)
	// customKick schedules a pass of the custom domain records; customSem is the one turn
	// passes and member actions share.
	customKick chan struct{}
	customSem  chan struct{}
	// zoneRefreshSem bounds how many refreshZonesNow calls run at once, so a sweep that queues
	// many providers at once (queueMissingZoneRefreshes) does not fire all their zone-listing
	// API calls simultaneously. Buffered; acquired/released as a token, never closed.
	zoneRefreshSem chan struct{}
	// verifier checks custom domain DNS outside syncMu (nil: no DNS gate).
	verifier *domainVerifier
	checker  *DomainDNSChecker

	syncMu sync.Mutex
	// bindMu orders deleting a platform provider (write) against binding a request to a
	// provider (read). Without it a request validated just before the delete is saved
	// pointing at a provider that is gone. Only this process writes these rows.
	bindMu    sync.RWMutex
	mu        sync.Mutex
	orders    []time.Time
	orgOrders map[string][]time.Time // first issuances per org in the last hour
	quotaWait map[string]time.Time
	backoff   map[string]backoffState
}

type backoffState struct {
	fails int
	next  time.Time
	err   string // last error text (errText), for OnHostStatus
}

// HostStatus is the certificate state of one panel name (Config.OnHostStatus).
type HostStatus struct {
	// Status: issued, pending (not ordered yet, or held by the hourly cap) or failed (no valid
	// certificate; Error and RetryAt set). A failed renewal of a still valid certificate is
	// issued with Error and RetryAt set.
	Status   string
	Error    string
	NotAfter time.Time
	RetryAt  time.Time
}

var _ core.CertRequester = (*Manager)(nil)

// New returns a Manager that uses lego. routes is told to re-push after certificates change.
func New(cfg Config, st store.Store, keys Keys, routes core.RouteRefresher) (*Manager, error) {
	cfg.defaults()
	ch := NewHTTPChallenges(st)
	iss, err := NewLegoIssuer(cfg, keys, ch)
	if err != nil {
		return nil, err
	}
	m := newManager(cfg, st, keys, routes, iss, ch)
	if m.cfg.DomainDNS == nil {
		resolver := cfg.DNSResolver
		if resolver == nil {
			if resolver, err = ResolverFromSpec(""); err != nil {
				return nil, err
			}
		}
		m.checker = &DomainDNSChecker{Nodes: st.System(), Resolver: resolver, Prober: newHTTPProber(ch), ProxyAddress: cfg.ProxyAddress,
			ExtraAddresses: cfg.IngressAddresses, CNAMETarget: cfg.CNAMETarget}
		m.cfg.DomainDNS = m.checker.Check
		m.verifier = newDomainVerifier(m, m.cfg.DomainDNS)
	}
	m.zones = fetchZones
	m.newRecords = newProviderRecords
	m.customRecords = newRecordAPI
	return m, nil
}

// NewWithIssuer is New with a custom Issuer (tests).
func NewWithIssuer(cfg Config, st store.Store, keys Keys, routes core.RouteRefresher, iss Issuer) *Manager {
	cfg.defaults()
	m := newManager(cfg, st, keys, routes, iss, NewHTTPChallenges(st))
	if cfg.DomainDNS != nil {
		m.verifier = newDomainVerifier(m, cfg.DomainDNS)
	}
	return m
}

func newManager(cfg Config, st store.Store, keys Keys, routes core.RouteRefresher, iss Issuer, ch *HTTPChallenges) *Manager {
	ch.now = cfg.Now
	return &Manager{
		cfg: cfg, st: st, keys: keys, routes: routes, issuer: iss, http: ch, log: cfg.Log,
		kick: make(chan struct{}, 1), backoff: map[string]backoffState{}, quotaWait: map[string]time.Time{}, orgOrders: map[string][]time.Time{},
		zoneRefreshSem: make(chan struct{}, zoneRefreshConcurrency),
		customKick:     make(chan struct{}, 1), customSem: make(chan struct{}, 1),
	}
}

// Challenges is the HTTP-01 provider (for issuers built outside New).
func (m *Manager) Challenges() *HTTPChallenges { return m.http }

// ChallengeHandler answers ACME HTTP-01 requests; mount it at ChallengePath.
func (m *Manager) ChallengeHandler() http.Handler { return m.http }

// DomainsChanged implements core.CertRequester: it schedules a sync and returns at once.
func (m *Manager) DomainsChanged() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
	if m.verifier != nil {
		m.verifier.wake() // a new domain gets its first DNS check right away
	}
	m.customDNSChanged() // and its records, or a deleted one's records go
}

// Run syncs at start, on every DomainsChanged and every Interval until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	mergePending := true
	recoverPending := true
	zonesPending := true
	t := time.NewTicker(m.cfg.Interval)
	defer t.Stop()
	if m.verifier != nil {
		go m.verifier.run(ctx)
	}
	if m.customDNSEnabled() {
		go m.runCustomDNS(ctx)
	}
	for {
		if mergePending {
			if err := m.MergeLegacyProviders(ctx); err != nil {
				if ctx.Err() == nil {
					m.log.Warn("merge legacy providers", "err", err)
				}
			} else {
				mergePending = false
			}
		}
		if recoverPending {
			if err := m.recoverProjectIssuance(ctx); err != nil {
				if ctx.Err() == nil {
					m.log.Warn("recover certificate requests", "err", err)
				}
			} else {
				recoverPending = false
			}
		}
		if zonesPending {
			if err := m.queueMissingZoneRefreshes(ctx); err != nil {
				if ctx.Err() == nil {
					m.log.Warn("queue missing DNS provider zone refreshes", "err", err)
				}
			} else {
				zonesPending = false
			}
		}
		if err := m.Sync(ctx); err != nil && ctx.Err() == nil {
			m.log.Warn("certificate sync", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-m.kick:
		}
	}
}

// customPlan reports plans that serve a tenant's own hostname (HTTP-01 DNS gate applies).
func customPlan(p plan) bool {
	return p.tenantOrg != "" || slices.ContainsFunc(p.domains, needsDNS)
}

// plan is one certificate the domains need.
type plan struct {
	orgID        string
	tenantOrg    string // org owning a non-service custom hostname (TenantExtraHostsFunc); enforces DNS gate & per-org quota without OnHostStatus
	quotaOrg     string // org billed for per-org ACME quota on platform-generated hosts (sandbox previews) without custom DNS gate
	noHostStatus bool   // suppress OnHostStatus even when domains is empty and dns01 is false
	request      *store.CertificateRequest
	id           string
	name         string // hostname or *.parent
	dns01        bool
	domains      []core.Domain
	// purpose is "" for a routing certificate or "db-external" for the platform's
	// *.db.<BaseDomain> wildcard (set in orgPlans, carried through to saveCertificate).
	purpose string
}

var hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// CertID is the id of the certificate for a name (hostname or wildcard).
func CertID(name string) string {
	h := sha256.Sum256([]byte(name))
	return "crt_" + hex.EncodeToString(h[:10])
}

func (m *Manager) plans(domains []core.Domain) []plan {
	dns := m.issuer.DNS01() && m.cfg.BaseDomain != ""
	byName := map[string]*plan{}
	add := func(host string, generated bool, d *core.Domain) {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		if !hostRE.MatchString(host) {
			return
		}
		name, wild := host, false
		if dns && generated && strings.HasSuffix(host, "."+m.cfg.BaseDomain) {
			name, wild = "*."+host[strings.IndexByte(host, '.')+1:], true
		}
		p := byName[name]
		if p == nil {
			p = &plan{id: CertID(name), name: name, dns01: wild}
			byName[name] = p
		}
		if d != nil {
			p.domains = append(p.domains, *d)
		}
	}
	for i := range domains {
		add(domains[i].Hostname, domains[i].UsesPlatformCertificate(), &domains[i])
	}
	for _, h := range m.extraHosts() {
		add(h, false, nil)
	}
	out := make([]plan, 0, len(byName))
	for _, p := range byName {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *Manager) sandboxPreviewPlans(routes []core.SandboxPreviewRoute, existing []plan) []plan {
	if len(routes) == 0 {
		return nil
	}
	dns := m.issuer.DNS01() && m.cfg.BaseDomain != ""
	taken := make(map[string]bool, len(existing))
	for _, p := range existing {
		taken[strings.ToLower(p.name)] = true
	}
	byName := map[string]*plan{}
	for _, rt := range routes {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rt.Hostname), "."))
		if !hostRE.MatchString(host) {
			continue
		}
		// Reuse any platform DNS-01 wildcard plan that already covers this hostname.
		covered := false
		for _, p := range existing {
			if p.orgID == "" && p.dns01 && core.CertificateCovers(p.name, host) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		name, wild := host, false
		if dns && strings.HasSuffix(host, "."+m.cfg.BaseDomain) {
			if i := strings.IndexByte(host, '.'); i >= 0 {
				name, wild = "*."+host[i+1:], true
			}
		}
		if taken[name] {
			continue
		}
		if _, ok := byName[name]; !ok {
			byName[name] = &plan{
				id:           CertID(name),
				name:         name,
				dns01:        wild,
				quotaOrg:     rt.OrgID,
				noHostStatus: true,
			}
		}
	}
	out := make([]plan, 0, len(byName))
	for _, p := range byName {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *Manager) tenantExtraPlans(ctx context.Context, existing []plan) []plan {
	hs := m.tenantExtraHosts(ctx)
	if len(hs) == 0 {
		return nil
	}
	taken := make(map[string]bool, len(existing))
	for _, p := range existing {
		taken[strings.ToLower(p.name)] = true
	}
	var out []plan
	for _, th := range hs {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(th.Hostname), "."))
		if th.OrgID == "" || !hostRE.MatchString(host) || taken[host] {
			continue
		}
		taken[host] = true
		out = append(out, plan{id: CertID(host), name: host, tenantOrg: th.OrgID})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *Manager) extraHosts() []string {
	out := append([]string(nil), m.cfg.ExtraHosts...)
	if m.cfg.ExtraHostsFunc != nil {
		out = append(out, m.cfg.ExtraHostsFunc()...)
	}
	return out
}

func (m *Manager) tenantExtraHosts(ctx context.Context) []TenantExtraHost {
	if m.cfg.TenantExtraHostsFunc == nil {
		return nil
	}
	hs, err := m.cfg.TenantExtraHostsFunc(ctx)
	if err != nil {
		m.log.Warn("load tenant extra hosts for certificates", "err", err)
		return nil
	}
	return hs
}

// report tells OnHostStatus about a panel name (plans without tenant domains).
func (m *Manager) report(p plan, st HostStatus) {
	if m.cfg.OnHostStatus == nil || len(p.domains) > 0 || p.tenantOrg != "" || p.noHostStatus || p.dns01 {
		return
	}
	m.cfg.OnHostStatus(p.name, st)
}

// retryState is the backoff of a name: its next attempt and last error.
func (m *Manager) retryState(id string) (time.Time, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.backoff[id]
	return b.next, b.err
}

// Sync obtains missing certificates, renews due ones, updates domain cert status and re-pushes
// routes when anything changed.
func (m *Manager) Sync(ctx context.Context) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	domains, err := m.st.System().AllDomains(ctx)
	if err != nil {
		return fmt.Errorf("load domains: %w", err)
	}
	sandboxRoutes, err := m.st.System().AllActiveSandboxPreviewRoutes(ctx)
	if err != nil {
		return fmt.Errorf("load sandbox preview routes: %w", err)
	}
	certs, err := m.st.System().Certificates(ctx)
	if err != nil {
		return fmt.Errorf("load certificates: %w", err)
	}
	byID := map[string]core.Certificate{}
	for _, c := range certs {
		byID[c.ID] = c
	}
	changed := false
	var activate []core.Domain
	now := m.cfg.Now()
	var due []dueOrder
	if err := m.ensurePlatformRequests(ctx, domains, sandboxRoutes...); err != nil {
		m.log.Warn("enqueue platform certificates", "err", err)
	}
	managed, remaining, err := m.orgPlans(ctx, domains, certs)
	if err != nil {
		return err
	}
	plans := append(m.plans(remaining), managed...)
	plans = append(plans, m.meshPlans()...)
	plans = append(plans, m.sandboxPreviewPlans(sandboxRoutes, plans)...)
	plans = append(plans, m.tenantExtraPlans(ctx, plans)...)
	m.repairPurposes(ctx, plans, byID)
	if m.verifier != nil {
		exempt := map[string]bool{}
		for _, p := range plans {
			if p.dns01 || p.request != nil {
				for _, d := range p.domains {
					exempt[strings.ToLower(d.Hostname)] = true
				}
			}
		}
		m.verifier.setExempt(exempt)
	}
	for _, p := range plans {
		c, have := byID[p.id]
		valid := have && len(c.CertPEM) > 0 && now.Before(c.NotAfter)
		if valid && now.Before(c.RenewAfter) {
			if p.request != nil && p.request.Status != "issued" {
				changed = true
				// This reconciliation transition never re-resolves credentials, so it must not
				// erase a shared_revoked marker a previous renewal left on the request.
				errMsg := ""
				if p.request.Error == sharedRevokedError {
					errMsg = sharedRevokedError
				}
				if err := m.requestState(ctx, p.orgID, p.request.ID, "deploying", errMsg, time.Time{}, false); err != nil {
					return err
				}
			}
			for _, d := range p.domains {
				if d.CertStatus != "issued" || d.CertError != "" {
					activate = append(activate, d)
				}
			}
			m.report(p, HostStatus{Status: "issued", NotAfter: c.NotAfter})
			continue
		}
		due = append(due, dueOrder{plan: p, valid: valid, renewal: have && len(c.CertPEM) > 0, notAfter: c.NotAfter})
	}
	// publish puts the certificates obtained so far into the routes and marks them issued.
	publish := func() error {
		if !changed && len(activate) == 0 {
			return nil
		}
		m.setStatus(ctx, activate, "deploying", "")
		if m.routes != nil {
			if err := m.routes.RefreshRoutes(ctx); err != nil {
				m.setStatus(ctx, activate, "deploying", "Certificate issued; waiting for ingress confirmation. The next certificate sync retries automatically.")
				m.log.Warn("push routes after certificate change", "err", err)
				return err
			}
		}
		// The signed certificate is now included in an acknowledged route refresh.
		// Existing nodes marked degraded/offline still recover through normal node reconciliation.
		m.setStatus(ctx, activate, "issued", "")
		if err := m.activateProjectCertificates(ctx); err != nil {
			return err
		}
		changed, activate = false, nil
		return nil
	}
	for _, o := range orderQueue(due) {
		p := o.plan
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := m.cfg.Now()
		if p.request != nil && now.Before(p.request.RetryAt) {
			continue
		}
		// DNS-01 validates ownership through TXT records and does not need A/AAAA. The gate
		// only reads the verifier's result; checks run outside syncMu.
		if !p.dns01 && p.request == nil && m.verifier != nil && customPlan(p) {
			st := m.verifier.state(p.name, p.domains)
			switch {
			case st.Passing():
			case !o.valid:
				msg := "Waiting for the first DNS check; it runs automatically within seconds."
				if st != nil {
					msg = st.Message
				}
				m.setStatus(ctx, p.domains, "waiting_dns", msg)
				continue
			case st != nil && st.Status != core.DomainDNSVerifying:
				// A still valid certificate always renews: blocking it on our DNS view (another
				// CDN, a stale AAAA we cannot see the CA's side of) would let it expire.
				m.verifier.renewalWarning(ctx, p, o.notAfter, st)
			}
		}
		if !m.mayOrder(p.id, o.org(), o.renewal, now) {
			next, lastErr := m.retryState(p.id)
			switch {
			case o.valid:
				m.setStatus(ctx, p.domains, "issued", "")
				m.report(p, HostStatus{Status: "issued", NotAfter: o.notAfter, Error: lastErr, RetryAt: next})
			case lastErr != "":
				// The hostname backoff survives deleting/readding a domain. Restore
				// its failure on the new row instead of leaving it silently pending.
				m.setStatus(ctx, p.domains, "failed", lastErr)
				m.report(p, HostStatus{Status: "failed", Error: lastErr, RetryAt: next})
			default:
				m.setStatus(ctx, p.domains, "pending", "Waiting for the certificate order limit; the queue retries automatically.")
				m.report(p, HostStatus{Status: "pending"})
			}
			continue
		}
		m.report(p, HostStatus{Status: "pending"})
		if !o.valid {
			m.setStatus(ctx, p.domains, "issuing", "")
		}
		if p.request != nil {
			if err := m.requestState(ctx, p.orgID, p.request.ID, "issuing", "", now.Add(15*time.Minute), true, p.request.ProviderID); err != nil {
				if errors.Is(err, core.ErrConflict) {
					m.DomainsChanged()
					continue
				}
				return err
			}
		}
		var sharedRevoked bool
		var err error
		ordered := make(chan struct{})
		go func() {
			defer close(ordered)
			orderCtx, cancel := context.WithTimeout(ctx, orderTimeout)
			defer cancel()
			sharedRevoked, err = m.obtain(orderCtx, p, o.renewal)
		}()
		// An order can take up to orderTimeout. What the pass already has does not wait for a slow
		// one: a domain whose certificate was issued in seconds used to stay without HTTPS until
		// every order had ended. Quick orders still share one push. A failed push is repeated
		// after the orders and by the next sync.
		select {
		case <-ordered:
		case <-time.After(m.cfg.SlowOrder):
			_ = publish()
			<-ordered
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			msg := m.errText(err)
			if p.request != nil {
				msg = "DNS-01 issuance failed. Check DNS read/write permissions, authoritative DNS and ACME connectivity."
				if errors.Is(err, context.DeadlineExceeded) {
					msg = "Certificate issuance timed out after 10 minutes. Check DNS propagation and ACME connectivity."
				}
			}
			next := m.failed(p.id, now, msg)
			m.log.Warn("certificate order failed", "name", p.name, "retry_at", next, "err", msg)
			if p.request != nil {
				if err := m.requestState(ctx, p.orgID, p.request.ID, "failed", msg, next, false); err != nil {
					return err
				}
			}
			if !o.valid {
				m.setStatus(ctx, p.domains, "failed", msg)
				m.report(p, HostStatus{Status: "failed", Error: msg, RetryAt: next})
			} else {
				m.report(p, HostStatus{Status: "issued", NotAfter: o.notAfter, Error: msg, RetryAt: next})
			}
			continue
		}
		m.succeeded(p.id)
		if p.request != nil {
			// A successful renewal through a since-revoked shared platform provider (see
			// providerCredentialsForRequest) is marked even on success, because success is
			// exactly when the normal flow would otherwise clear any error indicator - and an
			// admin needs to see that this certificate is renewing on borrowed time.
			errMsg := ""
			if sharedRevoked {
				errMsg = sharedRevokedError
			}
			if err := m.requestState(ctx, p.orgID, p.request.ID, "deploying", errMsg, time.Time{}, false); err != nil {
				return err
			}
		}
		activate = append(activate, p.domains...)
		if cs, err := m.st.System().Certificates(ctx); err == nil {
			for _, c := range cs {
				if c.ID == p.id {
					m.report(p, HostStatus{Status: "issued", NotAfter: c.NotAfter})
				}
			}
		}
		changed = true
	}
	if err := publish(); err != nil {
		return err
	}

	m.reconcileDBRecords(ctx)
	m.reconcileTCPRecords(ctx)
	return nil
}

// repairPurposes restores Purpose on certificates saved while the SQLite store dropped it.
// Only the row whose id is the platform's own *.db.<BaseDomain> request id (orgPlans sets
// purpose only for that request) and whose owner and name match it is touched, so a tenant
// or routing certificate is never promoted. The existing certificate is reused, not reordered.
func (m *Manager) repairPurposes(ctx context.Context, plans []plan, byID map[string]core.Certificate) {
	for _, p := range plans {
		c, ok := byID[p.id]
		if p.purpose == "" || p.request == nil || p.orgID != "" || !ok || c.Purpose == p.purpose {
			continue
		}
		if c.OrgID != "" || c.ProjectID != "" || len(c.Domains) != 1 || c.Domains[0] != p.name || !leafCovers(c.CertPEM, p.name) {
			m.log.Warn("certificate purpose not repaired: ownership mismatch", "id", c.ID)
			continue
		}
		c.Purpose = p.purpose
		if err := m.st.System().UpsertCertificate(ctx, &c); err != nil {
			m.log.Warn("repair certificate purpose", "id", c.ID, "err", err)
			continue
		}
		byID[c.ID] = c
		m.log.Info("certificate purpose repaired", "id", c.ID, "purpose", c.Purpose)
		if m.cfg.OnDBCertificate != nil {
			if err := m.cfg.OnDBCertificate(ctx, c); err != nil {
				m.log.Warn("database certificate hook failed", "err", err)
			}
		}
	}
}

func leafCovers(certPEM []byte, name string) bool {
	leaf, err := leafOf(certPEM)
	if err != nil {
		return false
	}
	for _, san := range leaf.DNSNames {
		if strings.EqualFold(san, name) {
			return true
		}
	}
	return false
}

// obtain orders (or renews) the certificate for p. renewal reports whether a certificate for
// p.id already exists (possibly expired) - a renewal/auto-retry of a working deployment,
// rather than a first issuance - which relaxes shared-provider access (see
// providerCredentialsForRequest). sharedRevoked reports whether that relaxation was used.
func (m *Manager) obtain(ctx context.Context, p plan, renewal bool) (sharedRevoked bool, err error) {
	var certPEM, keyPEM []byte
	if p.request != nil {
		var token DNSCredentials
		token, sharedRevoked, err = m.providerCredentialsForRequest(ctx, p.orgID, p.request, renewal)
		if err != nil {
			return sharedRevoked, err
		}
		iss, ok := m.issuer.(dnsIssuer)
		if !ok {
			return sharedRevoked, errors.New("DNS issuer unavailable")
		}
		certPEM, keyPEM, err = iss.ObtainDNS(ctx, []string{p.name}, token)
	} else {
		certPEM, keyPEM, err = m.issuer.Obtain(ctx, []string{p.name}, p.dns01)
	}
	if err != nil {
		return sharedRevoked, err
	}
	projectID := ""
	if p.request != nil {
		projectID = p.request.ProjectID
	}
	return sharedRevoked, m.saveCertificate(ctx, p.id, p.orgID, projectID, p.purpose, []string{p.name}, certPEM, keyPEM, p.request != nil)
}
func (m *Manager) saveCertificate(ctx context.Context, id, org, projectID, purpose string, names []string, certPEM, keyPEM []byte, managed ...bool) error {
	leaf, err := leafOf(certPEM)
	if err != nil {
		return err
	}
	if _, err = tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return errors.New("CA returned a mismatched private key")
	}
	for _, name := range names {
		covered := false
		for _, san := range leaf.DNSNames {
			covered = covered || strings.EqualFold(name, san)
		}
		if !covered {
			return errors.New("CA returned a certificate without the requested name")
		}
	}
	cipher, nonce, err := m.keys.SealCertKey(id, keyPEM)
	if err != nil {
		return fmt.Errorf("seal key: %w", err)
	}
	renew := leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) * 2 / 3)
	if at, ok := m.issuer.RenewAt(ctx, leaf); ok && at.Before(leaf.NotAfter) {
		renew = at
	}
	c := &core.Certificate{DNSManaged: len(managed) > 0 && managed[0], ID: id, OrgID: org, ProjectID: projectID, Domains: names, CertPEM: certPEM, KeyCipher: cipher, KeyNonce: nonce, NotAfter: leaf.NotAfter, RenewAfter: renew, UpdatedAt: m.cfg.Now(), Purpose: purpose}
	if err := m.st.System().UpsertCertificate(ctx, c); err != nil {
		return err
	}
	if purpose == "db-external" && m.cfg.OnDBCertificate != nil {
		if err := m.cfg.OnDBCertificate(ctx, *c); err != nil {
			m.log.Warn("database certificate hook failed", "err", err)
		}
	}
	return nil
}

func leafOf(certPEM []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(certPEM)
	if blk == nil {
		return nil, errors.New("CA returned no certificate")
	}
	return x509.ParseCertificate(blk.Bytes)
}

func (m *Manager) setStatus(ctx context.Context, ds []core.Domain, status, msg string) {
	for i := range ds {
		d := &ds[i]
		if d.CertStatus == status && d.CertError == msg {
			continue
		}
		prevStatus, prevErr := d.CertStatus, d.CertError
		d.CertStatus, d.CertError = status, msg
		if err := m.st.Org(d.OrgID).UpdateDomain(ctx, d); err != nil && !errors.Is(err, core.ErrNotFound) {
			d.CertStatus, d.CertError = prevStatus, prevErr
			m.log.Warn("update domain cert status", "domain", d.ID, "err", err)
		}
	}
}

// errText is the message shown on the domain. CA errors are not secret, but keep them short
// and make sure the DNS token can never appear.
func (m *Manager) errText(err error) string {
	s := err.Error()
	if t := m.cfg.CloudflareToken; t != "" {
		s = strings.ReplaceAll(s, t, "***")
	}
	if len(s) > 500 {
		s = s[:500] + "…"
	}
	return s
}

// dueOrder is a certificate that needs an order now.
type dueOrder struct {
	plan     plan
	valid    bool // a current certificate exists (renewal before expiry)
	renewal  bool // the name had a certificate before
	notAfter time.Time
}

// org is the tenant that asked for the name ("" for the panel's own names).
func (o dueOrder) org() string {
	if o.plan.orgID != "" {
		return o.plan.orgID
	}
	if o.plan.tenantOrg != "" {
		return o.plan.tenantOrg
	}
	if o.plan.quotaOrg != "" {
		return o.plan.quotaOrg
	}
	if len(o.plan.domains) == 0 {
		return ""
	}
	return o.plan.domains[0].OrgID
}

// orderQueue puts the panel's names first, then renewals (soonest expiry first), then new
// names one org at a time (round robin), so neither a flood of one org's new domains nor the
// global cap can starve renewals or other orgs.
func orderQueue(due []dueOrder) []dueOrder {
	var platform, renew []dueOrder
	byOrg := map[string][]dueOrder{}
	var orgs []string
	for _, o := range due {
		switch {
		case o.org() == "":
			platform = append(platform, o)
		case o.renewal:
			renew = append(renew, o)
		default:
			if byOrg[o.org()] == nil {
				orgs = append(orgs, o.org())
			}
			byOrg[o.org()] = append(byOrg[o.org()], o)
		}
	}
	sort.SliceStable(renew, func(i, j int) bool { return renew[i].notAfter.Before(renew[j].notAfter) })
	sort.Strings(orgs)
	out := append(platform, renew...)
	for more := true; more; {
		more = false
		for _, org := range orgs {
			if q := byOrg[org]; len(q) > 0 {
				out = append(out, q[0])
				byOrg[org] = q[1:]
				more = true
			}
		}
	}
	return out
}

// mayOrder applies the per-name backoff, the global hourly order cap and, for first issuances
// of a tenant's names, the per-org hourly cap, and reserves an order.
func (m *Manager) mayOrder(id, org string, renewal bool, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.backoff[id]; ok && now.Before(b.next) {
		return false
	}
	m.orders = lastHour(m.orders, now)
	if len(m.orders) >= m.cfg.MaxOrdersPerHour {
		m.quotaWait[id] = m.orders[len(m.orders)-m.cfg.MaxOrdersPerHour].Add(time.Hour)
		m.log.Warn("certificate order cap reached; waiting", "max_per_hour", m.cfg.MaxOrdersPerHour)
		return false
	}
	perOrg := org != "" && !renewal
	if perOrg {
		m.orgOrders[org] = lastHour(m.orgOrders[org], now)
		if len(m.orgOrders[org]) >= m.cfg.MaxOrdersPerOrgPerHour {
			m.quotaWait[id] = m.orgOrders[org][len(m.orgOrders[org])-m.cfg.MaxOrdersPerOrgPerHour].Add(time.Hour)
			return false
		}
		m.orgOrders[org] = append(m.orgOrders[org], now)
	}
	delete(m.quotaWait, id)
	m.orders = append(m.orders, now)
	return true
}

func lastHour(ts []time.Time, now time.Time) []time.Time {
	kept := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	return kept
}

// failed records a failure: retry after 5 min, doubling up to 24 h.
func (m *Manager) failed(id string, now time.Time, msg string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.backoff[id]
	b.fails++
	b.err = msg
	d := min(5*time.Minute<<min(b.fails-1, 10), 24*time.Hour)
	b.next = now.Add(d)
	m.backoff[id] = b
	return b.next
}

func (m *Manager) succeeded(id string) {
	m.mu.Lock()
	delete(m.backoff, id)
	m.mu.Unlock()
}
