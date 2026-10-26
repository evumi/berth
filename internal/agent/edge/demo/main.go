// Command demo runs the edge proxy in front of a sample page, for the toolbar's visual tests
// and local development:
//
//	go run ./internal/agent/edge/demo -addr 127.0.0.1:18190 [-page file.html] [-assets dir] [-protected]
//
// It serves 127.0.0.1 and localhost with the toolbar on and fixed deployment metadata. With
// -protected the host requires a share link, printed at start. Without it the demo still
// serves the full toolbar.json (a real unprotected host serves a reduced one), so the
// toolbar's visual tests see every item.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/gatetoken"
)

const samplePage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Acme storefront</title>
<style>
body{margin:0;font-family:Georgia,serif;background:#fff8ee;color:#3b2f20}
header{padding:24px 32px;background:#3b2f20;color:#fff8ee;font-size:22px}
main{padding:32px;max-width:720px}
h1{font-size:40px;margin:0 0 12px}
p{font-size:18px;line-height:1.6}
.cards{display:grid;grid-template-columns:repeat(auto-fill,minmax(180px,1fr));gap:16px;margin-top:24px}
.card{background:#fff;border:1px solid #e8d9c0;border-radius:12px;height:120px}
</style></head>
<body><header>Acme</header><main><h1>Fresh coffee, roasted daily</h1>
<p>This page stands in for a user's application behind the Berth edge proxy. The toolbar is
injected before the closing body tag.</p><div class="cards"><div class="card"></div><div class="card"></div><div class="card"></div><div class="card"></div></div></main></body></html>`

func main() {
	addr := flag.String("addr", "127.0.0.1:18190", "edge listen address (loopback)")
	pageFile := flag.String("page", "", "HTML file served as the app (default: a sample page)")
	assetsDir := flag.String("assets", "", "serve toolbar.js/css from this directory instead of the embedded copies")
	protected := flag.Bool("protected", false, "require a share link (printed at start)")
	flag.Parse()

	body := []byte(samplePage)
	if *pageFile != "" {
		b, err := os.ReadFile(*pageFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		body = b
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	app := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"path":%q}`, r.URL.Path)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(body)
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = app.Serve(ln) }()

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	dep := &agentpb.EdgeDeployment{
		EnvName: "pr-42", EnvKind: "preview", ServiceName: "web", Branch: "feat/checkout-redesign",
		CommitSha: "3f9c2a7d41be0c55e1a9f0d2b6c7e8a9f0123456", CommitMessage: "Redesign the checkout page and add Apple Pay",
		PrNumber: 42, PrUrl: "https://github.com/acme/storefront/pull/42", Status: "live", DeploymentId: "dep_demo",
		OpenUrl:  "https://berth.example.com/o/acme/services/svc_web?env=env_pr42",
		LogsUrl:  "https://berth.example.com/o/acme/services/svc_web/logs?env=env_pr42",
		ShareUrl: "https://berth.example.com/o/acme/projects/prj_store?env=env_pr42&share=1",
	}
	var hosts []*agentpb.EdgeHost
	for _, h := range []string{"127.0.0.1", "localhost"} {
		hosts = append(hosts, &agentpb.EdgeHost{Host: h, OrgId: "org_demo", EnvId: "env_pr42", ServiceId: "svc_web",
			Protected: *protected, Toolbar: true, Backends: []*agentpb.EdgeBackend{{Url: "http://" + ln.Addr().String()}},
			Deployment: dep})
	}
	e := edge.New(edge.Config{Addr: *addr, AssetsDir: *assetsDir, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))})
	if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: hosts, GatePublicKeys: [][]byte{pub}, PanelUrl: "https://berth.example.com"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var handler http.Handler = e
	if !*protected {
		full := edge.ToolbarJSON(hosts[0])
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/_berth/toolbar.json" {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				_, _ = w.Write(full)
				return
			}
			e.ServeHTTP(w, r)
		})
	}
	if *protected {
		now := time.Now()
		tok, _ := gatetoken.Sign(priv, gatetoken.Claims{Type: gatetoken.TypeShare, Org: "org_demo", Env: "env_pr42",
			IAT: now.Unix(), Exp: now.Add(24 * time.Hour).Unix(), JTI: "shr_demo"})
		fmt.Printf("share link: http://%s/?%s=%s\n", *addr, edge.ShareParam, tok)
	}
	fmt.Printf("edge demo on http://%s/\n", *addr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Addr: *addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
