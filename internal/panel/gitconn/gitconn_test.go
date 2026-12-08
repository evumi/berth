package gitconn

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitea"
	"github.com/evumi/berth/internal/panel/gitea/giteatest"
	"github.com/evumi/berth/internal/panel/gitlab"
	"github.com/evumi/berth/internal/panel/gitlab/gitlabtest"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/testutil/dbtemplate"
)

const (
	glBase = "https://gitlab.example" // the fake's clone URLs are on this host
	gtBase = "https://git.example"
	glTok  = "glpat-test"
	gtTok  = "gta-token-1234"
	sha1   = "1111111111111111111111111111111111111111"
	sha2   = "2222222222222222222222222222222222222222"
)

// schema runs the migrations once per test process; every fixture clones the result.
var schema dbtemplate.Template

// fx is one org on a real sqlite store and a real secrets.Box, with a GitLab and a Gitea fake
// behind the Manager's client factory.
type fx struct {
	t       *testing.T
	db      *sqlite.DB
	dbPath  string
	box     *secrets.Box
	m       *Manager
	orgID   string
	userID  string
	os      store.OrgStore
	gl      *gitlabtest.Server
	gt      *giteatest.Server
	project *core.Project
}

func newFx(t *testing.T, mod ...func(*Config)) *fx {
	t.Helper()
	f := &fx{t: t}
	f.dbPath = schema.Clone(t, func(path string) error {
		db, err := sqlite.Open(path)
		if err != nil {
			return err
		}
		return db.Close()
	})
	var err error
	if f.db, err = sqlite.Open(f.dbPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.db.Close() })
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	if f.box, err = secrets.New(kek, f.db.System()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	u := &core.User{Email: "owner@example.com", Name: "Owner", PasswordHash: "x"}
	if err := f.db.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	f.userID = u.ID
	f.orgID = f.newOrg("acme")
	f.os = f.db.Org(f.orgID)
	f.gl = gitlabtest.New(t)
	f.gt = giteatest.New(t, gtTok)
	cfg := Config{
		Store: f.db, Box: f.box, PanelURL: func() string { return "https://panel.test" }, AllowPrivate: true,
		Timeout: 3 * time.Second,
		NewClient: func(p core.GitProvider, baseURL, token string, hc *http.Client) (gitprovider.Client, error) {
			switch p {
			case core.GitProviderGitLab:
				return gitlab.New(f.gl.URL, token, f.gl.Client()), nil
			case core.GitProviderGitea:
				return gitea.New(f.gt.URL, token, f.gt.Client()), nil
			}
			return nil, errors.New("unknown provider")
		},
	}
	for _, o := range mod {
		o(&cfg)
	}
	f.m = New(cfg)
	proj := &core.Project{Slug: "shop", Name: "Shop"}
	if _, err := f.os.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	f.project = proj
	return f
}

// newOrg makes another org (with its own org key) in the same store.
func (f *fx) newOrg(slug string) string {
	f.t.Helper()
	id := ids.New(ids.Org)
	key, err := f.box.NewOrgKey(id)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.System().CreateOrg(context.Background(), &core.Org{ID: id, Slug: slug, Name: slug}, f.userID, key); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fx) glConn() *core.GitConnection {
	f.t.Helper()
	c, err := f.m.Connect(context.Background(), f.os, ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: glTok}, f.userID)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fx) gtConn() *core.GitConnection {
	f.t.Helper()
	c, err := f.m.Connect(context.Background(), f.os, ConnectRequest{Provider: core.GitProviderGitea, BaseURL: gtBase, Token: gtTok, Name: "Forge"}, f.userID)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fx) glRepo(id int64, name string) {
	f.gl.AddProject(gitlabtest.Project{ID: id, FullName: name, DefaultBranch: "main", AccessLevel: 40})
}

func (f *fx) service(slug string, src core.Source) *core.Service {
	f.t.Helper()
	svc := &core.Service{ProjectID: f.project.ID, Slug: slug, Name: slug, Port: 8080, Source: src}
	svc.Defaults()
	if err := f.os.CreateService(context.Background(), svc); err != nil {
		f.t.Fatal(err)
	}
	return svc
}

func fieldOf(err error) (field, msg string) {
	var fe *FieldError
	if errors.As(err, &fe) {
		return fe.Field, fe.Message
	}
	return "", ""
}

func TestNormalizeBaseURL(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://GitLab.com/", "https://gitlab.com"},
		{"https://gitlab.com", "https://gitlab.com"},
		{"  https://Git.Example.com:8443  ", "https://git.example.com:8443"},
		{"https://git.example.com//", "https://git.example.com"},
	} {
		got, err := NormalizeBaseURL(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeBaseURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"", "gitlab.com", "http://gitlab.com", "ftp://gitlab.com", "https://", "https://gitlab.com/group/proj",
		"https://gitlab.com/gitlab", "https://gitlab.com?x=1", "https://gitlab.com/?x=1", "https://user@gitlab.com",
		"https://user:pw@gitlab.com", "https://gitlab.com#frag", "https://gitlab.com/#frag", "https://:8443",
	} {
		got, err := NormalizeBaseURL(in)
		if f, _ := fieldOf(err); f != "base_url" {
			t.Errorf("NormalizeBaseURL(%q) = %q, %v; want a base_url field error", in, got, err)
		}
	}
}

