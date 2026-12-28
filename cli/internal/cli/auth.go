package cli

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/evumi/berth/cli/catalog"
)

const clientID = "berth-cli"

// defaultScopes are what the one-click consent grants (catalog.LoginScopes). Anything else
// (org:admin, projects:delete, high-risk scopes, ...) is asked for with --scopes and ticked
// on the consent page.
var defaultScopes = catalog.LoginScopes()

var scopeToken = regexp.MustCompile(`^[a-z_]+(:[a-z_]+)?$`)

// requestScopes is what a login asks for: the defaults, the scopes of the sign-in it replaces
// (so they are offered again) and the --scopes extras, each once, in that order.
func requestScopes(previous []string, extra string) []string {
	out := slices.Clone(defaultScopes)
	for _, s := range append(slices.Clone(previous), strings.Fields(strings.ReplaceAll(extra, ",", " "))...) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func normalizePanel(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("panel must be an origin URL, for example https://berth.example.com")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback())) {
		return "", errors.New("panel requires HTTPS (HTTP is allowed only for loopback development)")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

var sharedHTTPTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = 64
	t.MaxIdleConnsPerHost = 16
	t.IdleConnTimeout = 90 * time.Second
	return t
}()

func transport() *http.Client {
	return &http.Client{
		Transport:     sharedHTTPTransport,
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func validPanelEndpoint(panel, endpoint string) bool {
	if endpoint == "" {
		return false
	}
	u, err := url.Parse(endpoint)
	return err == nil && u.User == nil && u.Fragment == "" && u.Scheme+"://"+u.Host == panel
}

type tokenCacheKey struct {
	dir, panel string
}

type cachedToken struct {
	accessToken string
	expiry      time.Time
	mtime       time.Time
	size        int64
}

var (
	tokenCacheMu sync.RWMutex
	tokenCache   = map[tokenCacheKey]cachedToken{}
)

const tokenExpiryBuffer = 30 * time.Second

func tokenFresh(expiry time.Time) bool {
	return expiry.IsZero() || time.Until(expiry) > tokenExpiryBuffer
}

func updateTokenCache(s store, panel string, tok *oauth2.Token) {
	if tok == nil || tok.AccessToken == "" {
		invalidateTokenCache(s, panel)
		return
	}
	fi, err := os.Stat(s.path(panel))
	if err != nil {
		invalidateTokenCache(s, panel)
		return
	}
	tokenCacheMu.Lock()
	tokenCache[tokenCacheKey{dir: s.dir, panel: panel}] = cachedToken{
		accessToken: tok.AccessToken,
		expiry:      tok.Expiry,
		mtime:       fi.ModTime(),
		size:        fi.Size(),
	}
	tokenCacheMu.Unlock()
}

func invalidateTokenCache(s store, panel string) {
	tokenCacheMu.Lock()
	delete(tokenCache, tokenCacheKey{dir: s.dir, panel: panel})
	tokenCacheMu.Unlock()
}

func authContext(ctx context.Context, h *http.Client) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, h)
}

// OAuth errors can contain raw provider bodies, so expose only the protocol error code.
func safeAuthError(err error) error {
	if r, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		return fmt.Errorf("authorization failed (%s); run berth login again if your session expired", r.ErrorCode)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.New("authorization request failed; check the panel address and connection")
}

// How a sign-in can end without a token; the terminal says what happened and how to retry.
var (
	errLoginDenied  = errors.New("sign-in was denied in the browser; run berth login to try again")
	errLoginExpired = errors.New("sign-in request expired before it was authorized; run berth login to start a new one")
	errLoginTimeout = errors.New("could not finish sign-in (the panel timed out); run berth login again")
)

