// Package githubtest is a fake of the parts of GitHub the panel uses, for tests and for the
// devserver (web e2e). It verifies app JWTs (RS256, issuer) and installation tokens, and
// enforces token scoping: a token minted for some repository ids only works on those
// repositories.
//
// It also plays GitHub's browser pages of the three round trips, so a real browser can walk
// them: creating an app from a manifest (POST /settings/apps/new, then the conversion of the
// code), installing it (/apps/<slug>/installations/new, then the Setup URL) and authorizing a
// user (/login/oauth/authorize, the code exchange and GET /user/installations). API and web
// pages share one origin; give the App the same URL as APIURL and WebURL.
package githubtest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Repo is a repository of a fake installation.
type Repo struct {
	ID            int64
	FullName      string
	DefaultBranch string
	CloneURL      string // default https://github.com/<FullName>.git
}

// TokenRequest is one access_tokens call.
type TokenRequest struct {
	InstallationID int64
	RepositoryIDs  []int64
	Permissions    map[string]string
}

// Status is one commit status call.
type Status struct {
	Repo, SHA, State, Context, Description, TargetURL string
}

// Comment is a PR comment as the fake stores it.
type Comment struct {
	ID     int64
	Repo   string
	Number int
	Body   string
	Edits  int
}

// Pull is an open pull request of the fake: Repo is its base repository, HeadRepo the
// repository of its head branch (a fork when different).
type Pull struct {
	Repo     string
	Number   int
	Branch   string
	HeadRepo string
}

// Manifest is the app manifest the fake received (POST /settings/apps/new).
type Manifest struct {
	Name           string               `json:"name"`
	URL            string               `json:"url"`
	HookAttributes struct{ URL string } `json:"hook_attributes"`
	RedirectURL    string               `json:"redirect_url"`
	CallbackURLs   []string             `json:"callback_urls"`
	SetupURL       string               `json:"setup_url"`
	Public         bool                 `json:"public"`
	Permissions    map[string]string    `json:"default_permissions"`
	Events         []string             `json:"default_events"`
	// Owner is the organization of /organizations/<org>/settings/apps/new ("" for a user).
	Owner string `json:"-"`
}

type token struct {
	inst    int64
	repos   []int64 // empty: all repos of the installation
	perms   map[string]string
	expires time.Time
}

// Server is the fake. Fields are guarded by mu; use the accessor methods from tests.
type Server struct {
	// Server is set by New (an httptest server); NewHandler leaves it nil.
	*httptest.Server
	AppID int64
	Key   *rsa.PrivateKey
	// TokenTTL is the lifetime of minted tokens (default 1 h).
	TokenTTL time.Duration
	// Slug of the app the manifest flow creates (default "berth-test").
	Slug string
	// UserLogin is the GitHub user the browser pages act as (default "octocat").
	UserLogin string

	mu            sync.Mutex
	installs      map[int64]installation
	tokens        map[string]token
	tokenReqs     []TokenRequest
	statuses      []Status
	comments      map[int64]*Comment
	nextID        int64
	branches      map[string]string // "owner/name|branch" -> head sha
	pulls         []Pull
	nextDeploy    int64
	failNext      map[string]int // method+" "+path prefix -> number of 502 answers
	rateLimitNext int

	manifestCodes map[string]Manifest // code -> manifest (single use)
	manifest      *Manifest           // the app created
	clientID      string
	clientSecret  string
	webhookSecret string
	hookURL       string
	hookUpdates   int
	conversions   int
	oauthCodes    map[string]oauthCode
	userTokens    map[string]string         // ghu_ token -> user login
	userAccess    map[string]map[int64]bool // user login -> installation ids
	revoked       []string
	nextInstall   int64
}

type oauthCode struct {
	user, redirect string
}

type installation struct {
	login     string
	typ       string
	created   time.Time
	updated   time.Time
	repos     []Repo
	suspended bool
	selection string
	contents  *string
}

