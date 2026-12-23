// Package gate is the panel side of preview protection (ARCHITECTURE "Preview protection and
// toolbar"): GET /gate/authorize turns a panel session into a signed, host-bound gate token for
// a protected environment of an org the user belongs to; share links are signed here too; and
// EdgeInput tells routing which hostnames go through the agents' edge proxy and with what
// settings.
package gate

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gatetoken"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// TokenTTL is how long a gate token (and its cookie) lasts. A member removed from the org
// keeps access to hosts they already opened until then.
const TokenTTL = 12 * time.Hour

// MaxShareTTL caps share links.
const MaxShareTTL = 7 * 24 * time.Hour

// AuthorizePath is mounted on the panel's HTTP mux.
const AuthorizePath = "/gate/authorize"

// Config configures the gate. Store and Keys are required.
type Config struct {
	Store store.Store
	Keys  *KeyRing
	// PanelURL is the public panel URL (links in the toolbar, login redirects). Empty: relative.
	PanelURL string
	// PanelURLFunc, when set, is read instead of PanelURL every time (panelurl.Provider.URL), so
	// a switch to the panel domain reaches the authorize redirects and the edge table at once.
	PanelURLFunc func() string
	// TenantScheme and TenantPort build the URL of a tenant hostname (callback, share links):
	// https and the default port unless set (development: Traefik's websecure on :18443).
	TenantScheme string
	TenantPort   int
	// GitHubWebURL builds pull request links (default https://github.com).
	GitHubWebURL string
	Now          func() time.Time
	Log          *slog.Logger
}

// Gate implements the authorize endpoint, share link signing and routing's EdgeSource.
type Gate struct {
	c         Config
	saltMu    sync.Mutex
	salts     map[string][]byte // UTC YYYY-MM-DD -> 32-byte key (today + tomorrow, memory only)
	powKeys   map[string][]byte // UTC YYYY-MM-DD -> 32-byte key (today + yesterday, memory only)
	ephemFlag []byte            // fallback HMAC key when Keys is nil (tests)
}

// visitorSalts returns the current and next UTC days' random 32-byte keys, kept strictly in
// memory and rotated across UTC day boundaries. Pre-seeding tomorrow's salt ensures every
// ingress node switches seamlessly to the exact same key at 00:00 UTC without a deduplication gap.
func (g *Gate) visitorSalts() (day string, salt []byte, nextDay string, nextSalt []byte) {
	now := g.c.Now().UTC()
	day = now.Format("2006-01-02")
	nextDay = now.AddDate(0, 0, 1).Format("2006-01-02")

	g.saltMu.Lock()
	defer g.saltMu.Unlock()
	if g.salts == nil {
		g.salts = map[string][]byte{}
	}
	for k := range g.salts {
		if k < day {
			delete(g.salts, k)
		}
	}
	ensure := func(k string) []byte {
		if b := g.salts[k]; len(b) == 32 {
			return append([]byte(nil), b...)
		}
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		g.salts[k] = buf
		return append([]byte(nil), buf...)
	}
	return day, ensure(day), nextDay, ensure(nextDay)
}

// attackModeKeys returns today's, yesterday's, and tomorrow's in-memory 32-byte HMAC keys shared
// across ingress nodes so Attack Mode PoW clearance cookies verify seamlessly across multi-ingress
// nodes even during staggered UTC midnight key rollover.
func (g *Gate) attackModeKeys() (cur, prev, next []byte) {
	now := g.c.Now().UTC()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	tomorrow := now.AddDate(0, 0, 1).Format("2006-01-02")

	g.saltMu.Lock()
	defer g.saltMu.Unlock()
	if g.powKeys == nil {
		g.powKeys = map[string][]byte{}
	}
	for k := range g.powKeys {
		if k < yesterday {
			delete(g.powKeys, k)
		}
	}
	ensure := func(k string) []byte {
		if b := g.powKeys[k]; len(b) == 32 {
			return append([]byte(nil), b...)
		}
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		g.powKeys[k] = buf
		return append([]byte(nil), buf...)
	}
	return ensure(today), ensure(yesterday), ensure(tomorrow)
}

// flagsCookieKey returns a persistent 32-byte HMAC key shared across all ingress nodes for
// signing Berth Edge /_berth/flags sticky visitor cookies.
func (g *Gate) flagsCookieKey() []byte {
	if k := g.c.Keys.DeriveHMACKey("berth-edge-flags-cookie-v1"); len(k) == 32 {
		return k
	}
	g.saltMu.Lock()
	defer g.saltMu.Unlock()
	if len(g.ephemFlag) != 32 {
		g.ephemFlag = make([]byte, 32)
		_, _ = rand.Read(g.ephemFlag)
	}
	return append([]byte(nil), g.ephemFlag...)
}