func TestConnectGitLabSealsTheToken(t *testing.T) {
	f := newFx(t)
	f.gl.ExpiresAt = "2031-02-03"
	ctx := context.Background()
	c, err := f.m.Connect(ctx, f.os, ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: "https://GitLab.Example/", Token: "  " + glTok + "\n", Name: " Main "}, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Account != "root" || c.TokenLast4 != "test" || c.Name != "Main" || c.BaseURL != glBase || c.Status != "ok" ||
		c.OrgID != f.orgID || c.CreatedBy != f.userID || !strings.HasPrefix(c.ID, "gcn_") {
		t.Fatalf("connection %+v", c)
	}
	if want := time.Date(2031, 2, 3, 0, 0, 0, 0, time.UTC); !c.TokenExpiresAt.Equal(want) {
		t.Fatalf("expiry %v, want %v", c.TokenExpiresAt, want)
	}
	if len(c.TokenCipher) == 0 || len(c.TokenNonce) == 0 || len(c.WebhookCipher) == 0 || len(c.WebhookNonce) == 0 {
		t.Fatalf("token or webhook secret not sealed: %+v", c)
	}
	got, err := f.os.GitConnection(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := f.m.token(ctx, got)
	if err != nil || tok != glTok {
		t.Fatalf("token round trip: %q %v", tok, err)
	}
	secret, err := f.m.webhookSecret(ctx, got)
	if err != nil || len(secret) < 32 || secret == tok {
		t.Fatalf("webhook secret %q %v", secret, err)
	}
	// The token is in no field, no JSON form, no string form and not in the database file.
	j, _ := json.Marshal(got)
	forms := map[string]string{
		"json": string(j), "%+v": fmt.Sprintf("%+v", got), "%#v": fmt.Sprintf("%#v", *got),
		"cipher": string(got.TokenCipher), "webhook cipher": string(got.WebhookCipher),
	}
	for name, s := range forms {
		if strings.Contains(s, tok) || strings.Contains(s, secret) {
			t.Errorf("%s form leaks a secret: %s", name, s)
		}
	}
	for _, p := range []string{f.dbPath, f.dbPath + "-wal"} {
		b, _ := os.ReadFile(p)
		if bytes.Contains(b, []byte(tok)) || bytes.Contains(b, []byte(secret)) {
			t.Errorf("%s holds a secret in clear", filepath.Base(p))
		}
	}
	// Sealed under this org: another org's key cannot open it.
	other := f.newOrg("other")
	if _, err := f.box.OpenOrgSecret(ctx, other, purposeToken, c.ID, c.TokenCipher, c.TokenNonce); err == nil {
		t.Error("another org opened the token")
	}
	// The default name is the host.
	d := f.gtConn()
	if d.Name != "Forge" || d.Account != "berth-bot" || d.TokenLast4 != "1234" {
		t.Fatalf("gitea %+v", d)
	}
	d2, err := f.m.Connect(ctx, f.os, ConnectRequest{Provider: core.GitProviderGitea, BaseURL: gtBase, Token: gtTok}, f.userID)
	if err != nil || d2.Name != "git.example" {
		t.Fatalf("default name %+v %v", d2, err)
	}
}

func TestConnectRefusals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prep      func(*fx)
		req       ConnectRequest
		mod       func(*Config)
		field     string
		msgHas    string
		trustHost string
	}{
		{name: "bad token", req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: "glpat-wrong"}, field: "token", msgHas: "refused"},
		{name: "missing api scope", prep: func(f *fx) { f.gl.Scopes = []string{"read_api", "read_repository"} },
			req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: glTok}, field: "token", msgHas: "api"},
		{name: "forbidden token", prep: func(f *fx) { f.gl.FailNext("GET /user", 403, "no", 1) },
			req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: glTok}, field: "token"},
		{name: "unreachable", prep: func(f *fx) { f.gl.FailNext("GET /user", 500, "boom", 1) },
			req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: glTok}, field: "base_url", msgHas: "could not reach"},
		{name: "unknown provider", req: ConnectRequest{Provider: "github", BaseURL: glBase, Token: glTok}, field: "provider"},
		{name: "empty provider", req: ConnectRequest{BaseURL: glBase, Token: glTok}, field: "provider"},
		{name: "http base", req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: "http://gitlab.example", Token: glTok}, field: "base_url"},
		{name: "base with path", req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase + "/gitlab", Token: glTok}, field: "base_url"},
		{name: "empty token", req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: "   "}, field: "token"},
		{name: "token with space", req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: "glpat test"}, field: "token"},
		{name: "oversized token", req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: strings.Repeat("a", 513)}, field: "token"},
		{name: "long name", req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: glTok, Name: strings.Repeat("n", 101)}, field: "name"},
		{name: "loopback not trusted", mod: func(c *Config) { c.AllowPrivate = false },
			req: ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: "https://127.0.0.1", Token: glTok}, field: "base_url", msgHas: "private"},
		{name: "private ip not trusted", mod: func(c *Config) { c.AllowPrivate = false },
			req: ConnectRequest{Provider: core.GitProviderGitea, BaseURL: "https://10.1.2.3:3000", Token: gtTok}, field: "base_url", msgHas: "trusted"},
		{name: "localhost name", mod: func(c *Config) { c.AllowPrivate = false },
			req: ConnectRequest{Provider: core.GitProviderGitea, BaseURL: "https://localhost", Token: gtTok}, field: "base_url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mods []func(*Config)
			if tc.mod != nil {
				mods = append(mods, tc.mod)
			}
			f := newFx(t, mods...)
			if tc.prep != nil {
				tc.prep(f)
			}
			c, err := f.m.Connect(context.Background(), f.os, tc.req, f.userID)
			field, msg := fieldOf(err)
			if c != nil || field != tc.field || !strings.Contains(msg, tc.msgHas) {
				t.Fatalf("got %+v, %v; want field %q containing %q", c, err, tc.field, tc.msgHas)
			}
			if strings.Contains(fmt.Sprint(err), glTok) || strings.Contains(fmt.Sprint(err), gtTok) {
				t.Fatalf("error echoes the token: %v", err)
			}
			if cs, _ := f.os.GitConnections(context.Background()); len(cs) != 0 {
				t.Fatalf("a refused connect stored %+v", cs)
			}
		})
	}
}

// A trusted host skips the private-address refusal at connect time.
func TestConnectTrustedPrivateHost(t *testing.T) {
	f := newFx(t, func(c *Config) { c.AllowPrivate = false })
	ctx := context.Background()
	req := ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: "https://10.1.2.3:8443", Token: glTok}
	if _, err := f.m.Connect(ctx, f.os, req, f.userID); err == nil {
		t.Fatal("untrusted private host accepted")
	}
	if _, err := f.m.SetTrustedHosts(ctx, []string{"10.1.2.3:8443"}); err != nil {
		t.Fatal(err)
	}
	c, err := f.m.Connect(ctx, f.os, req, f.userID)
	if err != nil || c.BaseURL != "https://10.1.2.3:8443" {
		t.Fatalf("trusted host: %+v %v", c, err)
	}
}