// SetContentsPermission changes the installation's contents grant (empty: no grant).
func (s *Server) SetContentsPermission(id int64, permission string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := s.installs[id]
	in.contents = &permission
	s.installs[id] = in
}

// New starts a fake with a fresh app key.
func New(t testing.TB) *Server {
	s, err := NewHandler(4242)
	if err != nil {
		t.Fatal(err)
	}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

// NewHandler returns a fake that is not listening (mount it, e.g. in the devserver).
func NewHandler(appID int64) (*Server, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return &Server{AppID: appID, Key: key, Slug: "berth-test", UserLogin: "octocat", installs: map[int64]installation{}, tokens: map[string]token{},
		comments: map[int64]*Comment{}, branches: map[string]string{}, nextID: 1000, failNext: map[string]int{},
		manifestCodes: map[string]Manifest{}, oauthCodes: map[string]oauthCode{}, userTokens: map[string]string{},
		userAccess: map[string]map[int64]bool{}, nextInstall: 5000}, nil
}

// AddInstallation registers an installation of the app with its repositories.
func (s *Server) AddInstallation(id int64, login string, created time.Time, repos ...Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installs[id] = installation{login: login, typ: "User", created: created, updated: created, repos: repos, selection: "selected"}
}

// SetAccountType sets the account type of an installation (User or Organization).
func (s *Server) SetAccountType(id int64, typ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := s.installs[id]
	in.typ = typ
	s.installs[id] = in
}

// SetSuspended suspends or unsuspends an installation (tokens are refused while suspended).
func (s *Server) SetSuspended(id int64, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in := s.installs[id]
	in.suspended = on
	s.installs[id] = in
}

// RemoveInstallation uninstalls the app from an account.
func (s *Server) RemoveInstallation(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.installs, id)
}

// GrantUser lets user access installations (GET /user/installations).
func (s *Server) GrantUser(user string, ids ...int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userAccess[user] == nil {
		s.userAccess[user] = map[int64]bool{}
	}
	for _, id := range ids {
		s.userAccess[user][id] = true
	}
}

// SetOAuthClient sets the app's OAuth client (normally the manifest conversion does) and its
// callback URLs.
func (s *Server) SetOAuthClient(id, secret string, callbacks ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clientID, s.clientSecret = id, secret
	if s.manifest == nil {
		s.manifest = &Manifest{Name: s.Slug}
	}
	s.manifest.CallbackURLs = callbacks
}

// OAuthCode issues an authorization code for user, as GitHub does after /login/oauth/authorize
// redirects to redirectURI.
func (s *Server) OAuthCode(user, redirectURI string) string {
	c := "oc_" + randHex(10)
	s.mu.Lock()
	s.oauthCodes[c] = oauthCode{user: user, redirect: redirectURI}
	s.mu.Unlock()
	return c
}

// ManifestCode registers m as created on GitHub and returns the code the redirect carries.
func (s *Server) ManifestCode(m Manifest) string {
	c := "mc_" + randHex(10)
	s.mu.Lock()
	s.manifestCodes[c] = m
	s.mu.Unlock()
	return c
}

// CreatedManifest is the manifest of the app converted last (nil: none).
func (s *Server) CreatedManifest() *Manifest {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.manifest == nil {
		return nil
	}
	m := *s.manifest
	return &m
}

// WebhookSecret of the converted app ("" before a conversion).
func (s *Server) WebhookSecret() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.webhookSecret
}

// HookURL is the app's webhook URL (from the manifest or PATCH /app/hook/config), and how
// many times it was patched.
func (s *Server) HookURL() (string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hookURL, s.hookUpdates
}

// Conversions counts successful manifest conversions.
func (s *Server) Conversions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversions
}

// Revoked lists the user tokens revoked through DELETE /applications/{client_id}/token.
func (s *Server) Revoked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.revoked...)
}

