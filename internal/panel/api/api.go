// Package api is the panel's REST API (/api/v1), implementing docs/API.md.
//
// Every tenant route sits under /orgs/{org}; middleware loads the caller's membership (404 for
// non-members) and handlers reach data only through Store.Org(orgID), so an id from another
// org is "not found". Variable values are write-only: no handler ever decrypts one, with one
// narrow, audited exception: a database's own credentials (external.go, revealCredentials).
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/capacity"
	panelflags "github.com/evumi/berth/internal/panel/flags"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/machinetokens"
	"github.com/evumi/berth/internal/panel/mailer"
	"github.com/evumi/berth/internal/panel/meshadmin"
	"github.com/evumi/berth/internal/panel/panelurl"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/sso"
	"github.com/evumi/berth/internal/panel/statuspage"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/templates"
	"github.com/go-chi/chi/v5"
)

// Secrets is what the API needs from internal/panel/secrets (*secrets.Box satisfies it). The
// API encrypts and re-encrypts; it never decrypts.
type Secrets interface {
	NewOrgKey(orgID string) (*core.OrgKey, error)
	EncryptVariable(ctx context.Context, v *core.Variable, value []byte) error
	Reencrypt(ctx context.Context, src, dst *core.Variable) error
}

// Deps are the API's collaborators. Only Store is required; a nil dependency degrades the
// routes that need it (503) so the API can run and be tested alone. Pass nil interfaces, not
// typed nil pointers.
type Deps struct {
	Mail           *mailer.Service
	DatabaseAgent  DatabaseAgent
	IngressUpgrade IngressUpgrade
	EdgeLogs       EdgeLogSource
	EdgeTraffic    PendingEdgeTrafficSource
	Store          store.Store
	Secrets        Secrets
	Deploys        core.DeployNotifier
	// Scaler queues in-place scales (scale.go). Nil: 503.
	Scaler Scaler
	// Pauser pauses and resumes services (pause.go). Nil: 503.
	Pauser ServicePauser
	// Promoter runs the forced promotion of a PostgreSQL or MySQL replica (database_promote.go).
	// Nil: 503.
	Promoter DatabasePromoter
	// Releases is told about release-control events (release.go). Nil: no notices.
	Releases ReleaseNotifier
	Logs     core.LogSource
	// RuntimeLogs is the stored runtime log history (logs/search). Nil: 503.
	RuntimeLogs RuntimeLogHistory
	// LogDrains manages OTLP log drains. Nil: 503.
	LogDrains LogDrains
	Nodes     core.NodeAdmin
	Drainer   NodeDrainer
	// PanelEndpoints: nil hides the agent endpoint list (503).
	PanelEndpoints PanelEndpoints
	// NodeControl reports which path each node's live control stream uses (agentsrv.Registry).
	// Nil: nodes carry no control field.
	NodeControl NodeControl
	// PanelBackends: nil hides the panel HTTP backend list (503).
	PanelBackends PanelBackends
	// NodeOffline: nil makes taking a node out of service unavailable (503).
	NodeOffline NodeOfflineManager
	// PanelMove: nil makes moving the panel to another node unavailable (503).
	PanelMove PanelMover
	Certs     core.CertRequester
	Routes    core.RouteRefresher
	Stopper   core.ServiceStopper
	// OAuth is the OpenID Provider behind CLI sign-in. Nil: the consent API answers 503.
	OAuth OAuthService
	// Analytics is the Evumi service-analytics flow. Nil: its routes answer 503.
	Analytics Analytics
	// Integrations publishes the integration signing keys. Nil: the JWKS route answers 503.
	Integrations IntegrationKeys
	// Teardown deletes services and projects with everything they run and store (the
	// orchestrator, ARCHITECTURE §17). Nil: Stopper stops the instances and the rows are
	// deleted (tests).
	Teardown core.Teardown
	// Terminals relays in-browser terminals to node agents. Nil: the terminal answers
	// "unavailable".
	Terminals core.TerminalOpener
	// Diagnostics asks node agents for a running instance's engine-reported state. Nil: the
	// diagnostics route answers "unavailable".
	Diagnostics core.InstanceDiagnoser
	// PanelOrigin (scheme://host[:port] of --panel-url) is accepted as a WebSocket Origin in
	// addition to the request's own host.
	PanelOrigin string
	// BaseDomain is the platform domain for generated hostnames (ARCHITECTURE §6). Empty means
	// sslip.io names on PublicIP.
	BaseDomain string
	// PublicIP is used for sslip.io hostnames when BaseDomain is empty (default 127.0.0.1).
	PublicIP string
	// HostDNS is placement-aware DNS of generated hostnames (nil: off).
	HostDNS HostDNS
	// Secure marks cookies Secure (set when the panel is served over TLS).
	Secure bool
	Clock  func() time.Time
	Logger *slog.Logger
	// DefaultQuotas apply where an org's quota field is zero. Unset resource defaults use
	// online schedulable worker capacity; service and preview counts use quota.Builtin.
	DefaultQuotas core.Org
	// Capacity shares the scheduler's eligibility policy. Nil uses store-online workers.
	Capacity Capacity
	// TrustedProxies are peers whose X-Forwarded-For names the client (login rate limiting),
	// as returned by auth.ParseTrustedProxies (which always keeps loopback unless "none").
	// Nil: loopback only (Traefik on the same host); empty and non-nil: no proxy is trusted.
	TrustedProxies []netip.Prefix
	// TrustedProxySource adds proxies the panel resolves at request time (the mesh addresses
	// of its online ingress nodes, see cmd/berth-panel) to TrustedProxies. Nil: none.
	TrustedProxySource func() []netip.Prefix
	// DeviceKey signs known-device cookies (auth.DeviceKey of the master key), which exempt a
	// browser that logged in before from the per-email login cap. Nil: a random key per
	// process, so the cookies stop counting after a restart.
	DeviceKey []byte
	// P1 GitHub App and previews (github.go). Nil: those routes answer 503.
	ActionsWorkflowRefs []string
	GitHub              GitHubApp
	// GitHubOIDC verifies GitHub Actions job tokens for deploy grants (deploy_trusts.go). Nil:
	// the exchange answers 503.
	GitHubOIDC GitHubOIDC
	// GitLab and Gitea connections (gitconn.go). Nil: those routes answer 503.
	GitConnections GitConnections
	GitWebhook     GitWebhook
	GitHubWebhook  http.Handler
	Previews       Previews
	// GitHubSettings creates and manages the GitHub App from the UI (platform admins). Nil:
	// those routes answer 503.
	GitHubSettings GitHubSettings
	// P2: compose, templates, databases, backups, notifications (p2.go).
	P2 P2Deps
	// RegistryAddr is the panel registry's host:port ("" or nil: no registry). User images
	// there are refused (validate.go reservedImage).
	RegistryAddr func() string
	// PanelHost and ReservedHosts (Headscale, DERP) are hostnames the platform serves itself;
	// no tenant domain may take them (domains.go).
	PanelHost     string
	ReservedHosts []string
	// Shares signs preview share links (internal/panel/gate). Nil: creating one answers 503.
	Shares ShareSigner
	// Database external access (external.go). ExternalReservedPorts are host ports of this
	// panel's own listeners (--http, --grpc) a database may not take, on top of
	// dbexternal's fixed list and the registry port. ExternalAllowlists nil: allowlist changes
	// redeploy the database.
	ExternalReservedPorts []int
	// ExternalDraining: ports of deselected ingress listeners still closing on a node.
	ExternalDraining   func(nodeID, exceptServiceID string) []int
	ExternalAllowlists ExternalAllowlists
	// DatabaseIngress is the optional multi-ingress mode of database external access
	// (external_ingress.go). Nil: its routes work on the settings but nothing is configured.
	// StaticStore manages zero-container static site .site bundle storage (local, internal_s3, external_s3).
	StaticStore     StaticStorageManager
	ExportArtifact  func(context.Context, *core.Sandbox, string, func(io.Reader, bool) error) error
	DatabaseIngress DatabaseIngress
	// PublicTCPProxy, PublicPortAllowlists, and PublicPortCaps back service public TCP/UDP ports
	// (public_ports.go). Nil: routes still save settings and redeploy on changes.
	PublicTCPProxy       PublicTCPProxy
	PublicPortAllowlists PublicPortAllowlists
	PublicPortCaps       PublicPortCaps
	// DNSResolver backs POST .../external-access/dns-check (external.go). Nil: net.DefaultResolver.
	DNSResolver DNSResolver
	// Credentials reveals a database service's own credentials (*secrets.Box). Nil: the
	// reveal route answers 503.
	Credentials CredentialRevealer
	// RegistryChecker backs POST /orgs/{org}/registry/check (registry_check.go). Nil: a
	// registrycheck.New() that only reaches public https registries.
	RegistryChecker RegistryChecker
	// Config manages project config documents (config.go). Nil: those routes answer 503.
	Config ConfigService
	// ProjectFlags manages per-environment project feature flags (flags.go). Nil: auto-wired from Store.
	ProjectFlags ProjectFlagsService
	// PlatformFlags manages Berth's own platform feature flags (flags.go). Nil: auto-wired from Store.
	PlatformFlags PlatformFlagsService
	// Updates is the self-update manager (updates.go). Nil: those routes answer 503.
	Updates Updates
	// Mesh manages the mesh's Headscale (mesh.go). Nil: those routes answer 503.
	Mesh Mesh
	// PanelURL is the effective panel URL (panelurl.Provider): its hostnames are reserved like
	// PanelHost, its origins accepted like PanelOrigin (old and new during a switch), and it
	// decides the cookies' Secure flag per request (overriding Secure). Nil: the static fields.
	PanelURL *panelurl.Provider
	// PanelDomain is the platform panel domain setting (paneldomain.go). Nil: 503.
	PanelDomain PanelDomain
	NodeCleanup NodeCleanup

	// SystemStorage serves System settings → Storage; nil: 503.
	SystemStorage SystemStorage

	Geo GeoManager
	// ConfigPush pushes agents' configuration at once when a node's region label changes
	// (config.Syncer.NodeRelabeled). Nil: the next full reconcile does.
	ConfigPush NodeRelabelPusher
	WAF        WAFManager
	Moe        MoeManager
	// OTel coordinates the optional berth-otel plugin, per-org telemetry store, and OTLP destinations.
	OTel OTelManager
	// Telemetry manages the physically isolated 3-year hot/warm/cold telemetry store.
	Telemetry   TelemetryManager
	ColdArchive ColdArchiveManager
	DuckQuery   DuckDBQuerier
	// EdgeCache manages the edge response cache (edgecache.go). Nil: 503.
	EdgeCache EdgeCacheManager
	// NodeEdgeCache gives each node's cache status (agentsrv.Registry). Nil: nodes carry none.
	NodeEdgeCache NodeEdgeCache
	// IngressOutages lists the periods during which a connected ingress node had no usable
	// backend for a host (agentsrv.Registry.EdgeBackendOutages). Nil: services carry none.
	IngressOutages func() []agentsrv.EdgeBackendOutage
	// NodeOfflineGrace is how long a disconnected node still counts as serving (presence.Clock).
	NodeOfflineGrace time.Duration
	// NodeS3Gateway gives each node's object storage gateway counters (agentsrv.Registry). Nil:
	// nodes carry none.
	NodeS3Gateway NodeS3Gateway
	// EdgeAgents feeds the edge overview (edge_overview.go; agentsrv.Registry). Nil: 503.
	EdgeAgents EdgeOverviewAgents
	// Capabilities manages project capabilities and the project KV (capabilities.go). Nil: 503.
	Capabilities Capabilities
	// Regions is the scheduler's region view for deployment regions (regions.go).
	Regions       RegionScheduler
	ObjectStorage ObjectStorage
	// D2 is the project's D2 database service (d2.go). Nil: 503.
	D2 D2
	// TemplateFetcher copies Git templates' source at install time. Nil: GitHub.
	TemplateFetcher templates.Fetcher
	// Queues manages queues and alarms (queues.go; needs Capabilities). Nil: 503.
	Queues Queues
	// Cron is the project Cron manager (cron.go). Nil: 503.
	Cron Cron
	// Alerts and Uptime manage alert rules, incidents and uptime monitors (alerts.go). Nil: 503.
	Alerts Alerts
	Uptime Uptime
	// StatusPages manages public status pages and incidents (status_pages.go). Nil: built from Store.
	StatusPages *statuspage.Manager
	// SSO is the Google/OIDC sign-in configuration and flow (sso.go). Nil: built from Store
	// and Secrets like Mail.
	SSO *sso.Service
	// Sandboxes manages ephemeral isolated sandbox containers (sandboxes.go). Nil: 503.
	Sandboxes SandboxesManager
	// Machines manages platform-level cloud providers, elastic machine pools and VM lifecycles.
	Machines *machines.Manager
	// Runners manages org-scoped GitHub Actions runner profiles, 3-tier job scheduling and VM callbacks.
	Runners *ghrunner.Manager
	// RunnerCache serves the optional HMAC-authenticated Actions Cache Proxy.
	RunnerCache *ghrunner.CacheProxy
	// Demo manages single-VM public demo mode (demo.go). Nil or disabled: off.
	Demo DemoManager
}

