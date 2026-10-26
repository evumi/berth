package main

// ---- preview protection and toolbar (owner: panel-core; ARCHITECTURE "Preview protection and toolbar") ----

import (
	"flag"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/evumi/berth/internal/panel/gate"
	"github.com/evumi/berth/internal/panel/store"
)

type gateFlags struct {
	tenantPort int
	rotate     bool
}

func (g *gateFlags) register() {
	flag.IntVar(&g.tenantPort, "tenant-https-port", 0, "port of Traefik's websecure entrypoint in tenant URLs (preview login callback, share links); 0: 443 (development: 18443)")
	flag.BoolVar(&g.rotate, "rotate-gate-key", false, "rotate the preview gate signing key at start (the previous key keeps verifying until the next rotation)")
}

func newGate(g gateFlags, dataDir string, panelURL func() string, githubURL string, st store.Store, log *slog.Logger) (*gate.Gate, error) {
	keys, err := gate.LoadKeyRing(filepath.Join(dataDir, "gate"))
	if err != nil {
		return nil, err
	}
	if g.rotate {
		if err := keys.Rotate(); err != nil {
			return nil, fmt.Errorf("rotate gate key: %w", err)
		}
		log.Info("rotated the preview gate signing key")
	}
	return gate.New(gate.Config{Store: st, Keys: keys, PanelURLFunc: panelURL, TenantPort: g.tenantPort,
		GitHubWebURL: githubURL, Log: log}), nil
}

// ---- end preview protection ----
