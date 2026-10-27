package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Defaults for Config.
const (
	DefaultRepo      = "evumi/berth"
	DefaultNPMURL    = "https://registry.npmjs.org"
	DefaultGitHubAPI = "https://api.github.com"
	DefaultPackage   = "@evumi/berth-config"
)

// Check errors, as error_code in the status.
const (
	CodeTokenMissing    = "token_missing"
	CodeTokenInvalid    = "token_invalid"
	CodeRepoUnavailable = "repo_unavailable"
	CodeNotFound        = "not_found"
	CodeRateLimited     = "rate_limited"
	CodeNetwork         = "network"
	CodeAppUnavailable  = "app_unavailable"
	CodeAppAmbiguous    = "app_ambiguous"
)

// CheckError is a failed check with a code the UI translates. Messages never contain the token.
type CheckError struct {
	Code string
	Msg  string
}

func (e *CheckError) Error() string { return e.Msg }

// ErrPublishing means npm has the version but its GitHub release or a needed asset is not
// there yet (npm publishes before the binaries finish building).
var ErrPublishing = errors.New("the release is still being published")

// Release is the part of a GitHub release the updater uses.
type Release struct {
	Tag         string
	Body        string
	HTMLURL     string
	PublishedAt time.Time
	Prerelease  bool
	Draft       bool
	Assets      map[string]Asset
}

// Asset is a release asset, downloaded through the API by id.
type Asset struct {
	ID   int64
	Name string
	Size int64
}

// Client talks to the npm registry (version discovery, public, no auth) and the GitHub API
// (release metadata and assets, with the admin's token).
type Client struct {
	HTTP      *http.Client
	NPMURL    string
	GitHubAPI string
	Repo      string
	Package   string
	UserAgent string
	// Credential is called for every API request, so short-lived App tokens are
	// refreshed between assets. Explicit tokens are never retried as App tokens.
	Credential func(context.Context, bool) (Credential, error)
}

// maxMeta caps JSON metadata responses.
const maxMeta = 8 << 20