type server struct {
	staticAnalytics staticAnalyticsQueue
	d               Deps
	storageStore    store.Store
	log             *slog.Logger
	mw              *auth.Middleware
	limiter         *auth.Limiter
	heartbeat       time.Duration
	terms           terminalCounter
	termReg         terminalRegistry
	termCfg         atomic.Pointer[terminalConfig]
	reveals         revealLimiter
	diags           revealLimiter
	scriptTests     revealLimiter
	scriptHooks     revealLimiter
	scriptHookIPs   *auth.Limiter
	deployHooks     revealLimiter
	deployHookIPs   *auth.Limiter
	deployGrantIPs  *auth.Limiter
	// registryChecks throttles the wizard's anonymous registry probes, per user.
	registryChecks revealLimiter
	// registryChecker is the lazily built default when Deps.RegistryChecker is nil.
	defaultRegistryChecker sync.Once
	registryChecker        RegistryChecker
	// mux is the router routes() built; requireScope resolves bearer requests' patterns on it.
	mux               *chi.Mux
	oauthLookups      revealLimiter
	oauthStepUps      revealLimiter
	publicTemplates   atomic.Pointer[publicTemplatesSnapshot]
	databaseWorkbench databaseWorkbenchLimiter
	// nodeSched serializes read-modify-writes of a node's worker/builder/cordoned flags.
	nodeSched sync.Mutex

	// enrollLimiter throttles Evumi enrollment attempts per config token; enrollIPs caps per-IP bursts before token lookup.
	enrollLimiter      revealLimiter
	enrollIPs          *auth.Limiter
	machineInternalIPs *auth.Limiter
	runnerCacheIPs     *auth.Limiter
	// stepUps bounds password/passkey re-authentications per user; flowStarts bounds new
	// passkey and SSO sign-in flows per client (security.go).
	stepUps revealLimiter
	// totpAttempts bounds two-factor code attempts per user (twofactor.go).
	totpAttempts revealLimiter
	flowStarts   revealLimiter
	// codeSends allows one sign-in code mail per address per minute (logincode.go).
	codeSends revealLimiter
	// logLimits throttles log search/context and drain tests (logsearch.go).
	logLimits logLimits
	// otelTestLimiter throttles OTel destination test probes (otel.go).
	otelTestLimiter revealLimiter
	sentryIngestIPs *auth.Limiter
	// notifyTests throttles notification test sends (p2.go).
	notifyTests revealLimiter
	// backupDownloads throttles backup download requests per user and backup (backup_ext.go).
	backupDownloads revealLimiter
	// archiveExports throttles cold Parquet archive exports/lookups per user (telemetry.go).
	archiveExports revealLimiter
	// duckQueries throttles on-demand isolated DuckDB OLAP queries per user (telemetry.go).
	duckQueries revealLimiter
	// archiveSem bounds concurrent cold Parquet decrypt/export/lookup operations panel-wide.
	archiveSem chan struct{}
	// backupKeyRotations throttles Argon2id backup passphrase rotations per user and org (backup_ext.go, p2.go).
	backupKeyRotations revealLimiter
	// staticUploads throttles direct static site uploads per org and per user (static.go).
	staticUploads      revealLimiter
	staticUploadMu     sync.Mutex
	staticUploadActive map[string]int
	staticManifests    staticManifestCache
	staticReads        revealLimiter
	staticReadSlots    chan struct{}
	// chatPairBegins, chatPairChan, chatPairUser throttle chat identity pairing generation
	// and redemption (chat_identities.go, chat_interactions.go).
	chatPairBegins revealLimiter
	chatPairChan   revealLimiter
	chatPairUser   revealLimiter
	// chatReplay rejects replayed signed ChatOps webhook deliveries within chatReplayWindow.
	chatReplay chatReplayCache
	// chatSlackHTTP is the outbound client for Slack response_url callbacks (lazy default via outbound.Client; overrideable in tests).
	chatSlackOnce sync.Once
	chatSlackHTTP *http.Client
	chatSlackWG   sync.WaitGroup
	// importTx counts imports holding their write transaction; tests assert no network I/O
	// happens while it is non-zero (portable.go).
	importTx atomic.Int32
	// sandboxCreates, sandboxExecs, sandboxFiles, and sandboxTokenOps throttle sandbox operations per (org, user).
	sandboxCreates  revealLimiter
	sandboxExecs    revealLimiter
	sandboxFiles    revealLimiter
	sandboxTokenOps revealLimiter
	// sandboxWS enforces per-user/org/node concurrent WebSocket exec connection caps;
	// sandboxWSCfg holds revocation/ping/idle timings (overridable in tests).
	sandboxWS    sandboxWSCounter
	sandboxWSCfg atomic.Pointer[sandboxWSConfig]
	// demoLoginIPs bounds POST /auth/demo-login per client IP without cross-visitor email lockouts.
	demoLoginIPs *auth.Limiter
	// flagsEvalLimiter bounds POST .../flags/evaluate per user (flags.go).
	flagsEvalLimiter revealLimiter
	// firstOrgID caches the immutable first org ID after /setup completes.
	firstOrgID atomic.Pointer[string]
}