// loginError explains a failed sign-in: denied and expired get their own message, a cancel
// (Ctrl-C) stays a cancel, and anything else keeps only the protocol error code. A timeout is
// not "expired" here: it may be one HTTP call, even after the user approved (see waitError).
func loginError(err error) error {
	var r *oauth2.RetrieveError
	switch {
	case errors.As(err, &r) && r.ErrorCode == "access_denied":
		return errLoginDenied
	case errors.As(err, &r) && r.ErrorCode == "expired_token":
		return errLoginExpired
	case errors.Is(err, context.DeadlineExceeded):
		return errLoginTimeout
	}
	return safeAuthError(err)
}

// waitError is loginError for the wait for approval: it is "expired" only when the wait itself
// ran out (the command's deadline, or the request's expiry has passed). One poll hitting the
// HTTP client's timeout before then is a timeout, not an expired request.
func waitError(ctx context.Context, err error, expires time.Time) error {
	if errors.Is(err, context.DeadlineExceeded) && (errors.Is(ctx.Err(), context.DeadlineExceeded) || !expires.IsZero() && !time.Now().Before(expires)) {
		return errLoginExpired
	}
	return loginError(err)
}

// waitingFor says who approves (the user, as themselves: a grant never exceeds their role,
// so nobody else is asked) and until when.
func waitingFor(out io.Writer, expires time.Time) {
	fmt.Fprintln(out, "Waiting for you to authorize in the browser. No one else needs to approve: the CLI gets at most what your role allows in each organization.")
	if d := time.Until(expires); !expires.IsZero() && d > 0 {
		fmt.Fprintf(out, "The request expires in %s. Press Ctrl-C to cancel; run berth login to retry.\n", minutes(d))
		return
	}
	fmt.Fprintln(out, "Press Ctrl-C to cancel; run berth login to retry.")
}

func minutes(d time.Duration) string {
	switch n := int(d.Round(time.Minute).Minutes()); {
	case n < 1:
		return "less than a minute"
	case n == 1:
		return "1 minute"
	default:
		return fmt.Sprintf("%d minutes", n)
	}
}

// loginDeadline is when waiting ends: the panel's expiry, or the command's own deadline if sooner.
func loginDeadline(ctx context.Context, panel time.Time) time.Time {
	if d, ok := ctx.Deadline(); ok && (panel.IsZero() || d.Before(panel)) {
		return d
	}
	return panel
}

