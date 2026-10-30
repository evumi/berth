package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func testPanel(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/oauth/.well-known/openid-configuration" {
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": server.URL + "/oauth", "authorization_endpoint": server.URL + "/oauth/authorize", "token_endpoint": server.URL + "/oauth/token", "device_authorization_endpoint": server.URL + "/oauth/device_authorization", "revocation_endpoint": server.URL + "/oauth/revoke"})
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func seed(t *testing.T, s store, panel string, expired bool) {
	t.Helper()
	if err := os.Chmod(s.dir, 0700); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lock(context.Background(), panel)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	expiry := time.Now().Add(time.Hour)
	if expired {
		expiry = time.Now().Add(-time.Hour)
	}
	if err := s.save(&credentials{Panel: panel, Token: &oauth2.Token{AccessToken: "access-secret", RefreshToken: "refresh-secret", TokenType: "Bearer", Expiry: expiry}}); err != nil {
		t.Fatal(err)
	}
}

func TestPanelValidation(t *testing.T) {
	for _, s := range []string{"https://panel.example", "http://127.0.0.1:7000", "http://[::1]:7000", "http://localhost:7000"} {
		if _, err := normalizePanel(s); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{"http://panel.example", "https://user:pass@panel.example", "https://panel.example/path", "https://panel.example?x=1", "file:///tmp/x", ""} {
		if _, err := normalizePanel(s); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestBrowserPKCERejectsWrongState(t *testing.T) {
	var challenge string
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge || r.Form.Get("code") != "approved" || r.Form.Get("client_id") != clientID {
			t.Error("invalid PKCE exchange")
			http.Error(w, "bad", 400)
			return
		}
		io.WriteString(w, `{"access_token":"access-secret","refresh_token":"refresh-secret","token_type":"Bearer","expires_in":3600}`)
	})
	ctx, cancel := context.WithTimeout(authContext(context.Background(), transport()), 5*time.Second)
	defer cancel()
	cfg, _, err := discover(ctx, transport(), server.URL, defaultScopes)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	token, err := browserLogin(ctx, cfg, "test-machine", &output, func(ctx context.Context, target string) error {
		u, _ := url.Parse(target)
		q := u.Query()
		challenge = q.Get("code_challenge")
		if q.Get("code_challenge_method") != "S256" || q.Get("device_name") != "test-machine" {
			t.Error("missing auth parameters")
		}
		callback := q.Get("redirect_uri")
		res, err := http.Get(callback + "?state=wrong&code=attacker")
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Error("wrong state accepted")
		}
		res, err = http.Get(callback + "?state=" + url.QueryEscape(q.Get("state")) + "&code=approved")
		if err != nil {
			return err
		}
		res.Body.Close()
		<-ctx.Done()
		return ctx.Err()
	})
	if err != nil || token.AccessToken != "access-secret" {
		t.Fatalf("token=%v err=%v", token != nil, err)
	}
	if strings.Contains(output.String(), "access-secret") || strings.Contains(output.String(), "refresh-secret") {
		t.Fatal("tokens leaked")
	}
}

func TestDeviceLoginAndDenial(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprint(denied), func(t *testing.T) {
			var polls int
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				switch r.URL.Path {
				case "/oauth/device_authorization":
					if r.Form.Get("device_name") != "headless" {
						t.Error("missing device name")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"device_code": "device-secret", "user_code": "ABCD-EFGH", "verification_uri": "http://" + r.Host + "/cli/authorize", "expires_in": 30, "interval": 1})
				case "/oauth/token":
					if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || r.Form.Get("device_code") != "device-secret" {
						t.Error("wrong device exchange")
					}
					polls++
					if denied {
						w.WriteHeader(400)
						io.WriteString(w, `{"error":"access_denied"}`)
						return
					}
					if polls == 1 {
						w.WriteHeader(400)
						io.WriteString(w, `{"error":"authorization_pending"}`)
						return
					}
					io.WriteString(w, `{"access_token":"access-secret","refresh_token":"refresh-secret","token_type":"Bearer","expires_in":3600}`)
				}
			})
			ctx, cancel := context.WithTimeout(authContext(context.Background(), transport()), 8*time.Second)
			defer cancel()
			cfg, _, err := discover(ctx, transport(), server.URL, defaultScopes)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			tok, err := deviceLogin(ctx, cfg, "headless", &out)
			if denied {
				if err == nil || !strings.Contains(err.Error(), "access_denied") {
					t.Fatalf("denial: %v", err)
				}
			} else if err != nil || tok.AccessToken != "access-secret" {
				t.Fatalf("device: %v", err)
			}
			if !strings.Contains(out.String(), "ABCD-EFGH") || strings.Contains(out.String(), "device-secret") {
				t.Fatal("bad device output")
			}
		})
	}
}