// terminalConfig holds the terminal timings tests change while the server runs.
type terminalConfig struct {
	check       time.Duration // ping + access re-check interval (terminalPing)
	rate, burst float64       // browser→agent input, bytes per second and burst
}

// New returns the API handler. Routes are rooted at /api/v1, so mount it at "/api/v1/" (or
// serve it directly; unknown paths get a JSON 404).
func New(d Deps) http.Handler {
	return newServer(d).routes()
}

func newServer(d Deps) *server {
	if d.Mail == nil {
		box, _ := d.Secrets.(mailer.Box)
		d.Mail = mailer.New(d.Store, box)
	}
	if d.SSO == nil && d.Store != nil {
		box, _ := d.Secrets.(sso.Box)
		d.SSO = sso.New(d.Store, box)
		d.SSO.Now = d.Clock
	}
	if d.PlatformFlags == nil && d.Store != nil {
		d.PlatformFlags = &panelflags.PlatformService{Store: d.Store, Now: d.Clock}
	}
	if d.ProjectFlags == nil && d.Store != nil {
		d.ProjectFlags = &panelflags.ProjectService{Store: d.Store, Routes: d.Routes, Now: d.Clock}
	}
	rawStore := d.Store
	if d.Clock == nil {
		d.Clock = time.Now
	}
	if d.StatusPages == nil && rawStore != nil {
		d.StatusPages = statuspage.New(statuspage.Config{
			Store: rawStore,
			ReservedHosts: func() []string {
				all := append([]string{d.PanelHost}, d.ReservedHosts...)
				if d.PanelURL != nil {
					all = append(all, d.PanelURL.Hosts()...)
				}
				return all
			},
			PlatformHost: func(host string) bool {
				if b := strings.ToLower(d.BaseDomain); b != "" && (host == b || strings.HasSuffix(host, "."+b)) {
					return true
				}
				return host == "sslip.io" || strings.HasSuffix(host, ".sslip.io")
			},
			PanelURL: func() string {
				if d.PanelURL != nil {
					return d.PanelURL.URL()
				}
				return d.PanelOrigin
			},
			OnDomainChanged: func(ctx context.Context) {
				if d.Routes != nil {
					_ = d.Routes.RefreshRoutes(ctx)
				}
				if d.Certs != nil {
					d.Certs.DomainsChanged()
				}
			},
			Now: d.Clock,
		})
	}
	if d.Capacity == nil && d.Store != nil {
		// Capacity includes platform services, before userStore hides them from tenant APIs.
		d.Capacity = &capacity.Service{Store: d.Store, Clock: d.Clock}
	}
	if d.Regions == nil && d.Store != nil {
		d.Regions = scheduler.New(d.Store.System(), nil)
	}
	if d.Store != nil {
		d.Store = userStore{d.Store} // platform-managed services are not the API's (platform.go)
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if d.PublicIP == "" {
		d.PublicIP = "127.0.0.1"
	}
	s := &server{d: d, storageStore: rawStore, log: d.Logger, limiter: auth.NewLoginLimiter(d.Clock), heartbeat: 15 * time.Second}
	s.notifyTests.limit, s.notifyTests.window = notifyTestsPerMinute, time.Minute
	s.otelTestLimiter = revealLimiter{limit: otelTestsPerMinute, window: time.Minute}
	s.sentryIngestIPs = auth.NewLimiter(sentryIPRatePerMin, time.Minute, d.Clock)
	s.backupDownloads = revealLimiter{limit: backupDownloadsPerMinute, window: time.Minute}
	s.archiveExports = revealLimiter{limit: 20, window: time.Minute}
	s.duckQueries = revealLimiter{limit: 20, window: time.Minute}
	s.flagsEvalLimiter = revealLimiter{limit: 120, window: time.Minute}
	s.archiveSem = make(chan struct{}, 4)
	s.backupKeyRotations = revealLimiter{limit: backupKeyRotationsPerMinute, window: time.Minute}
	s.staticReads = revealLimiter{limit: 60, window: time.Minute}
	s.staticReadSlots = make(chan struct{}, 4)
	s.staticUploads = revealLimiter{limit: 10, window: time.Minute}
	s.staticUploadActive = map[string]int{}
	s.chatPairBegins = revealLimiter{limit: 10, window: time.Minute}
	s.chatPairChan = revealLimiter{limit: 20, window: time.Minute}
	s.chatPairUser = revealLimiter{limit: 5, window: time.Minute}
	s.scriptTests = revealLimiter{limit: 10, window: time.Minute}
	s.scriptHooks = revealLimiter{limit: 30, window: time.Minute}
	s.scriptHookIPs = auth.NewLimiter(120, time.Minute, d.Clock)
	s.deployHooks = revealLimiter{limit: deployHookPerHookPerMin, window: time.Minute}
	s.deployHookIPs = auth.NewLimiter(deployHookIPFallbackLimit, time.Minute, d.Clock)
	s.deployGrantIPs = auth.NewLimiter(deployGrantIPLimit, time.Minute, d.Clock)
	s.registryChecks = revealLimiter{limit: registryChecksPerMinute, window: time.Minute}
	s.oauthLookups = revealLimiter{limit: oauthLookupLimit, window: oauthLimitWindow}
	s.oauthStepUps = revealLimiter{limit: oauthStepUpLimit, window: oauthLimitWindow}
	s.enrollLimiter = revealLimiter{limit: 10, window: time.Minute}
	s.enrollIPs = auth.NewLimiter(30, time.Minute, d.Clock)
	s.machineInternalIPs = auth.NewLimiter(60, time.Minute, d.Clock)
	s.runnerCacheIPs = auth.NewLimiter(600, time.Minute, d.Clock)
	s.stepUps = revealLimiter{limit: stepUpLimit, window: stepUpWindow}
	s.totpAttempts = revealLimiter{limit: totpAttemptLimit, window: totpAttemptWindow}
	s.flowStarts = revealLimiter{limit: 60, window: time.Minute}
	s.codeSends = revealLimiter{limit: 1, window: loginCodeResend}
	s.diags = revealLimiter{limit: diagnosticsPerMinute, window: time.Minute}
	s.sandboxCreates = revealLimiter{limit: sandboxCreatesPerMinute, window: time.Minute}
	s.sandboxExecs = revealLimiter{limit: sandboxExecsPerMinute, window: time.Minute}
	s.sandboxFiles = revealLimiter{limit: sandboxFilesPerMinute, window: time.Minute}
	s.sandboxTokenOps = revealLimiter{limit: sandboxTokenOpsPerMinute, window: time.Minute}
	s.demoLoginIPs = auth.NewLimiter(30, time.Minute, d.Clock)
	s.sandboxWSCfg.Store(&sandboxWSConfig{
		check: sandboxWSCheckInterval,
		ping:  sandboxWSPingInterval,
		idle:  sandboxWSIdleTimeout,
	})
	s.termCfg.Store(&terminalConfig{check: terminalPing, rate: terminalInputRate, burst: terminalInputBurst})
	if d.TrustedProxies != nil {
		s.limiter.SetTrustedProxies(d.TrustedProxies)
	}
	if d.TrustedProxySource != nil {
		s.limiter.SetTrustedProxySource(d.TrustedProxySource)
	}
	if len(s.d.DeviceKey) == 0 {
		k, _ := auth.NewToken()
		s.d.DeviceKey = auth.DeviceKey([]byte(k))
	}
	s.mw = &auth.Middleware{Store: d.Store, ClientAddr: s.limiter.ClientAddr, Secure: s.secure, Now: d.Clock, OnError: s.writeError}
	var machineAuth auth.BearerAuthenticator
	if rawStore != nil {
		machineAuth = machinetokens.New(rawStore, d.Clock)
	}
	var sandboxAuth auth.BearerAuthenticator
	if sa, ok := d.Sandboxes.(auth.BearerAuthenticator); ok {
		sandboxAuth = sa
	}
	if machineAuth != nil || d.OAuth != nil || sandboxAuth != nil {
		s.mw.Bearer = auth.CompositeBearer{Machine: machineAuth, Sandbox: sandboxAuth, OAuth: d.OAuth}
	}
	return s
}

func (s *server) now() time.Time { return s.d.Clock().UTC() }

const apiPrefix = "/api/v1"

func (s *server) routes() http.Handler {
	r := chi.NewRouter()
	r.Use(s.recoverer, apiCompress, noStore, quotaWarnings)
	r.NotFound(func(w http.ResponseWriter, r *http.Request) { s.writeError(w, r, notFound("route")) })
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		s.writeError(w, r, &Error{Status: http.StatusMethodNotAllowed, Code: codeInvalid, Message: "method not allowed"})
	})
	m := s.mw
	owner := m.RequireRole(core.RoleOwner)

	s.mux = r
	r.Post(apiPrefix+"/integrations/evumi/enroll", s.enrollAnalytics) // authenticated by the config token, not a session
	r.Post(apiPrefix+"/internal/bootstrap/exchange", s.exchangeMachineBootstrap)
	r.Post(apiPrefix+"/internal/runner/claim", s.claimStandaloneRunnerJob)
	r.Post(apiPrefix+"/internal/runner/complete", s.completeStandaloneRunnerJob)
	r.Get(apiPrefix+"/internal/runner/cache/*", s.serveRunnerCache)
	r.Post(apiPrefix+"/internal/runner/cache/*", s.serveRunnerCache)
	r.Patch(apiPrefix+"/internal/runner/cache/*", s.serveRunnerCache)
	r.Post(apiPrefix+"/deploy-hooks", s.triggerDeployHook)                 // public; authenticated by Authorization: Bearer bdh_...
	r.Post(apiPrefix+"/deploy-hooks/{token}", s.triggerDeployHook)         // public; authenticated by bdh_... path token
	r.Post(apiPrefix+"/deploy-grants/github", s.exchangeGitHubDeployGrant) // public; authenticated by a GitHub Actions OIDC token
	// Public Sentry SDK-compatible ingestion endpoints (authenticated by X-Sentry-Auth / sentry_key + project_num).
	r.Options(apiPrefix+"/sentry/api/{project_num}/envelope", s.optionsSentryIngest)
	r.Options(apiPrefix+"/sentry/api/{project_num}/envelope/", s.optionsSentryIngest)
	r.Post(apiPrefix+"/sentry/api/{project_num}/envelope", s.ingestSentryEnvelope)
	r.Post(apiPrefix+"/sentry/api/{project_num}/envelope/", s.ingestSentryEnvelope)
	r.Options(apiPrefix+"/sentry/api/{project_num}/store", s.optionsSentryIngest)
	r.Options(apiPrefix+"/sentry/api/{project_num}/store/", s.optionsSentryIngest)
	r.Post(apiPrefix+"/sentry/api/{project_num}/store", s.ingestSentryStore)
	r.Post(apiPrefix+"/sentry/api/{project_num}/store/", s.ingestSentryStore)
	r.Get(apiPrefix+"/public/status/{slug}", s.publicStatusPage)           // public; cached sanitized status page
	r.Get(apiPrefix+"/public/status/{slug}/feed.atom", s.publicStatusFeed) // public; Atom 1.0 incident feed
	r.Get(apiPrefix+"/public/templates", s.publicListTemplates)            // public; cached read-only template catalog
	r.Route(apiPrefix, func(r chi.Router) {
		r.Use(m.LoadUser, s.requireScope)
		r.Get("/setup", s.getSetup)
		r.Post("/setup", s.postSetup)
		r.Post("/auth/login", s.login)
		r.Post("/auth/demo-login", s.demoLogin)
		r.Post("/auth/login/2fa", s.loginTwoFactor)
		r.Get("/auth/registration", s.registrationStatus)
		r.Post("/auth/register", s.register)
		r.Post("/auth/invitations/inspect", s.inspectInvitation)
		r.Post("/auth/invitations/accept", s.acceptInvitation)
		r.Post("/auth/reset-password", s.resetPassword)
		r.Get("/auth/methods", s.signInMethodsPublic)
		r.Post("/auth/code/send", s.loginCodeSend)
		r.Post("/auth/code/verify", s.loginCodeVerify)
		r.Post("/auth/passkey/begin", s.passkeyLoginBegin)
		r.Post("/auth/passkey/finish", s.passkeyLoginFinish)
		// Browser navigations (no CSRF header): state + browser binding cookie protect them.
		r.Get("/auth/sso/{provider}/start", s.ssoLoginStart)
		r.Get("/auth/sso/{provider}/callback", s.ssoCallback)
		r.Post("/script-webhooks/{org}/{webhook}", s.scriptWebhook)
		r.Post("/notify-interactions/{provider}/{org}/{channel}", s.notifyInteraction) // public; native signature verified
		r.Post("/github/webhook", s.githubWebhook)                                     // public; HMAC-verified
		r.Post("/git/webhook/{connection}", s.gitWebhook)                              // public; verified per connection
		// Browser redirects back from GitHub (GET, so no CSRF header): each needs the session
		// its single-use state is bound to, and sends a browser without one to the sign-in page.
		r.Get("/github/setup", s.githubSetup)
		r.Get("/github/oauth/callback", s.githubOAuthCallback)
		r.Get("/github/manifest/form", s.githubManifestForm)
		r.Get("/github/manifest/callback", s.githubManifestCallback)
		r.Get("/integrations/jwks.json", s.integrationJWKS)

		r.Group(func(r chi.Router) {
			r.Use(m.RequireUser, m.RequireCSRF, s.blockDemoAccount)
			r.Post("/auth/logout", s.logout)
			r.Get("/me", s.me)
			r.Get("/account/chat-identities", s.listChatIdentities)
			r.Post("/account/chat-identities/begin", s.beginChatIdentityPairing)
			r.Delete("/account/chat-identities/{identity}", s.deleteChatIdentity)
			s.securityRoutes(r)
			s.oauthRoutes(r)
			r.Get("/analytics/oauth/callback", s.analyticsCallback)
			r.Post("/orgs", s.createOrg)
			r.Get("/github/app", s.githubApp)
			r.Get("/templates", s.listTemplates)
			r.Get("/database-catalog", s.databaseCatalog)
			r.Route("/platform/accounts", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.accountSettings)
				r.Patch("/", s.patchAccountSettings)
				r.Get("/users", s.listPlatformUsers)
				r.Post("/users/{user}/reset-password", s.createPasswordReset)
				r.Delete("/users/{user}/two-factor", s.resetUserTwoFactor)
			})
			r.Route("/platform/sso", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.ssoSettings)
				r.Put("/{provider}", s.putSSOSettings)
			})
			r.Route("/platform/mail", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.mailSettings)
				r.Put("/", s.putMailSettings)
				r.Post("/test", s.testMail)
			})

			r.With(s.requireAdmin).Get("/platform/git-trusted-hosts", s.getGitTrustedHosts)
			r.With(s.requireAdmin).Put("/platform/git-trusted-hosts", s.putGitTrustedHosts)
			r.Route("/platform/github-app", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getGitHubAppSettings)
				r.Post("/manifest", s.startGitHubManifest)
				r.Post("/urls", s.updateGitHubAppURLs)
				r.Delete("/", s.deleteGitHubApp)
			})

			r.Route("/nodes", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.listNodes)
				r.Get("/resources", s.nodeResources)
				r.Get("/{node}/metrics", s.nodeMetrics)
				r.Get("/{node}/edge-logs", s.nodeEdgeLogs)
				r.Get("/{node}/ingress", s.nodeIngress)
				r.Post("/{node}/ingress", s.upgradeIngress)
				r.Post("/{node}/ingress/dns-check", s.checkIngressDNS)
				r.Post("/{node}/ingress/recheck", s.recheckIngress)
				r.Post("/{node}/ingress/migrate", s.migrateIngressBackends)
				r.Post("/join-tokens", s.createJoinToken)
				r.Get("/panel-endpoints", s.getPanelEndpoints)
				r.Put("/panel-endpoints", s.putPanelEndpoints)
				r.Get("/panel-move", s.getPanelMove)
				r.Post("/panel-move", s.startPanelMove)
				r.Post("/panel-move/switch", s.switchPanelMove)
				r.Post("/panel-move/cancel", s.cancelPanelMove)
				r.Post("/panel-move/complete", s.completePanelMove)
				r.Get("/panel-backends", s.getPanelBackends)
				r.Put("/panel-backends", s.putPanelBackends)
				r.Patch("/{node}", s.patchNode)
				r.Post("/{node}/drain", s.drainNode)
				r.Post("/{node}/offline", s.takeNodeOffline)
				r.Post("/{node}/online", s.bringNodeOnline)
				r.Delete("/{node}", s.deleteNode)
			})
			r.Route("/updates", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getUpdates)
				r.Post("/check", s.checkUpdates)
				r.Patch("/settings", s.patchUpdateSettings)
				r.Post("/upgrade", s.postUpgrade)
				r.Post("/agents", s.postUpdateAgents)
			})

			r.Route("/platform/mesh", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.meshCall(func(ctx context.Context, m Mesh, _ string) (*meshadmin.Status, error) { return m.Status(ctx) }))
				r.Post("/check", s.meshCall(func(ctx context.Context, m Mesh, _ string) (*meshadmin.Status, error) { return m.Check(ctx) }))
				r.Post("/adopt", s.meshCall(func(ctx context.Context, m Mesh, by string) (*meshadmin.Status, error) { return m.Adopt(ctx, by) }))
				r.Post("/release", s.meshCall(func(ctx context.Context, m Mesh, by string) (*meshadmin.Status, error) { return m.Release(ctx, by) }))
				r.Post("/upgrade", s.meshCall(func(ctx context.Context, m Mesh, by string) (*meshadmin.Status, error) { return m.Upgrade(ctx, by) }))
				r.Post("/rollback", s.meshCall(func(ctx context.Context, m Mesh, by string) (*meshadmin.Status, error) { return m.Rollback(ctx, by) }))
				r.Post("/restart", s.meshCall(func(ctx context.Context, m Mesh, by string) (*meshadmin.Status, error) { return m.Restart(ctx, by) }))
				r.Put("/certificate", s.putMeshCertificate)
				r.Post("/api-key/rotate", s.meshCall(func(ctx context.Context, m Mesh, by string) (*meshadmin.Status, error) { return m.RotateKey(ctx, by) }))
				r.Post("/setup", s.postMeshSetup)
				r.Post("/setup/cancel", s.meshCall(func(ctx context.Context, m Mesh, by string) (*meshadmin.Status, error) { return m.CancelSetup(ctx, by) }))
			})
			r.Route("/platform/telemetry", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPlatformTelemetry)
				r.Put("/", s.putPlatformTelemetry)
				r.Post("/duckdb/install", s.installPlatformDuckDB)
			})
			r.Route("/platform/https", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getHTTPSView)
				r.Get("/records", s.getPlatformCertificateRecords)
				r.Put("/providers", s.putDNSProvider)
				r.Put("/default-provider", s.setPlatformDNSProvider)
				r.Put("/db-certificate", s.putDBCertificate)
				r.Post("/providers/{provider}/test", s.testDNSProvider)
				r.Post("/certificates", s.requestCertificates)
				r.Post("/certificates/{certificate}/retry", s.retryProjectCertificate)
				r.Put("/certificates/{certificate}/provider", s.setCertificateProvider)
				r.Delete("/providers/{provider}", s.deleteDNSProvider)
			})

			r.Route("/platform/orgs", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPlatformOrgs)
				r.Get("/{org}/feature-flags", s.getPlatformOrgFeatureFlags)
				r.Put("/{org}/feature-flags", s.putPlatformOrgFeatureFlags)
				r.Get("/{org}/demo-sandbox-exemption", s.getOrgDemoSandboxExemption)
				r.Put("/{org}/demo-sandbox-exemption", s.putOrgDemoSandboxExemption)
			})
			r.Route("/platform/feature-flags", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.listPlatformFeatureFlags)
				r.Post("/", s.createPlatformFeatureFlag)
				r.Get("/{key}", s.getPlatformFeatureFlag)
				r.Put("/{key}", s.updatePlatformFeatureFlag)
				r.Delete("/{key}", s.deletePlatformFeatureFlag)
				r.Put("/{key}/internal-access", s.setPlatformFeatureFlagInternalAccess)
				r.Get("/{key}/orgs", s.listPlatformFeatureFlagOrgs)
				r.Post("/{key}/evaluate", s.evaluatePlatformFeatureFlag)
			})
			r.Route("/platform/demo", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPlatformDemo)
				r.Put("/", s.putPlatformDemo)
				r.Post("/init", s.initPlatformDemo)
				r.Post("/cleanup", s.cleanupPlatformDemo)
			})

			r.Route("/platform/moe", func(r chi.Router) { r.Use(s.requireAdmin); r.Get("/", s.getPlatformMoe); r.Put("/", s.putPlatformMoe) })
			r.With(s.requireAdmin).Get("/plugins/otel", s.getPlatformOTel)
			r.With(s.requireAdmin).Put("/plugins/otel", s.putPlatformOTel)
			r.Route("/platform/geo", func(r chi.Router) { r.Use(s.requireAdmin); r.Get("/", s.getPlatformGeo); r.Put("/", s.putPlatformGeo) })
			r.Route("/platform/waf", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPlatformWAF)
				r.Get("/events", s.getPlatformWAFEvents)
				r.Put("/", s.putPlatformWAF)
				r.Post("/reinstall", s.reinstallWAF)
				r.Get("/ip-blocks", s.getWAFIPBlocks)
				r.Post("/ip-blocks", s.createWAFIPBlock)
				r.Delete("/ip-blocks/{block}", s.deleteWAFIPBlock)
			})
			r.Route("/platform/edge-cache", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPlatformEdgeCache)
				r.Put("/", s.putPlatformEdgeCache)
			})
			r.Route("/platform/static-storage", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPlatformStaticStorage)
				r.Put("/", s.putPlatformStaticStorage)
			})
			r.Route("/platform/edge", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/overview", s.getEdgeOverview)
			})
			r.Route("/platform/node-cleanup", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getNodeCleanup)
				r.Put("/", s.putNodeCleanup)
				r.Post("/run", s.runNodeCleanup)
				r.Delete("/nodes/{node}/volumes/{name}", s.deleteNodeCleanupVolume)
			})
			r.Route("/platform/storage", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getSystemStorage)
				r.Post("/cleanup/preview", s.systemStorageCleanup(true))
				r.Post("/cleanup", s.systemStorageCleanup(false))
				r.Post("/nodes/{node}/volumes/{name}/preview", s.systemStorageVolume(true))
				r.Delete("/nodes/{node}/volumes/{name}", s.systemStorageVolume(false))
			})

			r.Route("/platform/panel-domain", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPanelDomain)
				r.Put("/", s.putPanelDomain)
				r.Delete("/", s.deletePanelDomain)
				r.Post("/switch", s.switchPanelDomain)
				r.Post("/dns-check", s.checkPanelDomainDNS)
			})
			r.Route("/platform/public-ports", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.getPlatformPublicPorts)
				r.Put("/", s.putPlatformPublicPorts)
			})
			r.With(s.requireAdmin).Get("/platform/sandboxes/settings", s.getSandboxPlatformSettings)
			r.With(s.requireAdmin).Put("/platform/sandboxes/settings", s.putSandboxPlatformSettings)
			r.Route("/platform/cloud-providers", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.listCloudProviders)
				r.Post("/", s.createCloudProvider)
				r.Patch("/{provider}", s.patchCloudProvider)
				r.Delete("/{provider}", s.deleteCloudProvider)
				r.Post("/{provider}/validate", s.validateCloudProvider)
				r.Get("/{provider}/regions", s.listCloudProviderRegions)
				r.Get("/{provider}/instance-types", s.listCloudProviderInstanceTypes)
			})
			r.Route("/platform/machine-pools", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.listMachinePools)
				r.Post("/", s.createMachinePool)
				r.Patch("/{pool}", s.patchMachinePool)
				r.Delete("/{pool}", s.deleteMachinePool)
			})
			r.Route("/platform/machines", func(r chi.Router) {
				r.Use(s.requireAdmin)
				r.Get("/", s.listMachines)
				r.Post("/", s.provisionMachine)
				r.Get("/kill-switch", s.getCloudKillSwitch)
				r.Put("/kill-switch", s.putCloudKillSwitch)
				r.Post("/{machine}/drain", s.drainMachine)
				r.Delete("/{machine}", s.deleteMachine)
			})

			r.Route("/orgs/{org}", func(r chi.Router) {
				r.Use(m.RequireMember(func(r *http.Request) string { return chi.URLParam(r, "org") }), s.loadOrgAccess, s.requireProjectScope)
				arch := s.requireArch
				nonViewer := s.requireNonViewer
				orgWide := s.requireOrgWide
				orgEng := s.requireOrgEng
				projAdmin := s.requireProjectAdmin
				r.Get("/", s.getOrg)
				r.Get("/quota", s.orgQuota)
				r.With(orgWide).Get("/feature-flags", s.getOrgEffectiveFeatureFlags)
				r.With(owner).Patch("/", s.patchOrg)
				r.With(orgWide).Get("/members", s.listMembers)
				r.With(owner).Get("/invitations", s.listInvitations)
				r.With(owner).Post("/invitations", s.createInvitation)
				r.With(owner).Post("/invitations/{invitation}/renew", s.renewInvitation)
				r.With(owner).Delete("/invitations/{invitation}", s.revokeInvitation)
				r.With(owner).Post("/members", s.addMember)
				r.With(owner).Patch("/members/{user}", s.patchMember)
				r.With(owner).Delete("/members/{user}", s.deleteMember)
				r.With(owner).Get("/audit", s.auditLog)

				r.Get("/projects", s.listProjects)
				r.With(orgEng).Post("/projects", s.createProject)
				r.With(orgEng).Post("/export", s.exportOrg)
				r.With(orgEng).Post("/import", s.importOrg)
				r.Get("/projects/{project}", s.getProjectP1)
				r.With(projAdmin).Get("/projects/{project}/members", s.listProjectMembers)
				r.With(projAdmin).Put("/projects/{project}/members", s.putProjectMember)
				r.With(projAdmin).Put("/projects/{project}/members/{user}", s.putProjectMember)
				r.With(projAdmin).Delete("/projects/{project}/members/{user}", s.deleteProjectMember)
				r.With(arch).Get("/projects/{project}/scripts", s.getScripts)
				r.With(owner).Post("/projects/{project}/scripts", s.createScript)
				r.With(arch).Get("/projects/{project}/scripts/webhooks", s.listScriptWebhooks)
				r.With(owner).Post("/projects/{project}/scripts/webhooks", s.createScriptWebhook)
				r.With(owner).Delete("/projects/{project}/scripts/webhooks/{webhook}", s.deleteScriptWebhook)
				r.With(owner).Put("/projects/{project}/scripts/bindings/{kind}", s.bindScript)
				r.With(owner).Post("/projects/{project}/scripts/test", s.testScript)
				r.Get("/projects/{project}/waf", s.getProjectWAF)
				r.With(arch).Put("/projects/{project}/waf", s.putProjectWAF)
				r.With(arch).Post("/projects/{project}/waf/exclusions", s.addWAFExclusion)
				r.With(arch).Delete("/projects/{project}/waf/exclusions/{exclusion}", s.deleteWAFExclusion)
				r.Get("/projects/{project}/waf/presets", s.getWAFPresets)
				r.With(arch).Post("/projects/{project}/waf/presets/{preset}/apply", s.applyWAFPreset)
				r.With(arch).Post("/projects/{project}/waf/rules", s.addWAFRule)
				r.With(arch).Patch("/projects/{project}/waf/rules/{rule}", s.updateWAFRule)
				r.With(arch).Delete("/projects/{project}/waf/rules/{rule}", s.deleteWAFRule)
				r.Get("/projects/{project}/waf/events", s.getWAFEvents)
				r.Get("/projects/{project}/waf/stats", s.getWAFStats)
				r.Get("/projects/{project}/waf/trend", s.getWAFTrend)
				r.Get("/projects/{project}/waf/browser-check", s.getBrowserCheck)
				r.Get("/projects/{project}/waf/detections", s.getWAFDetections)
				r.With(arch).Post("/projects/{project}/waf/detections/{detection}/release", s.releaseWAFDetection)
				r.Get("/projects/{project}/waf/ip-blocks", s.getWAFIPBlocks)
				r.With(arch).Post("/projects/{project}/waf/ip-blocks", s.createWAFIPBlock)
				r.With(arch).Delete("/projects/{project}/waf/ip-blocks/{block}", s.deleteWAFIPBlock)
				r.Get("/projects/{project}/waf/event-keys", s.getWAFEventKeys)
				r.With(arch).Post("/projects/{project}/waf/event-keys", s.createWAFEventKey)
				r.With(arch).Delete("/projects/{project}/waf/event-keys/{key}", s.deleteWAFEventKey)
				r.Get("/projects/{project}/waf/gateway-keys", s.getWAFGatewayKeys)
				r.With(arch).Post("/projects/{project}/waf/gateway-keys", s.createWAFGatewayKey)
				r.With(arch).Delete("/projects/{project}/waf/gateway-keys/{key}", s.deleteWAFGatewayKey)
				r.Get("/projects/{project}/waf/health", s.getWAFHealth)
				r.Get("/projects/{project}/waf/api-routes/observed", s.getWAFObservedRoutes)
				r.Post("/projects/{project}/waf/api-routes/preview", s.previewWAFAPIRoutes)
				r.Get("/projects/{project}/worker", s.getWorker)
				r.With(arch).Post("/projects/{project}/worker", s.createWorker)
				r.With(arch).Put("/projects/{project}/worker", s.putWorker)
				r.Get("/projects/{project}/worker/versions", s.workerVersions)
				r.Get("/projects/{project}/worker/versions/{revision}", s.getWorkerRevision)
				// Worker deploy delegates production release authorization to releasepolicy.CanDeploy.
				r.With(nonViewer).Post("/projects/{project}/worker/deploy", s.deployWorker)
				r.With(arch).Post("/projects/{project}/worker/invoke", s.invokeWorker)
				// Deprecated: the org's HTTPS configuration filtered to one project (docs §5).
				// New clients use /orgs/{org}/https below.
				r.With(orgWide).Get("/projects/{project}/https", s.getHTTPSView)
				r.With(owner).Put("/projects/{project}/https/providers", s.putDNSProvider)
				r.With(owner).Post("/projects/{project}/https/providers/{provider}/test", s.testDNSProvider)
				r.With(owner).Post("/projects/{project}/https/certificates", s.requestCertificates)
				r.With(owner).Post("/projects/{project}/https/certificates/{certificate}/retry", s.retryProjectCertificate)

				r.Route("/https", func(r chi.Router) {
					r.With(orgWide).Get("/", s.getHTTPSView)
					r.With(owner).Put("/providers", s.putDNSProvider)
					r.With(owner).Post("/providers/{provider}/test", s.testDNSProvider)
					r.With(owner).Post("/certificates", s.requestCertificates)
					r.With(owner).Post("/certificates/{certificate}/retry", s.retryProjectCertificate)
					r.With(owner).Put("/certificates/{certificate}/provider", s.setCertificateProvider)
					r.With(owner).Delete("/providers/{provider}", s.deleteDNSProvider)
				})

				r.With(arch).Patch("/projects/{project}", s.patchProjectP1)
				r.With(s.requireProjectDelete).Delete("/projects/{project}", s.deleteProject)
				r.Get("/projects/{project}/environments", s.listEnvironmentsP1)
				r.Get("/projects/{project}/services", s.listServices)
				r.Get("/projects/{project}/dependencies", s.listProjectDependencies)
				r.With(arch).Post("/projects/{project}/dependencies", s.addProjectDependency)
				r.With(arch).Delete("/projects/{project}/dependencies/{source}/{target}", s.deleteProjectDependency)
				r.With(arch).Post("/projects/{project}/services", s.createServiceP2)
				r.With(arch).Post("/projects/{project}/templates/{template}", s.installTemplate)
				r.With(arch).Post("/projects/{project}/custom-template", s.installCustomTemplate)
				r.With(arch).Post("/projects/{project}/compose", s.importCompose)

				r.With(nonViewer).Post("/environments/{env}/approve", s.approvePreview)
				r.With(nonViewer).Post("/environments/{env}/wake", s.wakePreview)
				r.With(nonViewer).Post("/environments/{env}/resume", s.wakePreview)
				r.Get("/environments/{env}/share-links", s.listShareLinks)
				r.With(nonViewer).Post("/environments/{env}/share-links", s.createShareLink)
				r.With(nonViewer).Delete("/share-links/{share}", s.revokeShareLink)
				r.Get("/environments/{env}/variables", s.listVariables)
				r.With(nonViewer).Put("/environments/{env}/variables", s.putVariables)
				r.With(nonViewer).Post("/environments/{env}/variables/copy", s.copyVariables)
				r.With(nonViewer).Post("/environments/{env}/variables/{variable}/reveal", s.revealVariable)
				r.With(nonViewer).Delete("/variables/{variable}", s.deleteVariable)
				r.Get("/environments/{env}/services/{service}/files", s.listServiceFiles)
				r.With(nonViewer).Put("/environments/{env}/services/{service}/files", s.putServiceFile)
				r.With(nonViewer).Delete("/environments/{env}/services/{service}/files/{file}", s.deleteServiceFile)
				r.With(orgWide).Get("/org-variables", s.listOrgVariables)
				r.With(orgEng).Post("/org-variables", s.createOrgVariable)
				r.With(orgEng).Patch("/org-variables/{variable}", s.patchOrgVariable)
				r.With(orgEng).Delete("/org-variables/{variable}", s.deleteOrgVariable)
				r.With(orgWide).Get("/org-variables/{variable}/affected", s.orgVariableAffected)
				r.With(orgEng).Post("/org-variables/{variable}/reveal", s.revealOrgVariable)
				r.Get("/services/{service}/inherited-variables", s.inheritedVariables)

				r.With(orgEng).Get("/log-drains", s.listLogDrains)
				r.With(owner).Post("/log-drains", s.createLogDrain)
				r.With(orgEng).Get("/log-drains/{drain}", s.getLogDrain)
				r.With(owner).Put("/log-drains/{drain}", s.updateLogDrain)
				r.With(owner).Delete("/log-drains/{drain}", s.deleteLogDrain)

				r.With(orgWide).Get("/runner-profiles", s.listRunnerProfiles)
				r.With(owner).Post("/runner-profiles", s.createRunnerProfile)
				r.With(owner).Patch("/runner-profiles/{profile}", s.patchRunnerProfile)
				r.With(owner).Delete("/runner-profiles/{profile}", s.deleteRunnerProfile)
				r.With(orgWide).Get("/runner-jobs", s.listRunnerJobs)
				r.With(nonViewer).Post("/runner-jobs/{job}/cancel", s.cancelRunnerJob)
				r.With(owner).Post("/log-drains/{drain}/test", s.testLogDrain)
				r.With(orgEng).Get("/otel-destinations", s.listOTelDestinations)
				r.With(owner).Post("/otel-destinations", s.createOTelDestination)
				r.With(owner).Put("/otel-destinations/{destination}", s.updateOTelDestination)
				r.With(owner).Delete("/otel-destinations/{destination}", s.deleteOTelDestination)
				r.With(owner).Post("/otel-destinations/{destination}/test", s.testOTelDestination)
				r.Get("/projects/{project}/otel/overview", s.getProjectOTelOverview)
				r.Get("/projects/{project}/otel/service-map", s.getProjectOTelServiceMap)
				r.Get("/projects/{project}/otel/traces", s.getProjectOTelTraces)
				r.Get("/services/{service}/otel/env-preview", s.getServiceOTelEnvPreview)
				r.Get("/services/{service}/otel/red", s.getServiceOTelRED)
				r.Get("/services/{service}/otel/traces", s.getServiceOTelTraces)
				r.Get("/services/{service}/otel/sentry-dsn", s.getServiceSentryDSN)
				r.With(arch).Post("/services/{service}/otel/sentry-dsn", s.createServiceSentryDSN)
				r.With(arch).Delete("/services/{service}/otel/sentry-dsn", s.deleteServiceSentryDSN)
				r.Get("/services/{service}/otel/sourcemaps", s.listServiceSourceMaps)
				r.With(arch).Post("/services/{service}/otel/sourcemaps", s.uploadServiceSourceMaps)
				r.With(arch).Delete("/services/{service}/otel/sourcemaps/{sourcemap}", s.deleteServiceSourceMap)
				r.With(arch).Post("/services/{service}/sentry-compat/releases/{release}/files", s.uploadServiceSentryCompatReleaseFile)
				r.With(arch).Post("/services/{service}/sentry-compat/releases/{release}/files/", s.uploadServiceSentryCompatReleaseFile)
				r.Get("/traces/{trace}", s.getOrgOTelTrace)
				r.With(orgWide).Get("/telemetry/archives", s.listOrgTelemetryArchives)
				r.With(orgEng).Post("/telemetry/archives/export", s.exportOrgTelemetryArchive)
				r.With(orgWide).Post("/telemetry/query", s.queryOrgTelemetry)
				r.With(orgEng).Post("/telemetry/compact", s.compactOrgTelemetry)
				r.Get("/projects/{project}/errors", s.getProjectErrors)
				r.Get("/services/{service}/errors", s.getServiceErrors)
				r.Get("/errors/{issue}", s.getOrgError)
				r.With(nonViewer).Patch("/errors/{issue}", s.patchOrgError)
				r.With(arch).Delete("/errors/{issue}", s.deleteOrgError)
				r.With(owner).Get("/registry-credentials", s.listRegistryCredentials)
				r.With(owner).Post("/registry-credentials", s.createRegistryCredential)
				r.With(owner).Get("/registry-credentials/{credential}", s.getRegistryCredential)
				r.With(owner).Put("/registry-credentials/{credential}", s.updateRegistryCredential)
				r.With(owner).Delete("/registry-credentials/{credential}", s.deleteRegistryCredential)
				r.With(orgEng).Post("/registry/check", s.checkRegistryImage)
				s.analyticsRoutes(r, orgWide, arch, owner)
				r.Get("/services/{service}", s.getService)
				r.Get("/services/{service}/production", s.productionStatus)
				r.With(owner).Get("/services/{service}/build/integration", s.buildIntegration)
				r.With(owner).Get("/services/{service}/build/workflow", s.buildWorkflow)
				r.With(arch).Patch("/services/{service}", s.patchService)
				r.With(arch).Delete("/services/{service}", s.deleteService)
				r.Get("/services/{service}/check", s.checkService)
				r.Get("/regions", s.listRegions)
				r.Get("/services/{service}/placement", s.getPlacement)
				r.With(arch).Post("/services/{service}/placement/check", s.checkPlacement)
				// Platform admins only, checked in the handlers after the service is found to be the
				// org's: an id of another org is "not found", never "forbidden" (rule 2).
				r.Get("/services/{service}/node-migrations", s.listServiceMigrations)
				r.Post("/services/{service}/node-migrations", s.migrateService)
				r.Get("/services/{service}/domains", s.listDomains)
				r.Get("/services/{service}/public-ports", s.getPublicPorts)
				r.With(arch).Put("/services/{service}/public-ports", s.putPublicPorts)
				r.Get("/services/{service}/domain-dns-targets", s.serviceDomainDNSTargets)
				r.With(arch).Post("/services/{service}/domains/{domain}/dns-check", s.recheckServiceDomainDNS)
				r.With(arch).Post("/services/{service}/domains/{domain}/dns-auto", s.setDomainDNSAuto)
				r.With(nonViewer).Post("/services/{service}/data", s.browseDatabase)
				r.With(nonViewer).Get("/services/{service}/data/databases", s.listInstanceDatabases)
				r.With(nonViewer).Post("/services/{service}/query", s.queryDatabase)
				r.With(arch).Post("/services/{service}/domains", s.createDomainP2)
				r.Get("/services/{service}/deployments", s.listDeployments)
				r.With(nonViewer).Post("/services/{service}/deployments", s.createDeployment)
				r.With(nonViewer).Post("/services/{service}/static-upload", s.uploadStaticSite)
				r.With(nonViewer).Post("/services/{service}/static-files", s.publishStaticFiles)
				r.With(nonViewer).Patch("/services/{service}/static-files", s.patchStaticFiles)
				r.Get("/services/{service}/static-diff", s.staticDiff)
				r.With(arch).Post("/services/{service}/static-fork", s.forkStatic)
				r.Get("/deployments/{deployment}/static-files", s.staticManifest)
				r.Get("/deployments/{deployment}/static-files/*", s.staticFile)
				r.With(orgWide).Get("/static-storage", s.getOrgStaticStorage)
				r.With(owner).Put("/static-storage", s.putOrgStaticStorage)
				r.With(owner).Delete("/static-storage", s.deleteOrgStaticStorage)
				r.With(arch).Post("/services/{service}/migrate-backend", s.migrateBackend)
				r.Get("/services/{service}/logs", s.serviceLogs)
				r.Get("/services/{service}/logs/retention", s.logRetention)
				r.Get("/services/{service}/logs/search", s.searchLogs)
				r.Get("/services/{service}/logs/context", s.logContext)
				r.Get("/services/{service}/metrics", s.serviceMetrics)
				r.Get("/services/{service}/http-metrics", s.serviceHTTPMetrics)
				r.Get("/artifacts", s.listArtifacts)
				r.Get("/services/{service}/edge-traffic", s.serviceEdgeTraffic)
				r.Get("/services/{service}/redirects", s.listServiceRedirects)
				r.With(arch).Post("/services/{service}/redirects", s.upsertServiceRedirect)
				r.With(arch).Delete("/services/{service}/redirects/{redirect}", s.deleteServiceRedirect)
				r.Get("/services/{service}/geo", s.getServiceGeo)
				r.With(arch).Put("/services/{service}/geo", s.putServiceGeo)
				r.Get("/services/{service}/cache", s.getServiceCache)
				r.With(arch).Put("/services/{service}/cache", s.putServiceCache)
				r.With(arch).Post("/services/{service}/cache/purge", s.purgeServiceCache)
				r.Get("/services/{service}/instances", s.serviceInstances)
				r.Get("/services/{service}/members", s.databaseMembers)
				r.Get("/services/{service}/database/promotion", s.databasePromotion)
				r.With(owner).Post("/services/{service}/database/promote", s.databasePromote)
				r.Get("/instances/{instance}/terminal", s.terminal)
				r.Get("/instances/{instance}/diagnostics", s.instanceDiagnostics)
				r.With(arch).Post("/services/{service}/backups", s.runBackup)
				r.Get("/services/{service}/backups", s.listBackups)
				// PostgreSQL point-in-time recovery (pitr.go).
				r.Get("/services/{service}/pitr", s.getPitr)
				r.With(owner).Put("/services/{service}/pitr", s.putPitr)
				r.With(owner).Delete("/services/{service}/pitr", s.deletePitr)
				r.With(arch).Post("/services/{service}/pitr/base-backups", s.runPitrBase)
				r.With(owner).Post("/services/{service}/pitr/restore", s.restorePitr)
				r.Get("/services/{service}/pitr/restores/{restore}", s.getPitrRestore)
				r.With(arch).Delete("/domains/{domain}", s.deleteDomain)

				r.Get("/deployments/{deployment}", s.getDeployment)
				r.With(nonViewer).Post("/deployments/{deployment}/rollback", s.rollbackDeployment)
				r.With(nonViewer).Post("/deployments/{deployment}/cancel", s.cancelDeployment)
				// Release controls (release.go): the policy decides which roles may approve.
				r.Get("/deployments/{deployment}/approvals", s.listApprovals)
				r.With(nonViewer).Post("/deployments/{deployment}/approve", s.approveDeployment)
				r.With(nonViewer).Post("/deployments/{deployment}/reject", s.rejectDeployment)
				r.Get("/approvals", s.listAwaiting)
				r.With(orgWide).Get("/release-policy", s.getReleasePolicy)
				r.With(owner).Put("/release-policy", s.putReleasePolicy)
				r.With(owner).Delete("/release-policy", s.deleteReleasePolicy)
				r.Get("/projects/{project}/release-policy", s.getReleasePolicy)
				r.With(projAdmin).Put("/projects/{project}/release-policy", s.putReleasePolicy)
				r.With(projAdmin).Delete("/projects/{project}/release-policy", s.deleteReleasePolicy)
				// In-place scaling (scale.go).
				r.With(arch).Post("/services/{service}/scale", s.scaleService)
				r.With(arch).Post("/services/{service}/pause", s.pauseService)
				r.With(arch).Post("/services/{service}/resume", s.resumeService)
				r.With(arch).Post("/services/{service}/sleep", s.sleepService)
				r.With(arch).Post("/services/{service}/wake", s.wakeService)
				r.Get("/services/{service}/scale-events", s.listScaleEvents)
				r.Get("/deployments/{deployment}/build-log", s.buildLog)
				r.Get("/deployments/{deployment}/stream", s.streamDeployment)

				r.With(orgEng).Post("/github/connect", s.connectGitHub)
				r.With(orgWide).Get("/github/installations", s.listInstallations)
				r.With(owner).Delete("/github/installations/{installation}", s.unlinkInstallation)
				r.With(orgWide).Get("/github/repos", s.githubRepos)
				r.With(orgWide).Get("/git/connections", s.listGitConnections)
				r.With(owner).Post("/git/connections", s.createGitConnection)
				r.With(owner).Patch("/git/connections/{connection}", s.patchGitConnection)
				r.With(owner).Delete("/git/connections/{connection}", s.deleteGitConnection)
				r.With(orgWide).Get("/git/connections/{connection}/repos", s.gitConnectionRepos)
				r.With(owner).Put("/backup-target", s.putBackupTarget)
				r.With(owner).Get("/notifications/scripts", s.getScripts)
				r.With(owner).Post("/notifications/scripts", s.createScript)
				r.With(owner).Put("/notifications/scripts/binding", s.bindScript)
				r.With(owner).Post("/notifications/scripts/test", s.testScript)
				r.With(orgWide).Get("/notifications", s.getNotifications)
				r.With(orgWide).Get("/notifications/telegram-preview", s.telegramPreview)
				r.With(owner).Put("/notifications", s.putNotifications)
				r.With(owner).Post("/notifications/{channel}/test", s.testNotification)
				s.p2Routes(r)
				s.externalRoutes(r)
				s.externalIngressRoutes(r)
				s.configRoutes(r)
				s.projectFlagRoutes(r)
				s.capabilityRoutes(r)
				s.queueRoutes(r)
				s.storageRoutes(r)
				s.d2Routes(r)
				s.cronRoutes(r)
				s.alertRoutes(r)
				s.statusPageRoutes(r)
				s.apiTokenRoutes(r)
				s.machineTokenRoutes(r)
				s.deployHookRoutes(r)
				s.deployTrustRoutes(r)
				s.sandboxRoutes(r, orgWide, orgEng, arch)
			})
		})
	})
	return r
}

