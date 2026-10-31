package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/evumi/berth/internal/panel/oauth"
)

// bearerTermWorld is a terminal world whose panel also runs the OAuth provider.
func bearerTermWorld(t *testing.T, clk *testClock) (*termWorld, *httptest.Server) {
	t.Helper()
	var op *httptest.Server
	var svc *oauth.Service
	tw := setupTermWorld(t, func(d *Deps) {
		var err error
		svc, err = oauth.New(oauth.Config{Store: d.Store.System(), MasterKey: []byte("oauth-api-test-master-key-0123456"),
			PanelURL: func() string { return op.URL }, Now: clk.now})
		if err != nil {
			t.Fatal(err)
		}
		d.OAuth = svc
		d.Clock = clk.now
	})
	mux := http.NewServeMux()
	mux.Handle(oauth.Path+"/", svc.Handler())
	op = httptest.NewServer(mux)
	t.Cleanup(op.Close)
	return tw, op
}

// cliStepUpLogin signs a CLI in with step-up scopes (the approver's password is required).
func cliStepUpLogin(t *testing.T, tw *termWorld, op *httptest.Server, approver *client, password string, scopes ...string) (token, grant string) {
	t.Helper()
	res, err := http.PostForm(op.URL+oauth.Path+"/device_authorization", url.Values{"client_id": {oauth.ClientID}, "scope": {"openid offline_access"}})
	must(t, err)
	var start struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	json.NewDecoder(res.Body).Decode(&start)
	res.Body.Close()
	var v oauthView
	approver.must(200, "GET", "/oauth/device?user_code="+start.UserCode, nil, &v)
	var out struct {
		Grant struct {
			ID string `json:"id"`
		} `json:"grant"`
	}
	approver.must(200, "POST", "/oauth/requests/"+v.Request.ID+"/approve",
		map[string]any{"orgs": []string{tw.orgA}, "scopes": scopes, "high_risk_ttl": "1h", "password": password}, &out)
	res, err = http.PostForm(op.URL+oauth.Path+"/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {start.DeviceCode}, "client_id": {oauth.ClientID}})
	must(t, err)
	return tokenResponse(t, res).AccessToken, out.Grant.ID
}

func dialBearer(t *testing.T, tw *termWorld, token string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// No Origin and no csrf: the CLI has neither.
	conn, res, err := websocket.Dial(ctx, tw.wsURL(tw.orgA, tw.inst, "cols=100&rows=30"),
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if conn != nil {
		t.Cleanup(func() { conn.CloseNow() })
	}
	return conn, res, err
}

func TestTerminalBearer(t *testing.T) {
	clk := &testClock{}
	tw, op := bearerTermWorld(t, clk)
	cfg := *tw.h.s.termCfg.Load()
	cfg.check = 50 * time.Millisecond
	tw.h.s.termCfg.Store(&cfg)

	// Without the terminal scope the handshake fails before any socket opens.
	plain, _ := cliStepUpLogin(t, tw, op, tw.owner, "correct horse battery", oauth.ScopeServicesRead)
	if _, res, err := dialBearer(t, tw, plain); err == nil || res == nil || res.StatusCode != 403 {
		t.Fatalf("no scope: %v %v", err, res)
	}
	if tw.terms.count() != 0 {
		t.Fatal("a terminal opened without the scope")
	}

	token, grant := cliStepUpLogin(t, tw, op, tw.owner, "correct horse battery", oauth.ScopeTerminal)
	conn, _, err := dialBearer(t, tw, token)
	if err != nil {
		t.Fatal(err)
	}
	if m := readText(t, conn); m["type"] != "ready" {
		t.Fatalf("not ready: %v", m)
	}
	ft, req := tw.terms.last(t)
	if req.Cols != 100 || req.Rows != 30 {
		t.Fatalf("request %+v", req)
	}
	stillOpen(t, conn, ft)

	// Revoking the grant ends its terminal at once.
	tw.owner.must(204, "DELETE", "/oauth/grants/"+grant, nil, nil)
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)

	// The high-risk window closing ends it at the next re-check.
	token, _ = cliStepUpLogin(t, tw, op, tw.owner, "correct horse battery", oauth.ScopeTerminal)
	conn, _, err = dialBearer(t, tw, token)
	if err != nil {
		t.Fatal(err)
	}
	if m := readText(t, conn); m["type"] != "ready" {
		t.Fatalf("not ready: %v", m)
	}
	ft, _ = tw.terms.last(t)
	clk.add(2 * time.Hour)
	expectTermError(t, conn, "revoked")
	waitClosed(t, ft)

	// A cookie session still needs Origin and csrf.
	if _, res, err := tw.dial(t, tw.owner, tw.orgA, tw.inst, "", func(h http.Header) { h.Del("Origin") }); err == nil || res.StatusCode != 403 {
		t.Fatalf("cookie without Origin: %v %v", err, res)
	}
}
