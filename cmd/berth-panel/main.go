// Command berth-panel is the control plane: REST API, SPA, orchestrator and agent gRPC server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/debugsrv"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/panel/agentchain"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/analytics"
	"github.com/evumi/berth/internal/panel/api"
	"github.com/evumi/berth/internal/panel/apitokens"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/capacity"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/coldarchive"
	projconfig "github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/d2"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/dbingress"
	"github.com/evumi/berth/internal/panel/demo"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/diskguard"
	"github.com/evumi/berth/internal/panel/duckquery"
	"github.com/evumi/berth/internal/panel/eastwest"
	"github.com/evumi/berth/internal/panel/edgecache"
	"github.com/evumi/berth/internal/panel/edgelogs"
	panelflags "github.com/evumi/berth/internal/panel/flags"
	"github.com/evumi/berth/internal/panel/gate"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/evumi/berth/internal/panel/ghoidc"
	"github.com/evumi/berth/internal/panel/gitconn"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/hostdns"
	"github.com/evumi/berth/internal/panel/ingress"
	"github.com/evumi/berth/internal/panel/maintenance"
	"github.com/evumi/berth/internal/panel/meshadmin"
	"github.com/evumi/berth/internal/panel/moe"
	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/panelurl"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/publictcp"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/remotebuild"
	declresources "github.com/evumi/berth/internal/panel/resources"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scaletozero"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/staticstore"
	"github.com/evumi/berth/internal/panel/statuspage"
	"github.com/evumi/berth/internal/panel/storageproxy"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/telemetry"
	"github.com/evumi/berth/internal/panel/templates"
	"github.com/evumi/berth/internal/panel/updates"
	"github.com/evumi/berth/internal/panel/waf"
	"github.com/evumi/berth/internal/panel/webui"
	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

var version = "dev"

type config struct {
	mesh                meshadmin.Settings // the effective ones, applyMeshSettings
	dataDir             string
	store               storeFlags // --database-url: PostgreSQL instead of SQLite (store.go)
	templateCatalogURL  string
	httpAddr            string
	grpcAddr            string
	advertiseGRPC       string
	actionsWorkflowRefs string
	panelURL            string
	internalURL         string // operator-only Config fallback (internal_url.go)
	baseDomain          string
	placementDNS        string
	publicIP            string
	acmeEmail           string
	acmeDir             string
	acmeOff             bool
	// ---- custom domain DNS checks (owner: orchestrator, certs) ----
	dnsCheckResolvers string
	ingressAddresses  string
	domainCNAMETarget string
	// ---- end custom domain DNS checks ----
	jsonLogs          bool
	trustedProxies    string
	standby           bool // --standby: a restored panel that must not write (healthz.go)
	gh                githubFlags
	p2                p2Flags        // P2 data & ecosystem (p2.go)
	imports           importFlags    // database dump imports (dbimport.go)
	alerts            alertFlags     // alerts and uptime monitors (alerts.go)
	multi             multiNodeFlags // P1 multi-node (mesh, registry, installer)
	edge              edgeFlags      // east-west + multi-ingress routing (eastwest.go)
	gate              gateFlags      // preview protection and toolbar (gate.go)
	panelDomain       domainFlags    // panel domain set from the UI (paneldomain.go)
	deployLogKeep     int            // log retention (owner: orchestrator)
	deployLogDays     int
	deployConcurrency int           // 0: 2 per online node, 4 to 16
	update            updateFlags   // self-update (update.go)
	pprofAddr         string        // loopback pprof endpoint (off by default)
	kvMemoryMB        int           // maxmemory of new project Valkeys (capabilities)
	kvMaxRegions      int           // regions (cells) of a regional project Valkey; 1 turns it off
	queuePerDay       int           // queue messages and alarms per environment and day (capabilities)
	disaster          disasterFlags // encrypted control-plane recovery archives
	logs              logFlags      // runtime log history and log drains (runtimelogs.go)
	mcp               mcpFlags      // remote MCP endpoint (mcp.go)
	demoMode          bool          // --demo-mode / BERTH_DEMO_MODE
	demoTTL           time.Duration // --demo-ttl / BERTH_DEMO_TTL
	duckdbBin         string        // --duckdb-bin / BERTH_DUCKDB_BIN
	duckdbMirror      string        // --duckdb-mirror / BERTH_DUCKDB_MIRROR
}

// ---- P1 GitHub App + previews (owner: github/previews) ----

type githubFlags struct {
	appID             int64
	slug              string
	keyFile           string
	webhookSecretFile string
	clientID          string
	clientSecretFile  string
	apiURL            string
	webURL            string
	previewIdleHours  int
	maxPreviews       int
	gitTokenFile      string
	gitTokenHosts     string
	gitTokenOrgs      string
}

func (g *githubFlags) register() {
	flag.Int64Var(&g.appID, "github-app-id", envInt64("BERTH_GITHUB_APP_ID"), "GitHub App id (env BERTH_GITHUB_APP_ID)")
	flag.StringVar(&g.slug, "github-app-slug", os.Getenv("BERTH_GITHUB_APP_SLUG"), "GitHub App URL name, as in github.com/apps/<slug> (env BERTH_GITHUB_APP_SLUG)")
	flag.StringVar(&g.keyFile, "github-private-key", os.Getenv("BERTH_GITHUB_PRIVATE_KEY_FILE"), "path of the GitHub App private key PEM (env BERTH_GITHUB_PRIVATE_KEY_FILE)")
	flag.StringVar(&g.webhookSecretFile, "github-webhook-secret-file", os.Getenv("BERTH_GITHUB_WEBHOOK_SECRET_FILE"),
		"file holding the GitHub webhook secret (or env BERTH_GITHUB_WEBHOOK_SECRET); without one every webhook is rejected")
	flag.StringVar(&g.clientID, "github-client-id", os.Getenv("BERTH_GITHUB_CLIENT_ID"),
		"OAuth client id of the GitHub App given by flags (env BERTH_GITHUB_CLIENT_ID); with the client secret, connects verify the GitHub user")
	flag.StringVar(&g.clientSecretFile, "github-client-secret-file", os.Getenv("BERTH_GITHUB_CLIENT_SECRET_FILE"),
		"file holding the GitHub App's OAuth client secret (or env BERTH_GITHUB_CLIENT_SECRET)")
	flag.StringVar(&g.apiURL, "github-api-url", "https://api.github.com", "GitHub API base URL (GitHub Enterprise: https://<host>/api/v3; tests: an emulator)")
	flag.StringVar(&g.webURL, "github-url", "https://github.com", "GitHub web URL: app creation, install and authorization pages")
	flag.StringVar(&g.webURL, "github-web-url", "https://github.com", "same as --github-url")
	flag.IntVar(&g.previewIdleHours, "preview-idle-hours", 24, "default hours without traffic or deploys before a preview sleeps (projects override)")
	flag.IntVar(&g.maxPreviews, "max-previews", 10, "default preview environments per org (org max_previews overrides): no new preview is created at the limit (sleeping and pending previews count), and the least recently used ones are put to sleep while more are awake")
	// ---- static clone token (owner: orchestrator) ----
	flag.StringVar(&g.gitTokenFile, "git-token-file", os.Getenv("BERTH_GIT_TOKEN_FILE"),
		"file holding a static git clone token (or env BERTH_GIT_TOKEN); used only with --git-token-hosts and --git-token-orgs")
	flag.StringVar(&g.gitTokenHosts, "git-token-hosts", "", "comma-separated hosts (exact match) that receive the static git token")
	flag.StringVar(&g.gitTokenOrgs, "git-token-orgs", "", "comma-separated org ids whose services may use the static git token")
}

// staticGitToken is the opt-in operator token: sent only to listed hosts for listed orgs.
func staticGitToken(g githubFlags, log *slog.Logger) (deploy.ScopedGitToken, error) {
	tok := os.Getenv("BERTH_GIT_TOKEN")
	if g.gitTokenFile != "" {
		b, err := os.ReadFile(g.gitTokenFile)
		if err != nil {
			return deploy.ScopedGitToken{}, fmt.Errorf("git token: %w", err)
		}
		tok = string(b)
	}
	s := deploy.NewScopedGitToken(tok, g.gitTokenHosts, g.gitTokenOrgs)
	if s.Token != "" && !s.Enabled() {
		log.Warn("a static git token is set but --git-token-hosts or --git-token-orgs is empty; it is not used")
	}
	return s, nil
}

func envInt64(name string) int64 {
	n, _ := strconv.ParseInt(os.Getenv(name), 10, 64)
	return n
}

// newGitHubApp builds the app from flags, or without credentials when no --github-app-id is
// given: a platform admin then creates the app from the UI (github.Settings), which installs
// its credentials at runtime. Secrets come from files or env, never argv.
func newGitHubApp(c config, panelURL func() string, log *slog.Logger) (*github.App, error) {
	cfg := github.Config{AppID: c.gh.appID, Slug: c.gh.slug, APIURL: c.gh.apiURL, WebURL: c.gh.webURL,
		ClientID: c.gh.clientID, PanelURLFunc: panelURL, Log: log}
	if c.gh.keyFile != "" {
		k, err := github.LoadPrivateKey(c.gh.keyFile)
		if err != nil {
			return nil, fmt.Errorf("github app key: %w", err)
		}
		cfg.PrivateKey = k
	}
	cfg.WebhookSecret = os.Getenv("BERTH_GITHUB_WEBHOOK_SECRET")
	if c.gh.webhookSecretFile != "" {
		b, err := os.ReadFile(c.gh.webhookSecretFile)
		if err != nil {
			return nil, fmt.Errorf("github webhook secret: %w", err)
		}
		cfg.WebhookSecret = strings.TrimSpace(string(b))
	}
	cfg.ClientSecret = os.Getenv("BERTH_GITHUB_CLIENT_SECRET")
	if c.gh.clientSecretFile != "" {
		b, err := os.ReadFile(c.gh.clientSecretFile)
		if err != nil {
			return nil, fmt.Errorf("github client secret: %w", err)
		}
		cfg.ClientSecret = strings.TrimSpace(string(b))
	}
	app := github.New(cfg)
	if app.Configured() {
		log.Info("GitHub App configured by flags", "app_id", c.gh.appID, "slug", c.gh.slug, "oauth", app.OAuthReady())
	} else if c.gh.appID != 0 || c.gh.keyFile != "" {
		log.Warn("GitHub App is missing its id, private key or webhook secret; GitHub features are off")
	}
	return app, nil
}

// githubSealer seals the UI-created app's secrets with the master key (AAD names the field).
type githubSealer struct{ box *secrets.Box }

func (s githubSealer) Seal(id string, p []byte) ([]byte, []byte, error) {
	return s.box.SealCertKey(id, p)
}
func (s githubSealer) Open(id string, c, n []byte) ([]byte, error) {
	return s.box.OpenCertKey(id, c, n)
}

// ---- end P1 GitHub App + previews ----

