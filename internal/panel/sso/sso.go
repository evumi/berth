// Package sso is the platform's OpenID Connect sign-in: exactly two providers, Google (an OIDC
// preset) and one generic OIDC provider. It owns the "platform_sso" system setting; client
// secrets are sealed with the master key (internal/panel/secrets) and never returned.
//
// Signing in with SSO only resolves an identity that a signed-in user bound before; the
// identity key is (provider, issuer, subject). Emails are never used to find or create users.
package sso

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	settingKey = "platform_sso"
	// Google and OIDC are the only provider ids.
	Google = "google"
	OIDC   = "oidc"
	// GoogleIssuer is Google's OpenID Connect issuer.
	GoogleIssuer = "https://accounts.google.com"
	maxScopes    = 10
	// discoveryTTL bounds how long a provider's discovery document and keys set are reused.
	discoveryTTL = time.Hour
)

// Providers lists the provider ids in display order.
var Providers = []string{Google, OIDC}

// ValidProvider reports whether id is a supported provider.
func ValidProvider(id string) bool { return id == Google || id == OIDC }

// Box seals secrets (secrets.Box).
type Box interface {
	SealCertKey(id string, plaintext []byte) ([]byte, []byte, error)
	OpenCertKey(id string, ciphertext, nonce []byte) ([]byte, error)
}

// ErrInvalid wraps configuration validation failures; Field names the input.
type ErrInvalid struct {
	Field, Message string
}

func (e *ErrInvalid) Error() string { return e.Field + ": " + e.Message }
func (e *ErrInvalid) Unwrap() error { return core.ErrInvalid }

// ErrNotConfigured is a provider that is not configured and enabled.
var ErrNotConfigured = errors.New("sign-in provider is not configured")

// ErrRejected is any failure of the provider's answer (exchange, ID token, nonce). Details are
// logged by the caller, never shown: provider bodies may echo codes or secrets.
var ErrRejected = errors.New("the identity provider's answer was rejected")

type providerConfig struct {
	Enabled     bool      `json:"enabled"`
	Issuer      string    `json:"issuer"`
	ClientID    string    `json:"client_id"`
	DisplayName string    `json:"display_name"`
	Scopes      []string  `json:"scopes,omitempty"`
	SecretLast4 string    `json:"secret_last4,omitempty"`
	Cipher      []byte    `json:"cipher,omitempty"`
	Nonce       []byte    `json:"nonce,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type document map[string]providerConfig

// View is what the admin API shows: metadata and the secret's last 4 characters only.
type View struct {
	ID          string    `json:"id"`
	Enabled     bool      `json:"enabled"`
	Issuer      string    `json:"issuer"`
	ClientID    string    `json:"client_id"`
	DisplayName string    `json:"display_name"`
	Scopes      []string  `json:"scopes"`
	SecretSet   bool      `json:"secret_set"`
	SecretLast4 string    `json:"secret_last4"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Input updates one provider. ClientSecret nil keeps the saved secret; "" clears it.
type Input struct {
	Enabled      bool     `json:"enabled"`
	Issuer       string   `json:"issuer"`
	ClientID     string   `json:"client_id"`
	ClientSecret *string  `json:"client_secret,omitempty"`
	DisplayName  string   `json:"display_name"`
	Scopes       []string `json:"scopes"`
}

// Public is an enabled provider as the sign-in page shows it.
type Public struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Claims are the verified facts of an ID token that Berth uses.
type Claims struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
}

// Start is a new authorization request. State, Nonce and Verifier stay server side.
type Start struct {
	URL      string
	State    string
	Nonce    string
	Verifier string
}

type cached struct {
	p  *oidc.Provider
	at time.Time
}

// Service is safe for concurrent use.
type Service struct {
	Store store.Store
	Box   Box
	// Client reaches the providers (discovery, keys, token endpoint).
	Client *http.Client
	Now    func() time.Time

	mu        sync.Mutex
	discovery map[string]cached
}

// New returns a Service with an SSRF-guarded, bounded HTTP client.
func New(st store.Store, box Box) *Service {
	return &Service{Store: st, Box: box, Client: defaultHTTPClient()}
}

