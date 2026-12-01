// Package paneldomain is the platform "panel domain" setting (ARCHITECTURE §6 "Panel domain"):
// a platform admin binds a hostname to the panel from the UI after installing by IP. The panel
// checks DNS against the ingress nodes, routes the name and orders its certificate through the
// normal certificate path, and switches the effective panel URL (panelurl.Provider) to
// https://<domain> once the certificate is issued and the admin asks for it.
//
// The setting lives in the system_settings table under SettingKey and overrides --panel-url;
// --panel-url stays the bootstrap value and keeps working, as does access by IP:port on the
// panel's own listener (the recovery path; berth-panel --reset-panel-domain clears the
// setting when a bad value locks the admin out).
package paneldomain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/evumi/berth/internal/panel/panelurl"
)

// SettingKey is the system_settings key.
const SettingKey = "panel_domain"

// Setting is the stored document.
type Setting struct {
	// Domain is the configured hostname ("" none).
	Domain string `json:"domain"`
	// Active is the hostname the panel was switched to ("" none). It differs from Domain
	// while a new domain waits for its certificate; the panel stays on Active meanwhile.
	Active     string    `json:"active"`
	HTTPSOnly  bool      `json:"https_only"`
	UpdatedAt  time.Time `json:"updated_at"`
	SwitchedAt time.Time `json:"switched_at"`
}

// Store is the slice of store.SystemStore the service uses.
type Store interface {
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
	DeleteSystemSetting(ctx context.Context, key string) error
	ListNodes(ctx context.Context) ([]core.Node, error)
	AllDomains(ctx context.Context) ([]core.Domain, error)
	Certificates(ctx context.Context) ([]core.Certificate, error)
}

// Resolver looks up A/AAAA records (*net.Resolver satisfies it).
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Config configures the service. Store and Provider are required.
type Config struct {
	Store    Store
	Provider *panelurl.Provider
	// Bootstrap is --panel-url ("" unset); Local the listener URL (http://<--http>).
	Bootstrap string
	Local     string
	// PublicIP is --public-ip, also an expected DNS answer.
	PublicIP string
	// ReservedHosts are the mesh hostnames (Headscale, DERP); the panel domain may not take one.
	ReservedHosts []string
	// GRPCAddress is the address agents dial; shown, never changed by a switch.
	GRPCAddress string
	// ACME: certificates are issued (false with --no-acme: a domain can be saved and routed but
	// never switched to, as it gets no certificate).
	ACME bool
	// GitHubConfigured shows the GitHub App URL warning. Nil: false.
	GitHubConfigured func() bool
	Resolver         Resolver
	DNSTimeout       time.Duration // default 5 s
	Now              func() time.Time
	Log              *slog.Logger
}

// Service implements the setting. Safe for concurrent use.
type Service struct {
	c Config

	mu    sync.Mutex // serializes writes of the setting
	certs sync.Map   // hostname -> certs.HostStatus (latest from the certificate manager)
}

