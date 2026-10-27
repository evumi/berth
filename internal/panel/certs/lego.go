package certs

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-acme/lego/v4/certcrypto"
	"github.com/go-acme/lego/v4/certificate"
	"github.com/go-acme/lego/v4/challenge"
	"github.com/go-acme/lego/v4/challenge/dns01"
	"github.com/go-acme/lego/v4/lego"
	"github.com/go-acme/lego/v4/registration"
)

// Directory URLs.
const (
	LetsEncrypt        = lego.LEDirectoryProduction
	LetsEncryptStaging = lego.LEDirectoryStaging
	PebbleLocal        = "https://127.0.0.1:14000/dir"
)

// Issuer obtains certificates. LegoIssuer is the real one; tests use fakes.
type Issuer interface {
	// Obtain returns a PEM certificate chain and PEM private key for names. dns01 selects the
	// DNS-01 challenge (required for wildcards), else HTTP-01.
	Obtain(ctx context.Context, names []string, dns01 bool) (certPEM, keyPEM []byte, err error)
	// RenewAt returns the CA's suggested renewal time (ACME ARI); ok is false when the CA does
	// not support ARI or the query failed.
	RenewAt(ctx context.Context, cert *x509.Certificate) (at time.Time, ok bool)
	// DNS01 reports whether DNS-01 is configured.
	DNS01() bool
}

// LegoIssuer talks ACME through lego. The account is created on first use and stored in
// <DataDir>/acme/account-<hash of directory>.json (0600), its key sealed by the master key.
type LegoIssuer struct {
	cfg  Config
	keys Keys
	http *HTTPChallenges

	mu     sync.Mutex
	user   *acmeUser
	hcli   *lego.Client
	dnscli *lego.Client
}

// NewLegoIssuer validates the configuration; it does not contact the CA.
func NewLegoIssuer(cfg Config, keys Keys, ch *HTTPChallenges) (*LegoIssuer, error) {
	cfg.defaults()
	if cfg.DataDir == "" {
		return nil, errors.New("certs: DataDir is required")
	}
	u, err := url.Parse(cfg.DirectoryURL)
	if err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("certs: directory URL %q must be https", cfg.DirectoryURL)
	}
	if cfg.InsecureSkipVerify && !isLoopback(u.Hostname()) {
		return nil, errors.New("certs: InsecureSkipVerify is only allowed for a local test CA (loopback directory URL)")
	}
	return &LegoIssuer{cfg: cfg, keys: keys, http: ch}, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (l *LegoIssuer) DNS01() bool { return l.cfg.CloudflareToken != "" }

type acmeUser struct {
	Email        string                 `json:"email"`
	Registration *registration.Resource `json:"registration,omitempty"`
	KeyCipher    []byte                 `json:"key_cipher"`
	KeyNonce     []byte                 `json:"key_nonce"`
	key          crypto.PrivateKey
}

func (u *acmeUser) GetEmail() string                        { return u.Email }
func (u *acmeUser) GetRegistration() *registration.Resource { return u.Registration }
func (u *acmeUser) GetPrivateKey() crypto.PrivateKey        { return u.key }

func (l *LegoIssuer) accountPath() string {
	h := sha256.Sum256([]byte(l.cfg.DirectoryURL))
	return filepath.Join(l.cfg.DataDir, "acme", "account-"+hex.EncodeToString(h[:6])+".json")
}

// accountKeyID is the AAD for the sealed account key: a sealed key copied to another
// directory's account file does not open.
func (l *LegoIssuer) accountKeyID() string { return "acme-account|" + l.cfg.DirectoryURL }