func TestUpdate(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	c := f.glConn()
	oldSecret, _ := f.m.webhookSecret(ctx, c)
	oldWebhook := slices.Clone(c.WebhookCipher)

	name := " Renamed "
	u, err := f.m.Update(ctx, f.os, c.ID, UpdateRequest{Name: &name})
	if err != nil || u.Name != "Renamed" || u.TokenLast4 != "test" {
		t.Fatalf("rename %+v %v", u, err)
	}
	if got, _ := f.os.GitConnection(ctx, c.ID); got.Name != "Renamed" {
		t.Fatalf("rename not stored: %+v", got)
	}
	for _, bad := range []string{"", "  ", strings.Repeat("x", 101)} {
		if _, err := f.m.Update(ctx, f.os, c.ID, UpdateRequest{Name: &bad}); func() bool { fl, _ := fieldOf(err); return fl != "name" }() {
			t.Errorf("name %q: %v", bad, err)
		}
	}

	// A token the instance refuses changes nothing.
	wrong := "glpat-wrong"
	if _, err := f.m.Update(ctx, f.os, c.ID, UpdateRequest{Token: &wrong}); func() bool { fl, _ := fieldOf(err); return fl != "token" }() {
		t.Fatalf("wrong token: %v", err)
	}
	spaced := "has space"
	if _, err := f.m.Update(ctx, f.os, c.ID, UpdateRequest{Token: &spaced}); func() bool { fl, _ := fieldOf(err); return fl != "token" }() {
		t.Fatalf("spaced token: %v", err)
	}
	if got, _ := f.os.GitConnection(ctx, c.ID); got.TokenLast4 != "test" {
		t.Fatalf("a refused token replaced the old one: %+v", got)
	}

	// Rotation: validated against the instance, sealed again, same webhook secret.
	f.gl.Token, f.gl.Username, f.gl.ExpiresAt = "glpat-rotated-9999", "rotated-bot", "2032-01-01"
	rot := " glpat-rotated-9999 "
	u, err = f.m.Update(ctx, f.os, c.ID, UpdateRequest{Token: &rot})
	if err != nil {
		t.Fatal(err)
	}
	if u.TokenLast4 != "9999" || u.Account != "rotated-bot" || u.TokenExpiresAt.IsZero() || u.Name != "Renamed" || u.Status != "ok" {
		t.Fatalf("rotated %+v", u)
	}
	got, _ := f.os.GitConnection(ctx, c.ID)
	tok, err := f.m.token(ctx, got)
	if err != nil || tok != "glpat-rotated-9999" {
		t.Fatalf("stored token %q %v", tok, err)
	}
	if s, _ := f.m.webhookSecret(ctx, got); s != oldSecret || !bytes.Equal(got.WebhookCipher, oldWebhook) {
		t.Fatalf("webhook secret changed on rotation")
	}
	// Rotation clears an error status.
	got.Status, got.Problem = "error", "the instance refused the access token; replace it"
	if err := f.os.UpdateGitConnection(ctx, got); err != nil {
		t.Fatal(err)
	}
	if u, err = f.m.Update(ctx, f.os, c.ID, UpdateRequest{Token: &rot}); err != nil || u.Status != "ok" || u.Problem != "" {
		t.Fatalf("status after rotation %+v %v", u, err)
	}
	// Another org's id is not found.
	other := f.db.Org(f.newOrg("b"))
	if _, err := f.m.Update(ctx, other, c.ID, UpdateRequest{Name: &name}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org update: %v", err)
	}
}

func TestTrustedHosts(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	if got, err := f.m.TrustedHosts(ctx); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("initial %#v %v", got, err)
	}
	got, err := f.m.SetTrustedHosts(ctx, []string{"GitLab.Example.com", " gitlab.example.com:443 ", "Git.Example.com:8443", "[::1]", "10.0.0.5", "git.example.com:8443"})
	want := []string{"gitlab.example.com:443", "git.example.com:8443", "[::1]:443", "10.0.0.5:443"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("normalized %v %v, want %v", got, err, want)
	}
	if back, err := f.m.TrustedHosts(ctx); err != nil || !slices.Equal(back, want) {
		t.Fatalf("round trip %v %v", back, err)
	}
	if !f.m.trusted(ctx, "https://GitLab.example.com") || !f.m.trusted(ctx, "https://git.example.com:8443") ||
		f.m.trusted(ctx, "https://git.example.com") || f.m.trusted(ctx, "https://evil.example.com") {
		t.Fatal("trusted() disagrees with the list")
	}
	for _, junk := range []string{"", "  ", "a/b", "user@host", "host name", "http://host", "host?x", "host#x", ":80", "host:"} {
		if _, err := f.m.SetTrustedHosts(ctx, []string{"ok.example.com", junk}); func() bool { fl, _ := fieldOf(err); return fl != "hosts" }() {
			t.Errorf("junk %q accepted: %v", junk, err)
		}
	}
	if back, _ := f.m.TrustedHosts(ctx); !slices.Equal(back, want) {
		t.Fatalf("a refused update changed the list: %v", back)
	}
	// The limit is 100 distinct entries; duplicates still count against the input length.
	var hundred []string
	for i := range 100 {
		hundred = append(hundred, fmt.Sprintf("h%d.example.com", i))
	}
	if out, err := f.m.SetTrustedHosts(ctx, hundred); err != nil || len(out) != 100 {
		t.Fatalf("100 hosts: %d %v", len(out), err)
	}
	if _, err := f.m.SetTrustedHosts(ctx, append(hundred, "h100.example.com")); func() bool { fl, _ := fieldOf(err); return fl != "hosts" }() {
		t.Fatalf("101 hosts: %v", err)
	}
	if out, err := f.m.SetTrustedHosts(ctx, nil); err != nil || out == nil || len(out) != 0 {
		t.Fatalf("clear %#v %v", out, err)
	}
}

