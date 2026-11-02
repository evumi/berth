package gate

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/routing"
	"gopkg.in/yaml.v3"
)

// edgeSender plays the ingress agent: it applies the edge table that travels with the routes.
type edgeSender struct {
	e    *edge.Server
	mu   sync.Mutex
	yaml string
}

func (s *edgeSender) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	r := m.GetRoutes()
	if err := s.e.Apply(r.GetEdge()); err != nil {
		return &agentpb.CommandResult{Ok: false, Error: err.Error()}, nil
	}
	s.mu.Lock()
	s.yaml = string(r.GetTraefikYaml())
	s.mu.Unlock()
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: r.GetVersion(), Confirmed: true}}}, nil
}

type oneIngress struct{}

func (oneIngress) IngressNodes(context.Context) ([]core.Node, error) {
	return []core.Node{{ID: "n1", Ingress: true, EdgeProxy: true}}, nil
}

type noKeys struct{}

func (noKeys) OpenCertKey(string, []byte, []byte) ([]byte, error) { return nil, nil }

func listen(t *testing.T, h http.Handler) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln
}

// TestEndToEnd runs the real gate handler (panel), the real routing refresher and the real edge
// proxy on loopback in front of an app, with a browser-like client (cookie jar, redirects).
func TestEndToEnd(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.gate.c.Now = time.Now

	// The app: records what it sees.
	var appMu sync.Mutex
	var appSeen []*http.Request
	app := listen(t, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		appMu.Lock()
		appSeen = append(appSeen, r.Clone(context.Background()))
		appMu.Unlock()
		rw.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(rw, "<html><body>app %s user=%q</body></html>", r.URL.Path, r.Header.Get("X-Berth-User"))
	}))
	// A live deployment with one healthy instance on the app.
	os := w.db.Org(w.alpha.ID)
	dep := &core.Deployment{ServiceID: w.svc.ID, EnvironmentID: w.pr1.ID, Trigger: "pr", CommitSHA: "abcdef1234567", CommitMessage: "Add checkout\n\nlong body"}
	must(t, os.CreateDeployment(ctx, dep))
	must(t, os.UpdateDeploymentStatus(ctx, dep.ID, core.DeployQueued, core.DeployLive, "", time.Now()))
	must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, ServiceID: w.svc.ID, EnvironmentID: w.pr1.ID, NodeID: "n1",
		State: core.InstanceHealthy, Weight: 100, BackendAddr: app.Addr().String()}))

	// The panel: gate + a stand-in for the SPA login page and the wake page.
	mux := http.NewServeMux()
	mux.Handle(AuthorizePath, w.gate)
	mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "panel.test") {
			fmt.Fprint(rw, "login page")
			return
		}
		fmt.Fprintf(rw, "wake page for %s", r.Host)
	})
	panel := listen(t, mux)
	_, panelPort, _ := net.SplitHostPort(panel.Addr().String())

	edgeLn, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	_, edgePort, _ := net.SplitHostPort(edgeLn.Addr().String())
	e := edge.New(edge.Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ectx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = e.Serve(ectx, edgeLn) }()

	var port int
	fmt.Sscan(edgePort, &port)
	w.gate.c.PanelURL = "http://panel.test:" + panelPort
	w.gate.c.TenantScheme, w.gate.c.TenantPort = "http", port

	sender := &edgeSender{e: e}
	ref := routing.NewRefresher(w.db, sender, oneIngress{}, noKeys{}, routing.Options{PanelBackend: "http://" + panel.Addr().String()}, nil)
	ref.SetEdge(w.gate)
	must(t, ref.RefreshRoutes(ctx))
	if !strings.Contains(sender.yaml, "service: berth-edge") || !strings.Contains(sender.yaml, "url: ${BERTH_EDGE_URL}") {
		t.Fatalf("traefik document:\n%s", sender.yaml)
	}

	// Every hostname resolves to the edge, panel.test to the panel (what DNS + Traefik do).
	newClient := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar, Timeout: 10 * time.Second, Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				h, _, _ := net.SplitHostPort(addr)
				if h == "panel.test" {
					return net.Dial(network, panel.Addr().String())
				}
				return net.Dial(network, edgeLn.Addr().String())
			}}}
	}
	get := func(c *http.Client, u string, accept string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", u, nil)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := c.Do(req)
		must(t, err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	tenant := func(host, path string) string { return "http://" + host + ":" + edgePort + path }

	// 1. Not signed in: the browser ends on the panel's login page with next=/gate/authorize.
	browser := newClient()
	resp, body := get(browser, tenant(w.prHost, "/dash?tab=1"), "text/html")
	if body != "login page" {
		t.Fatalf("step 1 ended at %s: %q", resp.Request.URL, body)
	}
	next := resp.Request.URL.Query().Get("next")
	if !strings.HasPrefix(next, AuthorizePath+"?") {
		t.Fatalf("next = %q", next)
	}
	// An API client is refused without reaching the app.
	if resp, _ := get(newClient(), tenant(w.prHost, "/api/x"), "application/json"); resp.StatusCode != 401 {
		t.Fatalf("api client: %d", resp.StatusCode)
	}

	// 2. Log in (the SPA would set this cookie), then continue to next.
	tok, hash := auth.NewToken()
	must(t, w.db.System().CreateSession(ctx, hash, w.ann.ID, time.Now().Add(time.Hour)))
	pu, _ := url.Parse(w.gate.c.PanelURL)
	browser.Jar.SetCookies(pu, []*http.Cookie{{Name: auth.SessionCookie, Value: tok, Path: "/"}})
	resp, body = get(browser, w.gate.c.PanelURL+next, "text/html")
	if resp.StatusCode != 200 || resp.Request.URL.String() != tenant(w.prHost, "/dash?tab=1") || !strings.HasPrefix(body, "<html><body>app /dash") {
		t.Fatalf("step 2: %d %s %q", resp.StatusCode, resp.Request.URL, body)
	}
	if !strings.Contains(body, edge.Snippet+"</body>") {
		t.Fatalf("toolbar not injected: %q", body)
	}
	appMu.Lock()
	last := appSeen[len(appSeen)-1]
	appMu.Unlock()
	if strings.Contains(last.Header.Get("Cookie"), "berth_gate") || last.Header.Get("X-Berth-User") != "" {
		t.Fatalf("app saw %v", last.Header)
	}
	// The toolbar's metadata comes from the panel's store.
	_, meta := get(browser, tenant(w.prHost, "/_berth/toolbar.json"), "application/json")
	for _, want := range []string{`"name":"pr-1"`, `"branch":"feat/x"`, `"sha":"abcdef1234567"`, `"message":"Add checkout"`, `"status":"live"`,
		`/o/` + w.alpha.ID + `/services/` + w.svc.ID + `?env=` + w.pr1.ID, `share=1`} {
		if !strings.Contains(meta, want) {
			t.Fatalf("toolbar.json lacks %s: %s", want, meta)
		}
	}

	// 3. Bob (other org) is refused at the panel and never gets a cookie for the host.
	bobClient := newClient()
	btok, bhash := auth.NewToken()
	must(t, w.db.System().CreateSession(ctx, bhash, w.bob.ID, time.Now().Add(time.Hour)))
	bobClient.Jar.SetCookies(pu, []*http.Cookie{{Name: auth.SessionCookie, Value: btok, Path: "/"}})
	if resp, _ := get(bobClient, tenant(w.prHost, "/"), "text/html"); resp.StatusCode != 403 {
		t.Fatalf("bob: %d at %s", resp.StatusCode, resp.Request.URL)
	}

	// 4. Forwarding the user is opt-in.
	p, err := os.Project(ctx, w.project.ID)
	must(t, err)
	p.Protection.ForwardUser = true
	must(t, os.UpdateProject(ctx, p))
	must(t, ref.RefreshRoutes(ctx))
	if _, body := get(browser, tenant(w.prHost, "/me"), "text/html"); !strings.Contains(body, `user="ann@example.com"`) {
		t.Fatalf("forward user: %q", body)
	}

	// 5. A share link opens the preview without an account, until it is revoked.
	l := &core.ShareLink{EnvironmentID: w.pr1.ID, Host: w.prHost, CreatedBy: w.ann.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	must(t, os.CreateShareLink(ctx, l))
	link, err := w.gate.ShareURL(l)
	must(t, err)
	guest := newClient()
	resp, body = get(guest, link, "text/html")
	if resp.StatusCode != 200 || strings.Contains(resp.Request.URL.RawQuery, "_berth_share") || !strings.HasPrefix(body, "<html><body>app /") {
		t.Fatalf("share: %d %s %q", resp.StatusCode, resp.Request.URL, body)
	}
	if _, body := get(guest, tenant(w.prHost, "/again"), "text/html"); !strings.HasPrefix(body, "<html><body>app /again") || strings.Contains(body, "ann@") {
		t.Fatalf("share cookie: %q", body)
	}
	// The share link is for pr-1 only.
	if resp, _ := get(newClient(), strings.Replace(link, w.prHost, w.sleepyHost, 1), "text/html"); !strings.Contains(resp.Request.URL.String(), "panel.test") {
		t.Fatalf("share link opened another environment: %s", resp.Request.URL)
	}
	must(t, os.RevokeShareLink(ctx, l.ID, time.Now()))
	must(t, ref.RefreshRoutes(ctx))
	if resp, body := get(guest, tenant(w.prHost, "/again"), "text/html"); body != "login page" {
		t.Fatalf("revoked share: %d %s %q", resp.StatusCode, resp.Request.URL, body)
	}

	// 6. A sleeping preview's wake page (the panel) is behind the gate too, Host preserved.
	if _, body := get(newClient(), tenant(w.sleepyHost, "/"), "text/html"); body != "login page" {
		t.Fatalf("sleeping preview without login: %q", body)
	}
	if resp, body := get(browser, tenant(w.sleepyHost, "/"), "text/html"); body != "wake page for "+w.sleepyHost+":"+edgePort {
		t.Fatalf("wake: %d %q", resp.StatusCode, body)
	}

	// 7. Turning protection off opens the preview to everyone.
	p.Protection.Previews = false
	must(t, os.UpdateProject(ctx, p))
	must(t, ref.RefreshRoutes(ctx))
	if resp, body := get(newClient(), tenant(w.prHost, "/open"), "text/html"); resp.StatusCode != 200 || !strings.Contains(body, "app /open") || !strings.Contains(body, edge.Snippet) {
		t.Fatalf("unprotected: %d %q", resp.StatusCode, body)
	}
	// And toolbar off as well: the hostname still uses the edge for platform error handling.
	p.Toolbar.Previews = false
	must(t, os.UpdateProject(ctx, p))
	must(t, ref.RefreshRoutes(ctx))
	// (Bravo's protected preview still goes through the edge.)
	var doc struct {
		HTTP struct {
			Routers map[string]struct {
				Rule    string `yaml:"rule"`
				Service string `yaml:"service"`
			} `yaml:"routers"`
		} `yaml:"http"`
	}
	must(t, yaml.Unmarshal([]byte(sender.yaml), &doc))
	direct := false
	for _, rt := range doc.HTTP.Routers {
		if rt.Rule == "Host(`"+w.prHost+"`)" {
			direct = rt.Service == routing.EdgeService
		}
	}
	if !direct {
		t.Fatalf("pr-1 missing the platform edge route:\n%s", sender.yaml)
	}
}
