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
	"os/exec"
	"runtime"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

const clientID = "berth-cli"

var defaultScopes = []string{"openid", "offline_access", "account:read", "org:read", "projects:read", "projects:write", "services:read", "services:write", "deploy", "logs:read", "previews:access", "variables:read", "variables:write", "capabilities:read", "capabilities:write", "api_tokens:write", "org:admin", "projects:delete"}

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

func transport() *http.Client {
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func authContext(ctx context.Context, h *http.Client) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, h)
}

// OAuth errors can contain raw provider bodies, so expose only the protocol error code.
func safeAuthError(err error) error {
	var r *oauth2.RetrieveError
	if errors.As(err, &r) {
		return fmt.Errorf("authorization failed (%s); run berth login again if your session expired", r.ErrorCode)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.New("authorization request failed; check the panel address and connection")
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
		if r.URL.Query().Get("error") != "" || v.code == "" {
			v.err = errors.New("sign-in was denied or did not return a code")
		}
		select {
		case completed <- v:
		default:
		}
		fmt.Fprintln(w, "Return to the terminal to finish signing in.")
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	target := cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("device_name", device))
	fmt.Fprintf(out, "Open this URL to sign in:\n%s\n", target)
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
			return nil, ctx.Err()
		case v := <-completed:
			if v.err != nil {
				return nil, v.err
			}
			token, err := cfg.Exchange(ctx, v.code, oauth2.VerifierOption(verifier))
			if err != nil {
				return nil, safeAuthError(err)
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
	fmt.Fprintf(out, "Open %s\nEnter code: %s\nWaiting for approval…\n", d.VerificationURI, d.UserCode)
	tok, err := cfg.DeviceAccessToken(ctx, d)
	if err != nil {
		return nil, safeAuthError(err)
	}
	return tok, nil
}

func accessToken(ctx context.Context, s store, panel string, h *http.Client) (string, error) {
	unlock, err := s.lock(ctx, panel)
	if err != nil {
		return "", err
	}
	defer unlock()
	c, err := s.read(panel)
	if err != nil {
		return "", err
	}
	if c.Token.Valid() {
		return c.Token.AccessToken, nil
	}
	cfg, endpoint, err := discover(ctx, h, panel, nil)
	if err != nil {
		return "", err
	}
	token, err := cfg.TokenSource(authContext(ctx, h), c.Token).Token()
	if err != nil {
		return "", safeAuthError(err)
	}
	c.Token = token
	if err := s.save(c); err != nil {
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
	_, endpoint, err := discover(ctx, h, panel, nil)
	if err != nil {
		return err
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
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("revocation failed; credentials retained so you can retry")
	}
	return nil
}