func TestPrivateButNotLocal(t *testing.T) {
	for addr, want := range map[string]bool{
		"10.200.201.202:443":          true,
		"172.30.31.32:3000":           true,
		"192.168.250.251:80":          true,
		"100.64.0.7:443":              true, // CGNAT / Headscale mesh
		"[fd12:3456:789a::1]:443":     true,
		"[::ffff:10.200.201.202]:443": true,
		"127.0.0.1:443":               false,
		"[::1]:443":                   false,
		"169.254.169.254:80":          false, // metadata
		"[fe80::1]:443":               false,
		"8.8.8.8:443":                 false,
		"0.0.0.0:443":                 false,
		"not-an-ip:443":               false,
		"10.200.201.202":              false, // no port
	} {
		if got := privateButNotLocal(addr); got != want {
			t.Errorf("privateButNotLocal(%q) = %v, want %v", addr, got, want)
		}
	}
}

// dial runs the client's dialer; the connection is refused (or times out) by the network when
// the guard lets it through, and by ErrPrivateAddress when it does not.
func dial(t *testing.T, m *Manager, trustedHost, addr string) error {
	t.Helper()
	tr := m.httpClient(trustedHost).Transport.(*http.Transport)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := tr.DialContext(ctx, "tcp", addr)
	if err == nil {
		c.Close()
	}
	return err
}

func TestHTTPClientAddressGuard(t *testing.T) {
	f := newFx(t, func(c *Config) { c.AllowPrivate = false; c.Timeout = 300 * time.Millisecond })
	const private, loopback, link = "10.200.201.202:443", "127.0.0.1:443", "169.254.169.254:80"
	refused := func(err error) bool {
		return err != nil && (errors.Is(err, outbound.ErrPrivateAddress) || strings.Contains(err.Error(), outbound.ErrPrivateAddress.Error()))
	}
	for _, tc := range []struct {
		name, trusted, addr string
		blocked             bool
	}{
		{"untrusted private", "", private, true},
		{"untrusted loopback", "", loopback, true},
		{"untrusted link-local", "", link, true},
		{"trusted private", private, private, false},
		{"trusted case-insensitive", strings.ToUpper(private), private, false},
		{"trusted loopback", loopback, loopback, true},
		{"trusted link-local", link, link, true},
		{"another trusted host does not help", "10.200.201.203:443", private, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := dial(t, f.m, tc.trusted, tc.addr)
			if refused(err) != tc.blocked {
				t.Fatalf("dial %s (trusted %q): %v; blocked want %v", tc.addr, tc.trusted, err, tc.blocked)
			}
		})
	}
	// The trusted private address is only unreachable here (no such host), not refused.
	if err := dial(t, f.m, private, private); refused(err) {
		t.Fatalf("trusted private host refused: %v", err)
	}
	// Redirects are never followed.
	hc := f.m.httpClient("")
	if err := hc.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v", err)
	}
	if hc.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("the client uses a proxy")
	}
	// With AllowPrivate the guard is off: a loopback fake is reachable.
	g := newFx(t)
	if err := dial(t, g.m, "", strings.TrimPrefix(g.gl.URL, "http://")); err != nil {
		t.Fatalf("AllowPrivate dial: %v", err)
	}
}

// The real client factory refuses a loopback instance at its first request when the guard is on.
func TestRealClientRefusesLoopback(t *testing.T) {
	f := newFx(t, func(c *Config) { c.AllowPrivate = false; c.NewClient = nil })
	cl, err := f.m.client(context.Background(), core.GitProviderGitLab, "https://"+strings.TrimPrefix(f.gl.URL, "http://"), glTok)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.m.validate(context.Background(), cl)
	if field, _ := fieldOf(err); field != "base_url" {
		t.Fatalf("validate against a loopback instance: %v", err)
	}
	if _, err := f.m.client(context.Background(), "svn", glBase, glTok); func() bool { fl, _ := fieldOf(err); return fl != "provider" }() {
		t.Fatalf("unknown provider: %v", err)
	}
}

type nextFake struct {
	mu    sync.Mutex
	calls []string
}

func (n *nextFake) rec(s string) { n.mu.Lock(); n.calls = append(n.calls, s); n.mu.Unlock() }
func (n *nextFake) GitToken(_ context.Context, svc *core.Service) (string, error) {
	n.rec("token:" + svc.Slug)
	return "next-token", nil
}
func (n *nextFake) GitClone(_ context.Context, svc *core.Service) (string, string, error) {
	n.rec("clone:" + svc.Slug)
	return "https://github.com/next/repo.git", "next-token", nil
}
func (n *nextFake) BranchHead(_ context.Context, _ store.OrgStore, svc *core.Service) (string, error) {
	n.rec("head:" + svc.Slug)
	return "next-head", nil
}