func (l *LegoIssuer) loadUser() (*acmeUser, error) {
	b, err := os.ReadFile(l.accountPath())
	if errors.Is(err, os.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			return nil, err
		}
		c, n, err := l.keys.SealCertKey(l.accountKeyID(), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
		if err != nil {
			return nil, fmt.Errorf("seal ACME account key: %w", err)
		}
		return &acmeUser{Email: l.cfg.Email, KeyCipher: c, KeyNonce: n, key: key}, nil
	}
	if err != nil {
		return nil, err
	}
	var u acmeUser
	if err := json.Unmarshal(b, &u); err != nil {
		return nil, fmt.Errorf("parse %s: %w", l.accountPath(), err)
	}
	p, err := l.keys.OpenCertKey(l.accountKeyID(), u.KeyCipher, u.KeyNonce)
	if err != nil {
		return nil, fmt.Errorf("open ACME account key: %w", err)
	}
	blk, _ := pem.Decode(p)
	if blk == nil {
		return nil, errors.New("ACME account key is not PEM")
	}
	key, err := x509.ParseECPrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse ACME account key: %w", err)
	}
	u.key = key
	if l.cfg.Email != "" {
		u.Email = l.cfg.Email
	}
	return &u, nil
}

func (l *LegoIssuer) saveUser(u *acmeUser) error {
	if err := os.MkdirAll(filepath.Dir(l.accountPath()), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(u, "", "  ")
	if err != nil {
		return err
	}
	tmp := l.accountPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.accountPath())
}

func (l *LegoIssuer) httpClient() (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if len(l.cfg.CACertsPEM) > 0 && !pool.AppendCertsFromPEM(l.cfg.CACertsPEM) {
		return nil, errors.New("certs: CACertsPEM contains no certificate")
	}
	return &http.Client{
		Timeout: 2 * time.Minute,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			TLSHandshakeTimeout: 15 * time.Second,
			TLSClientConfig: &tls.Config{
				RootCAs:            pool,
				MinVersion:         tls.VersionTLS12,
				InsecureSkipVerify: l.cfg.InsecureSkipVerify, // loopback only, checked in NewLegoIssuer
			},
		},
	}, nil
}

// clients creates the account and both lego clients on first use.
func (l *LegoIssuer) clients(ctx context.Context, creds DNSCredentials) (*lego.Client, *lego.Client, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	u, err := l.loadUser()
	if err != nil {
		return nil, nil, err
	}
	hc, err := l.httpClient()
	if err != nil {
		return nil, nil, err
	}
	hc.Transport = contextTransport{ctx: ctx, base: hc.Transport}
	newClient := func() (*lego.Client, error) {
		c := lego.NewConfig(u)
		c.CADirURL = l.cfg.DirectoryURL
		c.HTTPClient = hc
		c.UserAgent = "berth"
		c.Certificate.KeyType = certcrypto.EC256
		c.Certificate.Timeout = 5 * time.Minute
		return lego.NewClient(c)
	}
	hcli, err := newClient()
	if err != nil {
		return nil, nil, fmt.Errorf("ACME directory %s: %w", l.cfg.DirectoryURL, err)
	}
	if err := hcli.Challenge.SetHTTP01Provider(l.http); err != nil {
		return nil, nil, err
	}
	if u.Registration == nil {
		reg, err := hcli.Registration.Register(registration.RegisterOptions{TermsOfServiceAgreed: true})
		if err != nil {
			return nil, nil, fmt.Errorf("register ACME account: %w", err)
		}
		u.Registration = reg
		if err := l.saveUser(u); err != nil {
			return nil, nil, fmt.Errorf("save ACME account: %w", err)
		}
	}
	var dnscli *lego.Client
	if creds.Kind != "" {
		dnscli, err = newClient()
		if err != nil {
			return nil, nil, err
		}
		p, dnsTransport, err := newDNSProvider(ctx, creds)
		if err != nil {
			return nil, nil, errors.New("invalid DNS provider configuration")
		}
		if err := dnscli.Challenge.SetDNS01Provider(&boundedDNS{ctx: ctx, p: p, transport: dnsTransport}, dns01.WrapPreCheck(cancellablePreCheck(ctx))); err != nil {
			return nil, nil, err
		}
	}
	l.user, l.hcli, l.dnscli = u, hcli, dnscli
	return hcli, dnscli, nil
}

// forget drops the clients so the next call re-creates them (e.g. the CA lost the account).
func (l *LegoIssuer) forget(dropRegistration bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if dropRegistration && l.user != nil {
		l.user.Registration = nil
		_ = l.saveUser(l.user)
	}
	l.hcli, l.dnscli = nil, nil
}