func TestConcurrentRefreshAndLogout(t *testing.T) {
	var rotations atomic.Int32
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/oauth/token":
			rotations.Add(1)
			if r.Form.Get("refresh_token") != "refresh-secret" {
				t.Error("incorrect refresh")
			}
			io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600}`)
		case "/api/v1/me":
			if r.Header.Get("Authorization") != "Bearer new-access" {
				t.Error("wrong bearer")
			}
			io.WriteString(w, `{"user":{"id":"u"}}`)
		case "/oauth/revoke":
			if r.Form.Get("token") != "new-refresh" || r.Form.Get("token_type_hint") != "refresh_token" {
				t.Error("wrong revocation")
			}
		default:
			http.NotFound(w, r)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, true)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			var out bytes.Buffer
			if err := request(context.Background(), s, server.URL, transport(), "GET", "/me", nil, &out); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if rotations.Load() != 1 {
		t.Fatalf("rotations=%d", rotations.Load())
	}
	c, err := s.read(server.URL)
	if err != nil || c.Token.RefreshToken != "new-refresh" {
		t.Fatalf("rotation not persisted: %v", err)
	}
	info, _ := os.Stat(s.path(server.URL))
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("credential permissions %v", info.Mode())
	}
	if err := logout(context.Background(), s, server.URL, transport()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path(server.URL)); !os.IsNotExist(err) {
		t.Fatal("credentials retained")
	}
}

func TestRevocationFailureRetainsCredentials(t *testing.T) {
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 503) })
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	if err := logout(context.Background(), s, server.URL, transport()); err == nil {
		t.Fatal("expected revocation failure")
	}
	if _, err := s.read(server.URL); err != nil {
		t.Fatal("lost credentials on failed revoke")
	}
}

func TestRejectForeignDiscovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": "http://" + r.Host + "/oauth", "authorization_endpoint": "https://attacker.example/authorize"})
	}))
	defer server.Close()
	if _, _, err := discover(context.Background(), transport(), server.URL, nil); err == nil {
		t.Fatal("accepted foreign OAuth endpoint")
	}
}

func TestAPINeverFollowsRedirectOrLeaksErrorBody(t *testing.T) {
	var leaked atomic.Bool
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Store(true) }))
	defer foreign.Close()
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, foreign.URL, 302) })
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	var out bytes.Buffer
	err := request(context.Background(), s, server.URL, transport(), "GET", "/me", nil, &out)
	if err == nil || leaked.Load() {
		t.Fatal("followed redirect")
	}
	for _, path := range []string{"https://attacker.example", "//attacker.example", "/../oauth/token", "/%2e%2e/oauth/token"} {
		if err := request(context.Background(), s, server.URL, transport(), "GET", path, nil, &out); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
	err = safeAuthError(&oauth2.RetrieveError{Response: &http.Response{StatusCode: 400}, Body: []byte("refresh-secret"), ErrorCode: "invalid_grant"})
	if strings.Contains(err.Error(), "refresh-secret") {
		t.Fatal("leaked error body")
	}
}

func TestRefreshSaveFailureRevokesNewToken(t *testing.T) {
	for _, revokeFails := range []bool{false, true} {
		t.Run(fmt.Sprint(revokeFails), func(t *testing.T) {
			s := store{dir: t.TempDir()}
			var revoked string
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				switch r.URL.Path {
				case "/oauth/token":
					// Keep the old credential file but make temporary-file creation fail.
					if err := os.Rename(s.dir, s.dir+"-saved"); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(s.dir, nil, 0600); err != nil {
						t.Fatal(err)
					}
					io.WriteString(w, `{"access_token":"rotated-access","refresh_token":"rotated-refresh","token_type":"Bearer","expires_in":3600}`)
				case "/oauth/revoke":
					revoked = r.Form.Get("token")
					if revokeFails {
						w.WriteHeader(503)
					}
				}
			})
			seed(t, s, server.URL, true)
			t.Cleanup(func() { os.Remove(s.dir); os.RemoveAll(s.dir + "-saved") })
			_, err := accessToken(context.Background(), s, server.URL, transport())
			if err == nil || !strings.Contains(err.Error(), "logout --local") || !strings.Contains(err.Error(), "followed by berth login") {
				t.Fatalf("recovery error: %v", err)
			}
			if revoked != "rotated-refresh" {
				t.Fatalf("revoked %q", revoked)
			}
			if revokeFails && !strings.Contains(err.Error(), "panel settings") {
				t.Fatalf("missing manual revocation: %v", err)
			}
			if !revokeFails && !strings.Contains(err.Error(), "grant was revoked") {
				t.Fatalf("missing revocation result: %v", err)
			}
			if strings.Contains(err.Error(), "rotated-refresh") || strings.Contains(err.Error(), "rotated-access") {
				t.Fatal("token leaked")
			}
			if err := os.Remove(s.dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(s.dir+"-saved", s.dir); err != nil {
				t.Fatal(err)
			}
			if err := Run(context.Background(), []string{"logout", "--local", "--panel", server.URL, "--config-dir", s.dir}, io.Discard, io.Discard, "test"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(s.path(server.URL)); !os.IsNotExist(err) {
				t.Fatal("recovery retained credentials")
			}
		})
	}
}
