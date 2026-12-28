// Package gitconn manages an org's GitLab and Gitea connections: an instance URL and an access
// token, sealed with the org's key. It creates repository webhooks, serves them, hands clone
// credentials to deployments, and reports statuses and preview comments back. Every connection
// is loaded through the org-scoped store, so another org's connection id is "not found".
package gitconn

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitea"
	"github.com/evumi/berth/internal/panel/gitlab"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

// Sealer is the part of secrets.Box the connections need.
type Sealer interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

const (
	purposeToken   = "git-token"
	purposeWebhook = "git-webhook"
)

// Config wires a Manager.
type Config struct {
	Store store.Store
	Box   Sealer
	// PanelURL is the panel's public base URL (webhooks point at it).
	PanelURL func() string
	Log      *slog.Logger
	// AllowPrivate turns the address guard off. Tests only.
	AllowPrivate bool
	// NewClient overrides the provider clients (tests).
	NewClient func(provider core.GitProvider, baseURL, token string, hc *http.Client) (gitprovider.Client, error)
	Timeout   time.Duration
	// Notify receives the token-expiry reminders (expiry.go); nil sends none.
	Notify Notifier
}

// Manager is the connections service.
type Manager struct {
	cfg Config
	log *slog.Logger

	mu         sync.Mutex
	hookLocks  map[core.RepoRef]*hookLock
	trustedAt  time.Time
	trustedC   []string
	repos      map[core.RepoRef]cachedRepo
	transports map[string]*http.Transport
}

type cachedRepo struct {
	repo *gitprovider.Repo
	at   time.Time
}

const cacheTTL = 30 * time.Second

// lockHook serializes creating and releasing Berth's webhook on one repository: a release
// that saw no services must not delete a hook a service connected meanwhile relies on.
//
// The lock is per repository (a slow instance never holds up another org's repository) and
// is dropped from the map once nobody holds or waits for it.
func (m *Manager) lockHook(ref core.RepoRef) func() {
	m.mu.Lock()
	if m.hookLocks == nil {
		m.hookLocks = map[core.RepoRef]*hookLock{}
	}
	l := m.hookLocks[ref]
	if l == nil {
		l = &hookLock{}
		m.hookLocks[ref] = l
	}
	l.users++
	m.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		m.mu.Lock()
		if l.users--; l.users == 0 {
			delete(m.hookLocks, ref)
		}
		m.mu.Unlock()
	}
}

type hookLock struct {
	mu    sync.Mutex
	users int // holders and waiters, under Manager.mu
}

func New(cfg Config) *Manager {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 20 * time.Second
	}
	return &Manager{cfg: cfg, log: cfg.Log}
}

// FieldError is a request field the API reports as 422.
type FieldError struct{ Field, Message string }

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }

func fieldErr(field, format string, a ...any) error {
	return &FieldError{Field: field, Message: fmt.Sprintf(format, a...)}
}

// WebhookPath is where provider webhooks arrive; the connection id follows.
const WebhookPath = "/api/v1/git/webhook/"

// WebhookURL is the URL Berth registers on repositories of the connection.
func (m *Manager) WebhookURL(connID string) string {
	base := ""
	if m.cfg.PanelURL != nil {
		base = strings.TrimRight(m.cfg.PanelURL(), "/")
	}
	return base + WebhookPath + url.PathEscape(connID)
}

// NormalizeBaseURL accepts an https origin (no path, query, user or fragment) and returns it
// lowercased without a trailing slash.
func NormalizeBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		strings.Trim(u.Path, "/") != "" || u.Hostname() == "" {
		return "", fieldErr("base_url", "use the instance's https address, e.g. https://gitlab.com or https://git.example.com")
	}
	return "https://" + strings.ToLower(u.Host), nil
}

// hostPort is host:port of an https origin (port 443 when omitted), normalized like the
// agent normalizes Build.allow_private_host (gitsrc): lowercase, no trailing dot.
func hostPort(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	return net.JoinHostPort(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), port)
}