// LiveUserTokens counts user tokens not revoked.
func (s *Server) LiveUserTokens() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.userTokens)
}

// SetBranch sets the head commit of a branch (GET /repos/{repo}/branches/{branch}).
func (s *Server) SetBranch(fullName, branch, sha string) {
	s.mu.Lock()
	s.branches[fullName+"|"+branch] = sha
	s.mu.Unlock()
}

// AddPull registers an open pull request (GET /repos/{repo}/pulls).
func (s *Server) AddPull(p Pull) {
	s.mu.Lock()
	s.pulls = append(s.pulls, p)
	s.mu.Unlock()
}

// SetCloneURL overrides the clone_url GitHub reports for a repository (default
// https://github.com/<full name>.git).
func (s *Server) SetCloneURL(repoID int64, cloneURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, in := range s.installs {
		for i := range in.repos {
			if in.repos[i].ID == repoID {
				in.repos[i].CloneURL = cloneURL
			}
		}
		s.installs[id] = in
	}
}

// FailNext makes the next n calls whose "METHOD /path" starts with prefix answer 502.
func (s *Server) FailNext(prefix string, n int) {
	s.mu.Lock()
	s.failNext[prefix] = n
	s.mu.Unlock()
}

// RateLimitNext makes the next n calls answer 403 with X-RateLimit-Remaining: 0.
func (s *Server) RateLimitNext(n int) {
	s.mu.Lock()
	s.rateLimitNext = n
	s.mu.Unlock()
}

func (s *Server) TokenRequests() []TokenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TokenRequest(nil), s.tokenReqs...)
}

func (s *Server) Statuses() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Status(nil), s.statuses...)
}

// Comments returns the PR comments sorted by id.
func (s *Server) Comments() []Comment {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Comment
	for id := int64(0); id <= s.nextID; id++ {
		if c, ok := s.comments[id]; ok {
			out = append(out, *c)
		}
	}
	return out
}

