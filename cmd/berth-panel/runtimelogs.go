package main

// ---- runtime log history and log drains (owner: logs) ----

import (
	"context"
	"flag"
	"fmt"
	"log/slog"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/logdrains"
	"github.com/evumi/berth/internal/panel/runtimelogs"
	"github.com/evumi/berth/internal/panel/store"
)

type logFlags struct {
	days      int
	serviceMB int
	orgMB     int
	rateKB    int
	globalKB  int
}

func (l *logFlags) register() {
	flag.IntVar(&l.days, "runtime-log-days", runtimelogs.DefaultDays, "days of runtime log history kept for search (0: no history; live tail and log drains still work)")
	flag.IntVar(&l.serviceMB, "runtime-log-service-mb", runtimelogs.DefaultServiceMaxBytes>>20, "runtime log history kept per service, in MB (all its environments)")
	flag.IntVar(&l.orgMB, "runtime-log-org-mb", runtimelogs.DefaultOrgMaxBytes>>20, "runtime log history kept per organization, in MB")
	flag.IntVar(&l.rateKB, "runtime-log-rate-kb", runtimelogs.DefaultRateBytes>>10, "runtime log volume per service and environment, in KB/s, taken into history and log drains; more is dropped and counted")
	flag.IntVar(&l.globalKB, "runtime-log-global-kb", runtimelogs.DefaultGlobalRateBytes>>10, "runtime log volume of the whole panel, in KB/s, taken into history and log drains; more is dropped and counted")
}

func (l *logFlags) check() error {
	if l.days < 0 || l.serviceMB < 1 || l.orgMB < 1 || l.rateKB < 1 || l.globalKB < 1 {
		return fmt.Errorf("--runtime-log-days must be 0 or more and --runtime-log-service-mb, --runtime-log-org-mb, --runtime-log-rate-kb, --runtime-log-global-kb at least 1")
	}
	return nil
}

type logServices struct {
	collector *runtimelogs.Collector
	drains    *logdrains.Manager
}

// startLogs wires the drains to the orchestrator's build log and the collector's runtime lines.
// The returned stop waits for the collector's last write, so call it before closing the store.
func startLogs(ctx context.Context, l logFlags, st store.Store, box logdrains.Box, src core.LogSource, orch *deploy.Orchestrator, log *slog.Logger) (*logServices, func(), error) {
	drains := logdrains.New(logdrains.Config{Store: st, Box: box, Version: version, Log: log.With("component", "log-drains")})
	if err := drains.Start(ctx); err != nil {
		return nil, nil, err
	}
	orch.SetBuildLogHook(drains)
	days := l.days
	if days == 0 {
		days = -1
	}
	col := runtimelogs.New(st, src, drains, runtimelogs.Config{Days: days, ServiceMaxBytes: int64(l.serviceMB) << 20,
		OrgMaxBytes: int64(l.orgMB) << 20, RateBytes: int64(l.rateKB) << 10, GlobalRateBytes: int64(l.globalKB) << 10, Log: log.With("component", "runtime-logs")})
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); col.Run(cctx) }()
	return &logServices{collector: col, drains: drains}, func() { cancel(); <-done }, nil
}

// ---- end runtime log history and log drains ----