func TestClonesGitClone(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "trunk", Admin: true, Branches: map[string]string{"trunk": sha2}})
	gl, gt := f.glConn(), f.gtConn()
	next := &nextFake{}
	cl := Clones{M: f.m, Next: next}

	glSvc := f.service("gl", core.Source{Type: core.SourceGit, RepoURL: "https://attacker.example/stored.git", GitConnectionID: gl.ID, GitRepoID: 55, Branch: "main"})
	gtSvc := f.service("gt", core.Source{Type: core.SourceGit, RepoURL: "https://attacker.example/stored2.git", GitConnectionID: gt.ID, GitRepoID: 7})
	plain := f.service("plain", core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/plain.git", GitHubRepoID: 12})

	url, tok, err := cl.GitClone(ctx, glSvc)
	if err != nil || url != "https://gitlab.example/acme/web.git" || tok != glTok {
		t.Fatalf("gitlab clone: %q %q %v (the stored repo_url must not be used)", url, tok, err)
	}
	url, tok, err = cl.GitClone(ctx, gtSvc)
	if err != nil || url != "https://git.example/acme/api.git" || tok != gtTok {
		t.Fatalf("gitea clone: %q %q %v", url, tok, err)
	}
	if tok, err := cl.GitToken(ctx, glSvc); err != nil || tok != glTok {
		t.Fatalf("GitToken %q %v", tok, err)
	}
	if len(next.calls) != 0 {
		t.Fatalf("connection services reached Next: %v", next.calls)
	}

	url, tok, err = cl.GitClone(ctx, plain)
	if err != nil || url != "https://github.com/next/repo.git" || tok != "next-token" {
		t.Fatalf("non-connection clone %q %q %v", url, tok, err)
	}
	if tok, _ := cl.GitToken(ctx, plain); tok != "next-token" {
		t.Fatalf("non-connection token %q", tok)
	}
	if h, err := cl.BranchHead(ctx, f.os, plain); err != nil || h != "next-head" {
		t.Fatalf("non-connection head %q %v", h, err)
	}
	if !slices.Equal(next.calls, []string{"clone:plain", "token:plain", "head:plain"}) {
		t.Fatalf("Next calls %v", next.calls)
	}

	// Branch heads: the service's branch, else the repository's default branch.
	f.gl.SetBranch(55, "main", sha1)
	if h, err := cl.BranchHead(ctx, f.os, glSvc); err != nil || h != sha1 {
		t.Fatalf("gitlab head %q %v", h, err)
	}
	if h, err := cl.BranchHead(ctx, f.os, gtSvc); err != nil || h != sha2 {
		t.Fatalf("gitea default-branch head %q %v", h, err)
	}

	// A repository the token can no longer reach.
	gone := *glSvc
	gone.Source.GitRepoID = 999
	if _, _, err := cl.GitClone(ctx, &gone); err == nil || !strings.Contains(err.Error(), "can no longer reach") {
		t.Fatalf("missing repo: %v", err)
	}
	// A service of another org naming this org's connection: the connection is not found there.
	xsvc := *gtSvc
	xsvc.OrgID = f.newOrg("c")
	if _, _, err := cl.GitClone(ctx, &xsvc); err == nil || !strings.Contains(err.Error(), "was removed") {
		t.Fatalf("a service of another org used the connection: %v", err)
	}

	// A removed connection.
	if err := f.m.Disconnect(ctx, f.os, gl.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cl.GitClone(ctx, glSvc); err == nil || !strings.Contains(err.Error(), "was removed") {
		t.Fatalf("removed connection: %v", err)
	}
	// An expired token marks the connection.
	f.gt.Token = "rotated-elsewhere"
	if _, _, err := cl.GitClone(ctx, gtSvc); err == nil || !strings.Contains(err.Error(), "gitea") {
		t.Fatalf("revoked token: %v", err)
	}
	if got, _ := f.os.GitConnection(ctx, gt.ID); got.Status != "error" || got.Problem == "" {
		t.Fatalf("connection not marked: %+v", got)
	}
}

// The clone URL comes from the instance's answer, and a different host is refused.
func TestClonesRefuseForeignCloneHost(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	// A connection whose recorded base is another host than the fake's clone URLs.
	c, err := f.m.Connect(ctx, f.os, ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: "https://other.example", Token: glTok}, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	svc := f.service("s", core.Source{Type: core.SourceGit, GitConnectionID: c.ID, GitRepoID: 55})
	if _, _, err := (Clones{M: f.m, Next: &nextFake{}}).GitClone(ctx, svc); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("clone URL on another host: %v", err)
	}
	if _, _, err := f.m.ResolveRepo(ctx, f.os, c.ID, 55); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("ResolveRepo with a clone URL on another host: %v", err)
	}
}

func TestClonesGitCloneHints(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "main"})
	gl, gt := f.glConn(), f.gtConn()
	cl := Clones{M: f.m, Next: &nextFake{}}
	glSvc := f.service("gl", core.Source{Type: core.SourceGit, GitConnectionID: gl.ID, GitRepoID: 55})
	gtSvc := f.service("gt", core.Source{Type: core.SourceGit, GitConnectionID: gt.ID, GitRepoID: 7})
	plain := f.service("plain", core.Source{Type: core.SourceGit, RepoURL: "https://github.com/a/b.git", GitHubRepoID: 12})

	pr := func(conn string, repo int64, n int) *core.Environment {
		return &core.Environment{Kind: core.EnvPreview, PRNumber: n, PRRepoID: repo, PRConnectionID: conn}
	}
	check := func(name string, svc *core.Service, env *core.Environment, wantFetch, wantPrivate string) {
		t.Helper()
		fetch, private := cl.GitCloneHints(ctx, svc, env)
		if fetch != wantFetch || private != wantPrivate {
			t.Errorf("%s: (%q, %q), want (%q, %q)", name, fetch, private, wantFetch, wantPrivate)
		}
	}
	check("gitlab MR", glSvc, pr(gl.ID, 55, 3), "refs/merge-requests/3/head", "")
	check("gitea PR", gtSvc, pr(gt.ID, 7, 9), "refs/pull/9/head", "")
	check("other repository's PR", glSvc, pr(gl.ID, 56, 3), "", "")
	check("other connection's PR", glSvc, pr(gt.ID, 55, 3), "", "")
	check("github PR (no connection) on the same repo id", glSvc, pr("", 55, 3), "", "")
	check("no number", glSvc, pr(gl.ID, 55, 0), "", "")
	check("production", glSvc, &core.Environment{Kind: core.EnvProduction, PRNumber: 3, PRRepoID: 55, PRConnectionID: gl.ID}, "", "")
	check("nil env", glSvc, nil, "", "")
	check("not a connection service", plain, pr("", 12, 3), "", "")

	// Trusted: the agent may reach that host (without the default port).
	if _, err := f.m.SetTrustedHosts(ctx, []string{"gitlab.example", "git.example:8443"}); err != nil {
		t.Fatal(err)
	}
	check("trusted gitlab", glSvc, pr(gl.ID, 55, 3), "refs/merge-requests/3/head", "gitlab.example")
	check("trusted, no env", glSvc, nil, "", "gitlab.example")
	check("another port is another host", gtSvc, pr(gt.ID, 7, 9), "refs/pull/9/head", "")
	if _, err := f.m.SetTrustedHosts(ctx, []string{"git.example"}); err != nil {
		t.Fatal(err)
	}
	check("trusted gitea", gtSvc, nil, "", "git.example")
	// A deleted connection yields no hints.
	if err := f.m.Disconnect(ctx, f.os, gl.ID); err != nil {
		t.Fatal(err)
	}
	check("deleted connection", glSvc, pr(gl.ID, 55, 3), "", "")
}