// DeleteComment simulates a user deleting Berth's comment.
func (s *Server) DeleteComment(id int64) {
	s.mu.Lock()
	delete(s.comments, id)
	s.mu.Unlock()
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func msg(w http.ResponseWriter, status int, m string) {
	write(w, status, map[string]string{"message": m})
}

var (
	reToken      = regexp.MustCompile(`^/app/installations/(\d+)/access_tokens$`)
	reInst       = regexp.MustCompile(`^/app/installations/(\d+)$`)
	reStatus     = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/statuses/([0-9a-f]{40})$`)
	reComments   = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/issues/(\d+)/comments$`)
	reComment    = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/issues/comments/(\d+)$`)
	rePulls      = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/pulls$`)
	reDeploys    = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/deployments$`)
	reDeployStat = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/deployments/\d+/statuses$`)
	reBranch     = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/branches/(.+)$`)
	reConversion = regexp.MustCompile(`^/app-manifests/([A-Za-z0-9_-]+)/conversions$`)
	reRevoke     = regexp.MustCompile(`^/applications/([^/]+)/token$`)
	reNewApp     = regexp.MustCompile(`^(?:/organizations/([A-Za-z0-9-]+))?/settings/apps/new$`)
	reInstallNew = regexp.MustCompile(`^/apps/([a-z0-9-]+)/installations/new$`)
)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	for prefix, n := range s.failNext {
		if n > 0 && strings.HasPrefix(r.Method+" "+r.URL.Path, prefix) {
			s.failNext[prefix] = n - 1
			s.mu.Unlock()
			msg(w, http.StatusBadGateway, "temporary failure")
			return
		}
	}
	if s.rateLimitNext > 0 {
		s.rateLimitNext--
		s.mu.Unlock()
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(2*time.Second).Unix(), 10))
		msg(w, http.StatusForbidden, "API rate limit exceeded")
		return
	}
	s.mu.Unlock()

	p := r.URL.Path
	switch {
	// ---- browser pages ----
	case r.Method == http.MethodPost && reNewApp.MatchString(p):
		s.newAppPage(w, r, reNewApp.FindStringSubmatch(p)[1])
	case r.Method == http.MethodGet && reInstallNew.MatchString(p):
		s.installPage(w, r, reInstallNew.FindStringSubmatch(p)[1])
	case r.Method == http.MethodGet && p == "/__fake/install":
		s.installDone(w, r)
	case r.Method == http.MethodGet && p == "/login/oauth/authorize":
		s.authorizePage(w, r)
	case r.Method == http.MethodPost && p == "/login/oauth/access_token":
		s.accessToken(w, r)
	// ---- API ----
	case r.Method == http.MethodPost && reConversion.MatchString(p):
		s.convert(w, reConversion.FindStringSubmatch(p)[1])
	case r.Method == http.MethodPatch && p == "/app/hook/config":
		if !s.checkJWT(w, r) {
			return
		}
		var in struct {
			URL    string `json:"url"`
			Secret string `json:"secret"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		if in.URL != "" {
			s.hookURL = in.URL
		}
		if in.Secret != "" {
			s.webhookSecret = in.Secret
		}
		s.hookUpdates++
		s.mu.Unlock()
		write(w, 200, map[string]any{"url": in.URL, "content_type": "json"})
	case r.Method == http.MethodGet && p == "/user/installations":
		s.userInstallations(w, r)
	case r.Method == http.MethodDelete && reRevoke.MatchString(p):
		s.revoke(w, r, reRevoke.FindStringSubmatch(p)[1])
	case r.Method == http.MethodPost && reToken.MatchString(p):
		s.mintToken(w, r, id64(reToken.FindStringSubmatch(p)[1]))
	case r.Method == http.MethodGet && reInst.MatchString(p):
		if !s.checkJWT(w, r) {
			return
		}
		id := id64(reInst.FindStringSubmatch(p)[1])
		s.mu.Lock()
		in, ok := s.installs[id]
		s.mu.Unlock()
		if !ok {
			msg(w, http.StatusNotFound, "Not Found")
			return
		}
		write(w, 200, s.installationJSON(id, in))
	case r.Method == http.MethodGet && p == "/installation/repositories":
		tok, ok := s.checkToken(w, r, 0, "metadata")
		if !ok {
			return
		}
		s.mu.Lock()
		in := s.installs[tok.inst]
		s.mu.Unlock()
		list := []map[string]any{}
		for _, rp := range in.repos {
			if len(tok.repos) > 0 && !contains(tok.repos, rp.ID) {
				continue
			}
			clone := rp.CloneURL
			if clone == "" {
				clone = "https://github.com/" + rp.FullName + ".git"
			}
			list = append(list, map[string]any{"id": rp.ID, "full_name": rp.FullName, "default_branch": rp.DefaultBranch,
				"clone_url": clone, "html_url": "https://github.com/" + rp.FullName, "private": true})
		}
		write(w, 200, map[string]any{"total_count": len(list), "repositories": list})
	case r.Method == http.MethodGet && reBranch.MatchString(p):
		m := reBranch.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "contents"); !ok {
			return
		}
		s.mu.Lock()
		sha, ok := s.branches[m[1]+"|"+m[2]]
		s.mu.Unlock()
		if !ok {
			msg(w, http.StatusNotFound, "Branch not found")
			return
		}
		write(w, 200, map[string]any{"name": m[2], "commit": map[string]any{"sha": sha}})
	case r.Method == http.MethodPost && reStatus.MatchString(p):
		m := reStatus.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "statuses"); !ok {
			return
		}
		var in struct {
			State, Context, Description string
			TargetURL                   string `json:"target_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		s.statuses = append(s.statuses, Status{Repo: m[1], SHA: m[2], State: in.State, Context: in.Context, Description: in.Description, TargetURL: in.TargetURL})
		s.mu.Unlock()
		write(w, 201, map[string]any{"state": in.State})
	case r.Method == http.MethodGet && rePulls.MatchString(p):
		m := rePulls.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "pull_requests"); !ok {
			return
		}
		head := r.URL.Query().Get("head")
		out := []map[string]any{}
		s.mu.Lock()
		for _, pr := range s.pulls {
			owner, _, _ := strings.Cut(pr.HeadRepo, "/")
			if pr.Repo != m[1] || (head != "" && head != owner+":"+pr.Branch) {
				continue
			}
			out = append(out, map[string]any{"number": pr.Number, "state": "open",
				"head": map[string]any{"ref": pr.Branch, "repo": map[string]any{"id": s.repoIDLocked(pr.HeadRepo), "full_name": pr.HeadRepo}}})
		}
		s.mu.Unlock()
		write(w, 200, out)
	case r.Method == http.MethodGet && reComments.MatchString(p):
		m := reComments.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "pull_requests"); !ok {
			return
		}
		out := []map[string]any{}
		s.mu.Lock()
		for id := int64(0); id <= s.nextID; id++ {
			if c, ok := s.comments[id]; ok && c.Repo == m[1] && c.Number == int(id64(m[2])) {
				out = append(out, map[string]any{"id": c.ID, "body": c.Body, "performed_via_github_app": map[string]any{"id": s.AppID}})
			}
		}
		s.mu.Unlock()
		write(w, 200, out)
	case r.Method == http.MethodGet && reDeploys.MatchString(p):
		write(w, 200, []any{})
	case r.Method == http.MethodPost && reDeploys.MatchString(p):
		s.mu.Lock()
		s.nextDeploy++
		id := s.nextDeploy
		s.mu.Unlock()
		write(w, 201, map[string]any{"id": id})
	case r.Method == http.MethodPost && reDeployStat.MatchString(p):
		write(w, 201, map[string]any{})
	case r.Method == http.MethodPost && reComments.MatchString(p):
		m := reComments.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "pull_requests"); !ok {
			return
		}
		var in struct{ Body string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		s.nextID++
		c := &Comment{ID: s.nextID, Repo: m[1], Number: int(id64(m[2])), Body: in.Body}
		s.comments[c.ID] = c
		s.mu.Unlock()
		write(w, 201, map[string]any{"id": c.ID})
	case r.Method == http.MethodPatch && reComment.MatchString(p):
		m := reComment.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "pull_requests"); !ok {
			return
		}
		var in struct{ Body string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		c, ok := s.comments[id64(m[2])]
		if ok {
			c.Body = in.Body
			c.Edits++
		}
		s.mu.Unlock()
		if !ok {
			msg(w, http.StatusNotFound, "Not Found")
			return
		}
		write(w, 200, map[string]any{"id": c.ID})
	default:
		msg(w, http.StatusNotFound, "Not Found")
	}
}

func (s *Server) installationJSON(id int64, in installation) map[string]any {
	contents := "read"
	if in.contents != nil {
		contents = *in.contents
	}
	typ := in.typ
	if typ == "" {
		typ = "User"
	}
	sel := in.selection
	if sel == "" {
		sel = "selected"
	}
	html := "https://github.com/settings/installations/" + strconv.FormatInt(id, 10)
	if typ == "Organization" {
		html = "https://github.com/organizations/" + in.login + "/settings/installations/" + strconv.FormatInt(id, 10)
	}
	out := map[string]any{"id": id, "app_id": s.AppID, "account": map[string]string{"login": in.login, "type": typ},
		"repository_selection": sel, "html_url": html, "permissions": map[string]string{"contents": contents},
		"created_at": in.created.UTC().Format(time.RFC3339), "updated_at": in.updated.UTC().Format(time.RFC3339), "suspended_at": nil}
	if in.suspended {
		out["suspended_at"] = in.updated.UTC().Format(time.RFC3339)
	}
	return out
}

// ---- manifest flow ----

func page(w http.ResponseWriter, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>%s · Fake GitHub</title>
<style>body{font:15px system-ui;margin:40px auto;max-width:560px;color:#1f2328}a.btn{display:inline-block;background:#1f883d;color:#fff;padding:8px 16px;border-radius:6px;text-decoration:none;margin:4px 8px 4px 0}a.alt{background:#f6f8fa;color:#1f2328;border:1px solid #d0d7de}code{background:#f6f8fa;padding:2px 4px}</style>
</head><body><p>Fake GitHub (tests only)</p><h1>%s</h1>%s</body></html>`, html.EscapeString(title), html.EscapeString(title), body)
}