func main() {
	if handled, err := handoffCommand(os.Args[1:], os.Stdout); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "berth-panel:", err)
			os.Exit(1)
		}
		return
	}
	if handled, err := migrateDBCommand(os.Args[1:], os.Stdout); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "berth-panel:", err)
			os.Exit(1)
		}
		return
	}
	if handled, err := recoveryCommand(os.Args[1:], os.Stdout); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "berth-panel:", err)
			os.Exit(1)
		}
		return
	}
	// A soft memory limit makes the GC return memory after bursts (builds, Railpack planning)
	// instead of holding the high-water mark. GOMEMLIMIT overrides it.
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(128 << 20)
	}
	var c config
	flag.StringVar(&c.dataDir, "data-dir", "/var/lib/berth/panel", "panel data directory (database, master key, CA)")
	flag.StringVar(&c.httpAddr, "http", "127.0.0.1:7000", "HTTP listen address (API + UI); Traefik fronts it")
	flag.StringVar(&c.grpcAddr, "grpc", "0.0.0.0:7001", "agent gRPC listen address")
	flag.StringVar(&c.advertiseGRPC, "advertise-grpc", "", "host:port agents dial (default: the gRPC listen address, 127.0.0.1 if unspecified)")
	flag.StringVar(&c.actionsWorkflowRefs, "actions-workflow-refs", "", "comma-separated trusted reusable workflow OIDC refs (owner/repo/.github/workflows/build.yml@refs/tags/version); empty disables remote builds")
	// ---- remote template catalog (owner: templates) ----
	flag.StringVar(&c.templateCatalogURL, "template-catalog-url", envOr("BERTH_TEMPLATE_CATALOG_URL", templates.DefaultCatalogURL), "https URL of a remote template catalog pointer, <base>/v1/latest.json, merged with the built-in templates and refreshed every 10 minutes (env BERTH_TEMPLATE_CATALOG_URL; \"off\": built-in templates only)")
	// ---- end remote template catalog ----
	flag.StringVar(&c.panelURL, "panel-url", "", "public URL of the panel, e.g. https://berth.example.com (empty: local only); a panel domain bound in Settings overrides it, this stays the fallback")
	// ---- trusted internal API origin (owner: config) ----
	flag.StringVar(&c.internalURL, "internal-url", os.Getenv("BERTH_INTERNAL_URL"), "HTTPS panel origin reachable privately by apps and external API clients; requires private DNS, a trusted TLS certificate and an existing listener (env BERTH_INTERNAL_URL)")
	// ---- end trusted internal API origin ----
	flag.StringVar(&c.baseDomain, "base-domain", "", "base domain for generated hostnames (empty: sslip.io on --public-ip)")
	flag.StringVar(&c.publicIP, "public-ip", "127.0.0.1", "public IP of the ingress, used for sslip.io names")
	// ---- placement-aware generated hostnames (owner: integrator) ----
	flag.StringVar(&c.placementDNS, "placement-dns", os.Getenv("BERTH_PLACEMENT_DNS"), "comma-separated organization slugs or ids (\"*\": all) whose generated hostnames get their own A records, through the platform default DNS provider, listing only the ingress nodes that run them; empty: off, records published before are removed (env BERTH_PLACEMENT_DNS)")
	// ---- end placement-aware generated hostnames ----
	flag.StringVar(&c.acmeEmail, "acme-email", "", "ACME account email")
	flag.StringVar(&c.acmeDir, "acme-directory", "letsencrypt", "letsencrypt | staging | pebble | <directory URL>")
	flag.BoolVar(&c.acmeOff, "no-acme", false, "do not issue certificates (local development)")
	// ---- custom domain DNS checks (owner: orchestrator, certs) ----
	flag.StringVar(&c.dnsCheckResolvers, "dns-check-resolvers", os.Getenv("BERTH_DNS_CHECK_RESOLVERS"), "comma-separated resolver IPs for custom domain DNS checks (default: Cloudflare, Google, Quad9, OpenDNS, AliDNS and DNSPod, asked at the same time; \"system\": the host resolver) (env BERTH_DNS_CHECK_RESOLVERS)")
	flag.StringVar(&c.ingressAddresses, "ingress-addresses", os.Getenv("BERTH_INGRESS_ADDRESSES"), "comma-separated extra public IPs or hostnames that reach the ingress (NAT, load balancer), accepted by custom domain DNS checks and shown as A/AAAA targets (env BERTH_INGRESS_ADDRESSES)")
	flag.StringVar(&c.domainCNAMETarget, "domain-cname-target", os.Getenv("BERTH_DOMAIN_CNAME_TARGET"), "hostname that resolves to the ingress, offered as the CNAME target for custom subdomains (env BERTH_DOMAIN_CNAME_TARGET)")
	// ---- end custom domain DNS checks ----
	flag.BoolVar(&c.jsonLogs, "json-logs", false, "log as JSON")
	// ---- login limiting (owner: panel-core) ----
	flag.BoolVar(&c.standby, "standby", os.Getenv("BERTH_STANDBY") == "1", "start as a standby for a planned panel move (env BERTH_STANDBY=1): opens the database and the HTTP address but answers readiness 503 \"standby\" and every request 503, accepts no agent and runs no background loop, so it never writes while the active panel runs; promote it by restarting without this flag once the active panel is stopped (docs/RECOVERY.md)")
	flag.StringVar(&c.trustedProxies, "trusted-proxy", "", "comma-separated CIDRs or addresses of reverse proxies whose X-Forwarded-For names the client, in addition to loopback (Traefik on this host), which is always trusted; \"none\" trusts no proxy, not even loopback")
	// ---- deployment log retention (owner: orchestrator) ----
	flag.IntVar(&c.deployLogKeep, "deploy-log-keep", deploy.DefaultLogKeep, "build logs and deploy timelines kept per service and environment: the newest N deployments (the live and running ones always keep theirs); at least 1")
	flag.IntVar(&c.deployLogDays, "deploy-log-days", int(deploy.DefaultLogMaxAge/(24*time.Hour)), "build logs and deploy timelines older than this many days are deleted (deployment rows stay); at least 1")
	// ---- end deployment log retention ----
	flag.IntVar(&c.deployConcurrency, "deploy-concurrency", int(envInt64("BERTH_DEPLOY_CONCURRENCY")), "deployments the panel runs at once (env BERTH_DEPLOY_CONCURRENCY); 0 (default): 2 per online node, at least 4 and at most 16, re-evaluated as nodes join or leave")
	flag.StringVar(&c.pprofAddr, "pprof", "", "serve Go pprof profiles on this loopback address, e.g. 127.0.0.1:6060 (empty: off)")
	// ---- project capabilities (owner: integrator) ----
	flag.IntVar(&c.kvMaxRegions, "kv-max-regions", core.MaxValkeyCells, "most regions (one Valkey cell each) a project's KV store can span in regional mode (2 to 4); 1 turns regional mode off")
	flag.IntVar(&c.kvMemoryMB, "kv-memory-mb", capabilities.DefaultMemoryMB, "maxmemory (MB) of each new project's Valkey (kv, queues, alarms); writes past it fail (noeviction)")
	flag.IntVar(&c.queuePerDay, "queue-messages-per-day", queues.DefaultMessagesPerDay, "queue messages and alarms each environment may send per UTC day (0: no limit)")
	// ---- end project capabilities ----
	// ---- single-VM demo mode ----
	demoEnv := strings.ToLower(strings.TrimSpace(os.Getenv("BERTH_DEMO_MODE")))
	demoDefaultOn := demoEnv == "1" || demoEnv == "true" || demoEnv == "yes"
	demoDefaultTTL := demo.DefaultTTL
	var demoTTLEnvErr error
	if rawTTL := strings.TrimSpace(os.Getenv("BERTH_DEMO_TTL")); rawTTL != "" {
		if d, err := time.ParseDuration(rawTTL); err == nil {
			demoDefaultTTL = d
		} else {
			demoTTLEnvErr = fmt.Errorf("BERTH_DEMO_TTL=%q: %w", rawTTL, err)
		}
	}
	flag.BoolVar(&c.demoMode, "demo-mode", demoDefaultOn, "enable public demo mode with a shared demo account and automatic TTL cleanup of non-protected projects/services (env BERTH_DEMO_MODE=true)")
	flag.DurationVar(&c.demoTTL, "demo-ttl", demoDefaultTTL, "lifetime of non-protected demo projects and services before automatic cleanup, e.g. 4h (1h to 24h; env BERTH_DEMO_TTL)")
	flag.StringVar(&c.duckdbBin, "duckdb-bin", os.Getenv("BERTH_DUCKDB_BIN"), "optional path to standalone duckdb CLI binary for isolated cold Parquet OLAP queries (env BERTH_DUCKDB_BIN)")
	flag.StringVar(&c.duckdbMirror, "duckdb-mirror", os.Getenv("BERTH_DUCKDB_MIRROR"), "optional HTTPS mirror base URL for pinned DuckDB CLI release tarballs (env BERTH_DUCKDB_MIRROR)")
	// ---- end single-VM demo mode ----
	c.gh.register()
	c.p2.register()
	c.imports.register()
	c.alerts.register()
	c.multi.register()
	c.edge.register()
	c.gate.register()
	c.update.register()
	c.panelDomain.register()
	c.logs.register() // runtime log history and log drains (owner: logs)
	c.mcp.register()  // remote MCP endpoint (owner: panel-core)
	c.disaster.register(flag.CommandLine)
	c.store.register(flag.CommandLine)
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if c.panelDomain.reset {
		dbURL, err := c.store.value()
		if err == nil {
			err = resetPanelDomainOn(c.dataDir, dbURL)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "berth-panel:", err)
			os.Exit(1)
		}
		return
	}
	if c.kvMaxRegions < 1 || c.kvMaxRegions > core.MaxValkeyCells {
		fmt.Fprintf(os.Stderr, "berth-panel: --kv-max-regions must be 1 to %d\n", core.MaxValkeyCells)
		os.Exit(2)
	}
	if c.kvMemoryMB < 16 || c.kvMemoryMB > 1<<20 {
		fmt.Fprintln(os.Stderr, "berth-panel: --kv-memory-mb must be at least 16")
		os.Exit(2)
	}
	if c.deployConcurrency < 0 || c.deployConcurrency > 256 {
		fmt.Fprintln(os.Stderr, "berth-panel: --deploy-concurrency / BERTH_DEPLOY_CONCURRENCY must be between 0 and 256")
		os.Exit(2)
	}
	if c.demoMode {
		demoTTLFlagSet := false
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "demo-ttl" {
				demoTTLFlagSet = true
			}
		})
		if demoTTLEnvErr != nil && !demoTTLFlagSet {
			fmt.Fprintf(os.Stderr, "berth-panel: invalid %v (example: 4h)\n", demoTTLEnvErr)
			os.Exit(2)
		}
		if c.demoTTL < demo.MinTTL || c.demoTTL > demo.MaxTTL {
			fmt.Fprintf(os.Stderr, "berth-panel: --demo-ttl must be between %s and %s\n", demo.MinTTL, demo.MaxTTL)
			os.Exit(2)
		}
	}
	if err := checkRetentionFlags(c.deployLogKeep, c.deployLogDays); err != nil {
		fmt.Fprintln(os.Stderr, "berth-panel:", err)
		os.Exit(2)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if c.jsonLogs {
		log = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	slog.SetDefault(log)

	// Self-update: a new binary on trial rolls back when it cannot start (update.go).
	guard, err := updates.StartGuard(c.dataDir, version, log)
	if errors.Is(err, updates.ErrRolledBack) {
		log.Error("update rolled back", "err", err)
		restartSelf(log)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = run(ctx, c, log, guard)
	stop()
	switch {
	case errors.Is(err, errRestart):
		restartSelf(log)
	case err != nil:
		log.Error("berth-panel stopped", "err", err)
		// A new version that failed (migrations, listeners, not serving) restores the old one.
		if rerr := guard.Rollback(err); rerr != nil {
			log.Error("update rolled back", "err", rerr)
			restartSelf(log)
		}
		os.Exit(1)
	}
}

// checkRetentionFlags refuses values that cannot mean what they say: 0 would keep no log at
// all (or, as the orchestrator reads zero, silently the default), so both must be at least 1.
func checkRetentionFlags(keep, days int) error {
	if keep < 1 {
		return fmt.Errorf("--deploy-log-keep must be at least 1 (got %d)", keep)
	}
	if days < 1 {
		return fmt.Errorf("--deploy-log-days must be at least 1 (got %d)", days)
	}
	return nil
}

func run(ctx context.Context, c config, log *slog.Logger, guard *updates.Guard) (runErr error) {
	// ---- trusted internal API origin (owner: config) ----
	internalURL, err := projconfig.InternalURL(c.internalURL)
	if err != nil {
		return fmt.Errorf("--internal-url: %w", err)
	}
	c.internalURL = internalURL
	// ---- end trusted internal API origin ----
	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return err
	}
	dr, err := c.disaster.config(c.dataDir, log.With("component", "disaster-recovery"))
	if err != nil {
		return fmt.Errorf("control-plane backup configuration: %w", err)
	}
	dbURL, err := c.store.value()
	if err != nil {
		return err
	}
	if dbURL != "" {
		// The SQLite-file features refuse here, before anything starts (docs/POSTGRES.md).
		if dr != nil {
			return errPostgresFeature("scheduled control-plane backups (--dr-*)")
		}
		if c.standby {
			return errPostgresFeature("--standby")
		}
	}
	// Keep dependencies alive while HTTP drains; the signal only requests shutdown.
	stopCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	ctx, stopRuntime := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRuntime()
	defer func() {
		if cause := context.Cause(stopCtx); runErr == nil && (errors.Is(cause, errRestart) || errors.Is(cause, errTrialTimeout)) {
			runErr = cause
		}
	}()
	c.multi.agentBinaries = agentBinDir(c) // /downloads/ and upgrades share it
	if err := debugsrv.Start(ctx, c.pprofAddr, log); err != nil {
		return err
	}
	// ---- one writing panel (disaster/fence.go) ----
	// Before the database is opened: opening migrates it, and a retired directory stays as the
	// panel left it.
	if retired, err := disaster.Retired(c.dataDir); retired != nil {
		if err != nil {
			log.Error("read the retirement marker", "err", err)
		}
		return runRetired(stopCtx, c, log, guard, retired)
	}
	if !c.standby && disaster.StandbyOnly(c.dataDir) {
		return fmt.Errorf("%s was restored from a panel move's preparatory snapshot and only runs with --standby; the panel runs on the directory the final snapshot is restored into", c.dataDir)
	}
	if !c.standby {
		unlock, err := disaster.Lock(c.dataDir)
		if err != nil {
			return fmt.Errorf("%s: %w", c.dataDir, err)
		}
		defer unlock()
		// "backup --final" retires the directory while this process runs: stop writing and
		// come back retired.
		go watchRetirement(stopCtx, c.dataDir, 2*time.Second, func(r *disaster.Retirement) {
			log.Error("this panel was retired; stopping", "reason", r.Reason)
			cancelRun(errRestart)
		})
	}
	// ---- end one writing panel ----
	db, err := openStore(ctx, c.dataDir, dbURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer func() {
		stopRuntime()
		_ = db.Close()
	}()
	if !c.standby {
		// One panel per PostgreSQL database (SQLite has the data directory lock above).
		releaseWriter, writerLost, err := db.AcquireSingleWriter(ctx)
		if err != nil {
			return fmt.Errorf("database: %w", err)
		}
		defer releaseWriter()
		if writerLost != nil {
			go func() {
				select {
				case <-writerLost:
					log.Error("the database connection that holds this panel's writer lock was lost; stopping")
					cancelRun(errRestart)
				case <-stopCtx.Done():
				}
			}()
		}
	}
	if c.standby {
		// A bad restore fails here, not at the promotion.
		if err := disaster.Validate(ctx, c.dataDir); err != nil {
			return fmt.Errorf("standby data directory: %w", err)
		}
		return runStandby(stopCtx, c, log, guard)
	}
	epoch, err := disaster.Epoch(ctx, db.System())
	if err != nil {
		return err
	}
	// A restored panel holds node failovers until the nodes had time to find it.
	failoverHold, err := disaster.ClaimRestoreHold(ctx, db.System(), time.Now(), c.multi.restoreGrace)
	if err != nil {
		return err
	}
	if !failoverHold.IsZero() {
		// Routes and east-west proxies keep those nodes' backends for the same time.
		presence.RestoreHold = failoverHold
		log.Warn("restored panel: node failovers are held so nodes that are slow to reconnect are not treated as down", "until", failoverHold, "epoch", epoch)
	}
	box, err := secrets.Open(filepath.Join(c.dataDir, "master.key"), db.System())
	if err != nil {
		return fmt.Errorf("master key: %w", err)
	}

	grpcLis, err := net.Listen("tcp", c.grpcAddr)
	if err != nil {
		return fmt.Errorf("grpc listen: %w", err)
	}
	// grpcLocal is the gRPC listener as Traefik on this machine dials it (AgentPassthrough).
	grpcLocal := grpcLis.Addr().String()
	if host, port, _ := net.SplitHostPort(grpcLocal); host == "0.0.0.0" || host == "::" {
		grpcLocal = net.JoinHostPort("127.0.0.1", port)
	}
	advertise := c.advertiseGRPC
	if advertise == "" {
		advertise = grpcLis.Addr().String()
		if host, port, _ := net.SplitHostPort(advertise); host == "0.0.0.0" || host == "::" {
			advertise = net.JoinHostPort("127.0.0.1", port)
		}
	}
	advHost, _, _ := net.SplitHostPort(advertise)
	panelURL := c.panelURL
	if panelURL == "" {
		panelURL = "http://" + c.httpAddr
	}
	panelHost := ""
	if u, err := url.Parse(c.panelURL); err == nil && c.panelURL != "" {
		panelHost = u.Hostname()
	}
	// The effective panel URL: --panel-url until a platform admin switches to a panel domain
	// (paneldomain.go). Everything that builds panel links at runtime reads it from pu.
	pu := panelurl.New(panelurl.State{Bootstrap: c.panelURL, Local: "http://" + c.httpAddr})
	var ghConfigured func() bool
	// The mesh's settings: from here on c holds the effective ones (meshadmin.go).
	if err := applyMeshSettings(ctx, &c, db.System(), box); err != nil {
		return fmt.Errorf("mesh settings: %w", err)
	}
	maint := &maintenance.Lock{}
	var meshAdm *meshadmin.Manager
	meshHosts, _ := c.edge.passthrough(c.multi.headscaleURL) // validated again below
	pd := paneldomain.New(paneldomain.Config{
		Store: db.System(), Provider: pu, Bootstrap: c.panelURL, Local: "http://" + c.httpAddr,
		PublicIP: c.publicIP, GRPCAddress: advertise, ACME: !c.acmeOff, ReservedHosts: passthroughHosts(meshHosts),
		GitHubConfigured: func() bool { return ghConfigured != nil && ghConfigured() },
		Log:              log.With("component", "paneldomain"),
	})
	if err := pd.Load(ctx); err != nil {
		return err
	}

	srv, err := agentsrv.NewServer(agentsrv.Config{
		DataDir: c.dataDir,
		Epoch:   epoch,
		// A node proved a restored copy of this data runs as the panel now. Never serve again.
		OnSuperseded: func(newer uint64) {
			if err := disaster.Retire(c.dataDir, disaster.Retirement{At: time.Now().UTC(), NewerEpoch: newer,
				Reason: fmt.Sprintf("a node follows a newer panel (epoch %d, this one %d): this panel was replaced", newer, epoch)}); err != nil {
				log.Error("retire the replaced panel", "err", err)
			}
			cancelRun(errRestart)
		},
		ServerNames:   uniq([]string{advHost, "127.0.0.1", "localhost", panelHost}),
		PanelURL:      panelURL,
		PanelURLFunc:  pu.URL,
		AdvertiseAddr: advertise,
		IsControlNode: isControlNode,
		Logger:        log.With("component", "agentsrv"),
	}, db)
	if err != nil {
		return fmt.Errorf("agent server: %w", err)
	}
	trusted, err := auth.ParseTrustedProxies(c.trustedProxies)
	if err != nil {
		return fmt.Errorf("--trusted-proxy: %w", err)
	}
	proxySource := ingressProxySource(c.trustedProxies, db.System(), srv.Registry().Connected)
	clientIP := auth.ClientIPResolver(trusted, proxySource)
	// P1 GitHub App: clone tokens, webhooks, PR feedback.
	kek, err := secrets.LoadOrCreateKEK(filepath.Join(c.dataDir, "master.key"))
	if err != nil {
		return fmt.Errorf("master key: %w", err)
	}
	ghApp, err := newGitHubApp(c, pu.Public, log.With("component", "github"))
	deviceKey := auth.DeviceKey(kek) // known-device login cookies (panel-core)
	// --- panel-core: CLI sign-in (OpenID Provider, ARCHITECTURE §20) ---
	// Its signing and code keys are derived from the master key, so they need it before clear.
	cliAuth, cliAuthErr := oauth.New(oauth.Config{Store: db.System(), MasterKey: kek, PanelURL: pu.URL,
		DCR: c.mcp.enabled && c.mcp.dcr, ClientIP: clientIP, Log: log.With("component", "oauth")})
	// --- end panel-core ---
	clear(kek)
	if cliAuthErr != nil {
		return cliAuthErr
	}
	if err != nil {
		return err
	}
	ghConfigured = ghApp.Configured
	// Flags win when they name an app (deterministic infrastructure-as-code installs); else
	// the app a platform admin created from the UI, if any, is loaded.
	ghSettings := &github.Settings{App: ghApp, Store: db.System(), Sealer: githubSealer{box}, FromFlags: c.gh.appID != 0,
		Log: log.With("component", "github")}
	if err := ghSettings.Load(ctx); err != nil {
		return err
	}
	feedback := github.NewFeedback(ghApp, db, log.With("component", "github"))
	// ---- GitLab and Gitea connections (internal/panel/gitconn) ----
	gitConns := gitconn.New(gitconn.Config{Store: db, Box: box, PanelURL: pu.URL, Log: log.With("component", "git")})
	feedback.Forge = gitConns
	// ---- end GitLab and Gitea connections ----
	reg := srv.Registry()
	mn, err := c.multi.setup(c, db, srv, box, func() *meshadmin.Manager { return meshAdm }, log)
	if err != nil {
		return err
	}
	mn.install.SetPanelURLFunc(pu.URL)
	// ---- orchestrator: control plane over the mesh (docs/CONTROL-PLANE-OVER-MESH.md) ----
	// The panel host's own tailnet address on the gRPC listen port; the listener binds every
	// interface by default, so it serves there too. Without a mesh nothing is announced.
	if mn.mesh != nil {
		grpcPort := strconv.Itoa(portOf(c.grpcAddr))
		srv.SetMeshControlAddr(func() string {
			if ip := mn.mesh.ControlIP(); ip != "" {
				return net.JoinHostPort(ip, grpcPort)
			}
			return ""
		})
	}
	// ---- end control plane over the mesh ----
	sched := scheduler.New(db.System(), reg)
	sched.SetReservationStore(db)
	// P1: nodes not in the mesh yet get no work (their ports would not be reachable).
	sched.SetExclude(func(id string) bool { return srv.Excluded(id) || !mn.mesh.Ready(id) })
	// ---- service analytics (Evumi; owner: api/analytics) ----
	analyticsSigner, err := box.IntegrationSigner(ctx, db.System(), time.Now)
	if err != nil {
		return fmt.Errorf("integration keys: %w", err)
	}
	analyticsCfg := analytics.Config{
		Store:    db,
		Box:      box,
		Signer:   analyticsSigner,
		Panel:    pu,
		Outbound: outbound.Client(outbound.Options{Timeout: 30 * time.Second, NoRedirects: true}),
		// Managed instances are reached through the ingress nodes routing already tracks.
		Ingress: analytics.NewIngressClient(sched),
	}
	analyticsSvc := analytics.New(analyticsCfg)
	// ---- end service analytics ----
	resources := &capacity.Service{Store: db, Scheduler: sched, Removing: srv.Excluded}
	// ---- east-west + multi-ingress routing (owner: orchestrator; eastwest.go) ----
	passthrough, err := c.edge.passthrough(c.multi.headscaleURL)
	if err != nil {
		return err
	}
	localPanel, remotePanel, remotePanelPort := panelBackends(c.httpAddr)
	router := routing.NewRefresher(db, reg, sched, box, routing.Options{
		PanelHost:          panelHost,
		PanelHosts:         pu.Hosts,
		PanelBackend:       localPanel,
		RemotePanelBackend: remotePanel,
		RemotePanelPort:    remotePanelPort,
		Passthrough:        passthrough,
		SeqFile:            filepath.Join(c.dataDir, "route-seq"),
		DisconnectGrace:    c.multi.offlineGrace,
		// Agent endpoints of the form name:443 (the control stream through the ingress,
		// docs/CONTROL-PLANE-OVER-MESH.md): TLS for those names goes to the gRPC listener.
		AgentPassthrough: func() []routing.Passthrough {
			var out []routing.Passthrough
			for _, h := range srv.IngressHosts() {
				out = append(out, routing.Passthrough{Name: "agent-" + h, Host: h, Backend: grpcLocal})
			}
			return out
		},
	}, log.With("component", "routing"))
	data := newP2(c.p2, db, box, reg, c.publicIP, c.multi.offlineGrace, log)        // P2 data & ecosystem (p2.go)
	data.imports = newImports(c.imports, c.dataDir, c.publicIP, db, data, srv, log) // database dump imports (dbimport.go)
	router.SetControl(isControlNode)
	router.SetRelayCaps(relayCaps{reg})
	router.SetWAFCaps(relayCaps{reg})
	router.SetMoeCaps(relayCaps{reg})
	// ---- panel move (panelmove owner) ----
	moveRuntime := panelRuntime(c)
	// Headscale moves with the panel when it runs next to it (movehs_panel.go).
	var moveHeadscale *headscaleMover
	var moveHeadscaleCfg panelmove.HeadscaleMover
	if c.multi.headscaleURL != "" {
		moveHeadscale = &headscaleMover{container: c.edge.container(), dataDir: c.dataDir, passthrough: c.edge.headscaleHost != "" || c.edge.derpHost != "",
			nodes: db.System().ListNodes, isControl: isControlNode, connected: reg.Connected, agents: reg,
			sha: func() (string, error) { return fileSHA256(moveRuntime.Exe) }}
		for _, name := range []string{c.edge.headscaleHost, c.edge.derpHost} {
			if name != "" {
				moveHeadscale.names = append(moveHeadscale.names, name)
			}
		}
		moveHeadscaleCfg = moveHeadscale
	}
	// Public DNS, never this machine's hosts file (which maps the mesh's name to loopback).
	meshNames := &dnsCache{}
	if r, err := certs.ResolverFromSpec(c.dnsCheckResolvers); err == nil {
		meshNames.resolve = r
	}
	moveOrigins := func(ctx context.Context) ([]string, bool) {
		meshIP := ""
		if mn.mesh != nil {
			meshIP = mn.mesh.ControlIP()
		}
		nodes, _ := db.System().ListNodes(ctx)
		return moveSourceURLs(meshIP, c.httpAddr, controlBackendIP(nodes), pu.URL())
	}
	moveMgr := panelmove.New(panelmove.Config{
		DataDir: c.dataDir, Version: version, Epoch: epoch, Settings: db.System(), Unsupported: panelMoveUnsupported(dbURL),
		Nodes: db.System().ListNodes, Connected: reg.Connected, IsControlNode: isControlNode,
		Endpoints: srv, Backends: router, GRPCPort: listenPort(c.grpcAddr, 7001), HTTPPort: listenPort(c.httpAddr, 7000),
		Arch: runtime.GOARCH, Agents: reg, MoveInSupported: reg.PanelMoveIn,
		// The mesh address first: it reaches this panel directly, also once it is retired and
		// the ingress relays have no ready panel to forward to.
		SourceURLs: func() []string {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			urls, _ := moveOrigins(ctx)
			return urls
		},
		BinarySHA256: func() (string, error) { return fileSHA256(moveRuntime.Exe) },
		Headscale:    moveHeadscaleCfg, Maintenance: maint,
		Warnings: func(ctx context.Context, s *panelmove.State) []string {
			m := meshMoveFacts(ctx, c, s, moveHeadscale, db.System().ListNodes, meshNames.lookup, true)
			m.renews = meshAdm.RenewsCertificate()
			return moveWarnings(c, m)
		},
		MoveBlockers: func(ctx context.Context, s *panelmove.State) []string {
			out := meshMoveFacts(ctx, c, s, moveHeadscale, db.System().ListNodes, meshNames.lookup, true).blockers()
			if _, ok := moveOrigins(ctx); !ok {
				out = append(out, noMoveOriginBlocker)
			}
			return out
		},
		Prefetch: func(ctx context.Context) {
			nodes, _ := db.System().ListNodes(ctx)
			meshNames.prefetch(ctx, meshLookupHosts(c, nodes))
		},
		Log: func(msg string, err error) { log.Warn(msg, "err", err) },
		AfterMove: func(ctx context.Context, s *panelmove.State) []string {
			return meshMoveFacts(ctx, c, s, moveHeadscale, db.System().ListNodes, meshNames.lookup, false).afterMove()
		},
		Registry: func() *panelmove.RegistryInfo {
			if a := mn.registry.Auth(); a != nil && a.GetServer() != "" {
				return &panelmove.RegistryInfo{Addr: a.GetServer(), Username: a.GetUsername(), Password: a.GetPassword()}
			}
			return nil
		},
	})
	go serveMoveOnMesh(stopCtx, c.dataDir, c.httpAddr, panelmove.Handler(c.dataDir, moveRuntime), log)
	if moved, err := moveMgr.Promote(ctx); err != nil {
		log.Error("panel move: record the promotion", "err", err)
	} else if moved {
		log.Info("this panel was restored from a panel move and is the control plane now; finish the move on the node page", "epoch", epoch)
	}
	// A switch this panel did not survive (it stopped Headscale and died before it retired):
	// Headscale is started here again as soon as this machine's agent is back.
	moveMgr.KeepRecovering(stopCtx)
	// ---- end panel move ----
	// Preview protection and toolbar (gate.go): edges get the gate's keys and host table.
	previewGate, err := newGate(c.gate, c.dataDir, pu.URL, c.gh.webURL, db, log.With("component", "gate"))
	if err != nil {
		return err
	}
	telStore, err := telemetry.Open(c.dataDir)
	if err != nil {
		return fmt.Errorf("telemetry store: %w", err)
	}
	defer telStore.Close()
	reg.SetTelemetryStore(telStore)
	otelStore, err := otelstore.Open(c.dataDir)
	if err != nil {
		return fmt.Errorf("otel store: %w", err)
	}
	defer otelStore.Close()
	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: db,
		Store:     telStore,
		Box:       box,
		OTelUsage: otelStore,
		Log:       log.With("component", "telemetry"),
	})
	wafMgr := waf.New(waf.Config{Store: db, Telemetry: telStore, TelemetryMigrated: telMgr.IsMigrated, Agents: reg, Routes: router, Edge: previewGate, Version: version, DataDir: c.dataDir, ReleaseURL: c.update.releaseURL, PanelURL: pu.URL, Box: box})
	moeMgr := moe.New(moe.Config{Store: db, Agents: reg, Routes: router, Edge: wafMgr, Version: version, DataDir: c.dataDir, ReleaseURL: c.update.releaseURL, PanelURL: pu.URL})
	coldMgr := coldarchive.New(coldarchive.Config{
		DataDir:   c.dataDir,
		MainStore: db,
		Telemetry: telMgr,
		OTelStore: otelStore,
		Box:       box,
		Log:       log.With("component", "coldarchive"),
	})
	telMgr.SetColdArchive(coldMgr)
	otelStore.SetColdArchiveGuard(coldMgr.TracePruneGuard())
	duckMgr := duckquery.New(duckquery.Config{
		DataDir:       c.dataDir,
		BinaryPath:    c.duckdbBin,
		MirrorBaseURL: c.duckdbMirror,
		Telemetry:     telMgr,
		Stager:        coldMgr,
		Log:           log.With("component", "duckquery"),
	})
	srv.SetRawParquetIngester(coldArchiveIngestAdapter{m: coldMgr})
	srv.SetEdgeIngestConfigProvider(func(pctx context.Context) *agentpb.SetEdgeIngestConfig {
		cfg, serr := telMgr.Settings(pctx)
		if serr != nil {
			return nil
		}
		return agentsrv.EdgeIngestProtoFromTelemetry(cfg)
	})
	telMgr.SetOnSettingsChanged(func(pctx context.Context, cfg core.TelemetryPlatform) {
		srv.PushEdgeIngestConfigToAll(pctx, agentsrv.EdgeIngestProtoFromTelemetry(cfg))
	})
	geoMgr := georouting.New(georouting.Config{Store: db, Agents: reg, Routes: router, Edge: moeMgr, IPs: wafMgr, IsControl: isControlNode})
	cacheMgr := edgecache.New(edgecache.Config{Store: db, Routes: router, Edge: geoMgr, Agents: reg})
	otelMgr := otel.New(otel.Config{
		Store:      db,
		Telemetry:  otelStore,
		Agents:     reg,
		Box:        box,
		Moe:        moeMgr,
		Routes:     router,
		Edge:       cacheMgr,
		Version:    version,
		DataDir:    c.dataDir,
		ReleaseURL: c.update.releaseURL,
		PanelURL:   pu.URL,
		PublicKey:  updates.ReleasePublicKey,
		Log:        log.With("component", "otel"),
	})
	router.SetEdge(otelMgr)
	data.notify.Template = moeMgr.Template
	data.notify.PanelURL = pu.URL // Telegram widget links (owner: notify)
	ew := newEastWest(db, srv, c.multi.offlineGrace, box, log)
	// ---- project config (ARCHITECTURE "Config") ----
	cfgSync := &projconfig.Syncer{Store: db, Sender: reg, Log: log.With("component", "config")}
	cfgSvc := &projconfig.Service{Store: db, Box: box, Pusher: cfgSync, Log: log.With("component", "config")}
	projFlagsSvc := &panelflags.ProjectService{Store: db, Pusher: cfgSync, Routes: router}
	platFlagsSvc := &panelflags.PlatformService{Store: db}
	cfgSync.Flags = projFlagsSvc
	// ---- end project config ----
	// ---- project capabilities and Valkey (ARCHITECTURE "Project capabilities and Valkey") ----
	capMgr := &capabilities.Manager{Store: db, Box: box, Agents: reg, Push: cfgSync, MemoryMB: c.kvMemoryMB, MessagesPerDay: perDay(c.queuePerDay),
		OTelAvailable: func(ctx context.Context) bool {
			st, err := otelMgr.Settings(ctx)
			return err == nil && st.Enabled
		},
		OnOTelChanged: func(string) { otelMgr.NotifyConfigChanged() },
		MaxRegions:    c.kvMaxRegions, // regional Valkey cells (ARCHITECTURE "Regional Valkey cells")
		RegionWorkers: func(ctx context.Context) (map[string]int, error) {
			rs, err := sched.Regions(ctx)
			out := make(map[string]int, len(rs))
			for _, r := range rs {
				out[r.Region] = r.Workers
			}
			return out, err
		},
		RegionalCells: reg.SupportsRegionalCells, // new containers get BERTH_KV_READ_URL on these nodes
		Log:           log.With("component", "capabilities")}
	storageMgr := &objectstorage.Manager{Store: db, Box: box, BaseDomain: c.baseDomain, PublicIP: c.publicIP, Image: defaultStorageImage, CORSOrigins: pu.Origins}
	storageMgr.Quota = func(ctx context.Context, org string, svc *core.Service) error {
		return (quota.Checker{Capacity: resources.Defaults, Free: resources.MemoryFree}).CheckServices(ctx, db.Org(org), svc)
	}
	staticMgr := staticstore.New(staticstore.Config{
		DataDir: c.dataDir,
		Log:     log.With("component", "staticstore"),
	}, db, box, storageMgr)
	defer staticMgr.Close()
	srv.SetArtifactKV(capMgr)
	srv.SetStaticBundleResolver(func(ctx context.Context, bundleID string) (io.ReadCloser, error) {
		b, err := db.System().StaticBundleByID(ctx, bundleID)
		if err != nil {
			return nil, err
		}
		return staticMgr.Open(ctx, b)
	})
	cfgSync.Queues = capMgr // queues and alarms ride on the config push
	cfgSync.KV = capMgr
	hooks := data.deployHooks()
	hooks.Admission = moeMgr.Admit
	hooks.OTelActive = otelMgr.DeployOTel
	releaseHooks(&hooks, data.notify) // scale.go: release policy gate
	// Drained database proxies: re-push the gateways and KV/queue entries that pointed at them.
	hooks.DatabaseBackendsChanged = func(orgID string, svc core.Service, env core.Environment) {
		data.dbs.BackendsChanged(orgID, svc, env)
		capMgr.BackendsChanged(orgID, svc, env)
	}
	if prev := hooks.Finished; prev != nil {
		hooks.Finished = func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus, msg string) {
			prev(orgID, d, svc, env, st, msg)
			capMgr.DeploymentFinished(orgID, d, svc, env, st, msg)
		}
	} else {
		hooks.Finished = capMgr.DeploymentFinished
	}
	storageFinished := hooks.Finished
	hooks.Finished = func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus, msg string) {
		storageFinished(orgID, d, svc, env, st, msg)
		storageMgr.DeploymentFinished(orgID, d, svc, env, st, msg)
	}
	// ---- end project capabilities ----
	// ---- cron (ARCHITECTURE "Cron"): jobs follow live deployments; runs are cancelled before a
	// service's rows go ----
	cronMgr := &cron.Manager{Store: db, Box: box, Connected: reg.Connected, Log: log.With("component", "cron")}
	prevFinished := hooks.Finished
	hooks.Finished = func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus, msg string) {
		prevFinished(orgID, d, svc, env, st, msg)
		cronMgr.DeploymentFinished(orgID, d, svc, env, st, msg)
	}
	if prev := hooks.ServiceDeleting; prev != nil {
		hooks.ServiceDeleting = func(ctx context.Context, os store.OrgStore, svc *core.Service) ([]string, error) {
			_, _ = cronMgr.ServiceDeleting(ctx, os, svc)
			return prev(ctx, os, svc)
		}
	} else {
		hooks.ServiceDeleting = cronMgr.ServiceDeleting
	}
	hooks.ServiceResourcesDeleting = storageMgr.ServiceDeleting
	hooks.ServicesDeleted = func(ctx context.Context, orgID string, serviceIDs []string, projectID string) {
		if projectID != "" {
			_ = telMgr.PurgeProject(ctx, orgID, projectID, serviceIDs)
			return
		}
		for _, sid := range serviceIDs {
			_ = telMgr.PurgeService(ctx, orgID, sid)
		}
	}
	// ---- end cron ----
	// ---- end east-west ----
	gitTok, err := staticGitToken(c.gh, log)
	if err != nil {
		return err
	}
	ghTokens := &github.GitTokens{App: ghApp, Store: db, Fallback: gitTok}
	// Services connected through a GitLab or Gitea connection clone through it; others as before.
	gitTokens := gitconn.Clones{M: gitConns, Next: ghTokens}
	var storageProxy atomic.Pointer[storageproxy.Handler]
	spRouter := storageProxyRouter{inner: router, proxy: &storageProxy}
	deps := deploy.Deps{
		Store: db, Agents: agentchain.Deploy(reg, agentchain.Managers{EastWest: ew, ObjectStorage: storageMgr, Cron: cronMgr, Capabilities: capMgr}, projconfig.Agents{Service: cfgSvc, Sync: cfgSync, DatabaseHosts: data.dbs.EnvDatabaseHosts, InternalURL: c.internalURL, PublicURL: strings.TrimRight(panelURL, "/"), PublicURLFunc: pu.URL}), Placer: sched, Router: eastwest.Router{Inner: spRouter, EW: ew}, Secrets: objectstorage.RuntimeSecrets{Box: box, Storage: storageMgr}, Hooks: hooks,
		GitTokens:      gitTokens,
		LogLimit:       func(ctx context.Context) int64 { return nodecleanup.LogMaxBytes(ctx, db.System()) },
		StaticStore:    staticMgr,
		StaticTransfer: staticTransferAdapter{srv: srv},
		StaticIngress:  sched,
		StaticQuota:    quota.Checker{Capacity: resources.Defaults, Free: resources.MemoryFree},
		StaticCaps:     reg,
	}
	if mn.registry != nil {
		deps.Registry = mn.registry
	}
	var remoteBuilds *remotebuild.Manager
	var wakeRemote func()
	// One verifier (and key cache) for build callbacks and deploy grants; their audiences differ.
	ghOIDC, err := ghoidc.New(ghoidc.Config{Issuer: "https://token.actions.githubusercontent.com", JWKSURL: "https://token.actions.githubusercontent.com/.well-known/jwks"})
	if err != nil {
		return err
	}
	if c.actionsWorkflowRefs != "" {
		publicURL := pu.Public()
		parsed, err := url.Parse(publicURL)
		if err != nil {
			return err
		}
		refs := strings.Split(c.actionsWorkflowRefs, ",")
		for i := range refs {
			refs[i] = strings.TrimSpace(refs[i])
		}
		remoteBuilds, err = remotebuild.New(remotebuild.Config{Store: db, GitHub: ghApp, Branches: ghTokens, Verifier: ghOIDC, PanelURL: publicURL, Audience: "berth:" + parsed.Host, AllowedReusableRefs: refs, ClientIP: clientIP, Wake: func() {
			if wakeRemote != nil {
				wakeRemote()
			}
		}})
		if err != nil {
			return fmt.Errorf("remote builds: %w", err)
		}
		deps.Remote = remoteBuilds
	}

	// ---- database external access: the panel's own ports are never a database's ----
	ownPorts := listenPorts(c.httpAddr, c.grpcAddr)
	// The ingress manager is built later; its draining ports are read through this pointer.
	var ingDrain atomic.Pointer[dbingress.Manager]
	drainingPorts := func(node, except string) []int {
		if m := ingDrain.Load(); m != nil {
			return m.DrainingPorts(node, except)
		}
		return nil
	}
	extPolicy := dbexternal.Policy{Draining: drainingPorts, Extra: ownPorts, More: func() []int {
		if p := dbexternal.PortOf(mn.registry.Addr()); p > 0 {
			return []int{p}
		}
		return nil
	}}
	resourceMgr := &declresources.Manager{Store: db, Capabilities: capMgr, Storage: storageMgr}
	orch, err := deploy.New(deploy.Config{ReconcileResources: resourceMgr.Reconcile,
		// ---- object storage standbys (objectstorage owner) ----
		PromoteStorage: storageMgr.NodeOffline, StorageReturned: storageMgr.NodeReturned,
		// ---- end object storage standbys ----
		DataDir: c.dataDir, Concurrency: c.deployConcurrency, Log: log.With("component", "deploy"), OfflineGrace: c.multi.offlineGrace, FailoverHoldUntil: failoverHold, ReadMaxLag: c.multi.readMaxLag,
		ExternalPolicy: extPolicy, LogKeep: c.deployLogKeep, LogMaxAge: time.Duration(c.deployLogDays) * 24 * time.Hour}, deps)
	if err != nil {
		return fmt.Errorf("orchestrator: %w", err)
	}
	orch.SetVolumeMover(offlineVolumes{server: srv})
	// ---- autoscaling and release controls (scale.go) ----
	autoscaler := newAutoscaler(db, reg, orch, log)
	scaleToZeroMgr := scaletozero.New(scaletozero.Config{Store: db, Heartbeats: reg, Controller: orch, PanelHosts: pu.Hosts, Log: log})
	approvals := approvalSweeper(db, orch, data.notify, log)
	// ---- end autoscaling and release controls ----
	alertMgr, uptimeMgr := newAlerts(c.alerts, db, data.notify.Notify, orch.UnhealthyInstances, reg, storageHealth(storageMgr), autoscaleAtMax(autoscaler), otelMgr, moeMgr.Execute, newAlertMetrics(db, telStore, telMgr.IsMigrated), edgeOutages(reg, db.System().ListNodes), reg.EdgeBackendReporters, func() []alerts.MeshCondition { return meshAdm.Alerts() }, c.publicIP, log) // alerts.go
	// orch.SetExternalTLSDependencies moved below (---- database platform certificate hooks
	// ----): it also needs certMgr.DBCertificate, which does not exist yet at this point.
	wakeRemote = orch.Kick
	orch.SetStatusHook(feedback)
	// ---- runtime log history and log drains (owner: logs) ----
	if err := c.logs.check(); err != nil {
		return err
	}
	logSvc, stopLogs, err := startLogs(ctx, c.logs, db, box, orch, orch, log)
	if err != nil {
		return fmt.Errorf("log drains: %w", err)
	}
	defer stopLogs()
	// ---- end runtime log history and log drains ----
	capMgr.Teardown, capMgr.Deploys = orch, orch
	storageMgr.Teardown, storageMgr.Deploys = orch, orch
	storageMgr.Routes = spRouter  // object storage standbys: a failover moves the storage hostnames
	router.SetStorage(storageMgr) // public bucket domains become edge storage hosts on agents that can
	// ---- object storage clusters (objectstorage owner) ----
	router.SetStorageMembers(storageMgr)                                                    // every joined member is pooled behind the storage domains
	storageMgr.NodeSupportsExtraPorts = reg.SupportsExtraPorts                              // a member's agent must forward the Raft port
	storageMgr.Gateways, storageMgr.EdgeHosts = storageGateways(reg), storageEdgeHosts(reg) // storageobs.go
	// ---- end object storage clusters ----
	// D2: the project's hidden libSQL database (internal/panel/d2).
	d2Mgr := &d2.Manager{Store: db, Databases: data.dbs, Teardown: orch, Deploys: orch,
		Quota: func(ctx context.Context, os store.OrgStore, svc *core.Service) error {
			return quota.Checker{Capacity: resources.Defaults, Free: resources.MemoryFree}.CheckServices(ctx, os, svc)
		}}
	capMgr.D2 = d2Mgr
	// Point-in-time recovery restores build a new database service and deploy it.
	data.backups.SetPitrHooks(deploy.DockerVolumeName, orch.Kick, func(ctx context.Context, org string, svc *core.Service) error {
		return quota.Checker{Capacity: resources.Defaults, Free: resources.MemoryFree}.CheckServices(ctx, db.Org(org), svc)
	})
	data.backups.SetVolumeHooks(deploy.DockerVolumeNameGen, orch)
	cfgSync.D2 = d2Mgr
	// Shared preview databases (ARCHITECTURE "Shared preview databases"): gateway entries ride
	// on the config push of pull request previews.
	data.dbs.Push = cfgSync
	cfgSync.Databases = data.dbs
	cfgSync.Storage = storageMgr // the agent's S3 gateway members
	cfgSync.S3Gateway = func(id string) bool { return reg.Capabilities(id).S3Gateway }
	cfgSync.S3Keys = func(id string) bool { return reg.Capabilities(id).S3Keys }
	storageMgr.Push, storageMgr.S3Gateway, storageMgr.S3Keys = cfgSync, cfgSync.S3Gateway, cfgSync.S3Keys
	cronMgr.Agents, cronMgr.Orch = orch.Agents(), orch
	mn.mesh.OnJoined(func(string) { orch.Kick() })
	// ---- self-update (update.go) ----
	updMgr := updates.New(updates.Config{
		Version: version, DataDir: c.dataDir, DBPath: filepath.Join(c.dataDir, "berth.db"),
		PanelUpgradeBlocked: panelUpgradeBlocked(dbURL),
		ReleaseURL:          c.update.releaseURL,
		AgentBinDir:         c.multi.agentBinaries, PanelURL: pu.URL, CheckInterval: c.update.checkInterval,
		Log: log.With("component", "updates"),
	}, updates.Deps{
		Store: db, DB: db, Nodes: db.System(), Agents: reg, Routes: router,
		Guard: guard, Audit: platformAudit(db, log), Restart: func() { cancelRun(errRestart) }, Maintenance: maint,
	})
	// ---- end self-update ----

	// ---- node cleanup ----
	cleanupMgr := nodecleanup.New(ctx, nodecleanup.Config{Store: db.System(), Agents: reg, Log: log.With("component", "nodecleanup")})
	defer cleanupMgr.Close()
	edgeLogMgr := &edgelogs.Manager{Store: db.System(), Source: reg, Log: log.With("component", "edge-logs")}
	ingressMgr := ingress.New(ingress.Config{Store: db, Agents: reg, WAF: wafMgr, Moe: moeMgr, Geo: geoMgr,
		Preflight: router.CheckIngressBackend,
		MeshSync:  mn.mesh.Sync, RefreshNode: router.RefreshNode, Changed: func() { geoMgr.Kick(); orch.Kick() }, PanelHosts: pu.Hosts, ProbeHost: pu.Host, BaseDomain: c.baseDomain,
		Log: log.With("component", "ingress")})
	// A route push after a deployment changed instances re-verifies the node's backends.
	router.SetPushed(ingressMgr.RoutesPushed)
	// ---- end node cleanup ----
	// ---- public TCP/UDP ports forwarder (owner: orchestrator) ----
	pubTCPMgr := publictcp.New(db, reg, publictcp.Config{DisconnectGrace: c.multi.offlineGrace, Log: log.With("component", "publictcp")})
	// ---- end public TCP/UDP ports forwarder ----
	// ---- isolated sandboxes (docs/proposals/sandboxes.md) ----
	sandboxMgr := newSandboxManager(db, box, reg, sched, router, c.dataDir, c.baseDomain, c.publicIP, mn.registry.Addr, c.p2.backupAllowPrivate, log.With("component", "sandboxes"))
	sandboxDataDomain := ""
	if b := strings.ToLower(strings.TrimSpace(c.baseDomain)); b != "" {
		sandboxDataDomain = "sbx." + b
		router.SetSandboxData(sandboxDataDomain, reg)
	}
	// ---- end isolated sandboxes ----
	srv.SetHooks(agentsrv.Hooks{
		OnWAFEvents: wafMgr.Receive, OnWAFDetections: wafMgr.ReceiveDetections,
		OnOtelBatch: otelMgr.HandleBatch,
		OnHello: func(ctx context.Context, n core.Node, h *agentpb.Hello) {
			updMgr.OnHello(n, h)
			wafMgr.OnHello(n.ID)
			moeMgr.OnHello(n.ID)
			otelMgr.OnHello(n.ID)
			go mn.mesh.OnHello(ctx, n, h) // a join can take a while; it must not delay route pushes
			ew.NodeConnected(n.ID)
			cfgSync.NodeHello(n.ID, h.GetConfig().GetRunning(), h.GetRegionalCells())
			orch.OnHello(ctx, n, h)
			cronMgr.OnHello(ctx, n.ID, h)
			pubTCPMgr.NodeReconnected(n.ID)
			go sandboxMgr.ReconcileHello(ctx, n, h)
		},
		OnEvent: func(node string, ev *agentpb.ContainerEvent) {
			orch.OnEvent(node, ev)
			alertMgr.ContainerEvent(node, ev) // crash loops and OOM kills (alerts.go)
		},
		OnDisconnect: func(id string) {
			orch.NodeDisconnected(id)
			ew.NodeGone(id)
			cfgSync.NodeGone(id)
			pubTCPMgr.Trigger()
		},
		OnNodeRemoved: func(ctx context.Context, id string) {
			mn.mesh.NodeRemoved(ctx, id)
			orch.NodeRemoved(ctx, id)
			sandboxMgr.DrainNode(ctx, id)
			ew.NodeGone(id)
			cfgSync.NodeGone(id)
			pubTCPMgr.Trigger()
		},
		OnNodeChanged: func(id string) {
			mn.mesh.NodeChanged(id)
			ew.Trigger() // backends on that node have a new mesh address
		},
		// ---- edge proxy: a node whose edge stopped (or came back) gets its own routes ----
		OnEdgeChanged: func(id string) {
			if err := router.RefreshNode(context.Background(), id); err != nil {
				log.Warn("refresh routes after edge change", "node", id, "err", err)
			}
		},
		OnSandboxDataPortChanged: func(id string) {
			rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := router.RefreshRoutes(rctx); err != nil {
				log.Warn("refresh routes after sandbox data port change", "node", id, "err", err)
			}
		},
		OnSandboxUsageDeltas: func(nodeID string, deltas []*agentpb.SandboxUsageDelta) {
			uctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			sandboxMgr.RecordUsageDeltas(uctx, nodeID, deltas)
		},
	})

	var certReq core.CertRequester
	var certMgr *certs.Manager
	statusPageMgr := statuspage.New(statuspage.Config{
		Store:    db,
		PanelURL: pu.URL,
		ReservedHosts: func() []string {
			all := append([]string{panelHost}, passthroughHosts(passthrough)...)
			return append(all, pu.Hosts()...)
		},
		PlatformHost: func(host string) bool {
			if b := strings.ToLower(c.baseDomain); b != "" && (host == b || strings.HasSuffix(host, "."+b)) {
				return true
			}
			return host == "sslip.io" || strings.HasSuffix(host, ".sslip.io")
		},
		OnDomainChanged: func(ctx context.Context) {
			if err := orch.RefreshRoutes(ctx); err != nil {
				log.WarnContext(ctx, "refresh routes after status page domain change", "err", err)
			}
			if certReq != nil {
				certReq.DomainsChanged()
			}
		},
	})
	if !c.acmeOff {
		caPEM, err := acmeCACerts(c.panelDomain.acmeCAFile)
		if err != nil {
			return err
		}
		// ---- custom domain DNS checks (owner: orchestrator, certs) ----
		dnsResolver, err := certs.ResolverFromSpec(c.dnsCheckResolvers)
		if err != nil {
			return err
		}
		ingressAddrs := nonEmpty(c.publicIP)
		for a := range strings.SplitSeq(c.ingressAddresses, ",") {
			if a = strings.TrimSpace(a); a != "" {
				ingressAddrs = append(ingressAddrs, a)
			}
		}
		// ---- end custom domain DNS checks ----
		certMgr, err = certs.New(certs.Config{
			CACertsPEM:     caPEM,
			ExtraHostsFunc: pu.Hosts,
			TenantExtraHostsFunc: func(ctx context.Context) ([]certs.TenantExtraHost, error) {
				owners, err := statusPageMgr.CustomDomainOwners(ctx)
				if err != nil {
					return nil, err
				}
				out := make([]certs.TenantExtraHost, 0, len(owners))
				for _, o := range owners {
					out = append(out, certs.TenantExtraHost{OrgID: o.OrgID, Hostname: o.CustomDomain})
				}
				return out, nil
			},
			OnHostStatus: pd.ReportCert,
			ProxyAddress: wafMgr.CloudflareAddress,
			// ---- custom domain DNS checks (owner: orchestrator, certs) ----
			DNSResolver:      dnsResolver,
			IngressAddresses: ingressAddrs,
			CNAMETarget:      strings.TrimSpace(c.domainCNAMETarget),
			// ---- end custom domain DNS checks ----
			DataDir:         c.dataDir,
			Email:           c.acmeEmail,
			DirectoryURL:    acmeDirectory(c.acmeDir),
			BaseDomain:      c.baseDomain,
			ExtraHosts:      nonEmpty(panelHost, sandboxDataDomain),
			CloudflareToken: os.Getenv("BERTH_CLOUDFLARE_TOKEN"),
			Log:             log.With("component", "certs"),
			// ---- database platform certificate hooks (owner: orchestrator) ----
			DBCertificateNeeded: orch.DBCertificateNeeded,
			OnDBCertificate:     orch.OnDBCertificate,
			DBRecordsWanted:     orch.DBRecordsWanted,
			MeshHostsFunc:       func() []string { return meshAdm.MeshHosts() },
			TCPRecordsWanted:    orch.TCPRecordsWanted,
			// ---- end database platform certificate hooks ----
		}, db, box, orch)
		if err != nil {
			return fmt.Errorf("certificates: %w", err)
		}
		certReq = certMgr
		sandboxMgr.SetCerts(certReq)
	}
	// ---- the mesh's Headscale (meshadmin.go) ----
	meshAdm, err = newMeshAdmin(ctx, c, meshAdminDeps{db: db, box: box, reg: reg, mn: mn, metrics: telStore, certs: certMgr, lock: maint, updates: updMgr, moving: moveMgr.Active,
		panelHosts: func() []string { return append(nonEmpty(panelHost), pu.Hosts()...) }, exe: moveRuntime.Exe, restart: func() { cancelRun(errRestart) }, log: log})
	if err != nil {
		return err
	}
	// ---- end the mesh's Headscale ----
	// ---- database external access: external TLS dependencies (owner: orchestrator) ----
	// certMgr exists only with ACME on; dbCert then wraps its DBCertificate (the shared
	// *.db.<BaseDomain> certificate, §4.2), read fresh on every call, never cached here. With
	// ACME off, dbCert stays nil and the platform issuer always fails a deployment (externalTLS).
	var dbCert deploy.DBCertificateSource
	if certMgr != nil {
		dbCert = func(ctx context.Context) (string, []byte, error) {
			cert, key, err := certMgr.DBCertificate(ctx)
			if err != nil {
				return "", nil, err
			}
			return string(cert.CertPEM), key, nil
		}
	}
	orch.SetExternalTLSDependencies(relayCaps{reg}, func(core.Node) string { return c.publicIP }, c.baseDomain, dbCert)
	// ---- database external ingress, multi-ingress mode (owner: orchestrator) ----
	ingMgr := dbingress.New(db, ingressNodes{reg}, ew, box, dbingress.Config{Log: log.With("component", "dbingress"),
		ReadyChanged: func() {
			if certReq != nil {
				certReq.DomainsChanged() // the A record follows the first ready ingress node
			}
		}})
	ingDrain.Store(ingMgr)
	ew.OnTrigger(ingMgr.Trigger)
	orch.SetIngressReadiness(ingMgr)
	orch.SetPublicPortHooks(deploy.PublicPortHooks{
		SyncPublicTCP: pubTCPMgr.Sync,
		DNSChanged: func() {
			if certReq != nil {
				certReq.DomainsChanged()
			}
		},
		SupportsPublicUDP: reg.SupportsPublicUDP,
	})
	// ---- end database external ingress ----
	// ---- end database external access ----
	subscribePanelURL(ctx, pu, orch, certReq, log)
	storageMgr.EnsureDomain = func(ctx context.Context, org string, svc *core.Service, env *core.Environment) (string, error) {
		return ensureStorageDomain(ctx, db, org, svc, env, c.baseDomain, c.publicIP, orch, certReq)
	}

	previewLimits := previewQuota(c.gh.maxPreviews)
	previewLimits.Capacity = resources.Defaults
	prev := previews.New(previews.Config{
		PanelURL:   pu.URL,
		BaseDomain: c.baseDomain, PublicIP: c.publicIP,
		ProductionHostname: func(svc, env, org string) string {
			return api.GeneratedHostname(svc, env, org, c.baseDomain, c.publicIP)
		},
		DefaultIdleHours: c.gh.previewIdleHours, DefaultMaxPreviews: c.gh.maxPreviews,
		Log: log.With("component", "previews"),
	}, previews.Deps{Store: db, Deploys: orch, Stopper: orch, Routes: orch, Certs: certReq, Secrets: box,
		Notifier: feedback, Heartbeats: reg, Quota: previewLimits, Branches: gitTokens, Config: previewHooks{config: cfgSvc, flags: projFlagsSvc, queues: capMgr, storage: storageMgr, cron: cronMgr},
		ReleaseFrozen: releaseFrozen(data.notify, log)})
	webhook := &github.Webhook{App: ghApp, Store: db, Handler: prev, Log: log.With("component", "github")}
	gitHook := &gitconn.Webhook{M: gitConns, Handler: prev}
	if remoteBuilds != nil {
		webhook.WorkflowRuns = remoteBuilds
	}
	// ---- unified cloud compute & GitHub Actions runners (docs/proposals/cloud-compute-and-gh-runners.md) ----
	cloudCompute := newCloudCompute(db, box, srv, reg, sched, orch, ghApp, pu, data.notify, c.dataDir, log)
	if cloudCompute.runners != nil {
		webhook.WorkflowJobs = cloudCompute.runners
	}
	// ---- end unified cloud compute & GitHub Actions runners ----

	mux := http.NewServeMux()
	if remoteBuilds != nil {
		mux.Handle("/api/v1/builds/callback", remoteBuilds.Handler())
	}
	// ---- placement-aware generated hostnames (owner: integrator) ----
	hostDNS := hostdns.New(hostdns.Config{
		System: db.System(), Org: func(id string) hostdns.Tenant { return db.Org(id) },
		BaseDomain: c.baseDomain, Orgs: splitList(c.placementDNS), Log: log.With("component", "hostdns"),
		Serving: presence.Clock{Grace: c.multi.offlineGrace}.Serving,
		Records: func(ctx context.Context) (hostdns.Records, error) {
			if certMgr == nil {
				return nil, errors.New("certificates are off (--no-acme): no DNS provider")
			}
			return certMgr.PlatformHostRecords(ctx)
		},
	})
	router.SetOnPush(hostDNS.Kick)
	// ---- end placement-aware generated hostnames ----
	drainer := sandboxDrainer{inner: orch, sandboxes: sandboxMgr}
	demoMgr := demo.New(demo.Config{
		Enabled:     c.demoMode,
		DefaultTTL:  c.demoTTL,
		Store:       db,
		Keys:        box,
		Teardown:    orch,
		NodeCleanup: cleanupMgr,
		CleanSandboxes: func(ctx context.Context, orgID string, olderThan time.Time) (int, error) {
			if sandboxMgr == nil {
				return 0, nil
			}
			protected := map[string]bool{}
			if ps, err := db.Org(orgID).Projects(ctx); err == nil {
				for _, p := range ps {
					if p.DemoProtected {
						protected[p.ID] = true
					}
				}
			}
			sbxs, err := sandboxMgr.List(ctx, orgID, "", "", 200)
			if err != nil {
				return 0, err
			}
			removed := 0
			for _, sbx := range sbxs {
				if sbx.ProjectID != "" && protected[sbx.ProjectID] {
					continue
				}
				if !olderThan.IsZero() && sbx.CreatedAt.After(olderThan) {
					continue
				}
				if sbx.IsActive() {
					_, _ = sandboxMgr.Kill(ctx, orgID, sbx.ID, "demo cleanup")
				}
				if err := sandboxMgr.Delete(ctx, orgID, sbx.ID); err == nil {
					removed++
				}
			}
			return removed, nil
		},
		OnChanged: func() {
			if certMgr != nil {
				certMgr.DomainsChanged()
			}
		},
		Log: log.With("component", "demo"),
	})
	if c.demoMode {
		if err := demoMgr.Load(ctx); err != nil {
			log.Warn("load demo state", "err", err)
		}
		log.Info("demo mode enabled", "ttl", demoMgr.TTL())
	}
	apiHandler := api.New(api.Deps{
		Mail:  data.mail,
		Demo:  demoMgr,
		Store: db, Secrets: box, DatabaseAgent: srv.Registry(), EdgeLogs: edgeLogMgr, EdgeTraffic: srv.Registry(), IngressUpgrade: ingressMgr,
		Capacity: resources, DefaultQuotas: core.Org{MaxPreviews: c.gh.maxPreviews},
		RuntimeLogs: logSvc.collector, LogDrains: logSvc.drains, // runtime log history and log drains (owner: logs)
		Scaler: orch, Pauser: orch, Promoter: orch, Releases: data.notify,
		Deploys: orch, Logs: orch, Nodes: srv, Drainer: drainer, NodeOffline: drainer, PanelMove: moveMgr, PanelEndpoints: srv, NodeControl: reg, PanelBackends: router, Certs: certReq, Routes: orch, Stopper: orch, Teardown: orch,
		Sandboxes:   sandboxMgr,
		Machines:    cloudCompute.machines,
		Runners:     cloudCompute.runners,
		RunnerCache: cloudCompute.cache,
		BaseDomain:  c.baseDomain, PublicIP: c.publicIP, HostDNS: hostDNS,
		Secure: strings.HasPrefix(c.panelURL, "https://"),
		Logger: log.With("component", "api"),
		GitHub: ghApp, GitHubWebhook: webhook, GitConnections: gitConns, GitWebhook: gitHook, Previews: prev, GitHubSettings: ghSettings,
		ActionsWorkflowRefs: actionsRefs(c.actionsWorkflowRefs),
		GitHubOIDC:          ghOIDC,
		P2:                  data.apiDeps(),
		TrustedProxies:      trusted,
		TrustedProxySource:  proxySource,
		DeviceKey:           deviceKey,
		// nil-safe: a nil *registry.Registry has no address.
		RegistryAddr: mn.registry.Addr,
		PanelHost:    panelHost,
		// in-browser terminals (ARCHITECTURE §13)
		Terminals:     srv.Registry(),
		Diagnostics:   srv.Registry(),
		PanelOrigin:   panelOrigin(c.panelURL),
		ReservedHosts: passthroughHosts(passthrough),
		Shares:        previewGate,
		// database external access
		ExternalReservedPorts: ownPorts,
		ExternalDraining:      drainingPorts,
		ExternalAllowlists:    orch,
		DatabaseIngress:       ingMgr,
		PublicTCPProxy:        pubTCPMgr,
		PublicPortAllowlists:  orch,
		PublicPortCaps:        reg,
		Credentials:           box,
		Config:                cfgSvc,
		ProjectFlags:          projFlagsSvc,
		PlatformFlags:         platFlagsSvc,
		Updates:               updMgr,
		Mesh:                  meshAdm,
		PanelURL:              pu,
		PanelDomain:           pd,
		NodeCleanup:           cleanupMgr,
		SystemStorage:         cleanupMgr,
		Geo:                   geoMgr,
		ConfigPush:            cfgSync,
		WAF:                   wafMgr,
		Moe:                   moeMgr,
		OTel:                  otelMgr,
		Telemetry:             telMgr,
		ColdArchive:           coldMgr,
		DuckQuery:             duckMgr,
		StaticStore:           staticMgr,
		ExportArtifact:        srv.ExportSandboxArtifact,
		EdgeCache:             cacheMgr,
		NodeEdgeCache:         reg,
		IngressOutages:        reg.EdgeBackendOutages,
		NodeOfflineGrace:      c.multi.offlineGrace,
		NodeS3Gateway:         reg,
		EdgeAgents:            reg,
		Capabilities:          capMgr,
		ObjectStorage:         storageMgr,
		D2:                    d2Mgr,
		// Template source is fetched with the same clone token policy as Git deployments.
		TemplateFetcher: &templates.GitHub{Tokens: ghTokens},
		Queues:          capMgr,
		Cron:            cronMgr,
		Alerts:          alertMgr, // alerts and uptime monitors (alerts.go)
		Uptime:          uptimeMgr,
		StatusPages:     statusPageMgr,
		OAuth:           cliAuth, // panel-core: CLI sign-in
		// ---- service analytics (owner: api/analytics) ----
		Analytics:    analyticsSvc,
		Integrations: analyticsSigner,
		// ---- end service analytics ----
		// ---- deployment regions (owner: api/placement) ----
		Regions: sched,
		// ---- end deployment regions ----
	})
	mux.Handle("/api/", apiHandler)
	mux.Handle(oauth.Path+"/", cliAuth.Handler())                               // panel-core: CLI sign-in protocol endpoints
	mountMCP(mux, c.mcp, apiHandler, cliAuth, pu, log.With("component", "mcp")) // panel-core: remote MCP
	mux.Handle(gate.AuthorizePath, previewGate)
	mux.Handle("/v1/config", cfgSvc.PublicHandler()) // apps on nodes without the local listener
	mux.Handle("/v1/config/", cfgSvc.PublicHandler())
	flagsPub := projFlagsSvc.PublicHandler()
	mux.Handle("/v1/flags", flagsPub)
	mux.Handle("/v1/flags/", flagsPub)
	// ---- Cloudflare-compatible queue API (project API tokens; docs/API.md) ----
	mux.Handle(cfcompat.Prefix+"/", apitokens.Handler(&apitokens.Resolver{Store: db, Queues: capMgr, ClientIP: clientIP, Log: log.With("component", "cfqueues")}))
	// ---- end Cloudflare-compatible queue API ----
	if certMgr != nil {
		mux.Handle(certs.ChallengePath, certMgr.ChallengeHandler())
	}
	mux.Handle("/install.sh", mn.install)
	mux.Handle("/downloads/plugins/", http.HandlerFunc(wafMgr.Download))
	mux.Handle("/downloads/moe/", http.HandlerFunc(moeMgr.Download))
	mux.Handle("/downloads/otel/", http.HandlerFunc(otelMgr.Download))
	mux.Handle("/downloads/", mn.install)
	mux.Handle(errorpage.Prefix, errorpage.Handler()) // error pages for Traefik and the edge
	webUI := webui.HandlerWithOrigin(func(r *http.Request) string {
		if pub := pu.Public(); pub != "" {
			return pub
		}
		if pu.SecureHost(r.Host) {
			return "https://" + strings.TrimSpace(r.Host)
		}
		return ""
	})
	mux.Handle("/", webUI)

	httpLis, err := net.Listen("tcp", c.httpAddr)
	if err != nil {
		return fmt.Errorf("http listen: %w", err)
	}
	// Hostnames of sleeping or starting previews reach the panel; they get the wake page.
	// "HTTPS only" (panel domain) redirects IP and plain-http access, loopback excepted.
	// The internal origin exempts only authenticated machine API paths from public redirects.
	health := &healthz{move: panelmove.Handler(c.dataDir, moveRuntime)}
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetUnencryptedHTTP2(true)
	hs := &http.Server{
		Handler:           health,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		Protocols:         &protos,
	}
	sp := storageproxy.New(storageproxy.Config{
		Store:        db,
		Next:         statusPageMgr.HostHandler(internalURLHandler(c.internalURL, pu, scaleToZeroMgr.WakeHandler(prev.WakeHandler(mux))), apiHandler, webUI),
		PanelHosts:   pu.Hosts,
		BucketPublic: storageMgr.PublicBucket,
	})
	storageProxy.Store(sp)
	health.next = sp

	errc := make(chan error, 8)
	// P1 loops return nil when their feature is off; only real failures stop the panel.
	go func() { _ = meshAdm.Run(ctx) }()
	go func() {
		if err := mn.mesh.Run(ctx); err != nil {
			errc <- err
		}
	}()
	go func() {
		if err := mn.runRegistry(ctx); err != nil {
			errc <- err
		}
	}()
	go func() { errc <- srv.Serve(ctx, grpcLis) }()
	orchDone := make(chan struct{})
	go func() {
		defer close(orchDone)
		if err := orch.Run(ctx); err != nil {
			errc <- err
		}
	}()
	if remoteBuilds != nil {
		go remoteBuilds.Run(ctx)
	}
	go feedback.Run(ctx)
	// ---- GitLab and Gitea connections: token expiry reminders (internal/panel/gitconn/expiry.go) ----
	gitConns.SetNotifier(data.notify)
	go gitConns.RunExpiry(ctx)
	// ---- end GitLab and Gitea connections ----
	go func() { errc <- runEastWest(ctx, ew) }()
	go func() { errc <- ingMgr.Run(ctx) }() // database external ingress (multi-ingress mode, §14)
	go pubTCPMgr.Run(ctx)                   // public TCP L4 forwarder (Phase 2)
	go sandboxMgr.RunReaper(ctx)            // isolated sandboxes expiry & retention reaper
	go sandboxMgr.RunMetering(ctx)          // immutable sandbox usage ledger settlement
	if cloudCompute.machines != nil {
		go cloudCompute.machines.Start(ctx) // cloud VM idle reclamation, billing alignment & orphan sweep
	}
	if cloudCompute.runners != nil {
		go cloudCompute.runners.Start(ctx) // GitHub Actions workflow_job reconciliation
	}
	if cloudCompute.cache != nil {
		go cloudCompute.cache.Start(ctx) // Actions Cache Proxy TTL and disk-cap sweeper
	}
	go func() { errc <- cfgSync.Run(ctx) }()
	go func() { _ = capMgr.Run(ctx, 30*time.Second) }()
	go storageMgr.Run(ctx)
	go func() { _ = cronMgr.Run(ctx) }()
	go alertMgr.Run(ctx)
	go autoscaler.Run(ctx)
	go scaleToZeroMgr.Run(ctx)
	go approvals.Run(ctx)
	go uptimeMgr.Run(ctx)
	if certMgr != nil {
		go func() { errc <- certMgr.Run(ctx) }()
	}
	go hostDNS.Run(ctx)
	go func() {
		if err := hs.Serve(httpLis); !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	go watchHealth(ctx, guard, httpLis.Addr(), cancelRun, log)
	go func() { _ = updMgr.Run(ctx) }()
	go cleanupMgr.Run(ctx)
	if c.demoMode {
		go func() { _ = demoMgr.Run(ctx) }()
	}
	// Ahead of the nightly cleanup, a worker or builder whose disk is nearly full gets an image-only one.
	diskGuard := diskguard.New(diskguard.Config{
		Nodes: func(ctx context.Context) ([]diskguard.Node, error) {
			all, err := db.System().ListNodes(ctx)
			if err != nil {
				return nil, err
			}
			var out []diskguard.Node
			for _, n := range all {
				if (n.Worker || n.Builder) && reg.Connected(n.ID) {
					out = append(out, diskguard.Node{ID: n.ID, Name: n.Name})
				}
			}
			return out, nil
		},
		Disk:  reg.DiskMB,
		Clean: cleanupMgr.CleanImages,
		Log:   log.With("component", "diskguard"),
	})
	diskGuardDone := make(chan struct{})
	go func() {
		defer close(diskGuardDone)
		diskGuard.Run(ctx)
	}()
	edgeLogCtx, stopEdgeLogs := context.WithCancel(ctx)
	edgeLogDone := make(chan struct{})
	go func() { defer close(edgeLogDone); edgeLogMgr.Run(edgeLogCtx) }()
	defer func() { stopEdgeLogs(); <-edgeLogDone }()
	ingressCtx, stopIngress := context.WithCancel(ctx)
	ingressDone := make(chan struct{})
	go func() { defer close(ingressDone); ingressMgr.Run(ingressCtx) }()
	defer func() { stopIngress(); <-ingressDone }()
	go geoMgr.Run(ctx)
	go wafMgr.Run(ctx)
	go moeMgr.Run(ctx)
	go otelMgr.Run(ctx)
	go telMgr.Run(ctx)
	go cliAuth.Run(ctx) // panel-core: purges expired CLI tokens
	go pruneMetrics(ctx, db, telMgr.IsMigrated, log)
	go runEdgeSaltMidnightRefresh(ctx, router, log)
	// ---- service analytics (owner: api/analytics) ----
	go runAnalytics(ctx, analyticsSvc, router, db, log.With("component", "analytics"))
	// ---- end service analytics ----
	go func() { _ = prev.Run(ctx) }()
	// ---- remote template catalog (owner: templates) ----
	if c.templateCatalogURL != "" && c.templateCatalogURL != "off" {
		// A bad URL or an unreachable catalog only costs the remote templates.
		if rc, err := templates.NewRemote(templates.RemoteConfig{
			URL:              c.templateCatalogURL,
			DataDir:          c.dataDir,
			PublicKey:        updates.ReleasePublicKey,
			RequireSignature: isOfficialTemplateCatalogURL(c.templateCatalogURL),
			Log:              log.With("component", "templates"),
		}); err != nil {
			log.Error("remote template catalog disabled", "err", err)
		} else {
			go rc.Run(ctx)
		}
	}
	// ---- end remote template catalog ----
	data.run(ctx)
	if dr != nil {
		dr.BeforeBackup = telMgr.PrepareBackup
		go func() { _ = dr.Run(ctx) }()
	}
	if err := bootstrapJoin(ctx, c, db, srv, log); err != nil {
		log.Warn("bootstrap join token", "err", err)
	}

	log.Info("berth-panel ready", "version", version, "http", c.httpAddr, "grpc", grpcLis.Addr().String(),
		"advertise", advertise, "ca_sha256", srv.Fingerprint())
	select {
	case <-stopCtx.Done():
	case err := <-errc:
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Error("component failed", "err", err)
		}
	}
	// Relays see 503 and stop sending new requests here before the server closes.
	health.draining.Store(true)
	time.Sleep(shutdownDrain)
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = hs.Shutdown(shutdown)
	drainWebhooks(webhook, 30*time.Second, log)
	drainWebhooks(gitHook, 30*time.Second, log)
	stopRuntime()
	// Wait (bounded) for in-flight deployment shutdown handling (including restart-retries) and
	// disk guard cleanups to finish before defers close the store.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer drainCancel()
	select {
	case <-orchDone:
	case <-drainCtx.Done():
		log.Warn("shutdown: deploy orchestrator did not finish in time")
	}
	select {
	case <-diskGuardDone:
	case <-drainCtx.Done():
		log.Warn("shutdown: disk guard did not finish in time")
	}
	return nil
}

