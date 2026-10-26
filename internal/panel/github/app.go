// Package github is the panel's GitHub App integration (P1): app (JWT) and installation-token
// authentication, the install flow with a signed state, repository listing, webhooks, and
// feedback to pull requests (one comment per preview, commit statuses).
//
// Tokens are never logged and never appear in errors: request paths carry no credentials and
// error messages are built from the status code and GitHub's own message only.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config configures the App. AppID, PrivateKey and WebhookSecret are all required for the
// integration to be "configured"; without them every GitHub route answers 503 and webhooks are
// rejected.
type Config struct {
	AppID         int64
	Slug          string // the app's URL name, for https://github.com/apps/<slug>/installations/new
	PrivateKey    *rsa.PrivateKey
	WebhookSecret string
	// StateKey signs install states (HMAC-SHA256). cmd/berth-panel derives it from the KEK.
	StateKey []byte
	// PanelURL is the public panel URL, used for links in statuses and comments.
	PanelURL string
	// PanelURLFunc, when set, is read instead of PanelURL (panelurl.Provider.Public), so links
	// follow a switch to the panel domain.
	PanelURLFunc func() string

	APIURL     string // default https://api.github.com
	WebURL     string // default https://github.com
	HTTPClient *http.Client
	// MaxAttempts bounds retries of one call (default 5). MaxWait caps one rate-limit wait
	// (default 60 s); a longer reset fails the call instead of blocking.
	MaxAttempts int
	MaxWait     time.Duration
	Sleep       func(ctx context.Context, d time.Duration) error
	Now         func() time.Time
	Log         *slog.Logger
}

// LoadPrivateKey reads a PEM RSA key (PKCS#1, as GitHub issues them, or PKCS#8).
func LoadPrivateKey(path string) (*rsa.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePrivateKey(b)
}

// ParsePrivateKey parses a PEM RSA private key.
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("github app key: no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, errors.New("github app key: not an RSA private key")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app key: not an RSA private key")
	}
	return rk, nil
}

// App talks to the GitHub API as the app and as its installations.
type App struct {
	cfg Config
	log *slog.Logger

	mu     sync.Mutex
	tokens map[string]cachedToken
	repos  map[int64]cachedRepos // installation id
	locks  map[string]*sync.Mutex
}

type cachedToken struct {
	token   string
	expires time.Time
}

type cachedRepos struct {
	repos []Repo
	at    time.Time
}

// New returns an App. It is usable (Configured) only with an app id, key and webhook secret.
func New(cfg Config) *App {
	if cfg.APIURL == "" {
		cfg.APIURL = "https://api.github.com"
	}
	if cfg.WebURL == "" {
		cfg.WebURL = "https://github.com"
	}
	cfg.APIURL = strings.TrimRight(cfg.APIURL, "/")
	cfg.WebURL = strings.TrimRight(cfg.WebURL, "/")
	cfg.PanelURL = strings.TrimRight(cfg.PanelURL, "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	if cfg.MaxWait <= 0 {
		cfg.MaxWait = time.Minute
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &App{cfg: cfg, log: cfg.Log, tokens: map[string]cachedToken{}, repos: map[int64]cachedRepos{}, locks: map[string]*sync.Mutex{}}
}

// Configured reports whether the app has credentials and a webhook secret.
func (a *App) Configured() bool {
	return a != nil && a.cfg.AppID != 0 && a.cfg.PrivateKey != nil && a.cfg.WebhookSecret != ""
}

// WebhookSecret is the shared secret webhooks are signed with.
func (a *App) WebhookSecret() string {
	if a == nil {
		return ""
	}
	return a.cfg.WebhookSecret
}

// InstallURL is where a user installs the app; GitHub sends state back to the setup URL.
func (a *App) InstallURL(state string) string {
	if a == nil || a.cfg.Slug == "" {
		return ""
	}
	u := a.cfg.WebURL + "/apps/" + a.cfg.Slug + "/installations/new"
	if state != "" {
		u += "?state=" + state // base64url, no escaping needed
	}
	return u
}

// ---------- app JWT ----------

// jwt returns an RS256 app token valid for 9 minutes (GitHub allows 10), backdated 60 s for
// clock drift.
func (a *App) jwt() (string, error) {
	if a.cfg.PrivateKey == nil || a.cfg.AppID == 0 {
		return "", ErrNotConfigured
	}
	now := a.cfg.Now()
	enc := base64.RawURLEncoding
	head := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": strconv.FormatInt(a.cfg.AppID, 10),
	})
	signing := head + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.cfg.PrivateKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign app token: %w", err)
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// ---------- HTTP ----------

// ErrNotConfigured means the GitHub App has no credentials.
var ErrNotConfigured = errors.New("the GitHub App is not configured")