// notImplemented answers P1/P2 routes with 501, after loading any object ids in the path so
// that ids from another org are still "not found".
func (s *server) notImplemented(w http.ResponseWriter, r *http.Request) {
	if m := auth.MembershipFrom(r.Context()); m != nil {
		os := s.d.Store.Org(m.OrgID)
		ctx := r.Context()
		for _, p := range []struct {
			name string
			load func(string) error
		}{
			{"project", func(id string) error { _, err := os.Project(ctx, id); return err }},
			{"service", func(id string) error { _, err := os.Service(ctx, id); return err }},
			{"env", func(id string) error { _, err := os.Environment(ctx, id); return err }},
		} {
			if id := chi.URLParam(r, p.name); id != "" {
				if err := p.load(id); err != nil {
					s.writeError(w, r, err)
					return
				}
			}
		}
	}
	s.writeError(w, r, errNotImplemented)
}

func (s *server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.ErrorContext(r.Context(), "panic", "method", r.Method, "path", safeLogPath(r), "panic", v)
				s.writeError(w, r, errors.New("panic"))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// ---- helpers ----

const (
	defaultBodyLimit  = 1 << 20
	variablesBodySize = 1 << 20
)

type list[T any] struct {
	Items []T    `json:"items"`
	Next  string `json:"next"`
}

func items[T any](v []T) list[T] {
	if v == nil {
		v = []T{}
	}
	return list[T]{Items: v}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func noContent(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }

// requireJSON insists on a JSON content type. Cross-site HTML forms cannot send one without a
// CORS preflight, which protects the CSRF-exempt login and setup routes.
func requireJSON(r *http.Request) error {
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/json" {
		return &Error{Status: http.StatusUnsupportedMediaType, Code: codeInvalid, Message: "Content-Type must be application/json"}
	}
	return nil
}

// decode reads a JSON body of at most limit bytes into v.
func decode(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	if err := requireJSON(r); err != nil {
		return err
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return err
		}
		if errors.Is(err, io.EOF) {
			return invalid("", "request body required")
		}
		// Name the mismatched field type without echoing untrusted input.
		return buildSafeJSONError(err)
	}
	if dec.More() {
		return invalid("", "unexpected data after JSON body")
	}
	return nil
}