func TestEnsureAndReleaseHook(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	c := f.glConn()
	conn, repo, err := f.m.ResolveRepo(ctx, f.os, c.ID, 55)
	if err != nil || conn.ID != c.ID || repo.FullName != "acme/web" || repo.CloneURL != "https://gitlab.example/acme/web.git" || repo.DefaultBranch != "main" {
		t.Fatalf("ResolveRepo %+v %+v %v", conn, repo, err)
	}
	if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil {
		t.Fatal(err)
	}
	hooks := f.gl.Hooks()
	secret, _ := f.m.webhookSecret(ctx, c)
	if len(hooks) != 1 || hooks[0].Project != 55 || hooks[0].URL != "https://panel.test/api/v1/git/webhook/"+c.ID || hooks[0].Token != secret ||
		!hooks[0].Push || !hooks[0].MergeRequests || !hooks[0].SSLVerified {
		t.Fatalf("hooks %+v (secret %q)", hooks, secret)
	}
	row, err := f.os.GitRepoHook(ctx, c.ID, 55)
	if err != nil || row.HookID != hooks[0].ID {
		t.Fatalf("hook row %+v %v", row, err)
	}
	// Idempotent: no second hook on the instance.
	for range 2 {
		if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.gl.Hooks()); n != 1 {
		t.Fatalf("%d hooks after repeated EnsureHook", n)
	}

	// Two services share the repository: the hook stays until the last one is gone.
	a := f.service("a", core.Source{Type: core.SourceGit, GitConnectionID: c.ID, GitRepoID: 55})
	b := f.service("b", core.Source{Type: core.SourceGit, GitConnectionID: c.ID, GitRepoID: 55})
	ref := core.RepoRef{Connection: c.ID, ID: 55}
	f.m.ReleaseHook(ctx, f.os, ref)
	if len(f.gl.Hooks()) != 1 {
		t.Fatal("hook removed while services use the repository")
	}
	if err := f.os.DeleteService(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	f.m.ReleaseHook(ctx, f.os, ref)
	if len(f.gl.Hooks()) != 1 {
		t.Fatal("hook removed while one service still uses the repository")
	}
	if err := f.os.DeleteService(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	f.m.ReleaseHook(ctx, f.os, ref)
	if len(f.gl.Hooks()) != 0 {
		t.Fatalf("hook left on the instance: %+v", f.gl.Hooks())
	}
	if _, err := f.os.GitRepoHook(ctx, c.ID, 55); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("hook row left: %v", err)
	}
	// Releasing again, or an empty ref, is harmless.
	f.m.ReleaseHook(ctx, f.os, ref)
	f.m.ReleaseHook(ctx, f.os, core.RepoRef{})
	f.m.ReleaseHook(ctx, f.os, core.RepoRef{Connection: c.ID})

	// The hook can be created again afterwards.
	if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil || len(f.gl.Hooks()) != 1 {
		t.Fatalf("re-ensure: %v %+v", err, f.gl.Hooks())
	}
}

func TestEnsureHookFailureIsReportedAndRetried(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	c := f.glConn()
	conn, repo, err := f.m.ResolveRepo(ctx, f.os, c.ID, 55)
	if err != nil {
		t.Fatal(err)
	}
	f.gl.FailNext("POST /projects/55/hooks", 403, "forbidden", 1)
	if err := f.m.EnsureHook(ctx, f.os, conn, repo); !errors.Is(err, gitprovider.ErrForbidden) {
		t.Fatalf("hook refused: %v", err)
	}
	if _, err := f.os.GitRepoHook(ctx, c.ID, 55); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("a failed hook was recorded: %v", err)
	}
	if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil || len(f.gl.Hooks()) != 1 {
		t.Fatalf("retry: %v %+v", err, f.gl.Hooks())
	}
}