func defaultHTTPClient() *http.Client {
	d := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   outbound.PublicGuard{LocalPorts: []int{80, 443}}.Control,
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         d.DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        8,
			IdleConnTimeout:     30 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 || req.URL.Scheme != "https" || req.URL.User != nil {
				return errors.New("sso redirect refused")
			}
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}
}

func validateDiscoveredEndpoints(issuer string, p *oidc.Provider) error {
	iu, err := url.Parse(issuer)
	if err != nil {
		return fmt.Errorf("invalid issuer: %w", err)
	}
	allowLoopbackHTTP := iu.Scheme == "http" && isLoopbackHost(iu.Hostname())
	var meta struct {
		JWKSURI string `json:"jwks_uri"`
	}
	_ = p.Claims(&meta)
	ep := p.Endpoint()
	for name, raw := range map[string]string{
		"authorization_endpoint": ep.AuthURL,
		"token_endpoint":         ep.TokenURL,
		"jwks_uri":               meta.JWKSURI,
	} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.User != nil {
			return fmt.Errorf("sso discovery %s is invalid", name)
		}
		if u.Scheme != "https" && !(allowLoopbackHTTP && u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
			return fmt.Errorf("sso discovery %s must use https", name)
		}
	}
	return nil
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func secretID(provider string) string { return "system:sso-client-secret:" + provider }

func (s *Service) read(ctx context.Context, st store.SystemStore) (document, error) {
	doc := document{}
	b, err := st.SystemSetting(ctx, settingKey)
	if errors.Is(err, core.ErrNotFound) {
		return doc, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("sso settings: %w", err)
	}
	return doc, nil
}

func view(id string, c providerConfig) View {
	v := View{ID: id, Enabled: c.Enabled, Issuer: c.Issuer, ClientID: c.ClientID, DisplayName: c.DisplayName,
		Scopes: c.Scopes, SecretSet: len(c.Cipher) > 0, UpdatedAt: c.UpdatedAt}
	if v.SecretSet {
		v.SecretLast4 = c.SecretLast4
	}
	if id == Google {
		v.Issuer, v.DisplayName = GoogleIssuer, "Google"
	}
	if v.Scopes == nil {
		v.Scopes = []string{}
	}
	return v
}

// List returns both providers, configured or not.
func (s *Service) List(ctx context.Context) ([]View, error) {
	doc, err := s.read(ctx, s.Store.System())
	if err != nil {
		return nil, err
	}
	out := make([]View, 0, len(Providers))
	for _, id := range Providers {
		out = append(out, view(id, doc[id]))
	}
	return out, nil
}

// Enabled lists the providers a user can sign in with.
func (s *Service) Enabled(ctx context.Context) ([]Public, error) {
	doc, err := s.read(ctx, s.Store.System())
	if err != nil {
		return nil, err
	}
	out := []Public{}
	for _, id := range Providers {
		if c := doc[id]; usable(c) {
			out = append(out, Public{ID: id, Name: view(id, c).DisplayName})
		}
	}
	return out, nil
}

// IsEnabled reports whether a provider can be used to sign in right now.
func (s *Service) IsEnabled(ctx context.Context, id string) bool {
	doc, err := s.read(ctx, s.Store.System())
	return err == nil && usable(doc[id])
}

func usable(c providerConfig) bool {
	return c.Enabled && c.ClientID != "" && len(c.Cipher) > 0 && c.Issuer != ""
}

func invalid(field, msg string) error { return &ErrInvalid{Field: field, Message: msg} }

func printable(v string) bool {
	return utf8.ValidString(v) && !strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// ValidateIssuer accepts an https URL (http only for localhost, for development) without
// query, fragment or credentials. It is kept exactly as entered: discovery compares the
// document's issuer byte for byte, so "https://tenant.example.com/" and the same URL without
// the slash are different issuers.
func ValidateIssuer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if raw == "" || len(raw) > 512 || err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.ForceQuery || !(u.Scheme == "https" || u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return "", invalid("issuer", "issuer must be an https URL without query or fragment")
	}
	return raw, nil
}

func isLoopbackHost(h string) bool {
	return strings.EqualFold(h, "localhost") || h == "127.0.0.1" || h == "::1"
}

// DefaultScopes apply when none are given.
var DefaultScopes = []string{"openid", "email", "profile"}

func normalizeScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		in = DefaultScopes
	}
	out := []string{"openid"}
	seen := map[string]bool{"openid": true}
	for _, sc := range in {
		sc = strings.TrimSpace(sc)
		if sc == "" || seen[sc] {
			continue
		}
		if len(sc) > 64 || strings.ContainsFunc(sc, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.:/", r))
		}) {
			return nil, invalid("scopes", "scopes are letters, digits and _ - . : / only")
		}
		seen[sc] = true
		out = append(out, sc)
	}
	if len(out) > maxScopes {
		return nil, invalid("scopes", fmt.Sprintf("at most %d scopes", maxScopes))
	}
	return out, nil
}

// Save validates and stores one provider. Enabling it loads the issuer's discovery document
// first, so a typo fails here and not on the sign-in page.
func (s *Service) Save(ctx context.Context, id string, in Input) (View, error) {
	if !ValidProvider(id) {
		return View{}, fmt.Errorf("provider: %w", core.ErrNotFound)
	}
	var c providerConfig
	c.Enabled = in.Enabled
	c.ClientID = strings.TrimSpace(in.ClientID)
	if len(c.ClientID) > 512 || !printable(c.ClientID) {
		return View{}, invalid("client_id", "client ID is too long or has control characters")
	}
	if id == Google {
		c.Issuer, c.DisplayName = GoogleIssuer, "Google"
	} else {
		c.DisplayName = strings.TrimSpace(in.DisplayName)
		if c.DisplayName == "" || utf8.RuneCountInString(c.DisplayName) > 40 || !printable(c.DisplayName) {
			return View{}, invalid("display_name", "display name is required, up to 40 characters")
		}
		if strings.TrimSpace(in.Issuer) != "" || in.Enabled {
			iss, err := ValidateIssuer(in.Issuer)
			if err != nil {
				return View{}, err
			}
			c.Issuer = iss
		}
	}
	scopes, err := normalizeScopes(in.Scopes)
	if err != nil {
		return View{}, err
	}
	c.Scopes = scopes
	var secret []byte
	if in.ClientSecret != nil {
		v := strings.TrimSpace(*in.ClientSecret)
		if len(v) > 1024 || !printable(v) || strings.ContainsAny(v, " \t") {
			return View{}, invalid("client_secret", "client secret is too long or has spaces or control characters")
		}
		secret = []byte(v)
	}
	if in.Enabled {
		if c.ClientID == "" {
			return View{}, invalid("client_id", "client ID is required to enable sign-in")
		}
		if err := s.checkDiscovery(ctx, c.Issuer); err != nil {
			return View{}, invalid("issuer", "could not load the OpenID configuration of this issuer")
		}
	}
	var out View
	err = s.Store.Tx(ctx, func(st store.Store) error {
		doc, err := s.read(ctx, st.System())
		if err != nil {
			return err
		}
		old := doc[id]
		c.Cipher, c.Nonce, c.SecretLast4 = old.Cipher, old.Nonce, old.SecretLast4
		if in.ClientSecret != nil {
			c.Cipher, c.Nonce, c.SecretLast4 = nil, nil, ""
			if len(secret) > 0 {
				if s.Box == nil {
					return errors.New("secret encryption unavailable")
				}
				if c.Cipher, c.Nonce, err = s.Box.SealCertKey(secretID(id), secret); err != nil {
					return err
				}
				c.SecretLast4 = last4(string(secret))
			}
		}
		if c.Enabled && len(c.Cipher) == 0 {
			return invalid("client_secret", "client secret is required to enable sign-in")
		}
		c.UpdatedAt = s.now().UTC()
		doc[id] = c
		b, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		out = view(id, c)
		return st.System().PutSystemSetting(ctx, settingKey, b)
	})
	return out, err
}

func last4(v string) string {
	r := []rune(v)
	if len(r) <= 4 {
		return ""
	}
	return string(r[len(r)-4:])
}

func (s *Service) clientCtx(ctx context.Context) context.Context {
	if s.Client != nil {
		ctx = oidc.ClientContext(ctx, s.Client)
	}
	return ctx
}

func (s *Service) checkDiscovery(ctx context.Context, issuer string) error {
	_, err := s.provider(ctx, issuer, true)
	return err
}