// buildSafeJSONError extracts field-level type info from json.UnmarshalTypeError without ever
// echoing untrusted user input or secret values.
func buildSafeJSONError(err error) error {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) && te.Field != "" && len(te.Field) <= 64 {
		want := "valid value"
		if te.Type != nil {
			want = te.Type.String()
		}
		return invalid(te.Field, "expected "+want)
	}
	return invalid("", "malformed JSON body")
}

// decodeOptional is decode for endpoints whose every field is optional: an empty body (with
// or without a Content-Type) is {}. A non-empty body must still be application/json.
func decodeOptional(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if ct := r.Header.Get("Content-Type"); ct != "" {
			if err := requireJSON(r); err != nil {
				return err
			}
		}
		return nil
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return decode(w, r, v, limit)
}

func (s *server) user(r *http.Request) *core.User { return auth.UserFrom(r.Context()) }

// org returns the org-scoped store for the route's org. The membership middleware has already
// checked that the caller belongs to it. For selected_projects members and project-scoped
// machine tokens, the returned store hides unauthorized projects and their child objects
// with core.ErrNotFound (404).
func (s *server) org(r *http.Request) store.OrgStore {
	os := s.d.Store.Org(auth.MembershipFrom(r.Context()).OrgID)
	if a := accessFrom(r.Context()); a.isRestricted() {
		os = scopedOrg{OrgStore: os, allowed: a.projects}
	}
	if b := auth.BearerFrom(r.Context()); b != nil && b.ProjectID != "" {
		os = projectOrg{OrgStore: os, projectID: b.ProjectID}
		if b.Deploy != nil {
			os = grantOrg{OrgStore: os, target: *b.Deploy}
		}
	}
	return os
}