// isOfficialTemplateCatalogURL reports whether raw points at the official Berth template
// catalog (which always publishes a minisign signature and must never fall back to unsigned).
func isOfficialTemplateCatalogURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	def, derr := url.Parse(templates.DefaultCatalogURL)
	if err != nil || derr != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, def.Scheme) &&
		strings.EqualFold(u.Host, def.Host) &&
		u.Path == def.Path
}

// ---- previews and webhooks (owner: orchestrator) ----

// previewQuota is the preview limit checker: --max-previews is the default for orgs without
// their own max_previews (before, the checker ignored the flag and used the built-in 10).
func previewQuota(maxPreviews int) quota.Checker {
	return quota.Checker{Defaults: core.Org{MaxPreviews: maxPreviews}}
}

// drainWebhooks waits (bounded) for accepted webhook events after the HTTP server stopped, so
// they finish and record their delivery before the store closes. One cut short stays claimed
// as processing and is processed again by a redelivery once its claim is stale.
func drainWebhooks(w interface{ Drain(context.Context) bool }, limit time.Duration, log *slog.Logger) bool {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if !w.Drain(ctx) {
		log.Warn("shutdown: webhook events still processing; GitHub redeliveries will process them again")
		return false
	}
	return true
}

// ---- end previews and webhooks ----