func (s *Server) newAppPage(w http.ResponseWriter, r *http.Request, org string) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", 400)
		return
	}
	var m Manifest
	if err := json.Unmarshal([]byte(r.PostForm.Get("manifest")), &m); err != nil || m.Name == "" || m.RedirectURL == "" {
		http.Error(w, "invalid manifest", 422)
		return
	}
	m.Owner = org
	code := s.ManifestCode(m)
	back := m.RedirectURL + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(r.URL.Query().Get("state"))
	owner := s.UserLogin
	if org != "" {
		owner = org
	}
	page(w, "Create GitHub App", fmt.Sprintf(`<p>Name: <code>%s</code> · owner: <code>%s</code> · public: <code>%v</code></p>
<p>Webhook: <code>%s</code></p><a class="btn" id="create-app" href="%s">Create GitHub App for %s</a>`,
		html.EscapeString(m.Name), html.EscapeString(owner), m.Public, html.EscapeString(m.HookAttributes.URL), html.EscapeString(back), html.EscapeString(owner)))
}

func (s *Server) convert(w http.ResponseWriter, code string) {
	s.mu.Lock()
	m, ok := s.manifestCodes[code]
	delete(s.manifestCodes, code)
	s.mu.Unlock()
	if !ok {
		msg(w, http.StatusNotFound, "Not Found")
		return
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(s.Key)})
	s.mu.Lock()
	s.manifest = &m
	s.clientID = "Iv1.fake" + randHex(4)
	s.clientSecret = "fake-client-secret-" + randHex(8)
	s.webhookSecret = "fake-webhook-secret-" + randHex(8)
	s.hookURL = m.HookAttributes.URL
	s.conversions++
	owner, typ := s.UserLogin, "User"
	if m.Owner != "" {
		owner, typ = m.Owner, "Organization"
	}
	out := map[string]any{"id": s.AppID, "slug": s.Slug, "name": m.Name, "html_url": "https://github.com/apps/" + s.Slug,
		"client_id": s.clientID, "client_secret": s.clientSecret, "webhook_secret": s.webhookSecret, "pem": string(pemKey),
		"owner": map[string]string{"login": owner, "type": typ}, "permissions": m.Permissions, "events": m.Events,
		"created_at": time.Now().UTC().Format(time.RFC3339)}
	s.mu.Unlock()
	write(w, 201, out)
}

