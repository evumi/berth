package main

// ---------- self-update (ARCHITECTURE §19; owner: integrator) ----------

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/updates"
	"github.com/evumi/berth/internal/selfupdate"
)

type updateFlags struct {
	releaseURL    string
	checkInterval time.Duration
}

func (u *updateFlags) register() {
	flag.StringVar(&u.releaseURL, "update-release-url", envOr("BERTH_UPDATE_RELEASE_URL", updates.DefaultReleaseURL), "public HTTPS release root (default: R2)")
	flag.DurationVar(&u.checkInterval, "update-check-interval", 6*time.Hour, "how often the panel checks for a new version")
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// agentBinDir is where /downloads/ serves agents from and where upgrades install new ones:
// --agent-binaries, else <data dir>/agent-binaries.
func agentBinDir(c config) string {
	if c.multi.agentBinaries != "" {
		return c.multi.agentBinaries
	}
	return filepath.Join(c.dataDir, "agent-binaries")
}

// platformAudit records platform actions in the first org's audit log (its owners are the
// platform admins), as node changes are.
func platformAudit(db *sqlite.DB, log *slog.Logger) func(ctx context.Context, actor, action, target string, meta map[string]any) {
	return func(ctx context.Context, actor, action, target string, meta map[string]any) {
		orgID, err := db.System().FirstOrgID(ctx)
		if err != nil || orgID == "" {
			return
		}
		if err := audit.Record(ctx, db.Org(orgID), actor, action, target, meta); err != nil {
			log.Error("audit", "action", action, "err", err)
		}
	}
}

var (
	// errRestart: the binary was replaced; exit (or re-exec) into the new one.
	errRestart = errors.New("restart requested by the updater")
	// errTrialTimeout: a new version on trial did not serve in time.
	errTrialTimeout = errors.New("the new version did not serve within 60 s")
)

// trialDeadline bounds how long a new version may take to serve before it rolls back.
const trialDeadline = 60 * time.Second

// watchHealth marks the update healthy once the panel answers its own HTTP API, and gives up
// (cancel with errTrialTimeout) when it does not within the deadline.
func watchHealth(ctx context.Context, g *updates.Guard, addr net.Addr, cancel context.CancelCauseFunc, log *slog.Logger) {
	if !g.Trial() {
		return
	}
	host, port, _ := net.SplitHostPort(addr.String())
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	u := "http://" + net.JoinHostPort(host, port) + "/api/v1/setup"
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(trialDeadline)
	for time.Now().Before(deadline) {
		resp, err := client.Get(u)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				g.Healthy()
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	log.Error("update: the new version is not serving; rolling back")
	cancel(errTrialTimeout)
}

// restartSelf runs the binary now at the executable's path (new or restored).
func restartSelf(log *slog.Logger) {
	exe, err := selfupdate.Executable()
	if err != nil {
		log.Error("restart: locate the binary", "err", err)
		os.Exit(1)
	}
	log.Info("restarting", "binary", exe, "supervised", selfupdate.Supervised())
	if err := selfupdate.Restart(exe); err != nil {
		log.Error("restart: exec", "err", err)
		os.Exit(1)
	}
}

// ---------- end self-update ----------
