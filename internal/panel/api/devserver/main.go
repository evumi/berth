//go:build devserver

// Command devserver runs the real panel API over a throwaway SQLite database, without an
// orchestrator, agents, routing or certificates, and serves the web UI next to it. It exists so
// the SPA can be exercised end to end against the real handlers (web/e2e-real). It is never
// part of a normal build:
//
//	GOTOOLCHAIN=auto go run -tags devserver ./internal/panel/api/devserver \
//	    --web-dir web/dist/client --seed-user bob@example.com:bob-password
//
// Routes that need a missing collaborator answer 503 `unavailable` (deploys, log streaming,
// node enrollment, GitHub, preview wake), exactly as the production panel does when that piece
// is not configured. The P2 collaborators (databases, backups, notifications) are real; with
// --dev-fixtures, POST /__dev/fixtures seeds nodes, previews and a live deployment so the UI of
// multi-node and preview states can be tested without agents.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/api"
	"github.com/evumi/berth/internal/panel/apitokens"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/capabilities"
	projconfig "github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/gate"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/mailer"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/waf"
	"github.com/evumi/berth/internal/panel/webui"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

type seeds []string

func (s *seeds) String() string     { return strings.Join(*s, ",") }
func (s *seeds) Set(v string) error { *s = append(*s, v); return nil }

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "devserver:", err)
		os.Exit(1)
	}
}

func run() error {
	addr := flag.String("addr", "127.0.0.1:17000", "listen address")
	webDir := flag.String("web-dir", "", "serve the SPA from this directory (web/dist/client); empty serves the embedded build")
	dataDir := flag.String("data-dir", "", "database directory; empty uses a temp dir removed on exit")
	baseDomain := flag.String("base-domain", "", "platform base domain (empty: sslip.io names)")
	publicIP := flag.String("public-ip", "127.0.0.1", "public IP for sslip.io names")
	var seed seeds
	flag.Var(&seed, "seed-user", "email:password of an extra user, created right after /setup succeeds (repeatable)")
	staticFixtures := flag.Bool("static-fixtures", false, "run the deployment orchestrator with a simulated static ingress for browser tests")
	devFixtures := flag.Bool("dev-fixtures", false, "serve POST /__dev/fixtures, which seeds nodes, previews and a live deployment for UI tests")
	fakeGitHub := flag.Bool("fake-github", false, "serve a fake GitHub under /__github and use it for the GitHub App (create, install, authorize)")
	githubURL := flag.String("github-url", "", "GitHub API and web URL to use instead (e.g. a local emulator); empty without --fake-github: no GitHub")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	dir := *dataDir
	if dir == "" {
		d, err := os.MkdirTemp("", "berth-devserver-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(d)
		dir = d
	}
	db, err := sqlite.Open(filepath.Join(dir, "berth.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		return err
	}
	box, err := secrets.New(kek, db.System())
	if err != nil {
		return err
	}

	// P2 collaborators work without agents, except that a backup needs a running database
	// instance (there is none here, so it answers 422 like a real panel would).
	dbs := &databases.Manager{Store: db, Secrets: box}
	notifier := notify.New(notify.Config{Log: log.With("component", "notify"), Mailer: mailer.New(db, box)}, db, box)
	// The devserver has no real storage or DNS: every backup endpoint "resolves" to one public
	// address so the save-time address check passes offline.
	bk := backups.New(backups.Config{Log: log.With("component", "backups"),
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
		}}, db, box, dbs, noAgents{}, notifier.Notify)
	terms := &devTerminals{}
	// Preview protection: the real gate (no edges are connected, so nothing enforces it here,
	// but share links are signed and /gate/authorize works).
	keys, err := gate.LoadKeyRing(filepath.Join(dir, "gate"))
	if err != nil {
		return err
	}
	previewGate := gate.New(gate.Config{Store: db, Keys: keys, PanelURL: "http://" + *addr, Log: log.With("component", "gate")})
	cfgSvc := &projconfig.Service{Store: db, Box: box, Log: log.With("component", "config")} // no agents: nothing to push
	pu, pd, err := newDevPanelDomain(db, *addr, *publicIP)
	if err != nil {
		return err
	}
	// No agents: switches, the Valkey record and queue definitions work; a Valkey stays
	// "provisioning", so message routes answer 503.
	capMgr := &capabilities.Manager{Store: db, Box: box, Log: log.With("component", "capabilities")}
	mux := http.NewServeMux()
	var ghDeps func(*api.Deps)
	if *fakeGitHub || *githubURL != "" {
		app, set, wh, err := newDevGitHub(context.Background(), db, box, *addr, *githubURL, *fakeGitHub, mux, log.With("component", "github"))
		if err != nil {
			return err
		}
		ghDeps = func(d *api.Deps) { d.GitHub, d.GitHubSettings, d.GitHubWebhook = app, set, wh }
	}
	deps := api.Deps{
		WAF:    waf.New(waf.Config{Store: db, Edge: previewGate, Version: "dev", DataDir: dir, PanelURL: func() string { return "http://" + *addr }}),
		Config: cfgSvc,
		Shares: previewGate,
		Store:  db, Secrets: box, Credentials: box, BaseDomain: *baseDomain, PublicIP: *publicIP, Logger: log,
		P2: api.P2Deps{Databases: dbs, Backups: bk, Notify: notifier},
		// no agents: terminals answer "node offline", except an echo shell on one fixture node
		Terminals: terms,
		PanelURL:  pu, PanelDomain: pd,
		Capabilities: capMgr,
		Queues:       capMgr,
		// No agents and no orchestrator: jobs are defined and listed, none runs (no deployment).
		Cron: &cron.Manager{Store: db, Box: box, Log: log.With("component", "cron")},
		// No node reports capacity here, and zero capacity means a zero resource limit: give the
		// dev panel explicit resource defaults so services can be created.
		DefaultQuotas: core.Org{MaxMemoryMB: 16384, MaxCPUMilli: 16000},
	}
	if ghDeps != nil {
		ghDeps(&deps)
	}
	if *staticFixtures {
		stop, err := startStaticFixtures(&deps, dir, box)
		if err != nil {
			return err
		}
		defer stop()
	}
	apiH := api.New(deps)
	var ui http.Handler = webui.Handler()
	if *webDir != "" {
		if _, err := fs.Stat(os.DirFS(*webDir), "."); err != nil {
			return fmt.Errorf("web dir: %w", err)
		}
		ui = webui.New(os.DirFS(*webDir))
	}
	mux.Handle("/api/v1/", seedAfterSetup(db, seed, log, apiH))
	mux.Handle(gate.AuthorizePath, previewGate)
	mux.Handle("/v1/config", cfgSvc.PublicHandler())
	mux.Handle("/v1/config/", cfgSvc.PublicHandler())
	// The Cloudflare-compatible queue API with project API tokens; without agents a queue
	// answers 503 (the project's Valkey never becomes ready here).
	mux.Handle(cfcompat.Prefix+"/", apitokens.Handler(&apitokens.Resolver{Store: db, Queues: capMgr, Log: log.With("component", "cfqueues")}))
	if *devFixtures {
		mux.HandleFunc("POST /__dev/fixtures", fixtures(db, terms))
		mux.HandleFunc("POST /__dev/panel-domain-cert", devPanelDomainCert(db, pd))
	}
	mux.Handle("/", ui)

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("devserver listening", "url", "http://"+ln.Addr().String(), "data", dir)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// seedAfterSetup creates the --seed-user accounts once POST /setup has succeeded. Seeding
// earlier would make /setup refuse to run, since setup only works on an empty user table.
func seedAfterSetup(db *sqlite.DB, seed seeds, log *slog.Logger, next http.Handler) http.Handler {
	var once sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/setup" || len(seed) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status != http.StatusCreated {
			return
		}
		once.Do(func() {
			for _, s := range seed {
				email, pw, ok := strings.Cut(s, ":")
				if !ok {
					log.Error("seed-user wants email:password")
					continue
				}
				if err := createUser(r.Context(), db, email, pw); err != nil {
					log.Error("seed user", "email", email, "err", err)
					continue
				}
				log.Info("seeded user", "email", email)
			}
		})
	})
}