// ---- install flow ----

func (s *Server) installPage(w http.ResponseWriter, r *http.Request, slug string) {
	s.mu.Lock()
	m := s.manifest
	s.mu.Unlock()
	if slug != s.Slug || m == nil || m.SetupURL == "" {
		http.Error(w, "no such app", 404)
		return
	}
	state := r.URL.Query().Get("state")
	link := func(login, typ string) string {
		q := url.Values{"login": {login}, "type": {typ}, "state": {state}}
		return "/__fake/install?" + q.Encode()
	}
	page(w, "Install "+slug, fmt.Sprintf(`<p>Where do you want to install %s?</p>
<a class="btn" id="install-user" href="%s">%s (personal)</a><a class="btn alt" id="install-org" href="%s">octo-org (organization)</a>`,
		html.EscapeString(slug), html.EscapeString(s.prefixed(r, link(s.UserLogin, "User"))), html.EscapeString(s.UserLogin), html.EscapeString(s.prefixed(r, link("octo-org", "Organization")))))
}

// prefixed keeps a mount prefix (the devserver serves the fake under one).
func (s *Server) prefixed(r *http.Request, p string) string {
	if pre := r.Header.Get("X-Fake-Prefix"); pre != "" {
		return pre + p
	}
	return p
}

// installDone creates the installation (with three repositories) for the user and redirects to
// the app's Setup URL like GitHub.
func (s *Server) installDone(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	login, typ := q.Get("login"), q.Get("type")
	if login == "" {
		login = s.UserLogin
	}
	s.mu.Lock()
	m := s.manifest
	s.nextInstall++
	id := s.nextInstall
	base := id * 10
	s.installs[id] = installation{login: login, typ: typ, created: time.Now(), updated: time.Now(), selection: "selected", repos: []Repo{
		{ID: base + 1, FullName: login + "/web", DefaultBranch: "main"},
		{ID: base + 2, FullName: login + "/api", DefaultBranch: "main"},
		{ID: base + 3, FullName: login + "/docs", DefaultBranch: "trunk"},
	}}
	if s.userAccess[s.UserLogin] == nil {
		s.userAccess[s.UserLogin] = map[int64]bool{}
	}
	s.userAccess[s.UserLogin][id] = true
	s.mu.Unlock()
	if m == nil {
		http.Error(w, "no app", 404)
		return
	}
	v := url.Values{"installation_id": {strconv.FormatInt(id, 10)}, "setup_action": {"install"}}
	if st := q.Get("state"); st != "" {
		v.Set("state", st)
	}
	http.Redirect(w, r, m.SetupURL+"?"+v.Encode(), http.StatusFound)
}