// New returns a Gate.
func New(c Config) *Gate {
	if c.TenantScheme == "" {
		c.TenantScheme = "https"
	}
	if c.GitHubWebURL == "" {
		c.GitHubWebURL = "https://github.com"
	}
	c.PanelURL = strings.TrimRight(c.PanelURL, "/")
	c.GitHubWebURL = strings.TrimRight(c.GitHubWebURL, "/")
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return &Gate{c: c}
}

// panelURL is the panel URL now, without a trailing slash.
func (g *Gate) panelURL() string {
	if g.c.PanelURLFunc != nil {
		return strings.TrimRight(g.c.PanelURLFunc(), "/")
	}
	return g.c.PanelURL
}

// PublicKeys are sent to edges.
func (g *Gate) PublicKeys() [][]byte { return g.c.Keys.PublicKeys() }

var validHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
var validState = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

// TenantURL is scheme://host[:port] + path for a tenant hostname.
func (g *Gate) TenantURL(host, pathAndQuery string) string {
	h := host
	if g.c.TenantPort > 0 && !(g.c.TenantScheme == "https" && g.c.TenantPort == 443) && !(g.c.TenantScheme == "http" && g.c.TenantPort == 80) {
		h = net.JoinHostPort(host, strconv.Itoa(g.c.TenantPort))
	}
	return g.c.TenantScheme + "://" + h + pathAndQuery
}

// ShareURL signs a share token for l and returns the link that carries it.
func (g *Gate) ShareURL(l *core.ShareLink) (string, error) {
	tok, err := gatetoken.Sign(g.c.Keys.Signer(), gatetoken.Claims{
		Type: gatetoken.TypeShare, Org: l.OrgID, Env: l.EnvironmentID, Sub: l.CreatedBy,
		IAT: l.CreatedAt.Unix(), Exp: l.ExpiresAt.Unix(), JTI: l.ID,
	})
	if err != nil {
		return "", err
	}
	return g.TenantURL(l.Host, "/?"+url.Values{"_berth_share": {tok}}.Encode()), nil
}

// ServeHTTP is GET /gate/authorize?host=&rd=&state=.
func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		page(w, http.StatusMethodNotAllowed, "Method not allowed", "不支持的请求", "", "", "")
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	host := strings.ToLower(strings.TrimSuffix(q.Get("host"), "."))
	rd := gatetoken.SafeRedirect(q.Get("rd"))
	state := q.Get("state")
	if !validHost.MatchString(host) || len(host) > 253 || !validState.MatchString(state) {
		page(w, http.StatusBadRequest, "Invalid request", "请求无效", "The sign-in link is malformed.", "登录链接格式不正确。", "")
		return
	}
	user := g.sessionUser(r)
	if user == nil {
		next := AuthorizePath + "?" + url.Values{"host": {host}, "rd": {rd}, "state": {state}}.Encode()
		http.Redirect(w, r, g.panelURL()+"/login?"+url.Values{"next": {next}}.Encode(), http.StatusFound)
		return
	}
	env, err := g.resolve(ctx, host, user.ID)
	switch {
	case errors.Is(err, errNoAccess):
		g.c.Log.Info("gate: access refused", "host", host, "user", user.ID)
		page(w, http.StatusForbidden, "No access", "无权访问",
			"Your Berth account ("+user.Email+") is not a member of the organization that owns this preview.",
			"你的 Berth 账号（"+user.Email+"）不是此预览所属组织的成员。", "")
		return
	case errors.Is(err, core.ErrNotFound):
		page(w, http.StatusNotFound, "Not found", "未找到", "No environment is served at this address.", "此地址没有对应的环境。", "")
		return
	case err != nil:
		g.c.Log.Error("gate: authorize", "host", host, "err", err)
		page(w, http.StatusInternalServerError, "Error", "出错了", "Try again in a moment.", "请稍后重试。", "")
		return
	case env == nil:
		// Not protected (any more): nothing to sign, the edge lets everyone in.
		http.Redirect(w, r, g.TenantURL(host, rd), http.StatusFound)
		return
	}
	now := g.c.Now()
	tok, err := gatetoken.Sign(g.c.Keys.Signer(), gatetoken.Claims{
		Type: gatetoken.TypeGate, Host: host, Org: env.OrgID, Env: env.ID, Sub: user.ID, Email: user.Email,
		IAT: now.Unix(), Exp: now.Add(TokenTTL).Unix(), JTI: ids.Random(20), Nonce: state,
	})
	if err != nil {
		g.c.Log.Error("gate: sign", "err", err)
		page(w, http.StatusInternalServerError, "Error", "出错了", "Try again in a moment.", "请稍后重试。", "")
		return
	}
	http.Redirect(w, r, g.TenantURL(host, "/_berth/callback?"+url.Values{"t": {tok}, "rd": {rd}}.Encode()), http.StatusFound)
}

