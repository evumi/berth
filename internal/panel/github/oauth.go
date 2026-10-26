package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// User authorization (OAuth of the GitHub App). It proves which GitHub user is connecting, so a
// member cannot connect an installation they merely know the id of: the installation must be
// in that user's GET /user/installations. The user token lives only inside userInstallations:
// it is used for that one listing, revoked right after (best effort), and never stored or
// logged.

// ErrNotAccessible: the GitHub user who authorized cannot access the installation.
var ErrNotAccessible = errors.New("your GitHub account cannot access this installation")

var codeRe = func(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// AuthorizeURL is where the browser authorizes the app for the user; GitHub then redirects to
// redirectURI with a code and the state.
func (a *App) AuthorizeURL(state, redirectURI string) string {
	q := url.Values{}
	q.Set("client_id", a.current().ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("allow_signup", "false")
	return a.cfg.WebURL + "/login/oauth/authorize?" + q.Encode()
}

// userInstallations exchanges code for a user token and returns the ids of this app's
// installations the user can access.
func (a *App) userInstallations(ctx context.Context, code, redirectURI string) (map[int64]bool, error) {
	if !codeRe(code) {
		return nil, fmt.Errorf("authorization code: %w", ErrState)
	}
	c := a.current()
	form := url.Values{}
	form.Set("client_id", c.ClientID)
	form.Set("client_secret", c.ClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.WebURL+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "berth-panel")
	resp, err := a.cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, errors.New("GitHub authorization: request failed")
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	_ = json.Unmarshal(b, &tok)
	if resp.StatusCode >= 300 || tok.AccessToken == "" {
		// error is GitHub's code (bad_verification_code, redirect_uri_mismatch, ...); never the body.
		e := tok.Error
		if len(e) > 64 {
			e = e[:64]
		}
		if e == "bad_verification_code" {
			return nil, fmt.Errorf("authorization code: %w", ErrState)
		}
		return nil, &APIError{Status: http.StatusBadGateway, Message: "authorization failed: " + e}
	}
	defer a.revokeUserToken(tok.AccessToken)
	out := map[int64]bool{}
	for page := 1; page <= 10; page++ {
		var res struct {
			Total         int `json:"total_count"`
			Installations []struct {
				ID    int64 `json:"id"`
				AppID int64 `json:"app_id"`
			} `json:"installations"`
		}
		if err := a.do(ctx, http.MethodGet, "/user/installations?per_page=100&page="+strconv.Itoa(page), "Bearer "+tok.AccessToken, nil, &res); err != nil {
			return nil, err
		}
		for _, in := range res.Installations {
			if in.AppID == 0 || in.AppID == c.AppID {
				out[in.ID] = true
			}
		}
		if len(res.Installations) < 100 {
			break
		}
	}
	return out, nil
}

// revokeUserToken deletes the user token on GitHub (DELETE /applications/{client_id}/token).
// Failures are ignored: the token was never stored and expires on its own.
func (a *App) revokeUserToken(token string) {
	c := a.current()
	body, _ := json.Marshal(map[string]string{"access_token": token})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, a.cfg.APIURL+"/applications/"+url.PathEscape(c.ClientID)+"/token", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.SetBasicAuth(c.ClientID, c.ClientSecret)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "berth-panel")
	resp, err := a.cfg.HTTPClient.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
	}
}