// ---- user authorization ----

func (s *Server) authorizePage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	m, cid := s.manifest, s.clientID
	s.mu.Unlock()
	redirect := q.Get("redirect_uri")
	if m == nil || q.Get("client_id") != cid {
		http.Error(w, "unknown client_id", 404)
		return
	}
	ok := false
	for _, c := range m.CallbackURLs {
		ok = ok || c == redirect
	}
	if !ok {
		page(w, "Redirect URI mismatch", `<p>The redirect_uri is not a callback URL of this app.</p>`)
		return
	}
	code := s.OAuthCode(s.UserLogin, redirect)
	back := redirect + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(q.Get("state"))
	page(w, "Authorize "+m.Name, fmt.Sprintf(`<p>Signed in as <code>%s</code>.</p><a class="btn" id="authorize" href="%s">Authorize %s</a>`,
		html.EscapeString(s.UserLogin), html.EscapeString(back), html.EscapeString(m.Name)))
}

func (s *Server) accessToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		write(w, 400, map[string]string{"error": "bad_request"})
		return
	}
	f := r.PostForm
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clientID == "" || f.Get("client_id") != s.clientID || f.Get("client_secret") != s.clientSecret {
		write(w, 200, map[string]string{"error": "incorrect_client_credentials"})
		return
	}
	c, ok := s.oauthCodes[f.Get("code")]
	delete(s.oauthCodes, f.Get("code"))
	if !ok {
		write(w, 200, map[string]string{"error": "bad_verification_code"})
		return
	}
	if c.redirect != "" && f.Get("redirect_uri") != c.redirect {
		write(w, 200, map[string]string{"error": "redirect_uri_mismatch"})
		return
	}
	tok := "ghu_fake" + randHex(12)
	s.userTokens[tok] = c.user
	write(w, 200, map[string]string{"access_token": tok, "token_type": "bearer", "scope": ""})
}