// bootstrapJoin writes a join command for the first node when no node exists yet, so a
// single-host install can enroll its local agent without the UI.
func bootstrapJoin(ctx context.Context, c config, db *sqlite.DB, srv *agentsrv.Server, log *slog.Logger) error {
	nodes, err := db.System().ListNodes(ctx)
	if err != nil || len(nodes) > 0 {
		return err
	}
	token, cmd, expires, err := srv.CreateJoinToken(ctx, true, "bootstrap")
	if err != nil {
		return err
	}
	path := filepath.Join(c.dataDir, "bootstrap-join.env")
	body := fmt.Sprintf("BERTH_JOIN_TOKEN=%s\nBERTH_CA_SHA256=%s\nBERTH_JOIN_EXPIRES=%s\n# %s\n",
		token, srv.Fingerprint(), expires.UTC().Format(time.RFC3339), cmd)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		return err
	}
	log.Info("no nodes yet: wrote a join token for the first node", "file", path)
	return nil
}

func pruneMetrics(ctx context.Context, db *sqlite.DB, migrated func() bool, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if migrated != nil && !migrated() {
				continue
			}
			if err := db.System().PruneMetrics(ctx, time.Now().Add(-7*24*time.Hour)); err != nil {
				log.Warn("prune metrics", "err", err)
			}
			if err := db.System().PruneEdgeTraffic(ctx, time.Now().Add(-core.EdgeTrafficRetention)); err != nil {
				log.Warn("prune edge traffic", "err", err)
			}
			// ---- browser check counts ----
			if err := db.System().PruneBrowserCheckCounts(ctx, time.Now().Add(-store.BrowserCheckRetention)); err != nil {
				log.Warn("prune browser check counts", "err", err)
			}
			// ---- end browser check counts ----
		}
	}
}