// APIError is a non-retryable GitHub answer. Message is GitHub's own text (no credentials).
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("GitHub API: HTTP %d", e.Status)
	}
	return fmt.Sprintf("GitHub API: HTTP %d: %s", e.Status, e.Message)
}

// IsNotFound reports a 404 from GitHub.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// do sends one call with retries: network errors and 5xx back off exponentially; rate limits
// (429, or 403 with X-RateLimit-Remaining: 0 or Retry-After) wait for the reset, at most
// MaxWait per wait. auth is the full Authorization header value.
func (a *App) do(ctx context.Context, method, path, auth string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	backoff := time.Second
	var last error
	for attempt := 1; attempt <= a.cfg.MaxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, a.cfg.APIURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "berth-panel")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := a.cfg.HTTPClient.Do(req)
		wait := backoff
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = fmt.Errorf("GitHub API: %s %s: request failed", method, routeOf(path))
		} else {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			resp.Body.Close()
			if resp.StatusCode < 300 {
				if out != nil && len(b) > 0 {
					if err := json.Unmarshal(b, out); err != nil {
						return fmt.Errorf("GitHub API: %s %s: decode response: %w", method, routeOf(path), err)
					}
				}
				return nil
			}
			var msg struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(b, &msg)
			ae := &APIError{Status: resp.StatusCode, Message: trimMsg(msg.Message)}
			last = ae
			if rl, ok := a.rateLimitWait(resp); ok {
				if rl > a.cfg.MaxWait {
					return fmt.Errorf("GitHub rate limit; resets in %s: %w", rl.Round(time.Second), ae)
				}
				wait = rl
			} else if resp.StatusCode < 500 {
				return ae
			}
		}
		if attempt == a.cfg.MaxAttempts {
			break
		}
		if err := a.cfg.Sleep(ctx, wait); err != nil {
			return err
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
	return last
}

// rateLimitWait reports how long to wait when resp is a rate-limit answer.
func (a *App) rateLimitWait(resp *http.Response) (time.Duration, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0, false
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			return time.Duration(n) * time.Second, true
		}
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			d := time.Until(time.Unix(n, 0)) + time.Second
			if d < time.Second {
				d = time.Second
			}
			return d, true
		}
		return time.Minute, true
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return time.Minute, true
	}
	return 0, false
}

// routeOf strips query strings for error messages.
func routeOf(path string) string {
	p, _, _ := strings.Cut(path, "?")
	return p
}