func queryInt(r *http.Request, name string, def, min, max int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		return 0, invalid(name, name+" must be an integer between "+strconv.Itoa(min)+" and "+strconv.Itoa(max))
	}
	return n, nil
}

func (s *server) kick() {
	if s.d.Deploys != nil {
		s.d.Deploys.Kick()
	}
}

// routesChangedWait bounds how long a request waits for the push to the ingress nodes;
// routesPushTimeout bounds the push itself, which goes on after the request.
const (
	routesChangedWait = 2 * time.Second
	routesPushTimeout = 30 * time.Second
)

// routesChanged pushes the routes and returns a warning for the caller's response when the
// push did not reach every ingress node (the change is saved; it applies with a later push).
// The warning names no node: tenants do not see the platform's nodes.
func (s *server) routesChanged(ctx context.Context) string {
	if s.d.Routes == nil {
		s.certsChanged()
		return ""
	}
	done := make(chan error, 1)
	go func() {
		pushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), routesPushTimeout)
		defer cancel()
		err := s.d.Routes.RefreshRoutes(pushCtx)
		if err != nil {
			// Logged here: the request may have stopped waiting.
			s.log.WarnContext(pushCtx, "refresh routes", "err", err)
		}
		// After the push, so that a new domain's HTTP-01 challenge finds its route.
		s.certsChanged()
		done <- err
	}()
	timer := time.NewTimer(routesChangedWait)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return routesWarning(err)
		}
		return ""
	case <-ctx.Done():
	case <-timer.C:
	}
	return "routes are still propagating to ingress nodes"
}