// runEdgeSaltMidnightRefresh refreshes ingress edge config shortly after each UTC midnight
// so every ingress node always holds both the current and next UTC days' visitor salts.
func runEdgeSaltMidnightRefresh(ctx context.Context, router core.RouteRefresher, log *slog.Logger) {
	if router == nil {
		return
	}
	for {
		now := time.Now().UTC()
		next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 15, 0, time.UTC)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			if err := router.RefreshRoutes(rctx); err != nil {
				log.Warn("refresh edge routes for UTC day salt rollover", "err", err)
			}
			cancel()
		}
	}
}

// ---- service analytics (owner: api/analytics) ----
// runAnalytics refreshes Evumi connections that have not been used for a while (their refresh
// tokens lapse after an idle window) and drops expired authorization transactions.
func runAnalytics(ctx context.Context, svc *analytics.Service, routes analytics.Router, db *sqlite.DB, log *slog.Logger) {
	refresh := time.NewTicker(6 * time.Hour)
	defer refresh.Stop()
	prune := time.NewTicker(time.Hour)
	defer prune.Stop()
	reconcile := time.NewTicker(time.Minute)
	defer reconcile.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-refresh.C:
			if err := svc.RefreshStale(ctx); err != nil {
				log.Warn("refresh analytics connections", "err", err)
			}
		case <-reconcile.C:
			if err := svc.ReconcileCollections(ctx, routes); err != nil {
				log.Warn("reconcile analytics collection", "err", err)
			}
		case <-prune.C:
			if err := db.System().DeleteExpiredAnalyticsAuthTx(ctx, time.Now()); err != nil {
				log.Warn("prune analytics authorizations", "err", err)
			}
		}
	}
}