// Each order owns its HTTP transport context, including account registration. Cancelling
// cannot leave an ACME order submitting more requests behind a completed panel attempt.
type contextTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t contextTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	resp, err := t.base.RoundTrip(r.Clone(ctx))
	if err != nil {
		stop()
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, done: func() { stop(); cancel() }}
	return resp, nil
}

type cancelBody struct {
	io.ReadCloser
	done func()
}

func (b *cancelBody) Close() error { err := b.ReadCloser.Close(); b.done(); return err }

type dnsTransport struct {
	mu  sync.Mutex
	ctx context.Context
}

func (t *dnsTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	ctx := t.ctx
	t.mu.Unlock()
	return (contextTransport{ctx: ctx, base: http.DefaultTransport}).RoundTrip(r)
}

type boundedDNS struct {
	transport *dnsTransport
	ctx       context.Context
	p         challenge.ProviderTimeout
}

func (p *boundedDNS) Present(domain, token, key string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	return p.p.Present(domain, token, key)
}
func (p *boundedDNS) CleanUp(domain, token, key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if p.transport != nil {
		p.transport.mu.Lock()
		p.transport.ctx = ctx
		p.transport.mu.Unlock()
	}
	return p.p.CleanUp(domain, token, key)
}
func (p *boundedDNS) Timeout() (time.Duration, time.Duration) { return p.p.Timeout() }
func (l *LegoIssuer) Obtain(ctx context.Context, names []string, dns bool) ([]byte, []byte, error) {
	creds := DNSCredentials{}
	if dns {
		creds = DNSCredentials{Kind: "cloudflare", Token: l.cfg.CloudflareToken}
		if !creds.valid() {
			return nil, nil, errors.New("DNS-01 is not configured")
		}
	}
	return l.obtainWithProvider(ctx, names, creds)
}
func (l *LegoIssuer) ObtainDNS(ctx context.Context, names []string, creds DNSCredentials) ([]byte, []byte, error) {
	if !creds.valid() {
		return nil, nil, errors.New("DNS-01 is not configured")
	}
	return l.obtainWithProvider(ctx, names, creds)
}
func (l *LegoIssuer) obtainWithProvider(ctx context.Context, names []string, creds DNSCredentials) ([]byte, []byte, error) {
	h, d, err := l.clients(ctx, creds)
	if err != nil {
		return nil, nil, err
	}
	cli := h
	if creds.Kind != "" {
		cli = d
	}
	// Stay with the operation until lego finishes its bounded DNS cleanup; no abandoned order
	// may race the next attempt. Its network I/O is cancelled through contextTransport.
	res, err := cli.Certificate.Obtain(certificate.ObtainRequest{Domains: names, Bundle: true})
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil {
		if strings.Contains(err.Error(), "accountDoesNotExist") {
			l.forget(true)
		}
		return nil, nil, err
	}
	return res.Certificate, res.PrivateKey, nil
}
func (l *LegoIssuer) RenewAt(ctx context.Context, cert *x509.Certificate) (time.Time, bool) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	h, _, err := l.clients(ctx, DNSCredentials{})
	if err != nil {
		return time.Time{}, false
	}
	ri, err := h.Certificate.GetRenewalInfo(certificate.RenewalInfoRequest{Cert: cert})
	if err != nil || ri == nil {
		return time.Time{}, false
	}
	at := ri.ShouldRenewAt(time.Now(), 10*365*24*time.Hour)
	if at == nil {
		return time.Time{}, false
	}
	return *at, true
}

// DNS lookups themselves have lego's socket deadlines; cancellation releases the order
// immediately and never lets an unfinished read-only propagation check submit a challenge.
func cancellablePreCheck(ctx context.Context) dns01.WrapPreCheckFunc {
	return func(domain, fqdn, value string, check dns01.PreCheckFunc) (bool, error) {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		type result struct {
			ok  bool
			err error
		}
		done := make(chan result, 1)
		go func() { ok, err := check(fqdn, value); done <- result{ok, err} }()
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case r := <-done:
			return r.ok, r.err
		}
	}
}