func createUser(ctx context.Context, db *sqlite.DB, email, password string) error {
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	email = strings.ToLower(strings.TrimSpace(email))
	name, _, _ := strings.Cut(email, "@")
	return db.System().CreateUser(ctx, &core.User{ID: ids.New(ids.User), Email: email, Name: name, PasswordHash: hash, CreatedAt: time.Now().UTC()})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

// Unwrap lets http.ResponseController and WebSocket upgrades reach the connection.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// noAgents is the agent link of a panel without nodes.
type noAgents struct{}

func (noAgents) Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return nil, errors.New("devserver: no agents are connected")
}

// fixtures seeds what the UI shows only with agents and GitHub attached: three nodes (one
// relayed, one without gVisor), preview environments of a project (an active one, a fork PR
// waiting for approval, a sleeping one and a closed one), and a live deployment with one
// healthy instance of a service in production (so its logs tab opens a log stream, which this
// server answers with 503). Body: {org_id, project_id, service_id}.
func fixtures(db *sqlite.DB, terms *devTerminals) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			OrgID     string `json:"org_id"`
			ProjectID string `json:"project_id"`
			ServiceID string `json:"service_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ctx := r.Context()
		now := time.Now().UTC()
		fail := func(err error) { http.Error(w, err.Error(), http.StatusInternalServerError) }
		var nodeIDs []string
		for _, n := range []core.Node{
			{Name: "tokyo-1", Status: core.NodeOnline, Ingress: true, Worker: true, BackendIP: "100.64.0.1", PublicIP: "198.51.100.20", Runsc: true, Version: "0.5.0", CPUMilli: 8000, MemoryMB: 16384},
			{Name: "tokyo-2", Status: core.NodeOnline, Worker: true, BackendIP: "100.64.0.2", Runsc: true, Version: "0.5.0", CPUMilli: 4000, MemoryMB: 8192},
			{Name: "home-nas", Status: core.NodeOffline, Worker: true, BackendIP: "100.64.0.7", MeshRelayed: true, Version: "0.4.9", CPUMilli: 4000, MemoryMB: 32768,
				Warnings: agentsrv.NodeWarnings(true, false, false, "iptables: permission denied")},
		} {
			n.ID = ids.New(ids.Node)
			n.LastSeen, n.CreatedAt = now.Add(-5*time.Second), now.Add(-72*time.Hour)
			if n.Status == core.NodeOffline {
				n.LastSeen = now.Add(-3 * time.Hour)
			}
			if err := db.System().UpsertNode(ctx, &n); err != nil {
				fail(err)
				return
			}
			nodeIDs = append(nodeIDs, n.ID)
		}
		os := db.Org(req.OrgID)
		p, err := os.Project(ctx, req.ProjectID)
		if err != nil {
			fail(err)
			return
		}
		p.PreviewsEnabled = true
		if err := os.UpdateProject(ctx, p); err != nil {
			fail(err)
			return
		}
		for _, e := range []core.Environment{
			{Name: "pr-12", Status: core.EnvActive, PRNumber: 12, Branch: "feat/new-header", HeadSHA: "4be1c0ffee2a9d7731c0ffee2a9d7731c0ffee2a", LastActive: now.Add(-20 * time.Minute)},
			{Name: "pr-14", Status: core.EnvPending, PRNumber: 14, Branch: "patch-1", HeadSHA: "9a8b7c6d5e4f30211234567890abcdef12345678", FromFork: true, LastActive: now.Add(-5 * time.Minute)},
			{Name: "pr-9", Status: core.EnvSleeping, PRNumber: 9, Branch: "chore/deps", HeadSHA: "1111111222222233333334444444555555566666", LastActive: now.Add(-50 * time.Hour)},
			{Name: "pr-3", Status: core.EnvDeleted, PRNumber: 3, Branch: "old", HeadSHA: "abcdefabcdefabcdefabcdefabcdefabcdefabcd", LastActive: now.Add(-400 * time.Hour)},
		} {
			e.ID, e.OrgID, e.ProjectID, e.Kind, e.CreatedAt = ids.New(ids.Environment), req.OrgID, p.ID, core.EnvPreview, now
			if err := os.CreateEnvironment(ctx, &e); err != nil {
				fail(err)
				return
			}
		}
		if req.ServiceID != "" {
			svc, err := os.Service(ctx, req.ServiceID)
			if err != nil {
				fail(err)
				return
			}
			envs, err := os.Environments(ctx, p.ID)
			if err != nil {
				fail(err)
				return
			}
			var prod string
			for _, e := range envs {
				if e.Kind == core.EnvProduction {
					prod = e.ID
				}
			}
			d := core.Deployment{ID: ids.New(ids.Deployment), OrgID: req.OrgID, ProjectID: p.ID, ServiceID: svc.ID, EnvironmentID: prod,
				Status: core.DeployLive, Trigger: "manual", Image: svc.Source.Image, CreatedAt: now.Add(-time.Hour), StartedAt: now.Add(-time.Hour), FinishedAt: now.Add(-59 * time.Minute)}
			if err := os.CreateDeployment(ctx, &d); err != nil {
				fail(err)
				return
			}
			in := core.Instance{ID: ids.New(ids.Instance), OrgID: req.OrgID, DeploymentID: d.ID, ServiceID: svc.ID, EnvironmentID: prod,
				NodeID: nodeIDs[0], ContainerID: "devserver", BackendAddr: "127.0.0.1:1", State: core.InstanceHealthy, Weight: 1, CreatedAt: now}
			if err := os.CreateInstance(ctx, &in); err != nil {
				fail(err)
				return
			}
			// An older second instance on tokyo-2, whose terminal is the devserver's echo shell;
			// tokyo-1 has no agent, so its terminal reports the node offline.
			in2 := in
			in2.ID, in2.NodeID, in2.ContainerID, in2.BackendAddr, in2.CreatedAt = ids.New(ids.Instance), nodeIDs[1], "devserver-2", "127.0.0.1:2", now.Add(-time.Minute)
			if err := os.CreateInstance(ctx, &in2); err != nil {
				fail(err)
				return
			}
			terms.setEchoNode(nodeIDs[1])
			// The active preview gets its generated hostname (share links need one).
			for _, e := range envs {
				if e.Kind == core.EnvPreview && e.Name == "pr-12" {
					o, err := os.Get(ctx)
					if err != nil {
						fail(err)
						return
					}
					host := svc.Slug + "-pr-12." + o.Slug + ".preview.berth.example.com"
					if err := os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: e.ID, Hostname: host, Generated: true}); err != nil {
						fail(err)
						return
					}
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