// ---- end service analytics ----

func acmeDirectory(v string) string {
	switch v {
	case "", "letsencrypt":
		return certs.LetsEncrypt
	case "staging":
		return certs.LetsEncryptStaging
	case "pebble":
		return certs.PebbleLocal
	}
	return v
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func passthroughHosts(ps []routing.Passthrough) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Host)
	}
	return out
}

func nonEmpty(s ...string) []string {
	var out []string
	for _, v := range s {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// panelOrigin is scheme://host[:port] of the panel URL ("" when unset or malformed).
func panelOrigin(panelURL string) string {
	u, err := url.Parse(panelURL)
	if err != nil || panelURL == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// listenPorts are the ports of listen addresses (host:port), for the external access policy.
func listenPorts(addrs ...string) []int {
	var out []int
	for _, a := range addrs {
		if p := dbexternal.PortOf(a); p > 0 {
			out = append(out, p)
		}
	}
	return out
}

func actionsRefs(raw string) []string {
	var refs []string
	for ref := range strings.SplitSeq(raw, ",") {
		if ref = strings.TrimSpace(ref); ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs
}

// listenPort is the port of a listen address, def when it has none.
func listenPort(addr string, def int) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return def
	}
	if n, err := strconv.Atoi(port); err == nil && n > 0 {
		return n
	}
	return def
}

// splitList splits a comma-separated flag into trimmed, non-empty items.
func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

type coldArchiveIngestAdapter struct {
	m *coldarchive.Manager
}

func (a coldArchiveIngestAdapter) PresignMicroBatch(ctx context.Context, orgID, orgSlug, dataset, dayUTC string, sizeBytes int64, sha256Hex string) (agentsrv.RawParquetGrant, error) {
	g, err := a.m.PresignMicroBatch(ctx, orgID, orgSlug, dataset, dayUTC, sizeBytes, sha256Hex)
	if err != nil {
		return agentsrv.RawParquetGrant{}, err
	}
	return agentsrv.RawParquetGrant{
		GrantID:        g.GrantID,
		URL:            g.URL,
		ExpiresAt:      g.ExpiresAt,
		UsePanelUpload: g.UsePanelUpload,
	}, nil
}

func (a coldArchiveIngestAdapter) CommitPresignedBatch(ctx context.Context, orgID, orgSlug, grantID string) (*core.ColdArchivePartition, error) {
	return a.m.CommitPresignedBatch(ctx, orgID, orgSlug, grantID)
}

func (a coldArchiveIngestAdapter) IngestInlineBatch(ctx context.Context, orgID, orgSlug, dataset, dayUTC string, parquetRaw []byte) (*core.ColdArchivePartition, error) {
	return a.m.IngestInlineBatch(ctx, orgID, orgSlug, dataset, dayUTC, parquetRaw)
}

// storageProxyRouter invalidates the storage proxy's bucket-domain cache whenever routes are
// refreshed (domain create/delete, bucket visibility change, storage failover, or teardown).
type storageProxyRouter struct {
	inner eastwest.RouterInner
	proxy *atomic.Pointer[storageproxy.Handler]
}

func (r storageProxyRouter) invalidate() {
	if sp := r.proxy.Load(); sp != nil {
		sp.Invalidate()
	}
}

func (r storageProxyRouter) RefreshRoutes(ctx context.Context) error {
	r.invalidate()
	return r.inner.RefreshRoutes(ctx)
}

func (r storageProxyRouter) RefreshNode(ctx context.Context, nodeID string) error {
	r.invalidate()
	return r.inner.RefreshNode(ctx, nodeID)
}

func (r storageProxyRouter) Converge(ctx context.Context) error {
	return r.inner.Converge(ctx)
}
