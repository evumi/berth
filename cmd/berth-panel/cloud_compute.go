package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"log/slog"
	"path/filepath"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/cloudprov/builtin"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/ghrunner"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/machines"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/panelurl"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

type cloudComputeWiring struct {
	machines *machines.Manager
	runners  *ghrunner.Manager
	cache    *ghrunner.CacheProxy
}

func newCloudCompute(
	db store.Store,
	box *secrets.Box,
	srv *agentsrv.Server,
	reg *agentsrv.Registry,
	sched *scheduler.Scheduler,
	orch *deploy.Orchestrator,
	ghApp *github.App,
	pu *panelurl.Provider,
	notifier *notify.Notifier,
	dataDir string,
	log *slog.Logger,
) *cloudComputeWiring {
	machMgr, err := machines.New(machines.Config{
		Store:    db,
		Secrets:  box,
		Registry: builtin.NewRegistry(),
		Nodes:    srv,
		Drainer:  orch,
		Panel:    srv,
		Log:      log.With("component", "machines"),
		OnAlert: func(ctx context.Context, kind, message string, meta map[string]any) {
			log.Warn("cloud compute alert", "kind", kind, "message", message, "meta", meta)
			if notifier != nil {
				notifier.CloudAlert(ctx, kind, message)
			}
		},
	})
	if err != nil {
		log.Error("init cloud machines manager", "err", err)
		return &cloudComputeWiring{}
	}

	// Link newly enrolled cloud nodes back to their MachineInstance and wire elastic builder scale-up.
	srv.SetOnNodeEnrolled(func(ctx context.Context, machineID, nodeID string) {
		if err := machMgr.OnNodeEnrolled(ctx, machineID, nodeID); err != nil {
			log.Warn("mark cloud machine ready on enroll", "machine", machineID, "node", nodeID, "err", err)
		}
	})
	orch.SetMachineScaler(machines.NewBuilderScaler(machMgr, reg.Connected))

	panelURLFn := func() string {
		if pu != nil {
			if pub := pu.Public(); pub != "" {
				return pub
			}
		}
		return srv.PanelURL()
	}

	var cacheProxy *ghrunner.CacheProxy
	if dataDir != "" {
		mac := hmac.New(sha256.New, box.RecoveryCodeKey())
		mac.Write([]byte("berth-runner-cache-signing-v1"))
		cp, cerr := ghrunner.NewCacheProxy(filepath.Join(dataDir, "runner-cache"), mac.Sum(nil), nil)
		if cerr != nil {
			log.Warn("init github runner cache proxy failed", "err", cerr)
		} else {
			cp.SetBaseURL(panelURLFn)
			cacheProxy = cp
		}
	}

	runnerMgr, err := ghrunner.New(ghrunner.Config{
		Store:     db,
		GitHub:    ghApp,
		Scheduler: sched,
		Agents:    reg,
		Machines:  machMgr,
		Cache:     cacheProxy,
		PanelURL:  panelURLFn,
		Log:       log.With("component", "ghrunner"),
	})
	if err != nil {
		log.Error("init github runner manager", "err", err)
		return &cloudComputeWiring{machines: machMgr, cache: cacheProxy}
	}
	machMgr.SetStandaloneBootstrapHook(runnerMgr.BootstrapJobForMachine)

	return &cloudComputeWiring{
		machines: machMgr,
		runners:  runnerMgr,
		cache:    cacheProxy,
	}
}