// certsChanged tells the certificate manager that hostnames changed, once the routes are pushed.
func (s *server) certsChanged() {
	if s.d.Certs != nil {
		s.d.Certs.DomainsChanged()
	}
}

// teardownAudit is the audit meta of a delete: what was stopped and removed, never a value.
func teardownAudit(name string, rep *core.TeardownReport) map[string]any {
	m := map[string]any{"name": name}
	if rep == nil {
		return m
	}
	m["services"] = rep.Services
	m["containers_stopped"] = rep.ContainersStopped
	m["containers_queued"] = rep.ContainersQueued
	m["deployments_cancelled"] = rep.DeploymentsCancelled
	m["volumes_removed"] = rep.VolumesRemoved
	m["volumes_queued"] = rep.VolumesQueued
	m["domains"] = rep.Domains
	m["external_ports"] = rep.ExternalPorts
	m["unlinked_variables"] = rep.UnlinkedVariables
	if len(rep.Warnings) > 0 {
		m["warnings"] = rep.Warnings
	}
	return m
}

// teardownView is the body of a delete: the report with empty lists as [] (documented as
// arrays).
func teardownView(rep *core.TeardownReport) *core.TeardownReport {
	if rep == nil {
		rep = &core.TeardownReport{}
	}
	for _, l := range []*[]string{&rep.Services, &rep.VolumesRemoved, &rep.Domains, &rep.UnlinkedVariables} {
		if *l == nil {
			*l = []string{}
		}
	}
	if rep.ExternalPorts == nil {
		rep.ExternalPorts = []int{}
	}
	return rep
}

func routesWarning(err error) string {
	if errors.Is(err, routing.ErrUnconfirmed) {
		return "Saved. The ingress has not confirmed the new routes yet; the change takes effect within a minute."
	}
	return "Saved, but the change could not be applied on every ingress node yet. It applies with the next route update; until then those nodes keep the previous settings."
}