var errNoAccess = errors.New("not a member")

func (g *Gate) sessionUser(r *http.Request) *core.User {
	tok := auth.SessionToken(r)
	if tok == "" {
		return nil
	}
	u, err := g.c.Store.System().SessionUser(r.Context(), auth.HashToken(tok), g.c.Now())
	if err != nil {
		return nil
	}
	return u
}

// resolve finds the environment a hostname serves and checks the user's membership. It returns
// (nil, nil) when the environment is not protected. A hostname is looked up across orgs (the
// route table is platform-wide), then everything else through the owning org's scoped store.
func (g *Gate) resolve(ctx context.Context, host, userID string) (*core.Environment, error) {
	domains, err := g.c.Store.System().AllDomains(ctx)
	if err != nil {
		return nil, fmt.Errorf("load domains: %w", err)
	}
	var d *core.Domain
	for i := range domains {
		if strings.EqualFold(domains[i].Hostname, host) {
			d = &domains[i]
			break
		}
	}
	if d == nil {
		return g.resolveSandboxPreview(ctx, host, userID)
	}
	m, err := g.c.Store.System().Membership(ctx, d.OrgID, userID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, errNoAccess
	} else if err != nil {
		return nil, err
	}
	os := g.c.Store.Org(d.OrgID)
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if env.Status == core.EnvDeleted {
		return nil, core.ErrNotFound
	}
	p, err := os.Project(ctx, env.ProjectID)
	if err != nil {
		return nil, err
	}
	if !p.Protected(env.Kind) {
		return nil, nil
	}
	// Any role may look, but a member limited to selected projects only at those, as in the API.
	if core.NormalizeRole(m.Role) != core.RoleOwner && core.NormalizeAccessScope(m.AccessScope) == core.ScopeSelectedProjects {
		if _, err := os.ProjectMembership(ctx, p.ID, userID); errors.Is(err, core.ErrNotFound) {
			return nil, errNoAccess
		} else if err != nil {
			return nil, err
		}
	}
	return env, nil
}

func (g *Gate) resolveSandboxPreview(ctx context.Context, host, userID string) (*core.Environment, error) {
	routes, err := g.c.Store.System().AllActiveSandboxPreviewRoutes(ctx)
	if err != nil {
		return nil, fmt.Errorf("load sandbox preview routes: %w", err)
	}
	var rt *core.SandboxPreviewRoute
	for i := range routes {
		if strings.EqualFold(routes[i].Hostname, host) {
			rt = &routes[i]
			break
		}
	}
	if rt == nil {
		return nil, core.ErrNotFound
	}
	m, err := g.c.Store.System().Membership(ctx, rt.OrgID, userID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, errNoAccess
	}
	if err != nil {
		return nil, err
	}
	role := core.NormalizeRole(m.Role)
	restricted := role != core.RoleOwner && core.NormalizeAccessScope(m.AccessScope) == core.ScopeSelectedProjects
	if restricted || role == core.RoleViewer || role == core.RoleQA || !core.CanEditArchitecture(role) {
		return nil, errNoAccess
	}
	if !rt.Protected {
		return nil, nil
	}
	return &core.Environment{ID: rt.SandboxID, OrgID: rt.OrgID}, nil
}

func page(w http.ResponseWriter, status int, titleEN, titleZH, bodyEN, bodyZH, link string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	a := ""
	if link != "" {
		a = `<p><a href="` + html.EscapeString(link) + `">继续 · Continue</a></p>`
	}
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="robots" content="noindex"><title>%s · Berth</title>
<style>body{font:16px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;margin:0;min-height:100vh;display:grid;place-items:center;background:#fafafa;color:#171717}main{max-width:28rem;padding:2rem 1rem}h1{font-size:1.25rem;margin:0 0 .5rem}p{margin:.25rem 0;color:#525252}a{color:#171717}@media (prefers-color-scheme:dark){body{background:#0a0a0a;color:#ededed}p{color:#a3a3a3}a{color:#ededed}}</style></head>
<body><main><h1>%s · %s</h1><p>%s</p><p>%s</p>%s</main></body></html>`,
		html.EscapeString(titleEN), html.EscapeString(titleZH), html.EscapeString(titleEN),
		html.EscapeString(bodyZH), html.EscapeString(bodyEN), a)
}