func (s *Service) provider(ctx context.Context, issuer string, fresh bool) (*oidc.Provider, error) {
	s.mu.Lock()
	c, ok := s.discovery[issuer]
	s.mu.Unlock()
	if ok && !fresh && s.now().Sub(c.at) < discoveryTTL {
		return c.p, nil
	}
	// The provider keeps this context for fetching keys later, so it is detached from the
	// request; the client's timeout bounds each fetch.
	p, err := oidc.NewProvider(s.clientCtx(context.WithoutCancel(ctx)), issuer)
	if err != nil {
		return nil, err
	}
	if err := validateDiscoveredEndpoints(issuer, p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.discovery == nil {
		s.discovery = map[string]cached{}
	}
	s.discovery[issuer] = cached{p: p, at: s.now()}
	s.mu.Unlock()
	return p, nil
}

type configured struct {
	cfg      providerConfig
	secret   string
	provider *oidc.Provider
}

func (s *Service) load(ctx context.Context, id string) (*configured, error) {
	if !ValidProvider(id) {
		return nil, ErrNotConfigured
	}
	doc, err := s.read(ctx, s.Store.System())
	if err != nil {
		return nil, err
	}
	c := doc[id]
	if !usable(c) || s.Box == nil {
		return nil, ErrNotConfigured
	}
	secret, err := s.Box.OpenCertKey(secretID(id), c.Cipher, c.Nonce)
	if err != nil {
		return nil, errors.New("sso client secret unavailable")
	}
	p, err := s.provider(ctx, c.Issuer, false)
	if err != nil {
		return nil, fmt.Errorf("sso discovery: %w", err)
	}
	return &configured{cfg: c, secret: string(secret), provider: p}, nil
}

func (c *configured) oauth(redirectURL string) *oauth2.Config {
	return &oauth2.Config{ClientID: c.cfg.ClientID, ClientSecret: c.secret, Endpoint: c.provider.Endpoint(),
		RedirectURL: redirectURL, Scopes: c.cfg.Scopes}
}

// Begin creates an authorization request (code flow with PKCE S256, state and nonce).
func (s *Service) Begin(ctx context.Context, id, redirectURL, state, nonce string) (*Start, error) {
	c, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	verifier := oauth2.GenerateVerifier()
	opts := []oauth2.AuthCodeOption{oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)}
	if id == Google {
		opts = append(opts, oauth2.SetAuthURLParam("prompt", "select_account"))
	}
	return &Start{URL: c.oauth(redirectURL).AuthCodeURL(state, opts...), State: state, Nonce: nonce, Verifier: verifier}, nil
}

// Finish exchanges the code and verifies the ID token: signature, issuer, audience (and azp
// when there are several audiences), expiry and nonce.
func (s *Service) Finish(ctx context.Context, id, redirectURL, code, verifier, nonce string) (*Claims, error) {
	c, err := s.load(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tok, err := c.oauth(redirectURL).Exchange(s.clientCtx(ctx), code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, fmt.Errorf("%w: token exchange failed", ErrRejected)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return nil, fmt.Errorf("%w: no id_token", ErrRejected)
	}
	idt, err := c.provider.VerifierContext(s.clientCtx(ctx), &oidc.Config{ClientID: c.cfg.ClientID, Now: s.now}).Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: id token: %v", ErrRejected, err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 || nonce == "" {
		return nil, fmt.Errorf("%w: nonce mismatch", ErrRejected)
	}
	var extra struct {
		Email         string `json:"email"`
		EmailVerified any    `json:"email_verified"`
		AZP           string `json:"azp"`
	}
	if err := idt.Claims(&extra); err != nil {
		return nil, fmt.Errorf("%w: claims", ErrRejected)
	}
	if len(idt.Audience) > 1 && extra.AZP != c.cfg.ClientID {
		return nil, fmt.Errorf("%w: azp mismatch", ErrRejected)
	}
	if idt.Subject == "" || len(idt.Subject) > 255 {
		return nil, fmt.Errorf("%w: subject", ErrRejected)
	}
	verified := extra.EmailVerified == true || extra.EmailVerified == "true"
	email := strings.TrimSpace(extra.Email)
	if len(email) > 254 || !printable(email) {
		email = ""
	}
	// The identity key uses the configured issuer: go-oidc accepts Google's tokens with
	// "accounts.google.com" as well as the https form, and both must find the same binding.
	return &Claims{Issuer: c.cfg.Issuer, Subject: idt.Subject, Email: email, EmailVerified: verified}, nil
}
