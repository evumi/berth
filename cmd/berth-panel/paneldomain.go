package main

// ---- panel domain (ARCHITECTURE §6 "Panel domain"; owner: integrator) ----

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/gate"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/panelurl"
)

type domainFlags struct {
	reset      bool
	acmeCAFile string
}

func (p *domainFlags) register() {
	flag.BoolVar(&p.reset, "reset-panel-domain", false,
		"remove the panel domain set in Settings and exit: the panel URL goes back to --panel-url (or the --http address). "+
			"Use it when a wrong domain locks you out; stop the panel first")
	flag.StringVar(&p.acmeCAFile, "acme-ca-cert", "",
		"PEM file of extra root certificates for the ACME server's TLS (a private CA such as step-ca, or pebble in tests)")
}

// resetPanelDomain deletes the stored setting. It opens the database directly; the panel must
// be stopped (a running panel keeps its current state until restart).
func resetPanelDomain(dataDir string) error { return resetPanelDomainOn(dataDir, "") }

// resetPanelDomainOn is resetPanelDomain on the panel's store: PostgreSQL when dbURL is set.
func resetPanelDomainOn(dataDir, dbURL string) error {
	db, err := openStore(context.Background(), dataDir, dbURL)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer db.Close()
	ctx := context.Background()
	b, err := db.System().SystemSetting(ctx, paneldomain.SettingKey)
	if errors.Is(err, core.ErrNotFound) {
		fmt.Println("no panel domain is set; nothing to do")
		return nil
	}
	if err != nil {
		return err
	}
	if err := db.System().DeleteSystemSetting(ctx, paneldomain.SettingKey); err != nil {
		return err
	}
	fmt.Printf("removed the panel domain setting (%s); start the panel again\n", strings.TrimSpace(string(b)))
	return nil
}

// acmeCACerts reads --acme-ca-cert ("" for none).
func acmeCACerts(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--acme-ca-cert: %w", err)
	}
	return b, nil
}

// panelRedirectExempt are the paths "HTTPS only" never redirects: ACME challenges (answered on
// any host), GitHub webhooks (GitHub does not follow redirects), the config endpoint apps poll
// with the URL they were started with, and the gate's authorize endpoint (it has its own
// redirects).
func panelRedirectExempt(r *http.Request) bool {
	p := r.URL.Path
	return strings.HasPrefix(p, certs.ChallengePath) || p == "/api/v1/github/webhook" ||
		p == "/v1/config" || strings.HasPrefix(p, "/v1/config/") ||
		p == "/v1/flags" || strings.HasPrefix(p, "/v1/flags/") || p == gate.AuthorizePath
}

// subscribePanelURL re-pushes routes (panel routers, edge table panel_url) and re-plans
// certificates whenever the effective panel URL or the panel hostnames change.
func subscribePanelURL(ctx context.Context, pu *panelurl.Provider, routes core.RouteRefresher, certReq core.CertRequester, log interface {
	Warn(msg string, args ...any)
}) {
	pu.Subscribe(func() {
		if certReq != nil {
			certReq.DomainsChanged()
		}
		go func() {
			if err := routes.RefreshRoutes(ctx); err != nil && ctx.Err() == nil {
				log.Warn("push routes after a panel domain change", "err", err)
			}
		}()
	})
}

// ---- end panel domain ----