// NPMVersions returns the dist-tags latest and next of the package ("" when absent).
func (c *Client) NPMVersions(ctx context.Context) (latest, next string, err error) {
	u := strings.TrimRight(c.NPMURL, "/") + "/" + strings.Replace(url.PathEscape(c.Package), "%40", "@", 1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", "", err
	}
	// The abbreviated document is enough for dist-tags and much smaller.
	req.Header.Set("Accept", "application/vnd.npm.install-v1+json")
	resp, err := c.do(req)
	if err != nil {
		return "", "", safeRequestError("npm registry", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", "", &CheckError{Code: CodeNotFound, Msg: "npm registry: package " + c.Package + " not found"}
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", "", &CheckError{Code: CodeRateLimited, Msg: "npm registry: rate limited"}
	case resp.StatusCode != http.StatusOK:
		return "", "", &CheckError{Code: CodeNetwork, Msg: fmt.Sprintf("npm registry: HTTP %d", resp.StatusCode)}
	}
	var doc struct {
		DistTags map[string]string `json:"dist-tags"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMeta)).Decode(&doc); err != nil {
		return "", "", &CheckError{Code: CodeNetwork, Msg: "npm registry: malformed response"}
	}
	return doc.DistTags["latest"], doc.DistTags["next"], nil
}

func (c *Client) api(ctx context.Context, token, path, accept string) (*http.Response, error) {
	return c.apiAttempt(ctx, token, path, accept, false)
}

func (c *Client) apiAttempt(ctx context.Context, token, path, accept string, refresh bool) (*http.Response, error) {
	refreshable := false
	if c.Credential != nil {
		credential, err := c.Credential(ctx, refresh)
		if err != nil {
			return nil, err
		}
		token, refreshable = credential.Token, credential.Refreshable
	}
	if token == "" {
		return nil, &CheckError{Code: CodeTokenMissing, Msg: "a GitHub token is needed to read the releases of " + c.Repo}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.GitHubAPI, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := c.do(req)
	if err != nil {
		return nil, safeRequestError("GitHub", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp, nil
	case http.StatusUnauthorized:
		resp.Body.Close()
		if refreshable && !refresh {
			return c.apiAttempt(ctx, "", path, accept, true)
		}
		return nil, &CheckError{Code: CodeTokenInvalid, Msg: "GitHub rejected the token (401): it is wrong, expired or revoked"}
	case http.StatusForbidden, http.StatusTooManyRequests:
		resp.Body.Close()
		if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.StatusCode == http.StatusTooManyRequests {
			return nil, &CheckError{Code: CodeRateLimited, Msg: "GitHub API rate limit reached" + resetHint(resp)}
		}
		return nil, &CheckError{Code: CodeTokenInvalid, Msg: "GitHub refused the token (403): it needs read access to Contents of " + c.Repo}
	case http.StatusNotFound:
		resp.Body.Close()
		return nil, errNotFound
	}
	resp.Body.Close()
	return nil, &CheckError{Code: CodeNetwork, Msg: fmt.Sprintf("GitHub: HTTP %d", resp.StatusCode)}
}

// url.Error includes the final redirect URL, which can contain a private asset's
// signed query. Classify failures without returning transport-controlled strings.
func safeRequestError(service string, err error) *CheckError {
	message := "network request failed; check the panel's network and proxy settings"
	var ne net.Error
	var dns *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		message = "request cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		message = "request timed out"
	case errors.As(err, &dns):
		message = "DNS lookup failed"
	}
	return &CheckError{Code: CodeNetwork, Msg: service + ": " + message}
}

var errNotFound = errors.New("not found")

func resetHint(resp *http.Response) string {
	n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil {
		return ""
	}
	return " until " + time.Unix(n, 0).UTC().Format(time.RFC3339)
}

// Release fetches the release of tag. A missing release is ErrPublishing when the repository
// is visible to the token, and a repo_unavailable CheckError when it is not (GitHub answers 404 for
// private repositories the token cannot read).
func (c *Client) Release(ctx context.Context, token, tag string) (*Release, error) {
	resp, err := c.api(ctx, token, "/repos/"+c.Repo+"/releases/tags/"+url.PathEscape(tag), "application/vnd.github+json")
	if errors.Is(err, errNotFound) {
		r2, err2 := c.api(ctx, token, "/repos/"+c.Repo, "application/vnd.github+json")
		if errors.Is(err2, errNotFound) {
			return nil, &CheckError{Code: CodeRepoUnavailable, Msg: "GitHub: repository " + c.Repo + " is not accessible to the configured credential (404); verify the repository name and grant Contents read access"}
		}
		if err2 != nil {
			return nil, err2
		}
		r2.Body.Close()
		return nil, ErrPublishing
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var doc struct {
		TagName     string    `json:"tag_name"`
		Body        string    `json:"body"`
		HTMLURL     string    `json:"html_url"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
		Assets      []struct {
			ID    int64  `json:"id"`
			Name  string `json:"name"`
			Size  int64  `json:"size"`
			State string `json:"state"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMeta)).Decode(&doc); err != nil {
		return nil, &CheckError{Code: CodeNetwork, Msg: "GitHub: malformed release"}
	}
	if doc.TagName != tag {
		return nil, &CheckError{Code: CodeNetwork, Msg: "GitHub: the release answered for another tag"}
	}
	if doc.Draft {
		return nil, ErrPublishing
	}
	r := &Release{Tag: tag, Body: doc.Body, HTMLURL: doc.HTMLURL, PublishedAt: doc.PublishedAt,
		Prerelease: doc.Prerelease, Assets: map[string]Asset{}}
	for _, a := range doc.Assets {
		if a.State != "" && a.State != "uploaded" {
			continue // still uploading
		}
		r.Assets[a.Name] = Asset{ID: a.ID, Name: a.Name, Size: a.Size}
	}
	return r, nil
}

// Download streams an asset into w (at most max bytes). The API answers with a redirect to a
// storage host; the token goes only to the API host (see client redirect policy).
func (c *Client) Download(ctx context.Context, token string, a Asset, w io.Writer, max int64) error {
	resp, err := c.api(ctx, token, "/repos/"+c.Repo+"/releases/assets/"+strconv.FormatInt(a.ID, 10), "application/octet-stream")
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("asset %s: %w", a.Name, ErrPublishing)
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	n, err := io.Copy(w, io.LimitReader(resp.Body, max+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", a.Name, err)
	}
	if n > max {
		return fmt.Errorf("download %s: larger than %d bytes", a.Name, max)
	}
	if a.Size > 0 && n != a.Size {
		return fmt.Errorf("download %s: got %d bytes, want %d", a.Name, n, a.Size)
	}
	return nil
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	return c.HTTP.Do(req)
}

// NewHTTPClient is the updater's HTTP client: never sends the Authorization header to another
// host than the one it was set for (GitHub redirects asset downloads to a storage host with
// its own signed URL), and follows at most 5 redirects.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}
}