func (s *Server) userInstallations(w http.ResponseWriter, r *http.Request) {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	user, found := s.userTokens[v]
	var ids []int64
	for id := range s.userAccess[user] {
		if _, ok := s.installs[id]; ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	list := []map[string]any{}
	for _, id := range ids {
		list = append(list, s.installationJSON(id, s.installs[id]))
	}
	s.mu.Unlock()
	if !ok || !found {
		msg(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	write(w, 200, map[string]any{"total_count": len(list), "installations": list})
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request, clientID string) {
	id, secret, ok := r.BasicAuth()
	var in struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !ok || id != s.clientID || secret != s.clientSecret || clientID != s.clientID {
		msg(w, http.StatusNotFound, "Not Found")
		return
	}
	delete(s.userTokens, in.AccessToken)
	s.revoked = append(s.revoked, in.AccessToken)
	w.WriteHeader(http.StatusNoContent)
}

// ---- installation tokens ----

func (s *Server) repoID(fullName string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repoIDLocked(fullName)
}

func (s *Server) repoIDLocked(fullName string) int64 {
	for _, in := range s.installs {
		for _, r := range in.repos {
			if r.FullName == fullName {
				return r.ID
			}
		}
	}
	return -1
}

func contains(l []int64, v int64) bool {
	return slices.Contains(l, v)
}

func id64(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) mintToken(w http.ResponseWriter, r *http.Request, inst int64) {
	if !s.checkJWT(w, r) {
		return
	}
	var in struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Permissions   map[string]string `json:"permissions"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenReqs = append(s.tokenReqs, TokenRequest{InstallationID: inst, RepositoryIDs: in.RepositoryIDs, Permissions: in.Permissions})
	installed, ok := s.installs[inst]
	if !ok {
		msg(w, http.StatusNotFound, "Not Found")
		return
	}
	if installed.suspended {
		msg(w, http.StatusForbidden, "This installation has been suspended")
		return
	}
	for _, id := range in.RepositoryIDs {
		found := false
		for _, rp := range installed.repos {
			found = found || rp.ID == id
		}
		if !found {
			msg(w, http.StatusUnprocessableEntity, "There is at least one repository that does not exist or is not accessible to the parent installation.")
			return
		}
	}
	ttl := s.TokenTTL
	if ttl == 0 {
		ttl = time.Hour
	}
	tok := fmt.Sprintf("ghs_fake%d", len(s.tokenReqs))
	exp := time.Now().Add(ttl)
	s.tokens[tok] = token{inst: inst, repos: in.RepositoryIDs, perms: in.Permissions, expires: exp}
	write(w, 201, map[string]any{"token": tok, "expires_at": exp.UTC().Format(time.RFC3339)})
}

// checkToken requires an installation token whose scope covers repoID (0: any) and perm.
func (s *Server) checkToken(w http.ResponseWriter, r *http.Request, repoID int64, perm string) (token, bool) {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "token ")
	s.mu.Lock()
	tok, found := s.tokens[v]
	s.mu.Unlock()
	if !ok || !found {
		msg(w, http.StatusUnauthorized, "Bad credentials")
		return token{}, false
	}
	if _, has := tok.perms[perm]; !has && perm != "metadata" {
		msg(w, http.StatusForbidden, "Resource not accessible by integration")
		return token{}, false
	}
	if repoID != 0 && len(tok.repos) > 0 && !contains(tok.repos, repoID) {
		msg(w, http.StatusNotFound, "Not Found")
		return token{}, false
	}
	return tok, true
}

func (s *Server) checkJWT(w http.ResponseWriter, r *http.Request) bool {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(v, ".")
	if !ok || len(parts) != 3 {
		msg(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err != nil || rsa.VerifyPKCS1v15(&s.Key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		msg(w, http.StatusUnauthorized, "signature does not match")
		return false
	}
	var claims struct {
		Iss string `json:"iss"`
		Exp int64  `json:"exp"`
		Iat int64  `json:"iat"`
	}
	b, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(b, &claims)
	if claims.Iss != strconv.FormatInt(s.AppID, 10) || claims.Exp-claims.Iat > 600 {
		msg(w, http.StatusUnauthorized, "bad claims")
		return false
	}
	return true
}