func TestResolveRepoRefusals(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	c := f.glConn()
	for _, tc := range []struct {
		name  string
		conn  string
		repo  int64
		field string
	}{
		{"unknown connection", "gcn_aaaaaaaaaaaaaaaaaaaa", 55, "source.git_connection_id"},
		{"no repository", c.ID, 0, "source.git_repo_id"},
		{"negative repository", c.ID, -1, "source.git_repo_id"},
		{"repository the token cannot reach", c.ID, 999, "source.git_repo_id"},
	} {
		if _, _, err := f.m.ResolveRepo(ctx, f.os, tc.conn, tc.repo); func() bool { fl, _ := fieldOf(err); return fl != tc.field }() {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// Another org's connection is "no such connection", not forbidden.
	other := f.db.Org(f.newOrg("b"))
	_, _, err := f.m.ResolveRepo(ctx, other, c.ID, 55)
	if field, msg := fieldOf(err); field != "source.git_connection_id" || !strings.Contains(msg, "no such") {
		t.Fatalf("cross-org ResolveRepo: %v", err)
	}
	if _, err := f.m.Repos(ctx, other, c.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org Repos: %v", err)
	}
	if err := f.m.Disconnect(ctx, other, c.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org Disconnect: %v", err)
	}
	if _, err := f.os.GitConnection(ctx, c.ID); err != nil {
		t.Fatalf("a cross-org Disconnect removed the connection: %v", err)
	}
	// Repos lists what the token reaches.
	repos, err := f.m.Repos(ctx, f.os, c.ID)
	if err != nil || len(repos) != 1 || repos[0].ID != 55 {
		t.Fatalf("repos %+v %v", repos, err)
	}
}

func TestDisconnect(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	f.glRepo(56, "acme/api")
	c := f.glConn()
	svc := f.service("web", core.Source{Type: core.SourceGit, RepoURL: "https://gitlab.example/acme/web.git", GitConnectionID: c.ID, GitRepoID: 55})
	for _, id := range []int64{55, 56} {
		conn, repo, err := f.m.ResolveRepo(ctx, f.os, c.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.gl.Hooks()) != 2 {
		t.Fatalf("setup hooks %+v", f.gl.Hooks())
	}
	// Best effort: one hook that cannot be removed does not keep the connection.
	f.gl.FailNext("DELETE /projects/56/hooks", 500, "boom", 1)
	if err := f.m.Disconnect(ctx, f.os, c.ID); err != nil {
		t.Fatal(err)
	}
	if hooks := f.gl.Hooks(); len(hooks) != 1 || hooks[0].Project != 56 {
		t.Fatalf("hooks after disconnect %+v", hooks)
	}
	if _, err := f.os.GitConnection(ctx, c.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("connection left: %v", err)
	}
	if hs, _ := f.os.GitRepoHooks(ctx, c.ID); len(hs) != 0 {
		t.Fatalf("hook rows left: %+v", hs)
	}
	got, err := f.os.Service(ctx, svc.ID)
	if err != nil || got.Source.GitConnectionID != "" || got.Source.RepoURL != "https://gitlab.example/acme/web.git" {
		t.Fatalf("service after disconnect: %+v %v", got.Source, err)
	}
	if err := f.m.Disconnect(ctx, f.os, c.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second disconnect: %v", err)
	}
	// A token the instance already revoked does not block removal either.
	d := f.gtConn()
	f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "main"})
	conn, repo, _ := f.m.ResolveRepo(ctx, f.os, d.ID, 7)
	if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil {
		t.Fatal(err)
	}
	f.gt.Token = "revoked"
	if err := f.m.Disconnect(ctx, f.os, d.ID); err != nil {
		t.Fatalf("disconnect with a revoked token: %v", err)
	}
}

func TestForgeFeedback(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "main"})
	gl, gt := f.glConn(), f.gtConn()
	glRef, gtRef := core.RepoRef{Connection: gl.ID, ID: 55}, core.RepoRef{Connection: gt.ID, ID: 7}

	st := gitprovider.CommitStatus{State: "success", Description: "Deployed", Context: "berth/web/production", TargetURL: "https://app.example"}
	if err := f.m.SetStatus(ctx, f.orgID, glRef, sha1, st); err != nil {
		t.Fatal(err)
	}
	if got := f.gl.Statuses(); len(got) != 1 || got[0].Project != 55 || got[0].SHA != sha1 || got[0].State != "success" || got[0].Name != "berth/web/production" {
		t.Fatalf("gitlab statuses %+v", got)
	}
	if err := f.m.SetStatus(ctx, f.orgID, gtRef, sha2, st); err != nil {
		t.Fatal(err)
	}
	if got := f.gt.Statuses(); len(got) != 1 || got[0].Repo != "acme/api" || got[0].SHA != sha2 || got[0].State != "success" || got[0].Context != "berth/web/production" {
		t.Fatalf("gitea statuses %+v", got)
	}

	id, err := f.m.UpsertComment(ctx, f.orgID, glRef, 3, 0, "first")
	if err != nil || id == 0 {
		t.Fatalf("gitlab comment %d %v", id, err)
	}
	if id2, err := f.m.UpsertComment(ctx, f.orgID, glRef, 3, id, "second"); err != nil || id2 != id {
		t.Fatalf("gitlab edit %d %v", id2, err)
	}
	if notes := f.gl.Notes(); len(notes) != 1 || notes[0].Project != 55 || notes[0].IID != 3 || notes[0].Body != "second" || notes[0].Edits != 1 {
		t.Fatalf("gitlab notes %+v", notes)
	}
	gid, err := f.m.UpsertComment(ctx, f.orgID, gtRef, 9, 0, "hello")
	if err != nil || gid == 0 {
		t.Fatalf("gitea comment %d %v", gid, err)
	}
	if cs := f.gt.Comments(); len(cs) != 1 || cs[0].Repo != "acme/api" || cs[0].Number != 9 || cs[0].Body != "hello" {
		t.Fatalf("gitea comments %+v", cs)
	}
	// A comment a person deleted is created again.
	f.gt.DeleteComment(gid)
	if nid, err := f.m.UpsertComment(ctx, f.orgID, gtRef, 9, gid, "again"); err != nil || nid == 0 || nid == gid {
		t.Fatalf("recreate %d %v", nid, err)
	}

	// Another org's id never reaches the connection.
	otherOrg := f.newOrg("b")
	nStatuses, nNotes := len(f.gl.Statuses()), len(f.gl.Notes())
	if err := f.m.SetStatus(ctx, otherOrg, glRef, sha2, st); err != nil {
		t.Fatalf("cross-org status: %v", err)
	}
	if cid, err := f.m.UpsertComment(ctx, otherOrg, glRef, 4, 17, "x"); err != nil || cid != 17 {
		t.Fatalf("cross-org comment %d %v", cid, err)
	}
	if len(f.gl.Statuses()) != nStatuses || len(f.gl.Notes()) != nNotes {
		t.Fatal("another org's feedback reached the connection")
	}

	// A repository that is gone: dropped, not retried forever.
	if err := f.m.SetStatus(ctx, f.orgID, core.RepoRef{Connection: gl.ID, ID: 999}, sha1, st); err != nil {
		t.Fatalf("missing repo status: %v", err)
	}
	// A server error is an error (the outbox retries it).
	f.gl.FailNext("POST /projects/55/statuses", 500, "boom", 1)
	if err := f.m.SetStatus(ctx, f.orgID, glRef, sha2, st); err == nil {
		t.Fatal("a 500 was swallowed")
	}

	// A deleted connection: feedback is a no-op without error.
	if err := f.m.Disconnect(ctx, f.os, gl.ID); err != nil {
		t.Fatal(err)
	}
	nStatuses, nNotes = len(f.gl.Statuses()), len(f.gl.Notes())
	if err := f.m.SetStatus(ctx, f.orgID, glRef, sha2, gitprovider.CommitStatus{State: "failure", Context: "berth/web/production"}); err != nil {
		t.Fatalf("status after disconnect: %v", err)
	}
	if cid, err := f.m.UpsertComment(ctx, f.orgID, glRef, 3, id, "late"); err != nil || cid != id {
		t.Fatalf("comment after disconnect: %d %v", cid, err)
	}
	if len(f.gl.Statuses()) != nStatuses || len(f.gl.Notes()) != nNotes {
		t.Fatal("feedback reached an instance after the connection was deleted")
	}
	if n := f.gl.Notes(); n[0].Body != "second" {
		t.Fatalf("note edited after disconnect: %+v", n)
	}
}