// New returns a Service; call Load before serving.
func New(c Config) *Service {
	if c.Resolver == nil {
		c.Resolver = net.DefaultResolver
	}
	if c.DNSTimeout == 0 {
		c.DNSTimeout = 5 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return &Service{c: c}
}

// InputError is a validation failure of one field (the API answers 422).
type InputError struct{ Field, Message string }

func (e *InputError) Error() string { return e.Field + ": " + e.Message }

// ErrState wraps core.ErrConflict: the request does not fit the current state (409).
type ErrState struct{ Message string }

func (e *ErrState) Error() string { return e.Message }
func (e *ErrState) Unwrap() error { return core.ErrConflict }

// Load reads the setting and applies it to the provider.
func (s *Service) Load(ctx context.Context) error {
	st, err := s.read(ctx)
	if err != nil {
		return err
	}
	s.apply(st)
	return nil
}

func (s *Service) read(ctx context.Context) (Setting, error) {
	b, err := s.c.Store.SystemSetting(ctx, SettingKey)
	if errors.Is(err, core.ErrNotFound) {
		return Setting{}, nil
	}
	if err != nil {
		return Setting{}, fmt.Errorf("panel domain setting: %w", err)
	}
	var st Setting
	if err := json.Unmarshal(b, &st); err != nil {
		return Setting{}, fmt.Errorf("panel domain setting: %w", err)
	}
	// Never trust a stored name blindly (it ends up in Traefik rules and install commands).
	if NormalizeDomain(st.Domain) != st.Domain || validDomain(st.Domain) != "" {
		st.Domain = ""
	}
	if NormalizeDomain(st.Active) != st.Active || validDomain(st.Active) != "" {
		st.Active = ""
	}
	return st, nil
}

func (s *Service) write(ctx context.Context, st *Setting) error {
	st.UpdatedAt = s.c.Now().UTC()
	if st.Domain == "" && st.Active == "" {
		if err := s.c.Store.DeleteSystemSetting(ctx, SettingKey); err != nil {
			return err
		}
	} else {
		b, err := json.Marshal(st)
		if err != nil {
			return err
		}
		if err := s.c.Store.PutSystemSetting(ctx, SettingKey, b); err != nil {
			return err
		}
	}
	s.apply(*st)
	return nil
}

func (s *Service) apply(st Setting) {
	s.c.Provider.Set(panelurl.State{
		Bootstrap: s.c.Bootstrap, Local: s.c.Local,
		Active: st.Active, Pending: st.Domain, HTTPSOnly: st.HTTPSOnly,
	})
}

// NormalizeDomain lowercases, trims and drops a trailing dot.
func NormalizeDomain(d string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
}

// validDomain returns why d cannot be the panel domain, "" when it can.
func validDomain(d string) string {
	switch {
	case d == "":
		return "domain is required"
	case strings.Contains(d, "*"):
		return "wildcards are not allowed; enter one hostname such as berth.example.com"
	case strings.ContainsAny(d, ":/ @"):
		return "enter a hostname only, without scheme, port or path"
	}
	if _, err := netip.ParseAddr(strings.Trim(d, "[]")); err == nil {
		return "an IP address cannot get a certificate; enter a hostname that resolves to it"
	}
	if d == "localhost" || strings.HasSuffix(d, ".localhost") {
		return "localhost cannot get a public certificate"
	}
	if len(d) > 253 {
		return "domain is too long"
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return "domain must be a fully qualified name such as berth.example.com"
	}
	for _, l := range labels {
		if !validLabel(l) {
			return "domain must be a fully qualified name such as berth.example.com"
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return "domain must be a fully qualified name such as berth.example.com"
	}
	return ""
}

func validLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for _, c := range l {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// ---- views ----

// CertView is the certificate state of one panel hostname.
type CertView struct {
	// Status: none (no domain), pending (ordering or waiting), issued, failed (error set,
	// retried at retry_at), disabled (the panel runs with --no-acme).
	Status   string    `json:"status"`
	Error    string    `json:"error,omitempty"`
	NotAfter time.Time `json:"not_after"`
	RetryAt  time.Time `json:"retry_at"`
}

// GitHubURLs are the GitHub App URLs for the domain, to be updated on GitHub after a switch.
type GitHubURLs struct {
	SetupURL   string `json:"setup_url"`
	WebhookURL string `json:"webhook_url"`
	// CallbackURL is the OAuth callback URL (user authorization on connect).
	CallbackURL string `json:"callback_url"`
}

// View is GET /platform/panel-domain.
type View struct {
	Domain    string `json:"domain"`
	Active    string `json:"active"`
	HTTPSOnly bool   `json:"https_only"`
	// PanelURL is the effective URL now; BootstrapURL the one without the setting.
	PanelURL     string `json:"panel_url"`
	BootstrapURL string `json:"bootstrap_url"`
	// Cert is the certificate of Domain; ActiveCert that of Active while they differ.
	Cert       CertView  `json:"cert"`
	ActiveCert *CertView `json:"active_cert,omitempty"`
	// GitHub is set when a GitHub App is configured and a domain is set.
	GitHub      *GitHubURLs `json:"github,omitempty"`
	GRPCAddress string      `json:"grpc_address"`
	UpdatedAt   time.Time   `json:"updated_at"`
	SwitchedAt  time.Time   `json:"switched_at"`
}

// Get returns the current view.
func (s *Service) Get(ctx context.Context) (*View, error) {
	st, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	return s.view(ctx, st)
}

func (s *Service) view(ctx context.Context, st Setting) (*View, error) {
	all, err := s.c.Store.Certificates(ctx)
	if err != nil {
		return nil, fmt.Errorf("certificates: %w", err)
	}
	bootstrap := s.c.Bootstrap
	if bootstrap == "" {
		bootstrap = s.c.Local
	}
	v := &View{Domain: st.Domain, Active: st.Active, HTTPSOnly: st.HTTPSOnly && st.Active != "",
		PanelURL: s.c.Provider.URL(), BootstrapURL: bootstrap, GRPCAddress: s.c.GRPCAddress,
		UpdatedAt: st.UpdatedAt, SwitchedAt: st.SwitchedAt}
	v.Cert = CertView{Status: "none"}
	if st.Domain != "" {
		v.Cert = s.certView(st.Domain, all)
	}
	if st.Active != "" && st.Active != st.Domain {
		cv := s.certView(st.Active, all)
		v.ActiveCert = &cv
	}
	if gh := s.c.GitHubConfigured; gh != nil && gh() {
		if d := firstNonEmpty(st.Domain, st.Active); d != "" {
			v.GitHub = &GitHubURLs{SetupURL: "https://" + d + "/api/v1/github/setup", WebhookURL: "https://" + d + "/api/v1/github/webhook",
				CallbackURL: "https://" + d + "/api/v1/github/oauth/callback"}
		}
	}
	return v, nil
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// certView combines the stored certificate with the manager's latest report.
func (s *Service) certView(host string, all []core.Certificate) CertView {
	now := s.c.Now()
	id := certs.CertID(host)
	var rep certs.HostStatus
	if v, ok := s.certs.Load(host); ok {
		rep = v.(certs.HostStatus)
	}
	for _, c := range all {
		if c.ID == id && len(c.CertPEM) > 0 && now.Before(c.NotAfter) {
			// A failed renewal keeps the current certificate; its error is shown with it.
			return CertView{Status: "issued", NotAfter: c.NotAfter.UTC(), Error: rep.Error, RetryAt: utc(rep.RetryAt)}
		}
	}
	if !s.c.ACME {
		return CertView{Status: "disabled"}
	}
	if rep.Status == "failed" {
		return CertView{Status: "failed", Error: rep.Error, RetryAt: utc(rep.RetryAt)}
	}
	return CertView{Status: "pending"}
}

func utc(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}

// ReportCert is the certificate manager's per-host status hook (certs.Config.OnHostStatus).
func (s *Service) ReportCert(host string, st certs.HostStatus) {
	s.certs.Store(NormalizeDomain(host), st)
}

// certIssued reports whether host has a valid certificate now.
func (s *Service) certIssued(ctx context.Context, host string) (bool, error) {
	all, err := s.c.Store.Certificates(ctx)
	if err != nil {
		return false, err
	}
	return s.certView(host, all).Status == "issued", nil
}

// ---- writes ----

// PutRequest is PUT /platform/panel-domain.
type PutRequest struct {
	Domain       string `json:"domain"`
	HTTPSOnly    *bool  `json:"https_only"`
	SkipDNSCheck bool   `json:"skip_dns_check"`
}

// Put sets the domain (and/or the https-only option). A new domain is routed and its
// certificate ordered at once; the panel URL changes only with Switch.
func (s *Service) Put(ctx context.Context, req PutRequest) (*View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	d := NormalizeDomain(req.Domain)
	if d != st.Domain {
		if why := validDomain(d); why != "" {
			return nil, &InputError{"domain", why}
		}
		if err := s.checkFree(ctx, d); err != nil {
			return nil, err
		}
		if !req.SkipDNSCheck {
			res, err := s.CheckDNS(ctx, d)
			if err != nil {
				return nil, err
			}
			if res.Status != DNSOK {
				return nil, &InputError{"domain", res.Message}
			}
		}
		s.c.Log.Info("panel domain set", "domain", d, "active", st.Active)
		st.Domain = d
	}
	if req.HTTPSOnly != nil {
		if *req.HTTPSOnly && st.Active == "" {
			return nil, &InputError{"https_only", "switch the panel to the domain before redirecting other addresses to it"}
		}
		st.HTTPSOnly = *req.HTTPSOnly
	}
	if err := s.write(ctx, &st); err != nil {
		return nil, err
	}
	return s.view(ctx, st)
}

// checkFree refuses names a tenant or the mesh already uses.
func (s *Service) checkFree(ctx context.Context, d string) error {
	for _, h := range s.c.ReservedHosts {
		if NormalizeDomain(h) == d {
			return &InputError{"domain", "this hostname is used by the mesh (Headscale or DERP)"}
		}
	}
	ds, err := s.c.Store.AllDomains(ctx)
	if err != nil {
		return fmt.Errorf("domains: %w", err)
	}
	for _, x := range ds {
		if NormalizeDomain(x.Hostname) == d {
			return &ErrState{"this hostname is already a service's domain; remove it there first"}
		}
	}
	if sp, ok := s.c.Store.(interface {
		StatusPageCustomDomainExists(context.Context, string) (bool, error)
	}); ok {
		exists, err := sp.StatusPageCustomDomainExists(ctx, d)
		if err != nil {
			return fmt.Errorf("status page domains: %w", err)
		}
		if exists {
			return &ErrState{"this hostname is already a status page's custom domain; remove it there first"}
		}
	}
	return nil
}

// Switch makes https://<domain> the panel URL. The certificate must be issued.
func (s *Service) Switch(ctx context.Context) (*View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	if st.Domain == "" {
		return nil, &ErrState{"no panel domain is set"}
	}
	if st.Domain == st.Active {
		return nil, &ErrState{"the panel already uses this domain"}
	}
	ok, err := s.certIssued(ctx, st.Domain)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &ErrState{"the domain has no certificate yet; wait until it is issued"}
	}
	old := st.Active
	st.Active = st.Domain
	st.SwitchedAt = s.c.Now().UTC()
	if err := s.write(ctx, &st); err != nil {
		return nil, err
	}
	s.c.Log.Info("panel switched to its domain", "domain", st.Active, "previous", old)
	return s.view(ctx, st)
}

// Delete removes the setting: the panel goes back to --panel-url (or its listener URL), the
// domain's router goes and its certificate is no longer renewed.
func (s *Service) Delete(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.write(ctx, &Setting{}); err != nil {
		return err
	}
	s.c.Log.Info("panel domain removed")
	return nil
}

// ---- DNS ----

// DNS check statuses.
const (
	DNSOK       = "ok"        // at least one address is an online ingress node's
	DNSMismatch = "mismatch"  // resolves, but to none of them
	DNSNotFound = "not_found" // no A/AAAA records
	DNSError    = "error"     // lookup failed (timeout, SERVFAIL)
	DNSNoNodes  = "no_ingress"
)

// Expected is one address the domain may resolve to.
type Expected struct {
	IP   string `json:"ip"`
	Node string `json:"node"` // node name; "" for --public-ip
}

// DNSResult is POST /platform/panel-domain/dns-check.
type DNSResult struct {
	Domain   string     `json:"domain"`
	Status   string     `json:"status"`
	Resolved []string   `json:"resolved"`
	Expected []Expected `json:"expected"`
	Message  string     `json:"message"`
}

// CheckDNS resolves d and compares the answers with the public addresses of the online
// ingress nodes (their admin override or detected public IP) and --public-ip.
func (s *Service) CheckDNS(ctx context.Context, d string) (*DNSResult, error) {
	d = NormalizeDomain(d)
	if why := validDomain(d); why != "" {
		return nil, &InputError{"domain", why}
	}
	exp, err := s.expected(ctx)
	if err != nil {
		return nil, err
	}
	res := &DNSResult{Domain: d, Resolved: []string{}, Expected: exp}
	lctx, cancel := context.WithTimeout(ctx, s.c.DNSTimeout)
	defer cancel()
	addrs, lerr := s.c.Resolver.LookupNetIP(lctx, "ip", d)
	res.Resolved = dnscheck.Strings(addrs)
	var dnsErr *net.DNSError
	switch {
	case lerr != nil && errors.As(lerr, &dnsErr) && dnsErr.IsNotFound, lerr == nil && len(res.Resolved) == 0:
		res.Status, res.Message = DNSNotFound, d+" has no A or AAAA record yet"
		return res, nil
	case lerr != nil:
		res.Status, res.Message = DNSError, "DNS lookup of "+d+" failed; try again"
		return res, nil
	}
	if len(exp) == 0 {
		res.Status, res.Message = DNSNoNodes, "no online ingress node has a known public address to compare with"
		return res, nil
	}
	ips := make([]string, 0, len(exp))
	want := make([]netip.Addr, 0, len(exp))
	for _, e := range exp {
		ips = append(ips, e.IP)
		if ip, err := netip.ParseAddr(e.IP); err == nil {
			want = append(want, ip)
		}
	}
	if len(dnscheck.Compare(addrs, want, nil).Known) > 0 {
		res.Status, res.Message = DNSOK, d+" resolves to an ingress node"
		return res, nil
	}
	res.Status = DNSMismatch
	res.Message = d + " resolves to " + strings.Join(res.Resolved, ", ") + ", not to an ingress node (" + strings.Join(ips, ", ") + ")"
	return res, nil
}

func (s *Service) expected(ctx context.Context) ([]Expected, error) {
	nodes, err := s.c.Store.ListNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("nodes: %w", err)
	}
	out := []Expected{}
	seen := map[string]bool{}
	add := func(ip netip.Addr, node string) {
		if !ip.IsValid() || ip.IsUnspecified() {
			return
		}
		k := ip.Unmap().String()
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, Expected{IP: k, Node: node})
	}
	for _, n := range nodes {
		if !n.Ingress || n.Status != core.NodeOnline {
			continue
		}
		// An override that is a DNS name: what it resolves to counts.
		for _, ip := range dnscheck.Resolve(dnscheck.NodeHosts(n), func(host string) []netip.Addr {
			lctx, cancel := context.WithTimeout(ctx, s.c.DNSTimeout)
			defer cancel()
			ips, _ := s.c.Resolver.LookupNetIP(lctx, "ip", host)
			return ips
		}) {
			add(ip, n.Name)
		}
	}
	if ip, err := netip.ParseAddr(s.c.PublicIP); err == nil {
		add(ip, "")
	}
	return out, nil
}
