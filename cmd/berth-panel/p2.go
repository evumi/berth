package main

// ---- P2 data & ecosystem (owner: data): databases, backups, notifications ----

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/api"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbimport"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/mailer"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/presence"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

type p2Flags struct {
	smtp                  notify.SMTP
	mailAllowPrivateHosts string
	notifyAllowPrivate    bool
	backupAllowHTTP       bool
	backupAllowPrivate    bool
	backupHour            hourFlag
	pitrMaxWindowDays     int
}

// hourFlag is a UTC hour 0-23; out-of-range values fail flag parsing. Unset means
// databases.BuiltinBackupHour, and 0 is midnight.
type hourFlag struct{ h *int }

func (f *hourFlag) String() string {
	if f == nil || f.h == nil {
		return strconv.Itoa(databases.BuiltinBackupHour)
	}
	return strconv.Itoa(*f.h)
}

func (f *hourFlag) Set(s string) error {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 23 {
		return errors.New("must be a UTC hour 0-23")
	}
	f.h = &n
	return nil
}

func (f *p2Flags) register() {
	flag.StringVar(&f.smtp.Host, "smtp-host", os.Getenv("BERTH_SMTP_HOST"), "SMTP relay for email notifications (empty: email channels are off; env BERTH_SMTP_HOST)")
	flag.IntVar(&f.smtp.Port, "smtp-port", 587, "SMTP port (587 STARTTLS, 465 implicit TLS)")
	flag.StringVar(&f.smtp.Username, "smtp-user", os.Getenv("BERTH_SMTP_USER"), "SMTP username (password from env BERTH_SMTP_PASSWORD)")
	flag.StringVar(&f.smtp.From, "smtp-from", os.Getenv("BERTH_SMTP_FROM"), "From address of notification emails")
	flag.BoolVar(&f.smtp.Insecure, "smtp-insecure", false, "allow an SMTP relay without STARTTLS (local development)")
	flag.StringVar(&f.mailAllowPrivateHosts, "mail-allow-private-hosts", os.Getenv("BERTH_MAIL_ALLOW_PRIVATE_HOSTS"), "comma-separated private or local SMTP hostnames/IPs allowed in UI mail settings (env BERTH_MAIL_ALLOW_PRIVATE_HOSTS)")
	flag.BoolVar(&f.notifyAllowPrivate, "notify-allow-private", false, "let notification webhooks reach loopback/private addresses (development)")
	flag.BoolVar(&f.backupAllowHTTP, "backup-allow-http", false, "accept http:// S3 endpoints for backups (development, e.g. a local MinIO)")
	flag.BoolVar(&f.backupAllowPrivate, "backup-allow-private", false,
		"let backup S3 endpoints resolve to loopback/private/mesh/panel-host addresses (development, e.g. a local MinIO)")
	flag.IntVar(&f.pitrMaxWindowDays, "pitr-max-window-days", backups.PitrDefaultMaxWindowDays, "longest recoverable window a database may ask for with point-in-time recovery, in days")
	flag.Var(&f.backupHour, "backup-hour", "default UTC hour 0-23 of the daily backup of new databases (0 = midnight)")
}

type p2 struct {
	mail    *mailer.Service
	dbs     *databases.Manager
	notify  *notify.Notifier
	backups *backups.Manager
	imports *dbimport.Manager // set by main (dbimport.go); nil: imports answer 503
}

type agentSender interface {
	Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
}

func newP2(f p2Flags, db store.Store, box *secrets.Box, agents agentSender, publicIP string, offlineGrace time.Duration, log *slog.Logger) *p2 {
	f.smtp.Password = os.Getenv("BERTH_SMTP_PASSWORD")
	mailSvc := mailer.New(db, box)
	mailSvc.Guard.LocalAddrs = hostAddrsWith(publicIP)
	mailSvc.AllowPrivateHosts = splitList(f.mailAllowPrivateHosts)
	// Negative --offline-grace disables automatic failover, not alert damping; match presence.Clock.
	if offlineGrace < 0 {
		offlineGrace = presence.DefaultDisconnectGrace
	}
	n := notify.New(notify.Config{
		SMTP:             f.smtp,
		Mailer:           mailSvc,
		AllowPrivate:     f.notifyAllowPrivate,
		NodeOfflineGrace: offlineGrace,
		Log:              log.With("component", "notify"),
	}, db, box)
	dbs := &databases.Manager{Store: db, Secrets: box, DefaultBackupHour: f.backupHour.h}
	// ---- wiring (owner: data): template databases bound to an existing Postgres get a
	// dedicated database/role through the same agent dispatch member control already uses. ----
	dbs.Isolator = &databases.ControlIsolator{Store: db, Agents: agents}
	b := backups.New(backups.Config{AllowHTTP: f.backupAllowHTTP, AllowPrivate: f.backupAllowPrivate, PitrMaxWindowDays: f.pitrMaxWindowDays, Log: log.With("component", "backups")},
		db, box, dbs, agents, n.Notify)
	return &p2{mail: mailSvc, dbs: dbs, notify: n, backups: b}
}

func (p *p2) deployHooks() deploy.Hooks {
	finished := func(orgID string, d core.Deployment, svc core.Service, env core.Environment, st core.DeployStatus, msg string) {
		p.notify.DeploymentFinished(orgID, d, svc, env, st, msg)
		p.dbs.DeploymentFinished(orgID, d, svc, env, st, msg) // shared preview database gateways
	}
	return deploy.Hooks{Prepare: p.dbs.PrepareDeploy, Finished: finished, Progress: p.notify.DeploymentProgress, ServiceDeleting: p.dbs.ServiceDeleting}
}

func (p *p2) apiDeps() api.P2Deps {
	return api.P2Deps{Databases: p.dbs, Backups: p.backups, Notify: p.notify, Imports: p.imports}
}

func (p *p2) run(ctx context.Context) {
	go p.notify.Run(ctx, 0, 0)
	go p.backups.Schedule(ctx, 0)
	if p.imports != nil {
		go p.imports.Run(ctx, 0)
	}
}

// ---- end P2 ----