func TestWebhookURL(t *testing.T) {
	m := New(Config{PanelURL: func() string { return "https://panel.test/" }})
	if got := m.WebhookURL("gcn_abc"); got != "https://panel.test/api/v1/git/webhook/gcn_abc" {
		t.Fatalf("WebhookURL %q", got)
	}
	if got := ConnectionFromPath("/api/v1/git/webhook/gcn_abc/"); got != "gcn_abc" {
		t.Fatalf("ConnectionFromPath %q", got)
	}
	if got := New(Config{}).WebhookURL("x"); got != "/api/v1/git/webhook/x" {
		t.Fatalf("no panel url: %q", got)
	}
}

// A GitLab build gets a read-only project deploy token minted for it and revoked afterwards,
// never the connection token; Gitea (no such credential) and a GitLab that refuses to mint one
// fall back to GitClone.
func TestClonesGitBuildCredentials(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "main", Admin: true})
	gl, gt := f.glConn(), f.gtConn()
	cl := Clones{M: f.m, Next: &nextFake{}}
	glSvc := f.service("gl", core.Source{Type: core.SourceGit, RepoURL: "https://attacker.example/x.git", GitConnectionID: gl.ID, GitRepoID: 55, Branch: "main"})
	gtSvc := f.service("gt", core.Source{Type: core.SourceGit, GitConnectionID: gt.ID, GitRepoID: 7})
	plain := f.service("plain", core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/plain.git"})

	url, user, tok, release, ok, err := cl.GitBuildCredentials(ctx, glSvc, "dep_1")
	if err != nil || !ok || release == nil {
		t.Fatalf("gitlab: ok=%v err=%v", ok, err)
	}
	if url != "https://gitlab.example/acme/web.git" || tok == glTok || tok == "" || !strings.HasPrefix(user, "gitlab+deploy-token-") {
		t.Fatalf("gitlab credentials %q %q %q", url, user, tok)
	}
	dts := f.gl.DeployTokens()
	if len(dts) != 1 || dts[0].Project != 55 || dts[0].Name != "berth-dep_1" || !slices.Equal(dts[0].Scopes, []string{"read_repository"}) {
		t.Fatalf("deploy tokens %+v", dts)
	}
	exp, err := time.Parse(time.RFC3339, dts[0].ExpiresAt)
	if err != nil || time.Until(exp) > DeployTokenTTL || time.Until(exp) < DeployTokenTTL-time.Minute {
		t.Fatalf("deploy token expiry %q %v", dts[0].ExpiresAt, err)
	}
	release()
	if dts := f.gl.DeployTokens(); len(dts) != 0 {
		t.Fatalf("deploy token not revoked: %+v", dts)
	}

	// Gitea has no per-build credential: the connection token, resolved once here.
	if url, user, tok, release, ok, err := cl.GitBuildCredentials(ctx, gtSvc, "dep_2"); !ok || err != nil || release != nil ||
		user != "" || tok != gtTok || url != "https://git.example/acme/api.git" {
		t.Fatalf("gitea: %q %q %q ok=%v err=%v", url, user, tok, ok, err)
	}
	// Not a connection service: left to the next source.
	if _, _, _, release, ok, err := cl.GitBuildCredentials(ctx, plain, "dep_2"); ok || err != nil || release != nil {
		t.Fatalf("github: ok=%v err=%v", ok, err)
	}

	// GitLab refuses (not Maintainer): the build falls back to the connection token.
	f.gl.FailNext("POST /projects/55/deploy_tokens", 403, `{"message":"403 Forbidden"}`, 1)
	url, user, tok, release, ok, err = cl.GitBuildCredentials(ctx, glSvc, "dep_3")
	if !ok || err != nil || release != nil || user != "" || tok != glTok || url != "https://gitlab.example/acme/web.git" {
		t.Fatalf("refused mint: %q %q %q ok=%v err=%v", url, user, tok, ok, err)
	}
}

// A repository the token can no longer see: its hook is unreachable, so the row is forgotten
// (a later reconnect then creates a new hook instead of trusting a stale row). The per-repo
// lock map is empty once nobody holds a lock.
func TestReleaseHookOfAnUnreachableRepository(t *testing.T) {
	f := newFx(t)
	ctx := context.Background()
	f.glRepo(55, "acme/web")
	c := f.glConn()
	conn, repo, err := f.m.ResolveRepo(ctx, f.os, c.ID, 55)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil {
		t.Fatal(err)
	}
	f.gl.FailNext("GET /projects/55", 404, `{"message":"404 Project Not Found"}`, 1)
	f.m.ReleaseHook(ctx, f.os, core.RepoRef{Connection: c.ID, ID: 55})
	if _, err := f.os.GitRepoHook(ctx, c.ID, 55); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("the row of an unreachable repository was kept: %v", err)
	}
	// Any other failure keeps the row for Disconnect to retry.
	if err := f.m.EnsureHook(ctx, f.os, conn, repo); err != nil {
		t.Fatal(err)
	}
	f.gl.FailNext("GET /projects/55", 502, `{"message":"bad gateway"}`, 1)
	f.m.ReleaseHook(ctx, f.os, core.RepoRef{Connection: c.ID, ID: 55})
	if _, err := f.os.GitRepoHook(ctx, c.ID, 55); err != nil {
		t.Fatalf("the row was dropped on a transient failure: %v", err)
	}
	f.m.mu.Lock()
	n := len(f.m.hookLocks)
	f.m.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d hook locks left", n)
	}
}

func TestPrivateButNotLocalBlocksCloudMetadata(t *testing.T) {
	for _, addr := range []string{
		"100.100.100.200:80",
		"168.63.129.16:80",
		"169.254.169.254:80",
		"[fd00:ec2::254]:80",
		"127.0.0.1:8080",
	} {
		if privateButNotLocal(addr) {
			t.Fatalf("privateButNotLocal(%q) = true, want false", addr)
		}
	}
}