func discover(ctx context.Context, h *http.Client, panel string, scopes []string) (*oauth2.Config, string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", panel+"/oauth/.well-known/openid-configuration", nil)
	res, err := h.Do(req)
	if err != nil {
		return nil, "", errors.New("could not contact panel OAuth discovery")
	}
	defer res.Body.Close()
	var d struct {
		Issuer    string `json:"issuer"`
		Authorize string `json:"authorization_endpoint"`
		Token     string `json:"token_endpoint"`
		Device    string `json:"device_authorization_endpoint"`
		Revoke    string `json:"revocation_endpoint"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&d) != nil {
		return nil, "", errors.New("panel does not provide valid OAuth discovery")
	}
	if d.Issuer != panel+"/oauth" {
		return nil, "", errors.New("OAuth issuer does not match panel")
	}
	for _, endpoint := range []string{d.Authorize, d.Token, d.Device, d.Revoke} {
		u, err := url.Parse(endpoint)
		if err != nil || u.User != nil || u.Fragment != "" || u.Scheme+"://"+u.Host != panel {
			return nil, "", errors.New("OAuth endpoint must belong to the selected panel")
		}
	}
	return &oauth2.Config{ClientID: clientID, Scopes: scopes, Endpoint: oauth2.Endpoint{AuthURL: d.Authorize, TokenURL: d.Token, DeviceAuthURL: d.Device, AuthStyle: oauth2.AuthStyleInParams}}, d.Revoke, nil
}

func openBrowser(ctx context.Context, target string) error {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
		args = []string{target}
	case "windows":
		name = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", target}
	default:
		name = "xdg-open"
		args = []string{target}
	}
	return exec.CommandContext(ctx, name, args...).Run()
}

func browserLogin(ctx context.Context, cfg *oauth2.Config, device string, out io.Writer, open func(context.Context, string) error) (*oauth2.Token, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.New("could not bind loopback callback; use --device")
	}
	defer listener.Close()
	cfg.RedirectURL = "http://" + listener.Addr().String() + "/callback"
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	type result struct {
		code string
		err  error
	}
	completed := make(chan result, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		if r.Host != listener.Addr().String() || subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(state)) != 1 {
			http.Error(w, "Invalid login state", 400)
			return
		}
		v := result{code: r.URL.Query().Get("code")}
		switch e := r.URL.Query().Get("error"); {
		case e == "access_denied":
			v.err = errLoginDenied
		case e != "" || v.code == "":
			v.err = errors.New("sign-in did not complete in the browser; run berth login to try again")
		}
		select {
		case completed <- v:
		default:
		}
		if v.err != nil {
			fmt.Fprintln(w, "Sign-in was not authorized. You can close this tab; the terminal says how to retry.")
			return
		}
		fmt.Fprintln(w, "Return to the terminal to finish signing in.")
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	target := cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("device_name", device))
	fmt.Fprintf(out, "Opening your browser to authorize this device (%s). If it does not open, visit:\n%s\n", device, target)
	// The authorization request carries no server expiry, so the command's own deadline is shown.
	waitingFor(out, loginDeadline(ctx, time.Time{}))
	opener := make(chan error, 1)
	go func() { opener <- open(ctx, target) }()
	for {
		select {
		case err := <-opener:
			if err != nil {
				fmt.Fprintln(out, "Could not open a browser automatically; open the URL above, or use --device on a headless machine.")
			}
			opener = nil
		case <-ctx.Done():
			return nil, waitError(ctx, ctx.Err(), time.Time{})
		case v := <-completed:
			if v.err != nil {
				return nil, v.err
			}
			token, err := cfg.Exchange(ctx, v.code, oauth2.VerifierOption(verifier))
			if err != nil {
				return nil, loginError(err)
			}
			return token, nil
		}
	}

}

func deviceLogin(ctx context.Context, cfg *oauth2.Config, device string, out io.Writer) (*oauth2.Token, error) {
	d, err := cfg.DeviceAuth(ctx, oauth2.SetAuthURLParam("device_name", device))
	if err != nil {
		return nil, safeAuthError(err)
	}
	u, err := url.Parse(d.VerificationURI)
	base, _ := url.Parse(cfg.Endpoint.AuthURL)
	if err != nil || u.User != nil || u.Scheme != base.Scheme || u.Host != base.Host {
		return nil, errors.New("invalid device verification URL")
	}
	if d.DeviceCode == "" || d.UserCode == "" {
		return nil, errors.New("invalid device authorization response")
	}
	link := d.VerificationURI
	// The complete URI carries the code so the page opens on it; only a same-panel link is shown.
	if c, err := url.Parse(d.VerificationURIComplete); err == nil && d.VerificationURIComplete != "" && c.User == nil && c.Scheme == u.Scheme && c.Host == u.Host {
		link = d.VerificationURIComplete
	}
	fmt.Fprintf(out, "To authorize this device (%s), open:\n  %s\nCheck that the page shows the code: %s\n", device, link, d.UserCode)
	waitingFor(out, loginDeadline(ctx, d.Expiry))
	tok, err := cfg.DeviceAccessToken(ctx, d)
	if err != nil {
		return nil, waitError(ctx, err, d.Expiry)
	}
	return tok, nil
}

func accessToken(ctx context.Context, s store, panel string, h *http.Client) (string, error) {
	if s.token != "" {
		return s.token, nil
	}
	credPath := s.path(panel)
	if fi, err := os.Stat(credPath); err == nil {
		key := tokenCacheKey{dir: s.dir, panel: panel}
		tokenCacheMu.RLock()
		entry, ok := tokenCache[key]
		tokenCacheMu.RUnlock()
		if ok && entry.mtime.Equal(fi.ModTime()) && entry.size == fi.Size() && tokenFresh(entry.expiry) {
			return entry.accessToken, nil
		}
	}
	unlock, err := s.lock(ctx, panel)
	if err != nil {
		return "", err
	}
	defer unlock()
	// Re-check cache after acquiring lock in case a sibling goroutine just refreshed.
	if fi, err := os.Stat(credPath); err == nil {
		key := tokenCacheKey{dir: s.dir, panel: panel}
		tokenCacheMu.RLock()
		entry, ok := tokenCache[key]
		tokenCacheMu.RUnlock()
		if ok && entry.mtime.Equal(fi.ModTime()) && entry.size == fi.Size() && tokenFresh(entry.expiry) {
			return entry.accessToken, nil
		}
	}
	c, err := s.read(panel)
	if err != nil {
		invalidateTokenCache(s, panel)
		return "", err
	}
	if c.Token.Valid() {
		updateTokenCache(s, panel, c.Token)
		return c.Token.AccessToken, nil
	}
	var cfg *oauth2.Config
	var endpoint string
	if validPanelEndpoint(panel, c.TokenEndpoint) && validPanelEndpoint(panel, c.RevocationEndpoint) {
		cfg = &oauth2.Config{
			ClientID: clientID,
			Endpoint: oauth2.Endpoint{TokenURL: c.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams},
		}
		endpoint = c.RevocationEndpoint
	} else {
		cfg, endpoint, err = discover(ctx, h, panel, nil)
		if err != nil {
			return "", err
		}
		c.TokenEndpoint = cfg.Endpoint.TokenURL
		c.RevocationEndpoint = endpoint
	}
	token, err := cfg.TokenSource(authContext(ctx, h), c.Token).Token()
	if err != nil {
		invalidateTokenCache(s, panel)
		return "", safeAuthError(err)
	}
	c.Token = token
	if err := s.save(c); err != nil {
		invalidateTokenCache(s, panel)
		// The persisted refresh token has already been consumed. Revoke the new grant
		// before discarding its only usable token, even if the command was canceled.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if revokeToken(cleanupCtx, h, endpoint, token) != nil {
			return "", errors.New("could not save rotated credentials; revoke this CLI grant in panel settings, then run berth logout --local followed by berth login (use the same --panel and --config-dir)")
		}
		return "", errors.New("could not save rotated credentials; the server grant was revoked; run berth logout --local followed by berth login (use the same --panel and --config-dir)")
	}
	return token.AccessToken, nil
}

func logout(ctx context.Context, s store, panel string, h *http.Client) error {
	unlock, err := s.lock(ctx, panel)
	if err != nil {
		return err
	}
	defer unlock()
	c, err := s.read(panel)
	if err != nil {
		return err
	}
	endpoint := c.RevocationEndpoint
	if !validPanelEndpoint(panel, endpoint) {
		_, endpoint, err = discover(ctx, h, panel, nil)
		if err != nil {
			return err
		}
	}
	if err := revokeToken(ctx, h, endpoint, c.Token); err != nil {
		return err
	}
	return removeCredentials(s, panel)
}

func revokeToken(ctx context.Context, h *http.Client, endpoint string, credentials *oauth2.Token) error {
	token, hint := credentials.RefreshToken, "refresh_token"
	if token == "" {
		token, hint = credentials.AccessToken, "access_token"
	}
	form := url.Values{"client_id": {clientID}, "token": {token}, "token_type_hint": {hint}}
	req, _ := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := h.Do(req)
	if err != nil {
		return errors.New("revocation failed; credentials retained so you can retry")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
	}()
	if res.StatusCode != 200 {
		return errors.New("revocation failed; credentials retained so you can retry")
	}
	return nil
}