// normalizeTrusted lowercases a host or host:port entry, drops a trailing dot and adds :443.
func normalizeTrusted(h string) (string, bool) {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" || strings.ContainsAny(h, "/@?# \t") {
		return "", false
	}
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		host, port = strings.Trim(h, "[]"), "443"
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || port == "" {
		return "", false
	}
	return net.JoinHostPort(host, port), true
}

// TrustedHosts are the platform's trusted Git hosts, normalized to host:port.
func (m *Manager) TrustedHosts(ctx context.Context) ([]string, error) {
	m.mu.Lock()
	if m.trustedC != nil && time.Since(m.trustedAt) < cacheTTL {
		hosts := slices.Clone(m.trustedC)
		m.mu.Unlock()
		return hosts, nil
	}
	m.mu.Unlock()
	hosts, err := m.loadTrusted(ctx)
	if err == nil {
		m.mu.Lock()
		m.trustedC, m.trustedAt = slices.Clone(hosts), time.Now()
		m.mu.Unlock()
	}
	return hosts, err
}

func (m *Manager) loadTrusted(ctx context.Context) ([]string, error) {
	b, err := m.cfg.Store.System().SystemSetting(ctx, store.SystemSettingTrustedGitHosts)
	if errors.Is(err, core.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var hosts []string
	if err := json.Unmarshal(b, &hosts); err != nil {
		return nil, err
	}
	return hosts, nil
}

// SetTrustedHosts replaces the list (platform admins only; the API checks).
func (m *Manager) SetTrustedHosts(ctx context.Context, hosts []string) ([]string, error) {
	if len(hosts) > 100 {
		return nil, fieldErr("hosts", "at most 100 hosts")
	}
	out := []string{}
	for _, h := range hosts {
		n, ok := normalizeTrusted(h)
		if !ok {
			return nil, fieldErr("hosts", "%q is not a host or host:port", h)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	b, _ := json.Marshal(out)
	if err := m.cfg.Store.System().PutSystemSetting(ctx, store.SystemSettingTrustedGitHosts, b); err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.trustedC, m.trustedAt = slices.Clone(out), time.Now()
	m.mu.Unlock()
	return out, nil
}

// trusted reports whether baseURL's host:port is a trusted Git host.
func (m *Manager) trusted(ctx context.Context, baseURL string) bool {
	hosts, err := m.TrustedHosts(ctx)
	return err == nil && slices.Contains(hosts, hostPort(baseURL))
}

// httpClient refuses internal addresses (outbound.PublicGuard), except that a trusted host
// may resolve to a private address; loopback, link-local (metadata) and the panel's own
// addresses stay refused even then. Redirects are never followed.
func (m *Manager) httpClient(trustedHost string) *http.Client {
	key := strings.ToLower(trustedHost)
	m.mu.Lock()
	if m.transports == nil {
		m.transports = map[string]*http.Transport{}
	}
	tr, ok := m.transports[key]
	if !ok {
		if len(m.transports) >= 32 {
			for k, old := range m.transports {
				if k != "" {
					old.CloseIdleConnections()
					delete(m.transports, k)
					break
				}
			}
		}
		guard := outbound.PublicGuard{}
		th := trustedHost
		dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := &net.Dialer{Timeout: m.cfg.Timeout, KeepAlive: 30 * time.Second}
			if !m.cfg.AllowPrivate {
				privateOK := th != "" && strings.EqualFold(addr, th)
				d.Control = func(network, address string, c syscall.RawConn) error {
					if err := guard.Control(network, address, c); err == nil {
						return nil
					}
					if privateOK && privateButNotLocal(address) {
						return nil
					}
					return outbound.ErrPrivateAddress
				}
			}
			return d.DialContext(ctx, network, addr)
		}
		tr = &http.Transport{
			Proxy:               nil,
			DialContext:         dialer,
			TLSHandshakeTimeout: m.cfg.Timeout,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     60 * time.Second,
		}
		m.transports[key] = tr
	}
	m.mu.Unlock()
	return &http.Client{
		Timeout:       m.cfg.Timeout,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var cloudMetadataAddrs = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud IMDS (inside CGNAT)
	netip.MustParseAddr("168.63.129.16"),   // Azure WireServer
	netip.MustParseAddr("fd00:ec2::254"),   // AWS IPv6 IMDS (inside ULA)
}

// privateButNotLocal: an RFC 1918, CGNAT/mesh or ULA address that is not the panel host's own
// and not a known cloud metadata endpoint.
func privateButNotLocal(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap().WithZone("")
	if slices.Contains(cloudMetadataAddrs, ip) {
		return false
	}
	if !ip.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
		return false
	}
	return !slices.ContainsFunc(outbound.HostAddrs(), func(l netip.Addr) bool { return l.Unmap().WithZone("") == ip })
}

// resolvesPrivate reports whether the host resolves to a non-public address.
func resolvesPrivate(ctx context.Context, baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return true
	}
	if ip, err := netip.ParseAddr(strings.Trim(u.Hostname(), "[]")); err == nil {
		return outbound.NonPublic(ip)
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil {
		return false // unresolvable: the dial guard decides when it is reached
	}
	return slices.ContainsFunc(addrs, outbound.NonPublic)
}

func (m *Manager) client(ctx context.Context, provider core.GitProvider, baseURL, token string) (gitprovider.Client, error) {
	th := ""
	if m.trusted(ctx, baseURL) {
		th = hostPort(baseURL)
	}
	hc := m.httpClient(th)
	if m.cfg.NewClient != nil {
		return m.cfg.NewClient(provider, baseURL, token, hc)
	}
	switch provider {
	case core.GitProviderGitLab:
		return gitlab.New(baseURL, token, hc), nil
	case core.GitProviderGitea:
		return gitea.New(baseURL, token, hc), nil
	}
	return nil, fieldErr("provider", "provider must be gitlab or gitea")
}

// Client opens a connection's token and returns its client.
func (m *Manager) Client(ctx context.Context, c *core.GitConnection) (gitprovider.Client, error) {
	tok, err := m.cfg.Box.OpenOrgSecret(ctx, c.OrgID, purposeToken, c.ID, c.TokenCipher, c.TokenNonce)
	if err != nil {
		return nil, err
	}
	return m.client(ctx, c.Provider, c.BaseURL, string(tok))
}

func (m *Manager) token(ctx context.Context, c *core.GitConnection) (string, error) {
	tok, err := m.cfg.Box.OpenOrgSecret(ctx, c.OrgID, purposeToken, c.ID, c.TokenCipher, c.TokenNonce)
	return string(tok), err
}

func (m *Manager) webhookSecret(ctx context.Context, c *core.GitConnection) (string, error) {
	s, err := m.cfg.Box.OpenOrgSecret(ctx, c.OrgID, purposeWebhook, c.ID, c.WebhookCipher, c.WebhookNonce)
	return string(s), err
}

func last4(tok string) string {
	if len(tok) <= 4 {
		return ""
	}
	return tok[len(tok)-4:]
}

func validToken(tok string) bool {
	return tok != "" && len(tok) <= 512 && !strings.ContainsFunc(tok, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

// validate checks the token against the instance and maps refusals to field errors.
func (m *Manager) validate(ctx context.Context, cl gitprovider.Client) (*gitprovider.TokenInfo, error) {
	info, err := cl.Validate(ctx)
	switch {
	case errors.Is(err, gitprovider.ErrUnauthorized):
		return nil, fieldErr("token", "the instance refused this token (wrong, revoked or expired)")
	case errors.Is(err, gitprovider.ErrForbidden):
		return nil, fieldErr("token", "the token cannot read its own user; give it the api scope (GitLab) or user read access (Gitea)")
	case errors.Is(err, outbound.ErrPrivateAddress):
		return nil, fieldErr("base_url", "the instance resolves to a private address; ask a platform admin to add it to the trusted Git hosts")
	case err != nil:
		return nil, fieldErr("base_url", "could not reach the instance: %s", safeErr(err))
	}
	if len(info.Missing) > 0 {
		return nil, fieldErr("token", "the token is missing: %s", strings.Join(info.Missing, ", "))
	}
	return info, nil
}

// safeErr is an error text without anything that could echo a token (clients never include
// it, but URLs and bodies are cut short anyway).
func safeErr(err error) string {
	s := err.Error()
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func randomSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// ConnectRequest is the API body of a new connection.
type ConnectRequest struct {
	Provider core.GitProvider `json:"provider"`
	BaseURL  string           `json:"base_url"`
	Token    string           `json:"token"`
	Name     string           `json:"name"`
}

// Connect validates the token against the instance and stores the connection.
func (m *Manager) Connect(ctx context.Context, os store.OrgStore, req ConnectRequest, userID string) (*core.GitConnection, error) {
	if req.Provider != core.GitProviderGitLab && req.Provider != core.GitProviderGitea {
		return nil, fieldErr("provider", "provider must be gitlab or gitea")
	}
	base, err := NormalizeBaseURL(req.BaseURL)
	if err != nil {
		return nil, err
	}
	req.Token = strings.TrimSpace(req.Token)
	if !validToken(req.Token) {
		return nil, fieldErr("token", "paste the access token (one line, no spaces)")
	}
	name := strings.TrimSpace(req.Name)
	if len(name) > 100 {
		return nil, fieldErr("name", "at most 100 characters")
	}
	if !m.cfg.AllowPrivate && !m.trusted(ctx, base) && resolvesPrivate(ctx, base) {
		return nil, fieldErr("base_url", "the instance resolves to a private address; ask a platform admin to add it to the trusted Git hosts")
	}
	cl, err := m.client(ctx, req.Provider, base, req.Token)
	if err != nil {
		return nil, err
	}
	info, err := m.validate(ctx, cl)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = strings.TrimPrefix(base, "https://")
	}
	c := &core.GitConnection{ID: newConnID(), OrgID: os.OrgID(), Provider: req.Provider, BaseURL: base, Name: name,
		Account: info.Account, TokenLast4: last4(req.Token), TokenExpiresAt: info.ExpiresAt, Status: "ok", CreatedBy: userID}
	if c.TokenCipher, c.TokenNonce, err = m.cfg.Box.SealOrgSecret(ctx, c.OrgID, purposeToken, c.ID, []byte(req.Token)); err != nil {
		return nil, err
	}
	if c.WebhookCipher, c.WebhookNonce, err = m.cfg.Box.SealOrgSecret(ctx, c.OrgID, purposeWebhook, c.ID, []byte(randomSecret())); err != nil {
		return nil, err
	}
	if err := os.CreateGitConnection(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// UpdateRequest renames a connection or replaces its token (nil: unchanged).
type UpdateRequest struct {
	Name  *string `json:"name"`
	Token *string `json:"token"`
}

func (m *Manager) Update(ctx context.Context, os store.OrgStore, id string, req UpdateRequest) (*core.GitConnection, error) {
	c, err := os.GitConnection(ctx, id)
	if err != nil {
		return nil, err
	}
	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" || len(n) > 100 {
			return nil, fieldErr("name", "1 to 100 characters")
		}
		c.Name = n
	}
	if req.Token != nil {
		tok := strings.TrimSpace(*req.Token)
		if !validToken(tok) {
			return nil, fieldErr("token", "paste the access token (one line, no spaces)")
		}
		cl, err := m.client(ctx, c.Provider, c.BaseURL, tok)
		if err != nil {
			return nil, err
		}
		info, err := m.validate(ctx, cl)
		if err != nil {
			return nil, err
		}
		c.Account, c.TokenLast4, c.TokenExpiresAt, c.Status, c.Problem = info.Account, last4(tok), info.ExpiresAt, "ok", ""
		if c.TokenCipher, c.TokenNonce, err = m.cfg.Box.SealOrgSecret(ctx, c.OrgID, purposeToken, c.ID, []byte(tok)); err != nil {
			return nil, err
		}
	}
	if req.Token == nil {
		// A rename writes the name only: a row read before a concurrent token rotation must
		// not put the old token back.
		if err := os.SetGitConnectionName(ctx, c.ID, c.Name); err != nil {
			return nil, err
		}
		return os.GitConnection(ctx, c.ID)
	}
	if err := os.UpdateGitConnection(ctx, c); err != nil {
		return nil, err
	}
	if req.Token != nil {
		// A new token starts its own reminder cycle (expiry.go).
		if err := os.SetGitConnectionReminder(ctx, c.ID, 0); err != nil {
			return nil, err
		}
		c.TokenReminder = 0
	}
	return c, nil
}

// Disconnect removes Berth's webhooks (best effort: the token may already be revoked) and the
// connection. Services keep their repository URL and stop deploying on push.
func (m *Manager) Disconnect(ctx context.Context, os store.OrgStore, id string) error {
	c, err := os.GitConnection(ctx, id)
	if err != nil {
		return err
	}
	if hooks, err := os.GitRepoHooks(ctx, id); err == nil && len(hooks) > 0 {
		if cl, err := m.Client(ctx, c); err == nil {
			for _, h := range hooks {
				repo, err := cl.Repo(ctx, h.RepoID)
				if err == nil {
					err = cl.DeleteHook(ctx, repo, h.HookID)
				}
				if err != nil {
					m.log.Warn("remove a repository webhook of a deleted Git connection", "org", c.OrgID, "connection", id, "repo", h.RepoID, "err", err)
				}
			}
		}
	}
	return os.DeleteGitConnection(ctx, id)
}

// Repos lists the repositories the connection's token can reach.
func (m *Manager) Repos(ctx context.Context, os store.OrgStore, id string) ([]gitprovider.Repo, error) {
	c, err := os.GitConnection(ctx, id)
	if err != nil {
		return nil, err
	}
	cl, err := m.Client(ctx, c)
	if err != nil {
		return nil, err
	}
	repos, err := cl.Repos(ctx)
	m.noteResult(ctx, os, c, err)
	return repos, err
}

// noteResult records an authentication failure (or recovery) on the connection.
func (m *Manager) noteResult(ctx context.Context, os store.OrgStore, c *core.GitConnection, err error) {
	status, problem := c.Status, c.Problem
	switch {
	case errors.Is(err, gitprovider.ErrUnauthorized):
		status, problem = "error", "the instance refused the access token; replace it"
	case err == nil:
		status, problem = "ok", ""
	default:
		return
	}
	if status == c.Status && problem == c.Problem {
		return
	}
	c.Status, c.Problem = status, problem
	if uerr := os.SetGitConnectionStatus(ctx, c.ID, status, problem); uerr != nil && !errors.Is(uerr, core.ErrNotFound) {
		m.log.Warn("record Git connection status", "connection", c.ID, "err", uerr)
	}
}

// ResolveRepo checks that repoID is reachable through the org's connection and returns it,
// with a clone URL on the connection's own host.
func (m *Manager) ResolveRepo(ctx context.Context, os store.OrgStore, connID string, repoID int64) (*core.GitConnection, *gitprovider.Repo, error) {
	c, err := os.GitConnection(ctx, connID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, fieldErr("source.git_connection_id", "no such Git connection in this organization")
	}
	if err != nil {
		return nil, nil, err
	}
	if repoID <= 0 {
		return nil, nil, fieldErr("source.git_repo_id", "choose a repository of the connection")
	}
	cl, err := m.Client(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	repo, err := cl.Repo(ctx, repoID)
	m.noteResult(ctx, os, c, err)
	if errors.Is(err, core.ErrNotFound) || errors.Is(err, gitprovider.ErrForbidden) {
		return nil, nil, fieldErr("source.git_repo_id", "this repository is not available to the connection's token")
	}
	if err != nil {
		return nil, nil, err
	}
	if !sameHost(repo.CloneURL, c.BaseURL) {
		return nil, nil, fmt.Errorf("the instance returned a clone URL on another host for %s", repo.FullName)
	}
	return c, repo, nil
}

func sameHost(cloneURL, baseURL string) bool {
	u, err := url.Parse(cloneURL)
	return err == nil && u.Scheme == "https" && u.User == nil && hostPort(cloneURL) == hostPort(baseURL)
}

// EnsureHook creates the repository webhook unless Berth already has one there. A token that
// may not create hooks is not an error: the service then deploys only by hand.
func (m *Manager) EnsureHook(ctx context.Context, os store.OrgStore, c *core.GitConnection, repo *gitprovider.Repo) error {
	defer m.lockHook(core.RepoRef{Connection: c.ID, ID: repo.ID})()
	if _, err := os.GitRepoHook(ctx, c.ID, repo.ID); err == nil {
		return nil
	} else if !errors.Is(err, core.ErrNotFound) {
		return err
	}
	cl, err := m.Client(ctx, c)
	if err != nil {
		return err
	}
	secret, err := m.webhookSecret(ctx, c)
	if err != nil {
		return err
	}
	id, err := cl.CreateHook(ctx, repo, m.WebhookURL(c.ID), secret)
	if err != nil {
		m.log.Warn("create repository webhook", "org", c.OrgID, "connection", c.ID, "repo", repo.ID, "err", err)
		return err
	}
	err = os.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: c.ID, RepoID: repo.ID, HookID: id})
	if errors.Is(err, core.ErrNotFound) {
		// The connection was deleted while the hook was being created: Disconnect could not
		// see it, so take it down here rather than leave it on the repository.
		if derr := cl.DeleteHook(ctx, repo, id); derr != nil {
			m.log.Warn("remove a webhook of a deleted Git connection", "connection", c.ID, "repo", repo.ID, "err", derr)
		}
	}
	return err
}

// ReleaseHook removes Berth's webhook from a repository no service of the org uses any more.
func (m *Manager) ReleaseHook(ctx context.Context, os store.OrgStore, ref core.RepoRef) {
	if ref.Connection == "" || ref.ID == 0 {
		return
	}
	defer m.lockHook(ref)()
	svcs, err := os.ServicesByRepo(ctx, ref)
	if err != nil || len(svcs) > 0 {
		return
	}
	h, err := os.GitRepoHook(ctx, ref.Connection, ref.ID)
	if err != nil {
		return
	}
	c, err := os.GitConnection(ctx, ref.Connection)
	if err != nil {
		return
	}
	// The row is forgotten only once the hook is gone from the repository (DeleteHook treats
	// an already deleted hook as done): otherwise Disconnect can still find and remove it.
	cl, err := m.Client(ctx, c)
	var repo *gitprovider.Repo
	if err == nil {
		repo, err = cl.Repo(ctx, ref.ID)
	}
	if err == nil {
		err = cl.DeleteHook(ctx, repo, h.HookID)
	} else if errors.Is(err, core.ErrNotFound) {
		// The token no longer sees the repository (deleted, moved, access removed): its hook
		// cannot be reached, and a row kept for it would make a later reconnect skip
		// creating a new one.
		err = nil
	}
	if err != nil {
		m.log.Warn("remove repository webhook; kept for a later attempt", "org", c.OrgID, "connection", c.ID, "repo", ref.ID, "err", err)
		return
	}
	if err := os.DeleteGitRepoHook(ctx, ref.Connection, ref.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
		m.log.Warn("forget repository webhook", "connection", ref.Connection, "repo", ref.ID, "err", err)
	}
}