func trimMsg(s string) string {
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// ---------- installations and tokens ----------

// Installation is the part of GitHub's installation object Berth uses.
type Installation struct {
	ID      int64 `json:"id"`
	Account struct {
		Login string `json:"login"`
	} `json:"account"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	SuspendedAt *time.Time `json:"suspended_at"`
}

// Installation fetches an installation with the app JWT (proves it is an installation of this
// app).
func (a *App) Installation(ctx context.Context, id int64) (*Installation, error) {
	tok, err := a.jwt()
	if err != nil {
		return nil, err
	}
	var inst Installation
	if err := a.do(ctx, http.MethodGet, "/app/installations/"+strconv.FormatInt(id, 10), "Bearer "+tok, nil, &inst); err != nil {
		return nil, err
	}
	return &inst, nil
}

// Permission sets. Clone tokens go to agents, so they carry contents:read only; feedback
// tokens stay in the panel.
var (
	PermClone    = map[string]string{"contents": "read"}
	PermFeedback = map[string]string{"statuses": "write", "pull_requests": "write"}
	PermMetadata = map[string]string{"metadata": "read"}
)

// InstallationToken mints (or reuses) an installation token limited to repoIDs (none: every
// repository of the installation) and perms. Tokens are cached until 5 minutes before they
// expire.
func (a *App) InstallationToken(ctx context.Context, installationID int64, repoIDs []int64, perms map[string]string) (string, error) {
	ids := append([]int64(nil), repoIDs...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	pk := make([]string, 0, len(perms))
	for k, v := range perms {
		pk = append(pk, k+":"+v)
	}
	sort.Strings(pk)
	key := fmt.Sprintf("%d|%v|%s", installationID, ids, strings.Join(pk, ","))

	a.mu.Lock()
	l := a.locks[key]
	if l == nil {
		l = &sync.Mutex{}
		a.locks[key] = l
	}
	a.mu.Unlock()
	l.Lock()
	defer l.Unlock()

	now := a.cfg.Now()
	a.mu.Lock()
	if c, ok := a.tokens[key]; ok && now.Before(c.expires.Add(-5*time.Minute)) {
		a.mu.Unlock()
		return c.token, nil
	}
	a.mu.Unlock()

	jwt, err := a.jwt()
	if err != nil {
		return "", err
	}
	body := map[string]any{"permissions": perms}
	if len(ids) > 0 {
		body["repository_ids"] = ids
	}
	var res struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := "/app/installations/" + strconv.FormatInt(installationID, 10) + "/access_tokens"
	if err := a.do(ctx, http.MethodPost, path, "Bearer "+jwt, body, &res); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	if res.Token == "" {
		return "", errors.New("installation token: GitHub returned no token")
	}
	if res.ExpiresAt.IsZero() {
		res.ExpiresAt = now.Add(time.Hour)
	}
	a.mu.Lock()
	a.tokens[key] = cachedToken{token: res.Token, expires: res.ExpiresAt}
	a.mu.Unlock()
	return res.Token, nil
}

// Forget drops cached tokens and repository lists of an installation (it was removed or its
// repository selection changed).
func (a *App) Forget(installationID int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	prefix := strconv.FormatInt(installationID, 10) + "|"
	for k := range a.tokens {
		if strings.HasPrefix(k, prefix) {
			delete(a.tokens, k)
		}
	}
	delete(a.repos, installationID)
}

// Repo is a repository an installation can access.
type Repo struct {
	ID             int64  `json:"id"`
	FullName       string `json:"full_name"`
	CloneURL       string `json:"clone_url"`
	HTMLURL        string `json:"html_url"`
	DefaultBranch  string `json:"default_branch"`
	Private        bool   `json:"private"`
	InstallationID int64  `json:"installation_id"`
}

const reposTTL = time.Minute

// InstallationRepos lists the repositories of an installation (cached for a minute).
func (a *App) InstallationRepos(ctx context.Context, installationID int64) ([]Repo, error) {
	now := a.cfg.Now()
	a.mu.Lock()
	if c, ok := a.repos[installationID]; ok && now.Sub(c.at) < reposTTL {
		a.mu.Unlock()
		return c.repos, nil
	}
	a.mu.Unlock()
	tok, err := a.InstallationToken(ctx, installationID, nil, PermMetadata)
	if err != nil {
		return nil, err
	}
	var out []Repo
	for page := 1; page <= 20; page++ {
		var res struct {
			Total        int    `json:"total_count"`
			Repositories []Repo `json:"repositories"`
		}
		if err := a.do(ctx, http.MethodGet, "/installation/repositories?per_page=100&page="+strconv.Itoa(page), "token "+tok, nil, &res); err != nil {
			return nil, err
		}
		for _, r := range res.Repositories {
			r.InstallationID = installationID
			out = append(out, r)
		}
		if len(res.Repositories) < 100 || len(out) >= res.Total {
			break
		}
	}
	a.mu.Lock()
	a.repos[installationID] = cachedRepos{repos: out, at: now}
	a.mu.Unlock()
	return out, nil
}

// ---------- feedback calls ----------

// CommitStatus is one commit status.
type CommitStatus struct {
	State       string `json:"state"` // pending | success | failure | error
	TargetURL   string `json:"target_url,omitempty"`
	Description string `json:"description,omitempty"`
	Context     string `json:"context"`
}

func (a *App) feedbackToken(ctx context.Context, installationID, repoID int64) (string, error) {
	return a.InstallationToken(ctx, installationID, []int64{repoID}, PermFeedback)
}

// SetStatus creates a commit status on repo (owner/name) at sha.
func (a *App) SetStatus(ctx context.Context, installationID, repoID int64, repo, sha string, st CommitStatus) error {
	if !ValidRepoName(repo) || !shaRe.MatchString(sha) {
		return errors.New("github: invalid repository name or commit sha")
	}
	tok, err := a.feedbackToken(ctx, installationID, repoID)
	if err != nil {
		return err
	}
	if len(st.Description) > 140 {
		st.Description = st.Description[:137] + "..."
	}
	return a.do(ctx, http.MethodPost, "/repos/"+repo+"/statuses/"+sha, "token "+tok, st, nil)
}

// UpsertComment updates comment id on PR number, or creates one when id is 0 or the comment
// was deleted. It returns the comment id.
func (a *App) UpsertComment(ctx context.Context, installationID, repoID int64, repo string, number int, id int64, body string) (int64, error) {
	if !ValidRepoName(repo) || number <= 0 {
		return 0, errors.New("github: invalid repository name or pull request number")
	}
	tok, err := a.feedbackToken(ctx, installationID, repoID)
	if err != nil {
		return 0, err
	}
	in := map[string]string{"body": body}
	var res struct {
		ID int64 `json:"id"`
	}
	if id != 0 {
		err := a.do(ctx, http.MethodPatch, "/repos/"+repo+"/issues/comments/"+strconv.FormatInt(id, 10), "token "+tok, in, &res)
		if err == nil {
			return id, nil
		}
		if !IsNotFound(err) {
			return id, err
		}
	}
	if err := a.do(ctx, http.MethodPost, "/repos/"+repo+"/issues/"+strconv.Itoa(number)+"/comments", "token "+tok, in, &res); err != nil {
		return 0, err
	}
	return res.ID, nil
}
