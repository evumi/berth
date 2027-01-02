package backups

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// PostgreSQL point-in-time recovery (docs/proposals/database-pitr.md). The agent of the node
// that runs the primary holds the WAL archiver and takes the base backups; this file is the
// panel's part: the switch and its window, driving the agent every minute, base backup
// schedule, gaps, retention, the status the API shows. Restores are in pitr_restore.go.

// Error codes of PITR (422 on the API).
const (
	CodePitrUnsupported   = "pitr_unsupported"  // not a PostgreSQL database of this kind
	CodePitrNotEnabled    = "pitr_not_enabled"  // the database has no archive
	CodePitrOutOfRange    = "pitr_out_of_range" // the target time cannot be restored
	CodePitrUnavailable   = "pitr_unavailable"  // the node or the database cannot archive now
	CodePitrWindow        = "pitr_window"       // window_days out of bounds
	CodePitrRestoreFlight = "pitr_restore_busy" // a restore of this database is running
)

// Defaults.
const (
	PitrDefaultWindowDays = 7
	// PitrDefaultMaxWindowDays caps the window (the platform administrator's setting).
	PitrDefaultMaxWindowDays = 30
	pitrBaseEvery            = 24 * time.Hour
	pitrBaseRetryAfter       = time.Hour // after a failed base backup
	pitrLagAlertAfter        = 15 * time.Minute
	pitrAgentTimeout         = 2 * time.Minute
	pitrRetainEvery          = time.Hour
	// pitrStartupWait is how long enabling waits to learn that the archiver cannot start (a
	// database without max_slot_wal_keep_size, a refused login).
	pitrStartupWait = 20 * time.Second
	// pitrEnableTimeout bounds enabling once the archiver was asked to start.
	pitrEnableTimeout = 2 * time.Minute
)

// SetPitrHooks connects what a restore needs from the rest of the panel, which is built after
// the manager: the engine volume name of a service volume (deploy.DockerVolumeName), a wake-up
// for the deployment orchestrator, and the organization's service quota.
func (m *Manager) SetPitrHooks(volumeName func(orgID, serviceID, envID, name string) string, kick func(), quota func(ctx context.Context, orgID string, svc *core.Service) error) {
	m.cfg.VolumeName, m.cfg.Kick, m.cfg.Quota = volumeName, kick, quota
}

func pitrErr(code, format string, args ...any) *InputError {
	return &InputError{Msg: fmt.Sprintf(format, args...), Code: code}
}

// pitrPrefix is [<prefix>/]<org>/<service>/<environment>/pitr/.
func pitrPrefix(t *store.BackupTarget, orgID, serviceID, envID string) string {
	return objectPrefix(t, orgID, serviceID, envID) + "pitr/"
}

func pitrKey(serviceID, envID string) string { return "pitr|" + serviceID + "|" + envID }

// pitrScope loads what a PITR call is about: a PostgreSQL database of the org, in production.
func (m *Manager) pitrScope(ctx context.Context, orgID, serviceID, envID string) (store.OrgStore, *core.Service, *core.Environment, error) {
	os := m.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, nil, nil, err
	}
	if !databases.IsDatabase(svc) || svc.Source.DatabaseKind != "postgres" || svc.Platform != "" {
		return nil, nil, nil, pitrErr(CodePitrUnsupported, "point-in-time recovery is available for PostgreSQL databases only")
	}
	env, err := m.environment(ctx, os, svc, envID)
	if err != nil {
		return nil, nil, nil, err
	}
	if env.Kind != core.EnvProduction {
		return nil, nil, nil, pitrErr(CodePitrUnsupported, "point-in-time recovery covers the production environment only")
	}
	return os, svc, env, nil
}

// primaryInstance is the running primary member (the archiver follows it).
func (m *Manager) primaryInstance(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (*core.Instance, error) {
	inst, err := databases.MemberInstance(ctx, os, svc, envID, core.DBPrimary)
	if err != nil {
		return nil, err
	}
	if inst == nil || inst.ContainerID == "" || inst.NodeID == "" {
		return nil, pitrErr(CodePitrUnavailable, "the database is not running in this environment; deploy it first")
	}
	return inst, nil
}

// archiveMsg builds a PitrArchive command.
func archiveMsg(op string, inst *core.Instance, cfg *store.PitrConfig, t *store.BackupTarget, secret string, dbEnv map[string]string, prefix string, drop bool, enc *agentpb.BackupEncryption) *agentpb.PanelMessage {
	cmd := &agentpb.PitrArchive{Op: op, ContainerId: inst.ContainerID, DbEnv: dbEnv, Prefix: prefix, DropSlot: drop,
		Target:     &agentpb.S3Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: t.AccessKey, SecretKey: secret},
		Encryption: enc}
	if cfg != nil && cfg.ArchivedLSN != "" && cfg.Timeline > 0 {
		cmd.ResumeTimeline, cmd.ResumeLsn = int32(cfg.Timeline), cfg.ArchivedLSN
	}
	return &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PitrArchive{PitrArchive: cmd}}
}

// scrubValues removes every credential of a command from an error text.
func scrubValues(msg string, vals ...string) string {
	for _, v := range vals {
		if len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "***")
		}
	}
	if len(msg) > 1000 {
		msg = msg[:1000] + "…"
	}
	return msg
}

func dbEnvValues(env map[string]string, secret string) []string {
	vals := []string{secret}
	for _, v := range env {
		vals = append(vals, v)
	}
	return vals
}

// sendPitr sends one command and returns the agent's result; errors are scrubbed.
func (m *Manager) sendPitr(ctx context.Context, nodeID string, msg *agentpb.PanelMessage, vals []string) (*agentpb.CommandResult, error) {
	ctx, cancel := context.WithTimeout(ctx, pitrAgentTimeout)
	defer cancel()
	res, err := m.agents.Send(ctx, nodeID, msg)
	if err == nil && !res.GetOk() {
		err = errors.New(res.GetError())
	}
	if err != nil {
		return nil, errors.New(scrubValues(err.Error(), vals...))
	}
	return res, nil
}

// ---------- enable / disable ----------

// PitrEnableInput is the body of the enable call.
type PitrEnableInput struct {
	EnvironmentID string `json:"environment_id"`
	WindowDays    int    `json:"window_days"`
	By            string `json:"-"`
}

func (m *Manager) maxWindow() int {
	if m.cfg.PitrMaxWindowDays > 0 {
		return m.cfg.PitrMaxWindowDays
	}
	return PitrDefaultMaxWindowDays
}

// PitrEnable turns point-in-time recovery on (or changes its window): the archiver is started
// first, so its slot reserves WAL before the first base backup begins, and the call answers
// only once the archiver is streaming or has said why it cannot. The first base backup then
// runs in the background.
func (m *Manager) PitrEnable(ctx context.Context, orgID, serviceID string, in PitrEnableInput) (*PitrView, error) {
	os, svc, env, err := m.pitrScope(ctx, orgID, serviceID, in.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if in.WindowDays == 0 {
		in.WindowDays = PitrDefaultWindowDays
	}
	if in.WindowDays < 1 || in.WindowDays > m.maxWindow() {
		return nil, pitrErr(CodePitrWindow, "window_days must be between 1 and %d", m.maxWindow())
	}
	cur, err := os.PitrConfigOf(ctx, svc.ID, env.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if err == nil && cur.Enabled {
		cur.WindowDays = in.WindowDays
		cur.UpdatedAt = m.cfg.Now().UTC()
		if err := os.PutPitrConfig(ctx, cur); err != nil {
			return nil, err
		}
		return m.PitrView(ctx, orgID, svc.ID, env.ID)
	}
	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}
	inst, err := m.primaryInstance(ctx, os, svc, env.ID)
	if err != nil {
		return nil, err
	}
	dbEnv, err := m.dbs.BackupCredentials(ctx, os, svc, env.ID)
	if err != nil {
		return nil, &InputError{Msg: "the database has no credentials in this environment"}
	}
	prefix := pitrPrefix(t, orgID, svc.ID, env.ID)
	vals := dbEnvValues(dbEnv, secret)
	enc, err := m.encryptionForService(ctx, orgID, svc.ID)
	if err != nil {
		return nil, err
	}
	defer clearEnc(enc)
	// From here the archiver runs and holds a replication slot. A request that goes away must
	// not leave it behind with PITR recorded as off.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pitrEnableTimeout)
	defer cancel()
	// A restart of an earlier archive is not resumed: the new one starts from now, so the
	// recoverable range begins with the first base backup.
	res, err := m.sendPitr(ctx, inst.NodeID, archiveMsg("ensure", inst, nil, t, secret, dbEnv, prefix, false, enc), vals)
	if err != nil {
		return nil, pitrErr(CodePitrUnavailable, "the archiver could not be started: %s", err)
	}
	st := res.GetPitrArchive()
	deadline := time.Now().Add(pitrStartupWait)
	for st.GetLastError() == "" && st.GetState() != "streaming" && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		if res, err = m.sendPitr(ctx, inst.NodeID, archiveMsg("status", inst, nil, t, secret, dbEnv, prefix, false, nil), vals); err != nil {
			break
		}
		st = res.GetPitrArchive()
	}
	if st.GetLastError() != "" {
		_, _ = m.sendPitr(ctx, inst.NodeID, archiveMsg("stop", inst, nil, t, secret, dbEnv, prefix, true, nil), vals)
		return nil, pitrErr(CodePitrUnavailable, "the archiver could not start: %s", st.GetLastError())
	}
	now := m.cfg.Now().UTC()
	c := &store.PitrConfig{ServiceID: svc.ID, EnvironmentID: env.ID, Enabled: true, WindowDays: in.WindowDays, Status: store.PitrStarting,
		NodeID: inst.NodeID, ContainerID: inst.ContainerID, KeyVersion: int(enc.GetKeyVersion()), EnabledBy: in.By, EnabledAt: now, UpdatedAt: now}
	m.applyArchiveStatus(c, st, now)
	if err := os.PutPitrConfig(ctx, c); err != nil {
		return nil, err
	}
	// Turned on again after having been off: nothing was archived in between, so the archive
	// is not continuous across it. The base backup below starts the next range.
	if cur != nil && !cur.RecoverableUntil.IsZero() {
		from := cur.ArchivedLSN
		if from == "" {
			from = "disabled@" + cur.RecoverableUntil.UTC().Format(time.RFC3339)
		}
		if _, err := os.AddPitrGap(ctx, &store.PitrGap{ServiceID: svc.ID, EnvironmentID: env.ID, Timeline: cur.Timeline, FromLSN: from, ToLSN: st.GetArchivedLsn(),
			From: cur.RecoverableUntil, To: now, Reason: "disabled", DetectedAt: now}); err != nil {
			return nil, err
		}
	}
	m.pitrBaseAsync(orgID, svc, env, "enable", in.By)
	return m.PitrView(ctx, orgID, svc.ID, env.ID)
}

// PitrDisable stops the archiver and drops its slot, so the database stops holding WAL for
// it. The archive stays in storage (nothing is deleted); a node that is not reachable keeps
// its slot until the primary's limit invalidates it.
func (m *Manager) PitrDisable(ctx context.Context, orgID, serviceID, envID string) (*PitrView, error) {
	os, svc, env, err := m.pitrScope(ctx, orgID, serviceID, envID)
	if err != nil {
		return nil, err
	}
	cfg, err := os.PitrConfigOf(ctx, svc.ID, env.ID)
	if err != nil {
		return nil, pitrErr(CodePitrNotEnabled, "point-in-time recovery is not enabled for this database")
	}
	if cfg.Enabled {
		// A node that cannot be reached keeps the archiver: the row says so and the tick
		// repeats the stop until the agent confirms it.
		status := store.PitrDisabled
		if m.stopArchiver(ctx, os, svc, env, cfg) != nil {
			status = store.PitrStopping
		}
		cfg.Enabled, cfg.Status, cfg.StatusDetail, cfg.AlertState = false, status, "", ""
		cfg.UpdatedAt = m.cfg.Now().UTC()
		if err := os.PutPitrConfig(ctx, cfg); err != nil {
			return nil, err
		}
	}
	return m.PitrView(ctx, orgID, svc.ID, env.ID)
}

// stopArchiver returns an error only when the stop was sent and failed (the node may be
// unreachable); when there is nothing to send, there is nothing to repeat.
func (m *Manager) stopArchiver(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, cfg *store.PitrConfig) error {
	if cfg.NodeID == "" || cfg.ContainerID == "" {
		return nil // never started
	}
	// A stop needs no storage: the target may have been deleted since, and a missing target is
	// no evidence that the archiver stopped.
	t, secret, err := m.target(ctx, os.OrgID())
	if err != nil {
		t, secret = &store.BackupTarget{}, ""
	}
	// The credentials only drop the slot; without them the archiver still stops.
	dbEnv, err := m.dbs.BackupCredentials(ctx, os, svc, env.ID)
	drop := err == nil
	if !drop {
		dbEnv = nil
		m.cfg.Log.Warn("stop the WAL archiver without dropping its slot: no database credentials", "org", os.OrgID(), "service", svc.ID)
	}
	inst := &core.Instance{NodeID: cfg.NodeID, ContainerID: cfg.ContainerID}
	if _, err := m.sendPitr(ctx, cfg.NodeID, archiveMsg("stop", inst, nil, t, secret, dbEnv, pitrPrefix(t, os.OrgID(), svc.ID, env.ID), drop, nil), dbEnvValues(dbEnv, secret)); err != nil {
		m.cfg.Log.Warn("stop the WAL archiver", "org", os.OrgID(), "service", svc.ID, "err", err)
		return err
	}
	return nil
}

// pitrPutStatus stores the tick's view of an enabled database. It never writes the switch or
// the window, so a PitrDisable or PitrEnable that ran while the tick waited on the agent is
// not undone. The row having been switched off meanwhile is reported as false.
func (m *Manager) pitrPutStatus(ctx context.Context, os store.OrgStore, c *store.PitrConfig) (bool, error) {
	return os.PutPitrStatus(ctx, c)
}

// pitrStopAfterOff stops an archiver that an in-flight tick (re)started after the off switch,
// and leaves the stop pending when the node cannot be reached.
func (m *Manager) pitrStopAfterOff(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, c *store.PitrConfig) {
	cur, err := os.PitrConfigOf(ctx, c.ServiceID, c.EnvironmentID)
	if err != nil || cur.Enabled {
		return
	}
	cur.NodeID, cur.ContainerID = c.NodeID, c.ContainerID
	if m.stopArchiver(ctx, os, svc, env, cur) != nil {
		cur.Status, cur.UpdatedAt = store.PitrStopping, m.cfg.Now().UTC()
		_ = os.PutPitrConfig(ctx, cur)
		return
	}
	_ = os.FinishPitrStop(ctx, c.ServiceID, c.EnvironmentID)
}

// applyArchiveStatus copies what the agent reported into c.
func (m *Manager) applyArchiveStatus(c *store.PitrConfig, st *agentpb.PitrArchiveStatus, now time.Time) {
	if st == nil {
		return
	}
	switch st.GetState() {
	case "streaming":
		c.Status, c.StatusDetail = store.PitrStreaming, ""
	case "retrying":
		c.Status, c.StatusDetail = store.PitrRetrying, st.GetLastError()
	default:
		if c.Status != store.PitrStreaming && c.Status != store.PitrRetrying {
			c.Status = store.PitrStarting
		}
	}
	prevTLI := c.Timeline
	if st.GetTimeline() > 0 {
		c.Timeline = int(st.GetTimeline())
	}
	// The archived position only moves forward (a restarted archiver re-reports from the start
	// of its segment); a later timeline starts over, its positions are not comparable.
	if lsn := st.GetArchivedLsn(); lsn != "" && (c.ArchivedLSN == "" || int(st.GetTimeline()) > prevTLI || lsnLess(c.ArchivedLSN, lsn)) {
		c.ArchivedLSN = lsn
	}
	c.ServerLSN, c.LagBytes, c.SlotWALStatus = st.GetServerLsn(), st.GetLagBytes(), st.GetSlotWalStatus()
	if u := st.GetRecoverableUntilUnix(); u > 0 {
		if t := time.Unix(u, 0).UTC(); t.After(c.RecoverableUntil) {
			c.RecoverableUntil = t
		}
	}
	c.ReportedAt = now
}

// lsnLess compares two "X/Y" positions.
func lsnLess(a, b string) bool {
	pa, pb := parseLSN(a), parseLSN(b)
	return pa < pb
}

func parseLSN(s string) uint64 {
	hi, lo, ok := strings.Cut(s, "/")
	if !ok {
		return 0
	}
	var h, l uint64
	fmt.Sscanf(hi, "%x", &h)
	fmt.Sscanf(lo, "%x", &l)
	return h<<32 | l
}

// ---------- base backups ----------

// PitrBaseRun starts a base backup now (the archive must be enabled).
func (m *Manager) PitrBaseRun(ctx context.Context, orgID, serviceID, envID, by string) (*store.PitrBase, error) {
	os, svc, env, err := m.pitrScope(ctx, orgID, serviceID, envID)
	if err != nil {
		return nil, err
	}
	cfg, err := os.PitrConfigOf(ctx, svc.ID, env.ID)
	if err != nil || !cfg.Enabled {
		return nil, pitrErr(CodePitrNotEnabled, "point-in-time recovery is not enabled for this database")
	}
	b, err := m.pitrBase(ctx, orgID, svc, env, "manual", by)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// pitrBaseAsync is pitrBase for callers that do not wait; failures are on the record.
func (m *Manager) pitrBaseAsync(orgID string, svc *core.Service, env *core.Environment, trigger, by string) {
	m.wg.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout+5*time.Minute)
		defer cancel()
		if _, err := m.pitrBase(ctx, orgID, svc, env, trigger, by); err != nil {
			m.cfg.Log.Warn("PITR base backup", "org", orgID, "service", svc.ID, "trigger", trigger, "err", err)
		}
	})
}

// pitrBase records a base backup and runs it in the background; it returns the record.
func (m *Manager) pitrBase(ctx context.Context, orgID string, svc *core.Service, env *core.Environment, trigger, by string) (*store.PitrBase, error) {
	os := m.store.Org(orgID)
	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}
	// On a replica when there is one, like dumps: the primary carries no extra load.
	inst, err := liveInstance(ctx, os, svc, env.ID, func(n string) bool { return m.online(ctx, n) })
	if err != nil {
		return nil, err
	}
	dbEnv, err := m.dbs.BackupCredentials(ctx, os, svc, env.ID)
	if err != nil {
		return nil, &InputError{Msg: "the database has no credentials in this environment"}
	}
	enc, err := m.encryptionForService(ctx, orgID, svc.ID)
	if err != nil {
		return nil, err
	}
	k := pitrKey(svc.ID, env.ID) + "|base"
	m.mu.Lock()
	if m.running[k] {
		m.mu.Unlock()
		clearEnc(enc)
		return nil, fmt.Errorf("a base backup of this database is already running: %w", core.ErrConflict)
	}
	m.running[k] = true
	m.mu.Unlock()
	now := m.cfg.Now().UTC()
	objKey, metaKey := baseKeysFor(pitrPrefix(t, orgID, svc.ID, env.ID), now, enc != nil)
	encAlg := ""
	keyVer := 0
	if enc != nil {
		encAlg = backupcrypto.Algorithm
		keyVer = int(enc.GetKeyVersion())
	}
	b := &store.PitrBase{ID: ids.New("pbk"), ServiceID: svc.ID, EnvironmentID: env.ID, Status: store.PitrBaseRunning, Trigger: trigger,
		ObjectKey: objKey, MetaKey: metaKey, Encryption: encAlg, KeyVersion: keyVer, StartedAt: now, CreatedBy: by}
	if err := os.CreatePitrBase(ctx, b); err != nil {
		m.done(k)
		clearEnc(enc)
		return nil, err
	}
	cmd := &agentpb.PitrBaseBackup{ContainerId: inst.ContainerID, DbEnv: dbEnv, ObjectKey: objKey, MetaKey: metaKey,
		Target:     &agentpb.S3Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: t.AccessKey, SecretKey: secret},
		Encryption: enc}
	out := *b
	m.wg.Go(func() {
		defer m.done(k)
		defer clearEnc(enc)
		m.executeBase(orgID, svc, env, inst.NodeID, b, cmd, dbEnvValues(dbEnv, secret), t, secret)
	})
	return &out, nil
}

func (m *Manager) executeBase(orgID string, svc *core.Service, env *core.Environment, nodeID string, b *store.PitrBase, cmd *agentpb.PitrBaseBackup, vals []string, t *store.BackupTarget, secret string) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout+time.Minute)
	defer cancel()
	os := m.store.Org(orgID)
	res, err := m.agents.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PitrBaseBackup{PitrBaseBackup: cmd}})
	switch {
	case err != nil:
	case !res.GetOk():
		err = errors.New(res.GetError())
	case res.GetPitrBase() == nil:
		err = errors.New("the agent returned no base backup result")
	}
	b.FinishedAt = m.cfg.Now().UTC()
	if err != nil {
		b.Status, b.Error = store.PitrBaseFailed, scrubValues(err.Error(), vals...)
		if storageTransportError("upload to " + b.Error) {
			m.cfg.Log.Warn("base backup storage unreachable", "org", orgID, "service", svc.ID, "err", b.Error)
			b.Error = CodeUnreachable + ": " + ErrUnreachable.Msg
		}
	} else {
		r := res.GetPitrBase()
		b.Status, b.SizeBytes, b.StartLSN, b.EndLSN, b.Timeline, b.ServerVersion = store.PitrBaseSucceeded, r.GetSizeBytes(), r.GetStartLsn(), r.GetEndLsn(), int(r.GetTimeline()), r.GetServerVersion()
		if r.GetFinishedUnix() > 0 {
			// The agent's clock for the backup's own start and end (the panel's is for the record).
			b.StartedAt, b.FinishedAt = time.Unix(r.GetStartedUnix(), 0).UTC(), time.Unix(r.GetFinishedUnix(), 0).UTC()
		}
	}
	if uerr := os.UpdatePitrBase(ctx, b); uerr != nil {
		m.cfg.Log.Error("record base backup", "base", b.ID, "err", uerr)
	}
	if err != nil {
		m.cfg.Log.Warn("PITR base backup failed", "org", orgID, "service", svc.ID, "base", b.ID, "err", b.Error)
		m.notifyBackupFailed(ctx, os, svc, env, "Base backup: "+b.Error)
		return
	}
	if rerr := m.pitrRetain(ctx, orgID, svc, env, t, secret); rerr != nil {
		m.cfg.Log.Warn("PITR retention", "org", orgID, "service", svc.ID, "err", rerr)
	}
}

func (m *Manager) notifyBackupFailed(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, detail string) {
	if m.notify == nil {
		return
	}
	project := ""
	if p, err := os.Project(ctx, svc.ProjectID); err == nil {
		project = p.Name
	}
	m.notify(notify.Event{Kind: notify.BackupFailed, OrgID: os.OrgID(), Project: project, Service: svc.Name, ServiceID: svc.ID, Environment: env.Name, Detail: detail})
}

// ---------- retention ----------

// pitrRetain deletes what lies before the window: base backups older than the newest one that
// started before the window opens, and the WAL stored before that one started. It also
// measures the archive's size.
func (m *Manager) pitrRetain(ctx context.Context, orgID string, svc *core.Service, env *core.Environment, t *store.BackupTarget, secret string) error {
	os := m.store.Org(orgID)
	cfg, err := os.PitrConfigOf(ctx, svc.ID, env.ID)
	if err != nil {
		return err
	}
	bases, err := os.PitrBases(ctx, svc.ID, env.ID, 1000)
	if err != nil {
		return err
	}
	s3, err := m.cfg.S3(t, secret)
	if err != nil {
		return err
	}
	prefix := pitrPrefix(t, orgID, svc.ID, env.ID)
	objs, err := s3.List(ctx, t.Bucket, prefix)
	if err != nil {
		return err
	}
	var total int64
	for _, o := range objs {
		total += o.Size
	}
	var errs []error
	if pivot, ok := Pivot(bases, m.cfg.Now().Add(-time.Duration(cfg.WindowDays)*24*time.Hour)); ok {
		oldBases, walKeys := Expendable(bases, objs, prefix+"wal/", pivot)
		for _, b := range oldBases {
			failed := false
			for _, k := range BaseObjects(b) {
				if err := s3.Remove(ctx, t.Bucket, k); err != nil {
					errs, failed = append(errs, err), true
					continue
				}
				total -= sizeOf(objs, k)
			}
			if !failed {
				b.Status = store.PitrBaseExpired
				_ = os.UpdatePitrBase(ctx, &b)
			}
		}
		for _, k := range walKeys {
			if err := s3.Remove(ctx, t.Bucket, k); err != nil {
				errs = append(errs, err)
				continue
			}
			total -= sizeOf(objs, k)
		}
	}
	// Re-read: the archiver's report may have been stored meanwhile.
	if c, err := os.PitrConfigOf(ctx, svc.ID, env.ID); err == nil {
		c.StorageBytes = max(total, 0)
		_, _ = m.pitrPutStatus(ctx, os, c)
	}
	return errors.Join(errs...)
}

func sizeOf(objs []Object, key string) int64 {
	for _, o := range objs {
		if o.Key == key {
			return o.Size
		}
	}
	return 0
}

// ---------- the minute tick ----------

// PitrTick drives every enabled archive once: it makes sure the archiver runs on the node that
// has the primary (and stops it where the primary was), stores what it reports, records gaps
// and answers them with a new base backup, runs the daily base backup, applies retention and
// raises or clears the lag alert.
func (m *Manager) PitrTick(ctx context.Context) {
	cfgs, err := m.store.System().PitrConfigs(ctx)
	if err != nil {
		m.cfg.Log.Warn("PITR configs", "err", err)
		return
	}
	for i := range cfgs {
		if ctx.Err() != nil {
			return
		}
		c := cfgs[i]
		if err := m.pitrDrive(ctx, &c); err != nil {
			m.cfg.Log.Warn("PITR tick", "org", c.OrgID, "service", c.ServiceID, "err", err)
		}
	}
}

func (m *Manager) pitrDrive(ctx context.Context, c *store.PitrConfig) error {
	os := m.store.Org(c.OrgID)
	svc, err := os.Service(ctx, c.ServiceID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	env, err := os.Environment(ctx, c.EnvironmentID)
	if err != nil {
		return err
	}
	now := m.cfg.Now().UTC()
	// A restore (or anything else) may have changed the stored row since the list was read.
	if cur, err := os.PitrConfigOf(ctx, c.ServiceID, c.EnvironmentID); err == nil {
		c = cur
	}
	if !c.Enabled {
		// Switched off while the node was unreachable: send the stop again.
		if c.Status == store.PitrStopping && m.stopArchiver(ctx, os, svc, env, c) == nil {
			return os.FinishPitrStop(ctx, c.ServiceID, c.EnvironmentID)
		}
		return nil
	}
	t, secret, err := m.target(ctx, c.OrgID)
	if err != nil {
		return m.pitrSetStatus(ctx, os, c, store.PitrRetrying, "the organization's backup target is missing; configure it again")
	}
	inst, err := databases.MemberInstance(ctx, os, svc, env.ID, core.DBPrimary)
	if err != nil {
		return err
	}
	if inst == nil || inst.ContainerID == "" || inst.NodeID == "" {
		// Not running (a deploy, a node down): the archiver resumes when the primary is back.
		c.Status, c.StatusDetail = store.PitrRetrying, "the database is not running"
		c.UpdatedAt = now
		if _, err := m.pitrPutStatus(ctx, os, c); err != nil {
			return err
		}
		return m.pitrAlert(ctx, os, svc, env, c, now)
	}
	// The primary moved (a switchover, a new container): stop the archiver that followed the old
	// one and start it on the new.
	if c.ContainerID != "" && (c.ContainerID != inst.ContainerID || c.NodeID != inst.NodeID) {
		m.stopArchiver(ctx, os, svc, env, c)
	}
	dbEnv, err := m.dbs.BackupCredentials(ctx, os, svc, env.ID)
	if err != nil {
		return err
	}
	prefix := pitrPrefix(t, c.OrgID, svc.ID, env.ID)
	vals := dbEnvValues(dbEnv, secret)
	enc, err := m.encryptionForService(ctx, c.OrgID, svc.ID)
	if err != nil {
		return err
	}
	defer clearEnc(enc)
	res, err := m.sendPitr(ctx, inst.NodeID, archiveMsg("ensure", inst, c, t, secret, dbEnv, prefix, false, enc), vals)
	if err != nil {
		c.Status, c.StatusDetail = store.PitrRetrying, err.Error()
		c.UpdatedAt = now
		if _, perr := m.pitrPutStatus(ctx, os, c); perr != nil {
			return perr
		}
		return errors.Join(err, m.pitrAlert(ctx, os, svc, env, c, now))
	}
	st := res.GetPitrArchive()
	prevReport := c.ReportedAt
	c.NodeID, c.ContainerID, c.KeyVersion = inst.NodeID, inst.ContainerID, int(enc.GetKeyVersion())
	m.applyArchiveStatus(c, st, now)
	c.UpdatedAt = now
	newGap := false
	for _, g := range st.GetGaps() {
		from, to := time.Unix(g.GetFromUnix(), 0).UTC(), time.Unix(g.GetToUnix(), 0).UTC()
		if g.GetFromUnix() == 0 {
			// The restarted archiver does not remember when the archive last moved: the last
			// time we heard from it, or the newest recoverable time.
			from = c.RecoverableUntil
			if from.IsZero() {
				from = prevReport
			}
		}
		if g.GetToUnix() == 0 {
			to = now
		}
		added, err := os.AddPitrGap(ctx, &store.PitrGap{ServiceID: svc.ID, EnvironmentID: env.ID, Timeline: int(g.GetTimeline()), FromLSN: g.GetFromLsn(), ToLSN: g.GetToLsn(),
			From: from, To: to, Reason: g.GetReason(), DetectedAt: now})
		if err != nil {
			return err
		}
		newGap = newGap || added
	}
	if ok, err := m.pitrPutStatus(ctx, os, c); err != nil {
		return err
	} else if !ok {
		m.pitrStopAfterOff(ctx, os, svc, env, c)
		return nil
	}
	if newGap {
		// From here the WAL is continuous again; a base backup makes the stretch after the gap
		// restorable on its own.
		m.pitrBaseAsync(c.OrgID, svc, env, "gap", "")
	}
	if err := m.pitrScheduleBase(ctx, os, svc, env, c, now); err != nil {
		m.cfg.Log.Warn("PITR base schedule", "service", svc.ID, "err", err)
	}
	if m.retainDue(svc.ID, env.ID, now) {
		if err := m.pitrRetain(ctx, c.OrgID, svc, env, t, secret); err != nil {
			m.cfg.Log.Warn("PITR retention", "service", svc.ID, "err", err)
		}
		// Retention stored the archive's size: keep it when the alert state is saved below.
		if cur, err := os.PitrConfigOf(ctx, c.ServiceID, c.EnvironmentID); err == nil {
			c.StorageBytes = cur.StorageBytes
		}
	}
	return m.pitrAlert(ctx, os, svc, env, c, now)
}

// retainDue reports (and records) that retention is due for a database: once an hour.
func (m *Manager) retainDue(serviceID, envID string, now time.Time) bool {
	k := pitrKey(serviceID, envID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if last, ok := m.pitrRetained[k]; ok && now.Sub(last) < pitrRetainEvery {
		return false
	}
	m.pitrRetained[k] = now
	return true
}

func (m *Manager) pitrSetStatus(ctx context.Context, os store.OrgStore, c *store.PitrConfig, status, detail string) error {
	c.Status, c.StatusDetail, c.UpdatedAt = status, detail, m.cfg.Now().UTC()
	_, err := m.pitrPutStatus(ctx, os, c)
	return err
}

// pitrScheduleBase starts the daily base backup, and the first one when none succeeded yet.
func (m *Manager) pitrScheduleBase(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, c *store.PitrConfig, now time.Time) error {
	every := pitrBaseEvery
	if m.cfg.PitrBaseEvery > 0 {
		every = m.cfg.PitrBaseEvery
	}
	bases, err := os.PitrBases(ctx, svc.ID, env.ID, 20)
	if err != nil {
		return err
	}
	var lastOK, lastTry time.Time
	for _, b := range bases {
		if b.StartedAt.After(lastTry) {
			lastTry = b.StartedAt
		}
		if b.Status == store.PitrBaseRunning {
			if now.Sub(b.StartedAt) < m.cfg.Timeout+10*time.Minute {
				return nil
			}
			continue
		}
		if b.Status == store.PitrBaseSucceeded && b.StartedAt.After(lastOK) {
			lastOK = b.StartedAt
		}
	}
	due := lastOK.IsZero() || now.Sub(lastOK) >= every
	if !due || now.Sub(lastTry) < pitrBaseRetryAfter && lastTry.After(lastOK) {
		return nil
	}
	_, err = m.pitrBase(ctx, os.OrgID(), svc, env, "scheduled", "")
	if errors.Is(err, core.ErrConflict) {
		return nil
	}
	return err
}

// pitrAlert raises the lag or gap notification once and clears it once the archive is healthy
// again.
func (m *Manager) pitrAlert(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, c *store.PitrConfig, now time.Time) error {
	threshold := m.cfg.PitrLagAlert
	if threshold <= 0 {
		threshold = pitrLagAlertAfter
	}
	state, detail := "", ""
	switch {
	case c.Status == store.PitrRetrying && now.Sub(laterOf(c.ReportedAt, c.EnabledAt)) >= threshold:
		state, detail = "lag", c.StatusDetail
		if detail == "" {
			detail = "the archiver is not reporting"
		}
	case !c.RecoverableUntil.IsZero() && now.Sub(c.RecoverableUntil) >= threshold && c.Status != store.PitrStarting:
		state, detail = "lag", fmt.Sprintf("the newest recoverable time is %s old", now.Sub(c.RecoverableUntil).Round(time.Minute))
	}
	if state == "" {
		if m.openGap(ctx, os, svc.ID, env.ID) {
			state, detail = "gap", "the archive has a gap; a new base backup is taken"
		}
	}
	if state == c.AlertState {
		return nil
	}
	if state != "" || c.AlertState != "" {
		if m.notify != nil {
			project := ""
			if p, err := os.Project(ctx, svc.ProjectID); err == nil {
				project = p.Name
			}
			ev := notify.Event{Kind: notify.PitrLag, OrgID: os.OrgID(), Project: project, Service: svc.Name, ServiceID: svc.ID, Environment: env.Name, Detail: detail, State: notify.StateFiring}
			if state == "" {
				ev.State, ev.Detail = notify.StateResolved, ""
			}
			m.notify(ev)
		}
	}
	c.AlertState = state
	_, err := m.pitrPutStatus(ctx, os, c)
	return err
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// openGap reports whether a gap was detected that no successful base backup has covered yet:
// a gap is open until a base backup that started after it has finished (or a day passed).
func (m *Manager) openGap(ctx context.Context, os store.OrgStore, serviceID, envID string) bool {
	gaps, err := os.PitrGaps(ctx, serviceID, envID)
	if err != nil || len(gaps) == 0 {
		return false
	}
	last := gaps[len(gaps)-1]
	bases, err := os.PitrBases(ctx, serviceID, envID, 20)
	if err != nil {
		return false
	}
	for _, b := range bases {
		if b.Status == store.PitrBaseSucceeded && !b.StartedAt.Before(last.To) {
			return false
		}
	}
	return m.cfg.Now().Sub(last.DetectedAt) < 24*time.Hour
}

// ---------- the view ----------

// PitrView is what the API shows of a database's point-in-time recovery.
type PitrView struct {
	ServiceID        string            `json:"service_id"`
	EnvironmentID    string            `json:"environment_id"`
	Enabled          bool              `json:"enabled"`
	WindowDays       int               `json:"window_days"`
	Status           string            `json:"status"`
	StatusDetail     string            `json:"status_detail,omitempty"`
	LagBytes         int64             `json:"lag_bytes"`
	LagSeconds       int64             `json:"lag_seconds"`
	RecoverableUntil *time.Time        `json:"recoverable_until"`
	Ranges           []Range           `json:"ranges"`
	Gaps             []store.PitrGap   `json:"gaps"`
	StorageBytes     int64             `json:"storage_bytes"`
	ReportedAt       *time.Time        `json:"reported_at"`
	Bases            []store.PitrBase  `json:"bases"`
	Restores         []PitrRestoreView `json:"restores"`
}

// PitrView assembles the status of the database's archive. A database that never enabled it
// answers with enabled false and empty lists.
func (m *Manager) PitrView(ctx context.Context, orgID, serviceID, envID string) (*PitrView, error) {
	os, svc, env, err := m.pitrScope(ctx, orgID, serviceID, envID)
	if err != nil {
		return nil, err
	}
	v := &PitrView{ServiceID: svc.ID, EnvironmentID: env.ID, Status: store.PitrDisabled, WindowDays: PitrDefaultWindowDays,
		Ranges: []Range{}, Gaps: []store.PitrGap{}, Bases: []store.PitrBase{}, Restores: []PitrRestoreView{}}
	cfg, err := os.PitrConfigOf(ctx, svc.ID, env.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if err == nil {
		v.Enabled, v.WindowDays, v.Status, v.StatusDetail = cfg.Enabled, cfg.WindowDays, cfg.Status, cfg.StatusDetail
		v.LagBytes, v.StorageBytes = cfg.LagBytes, cfg.StorageBytes
		if !cfg.RecoverableUntil.IsZero() {
			u := cfg.RecoverableUntil
			v.RecoverableUntil = &u
			v.LagSeconds = max(0, int64(m.cfg.Now().Sub(u).Seconds()))
		}
		if !cfg.ReportedAt.IsZero() {
			r := cfg.ReportedAt
			v.ReportedAt = &r
		}
	}
	bases, err := os.PitrBases(ctx, svc.ID, env.ID, 50)
	if err != nil {
		return nil, err
	}
	gaps, err := os.PitrGaps(ctx, svc.ID, env.ID)
	if err != nil {
		return nil, err
	}
	v.Bases, v.Gaps = bases, gaps
	if v.Bases == nil {
		v.Bases = []store.PitrBase{}
	}
	if v.Gaps == nil {
		v.Gaps = []store.PitrGap{}
	}
	if cfg != nil {
		if r := Ranges(bases, gaps, cfg.RecoverableUntil); r != nil {
			v.Ranges = r
		}
	}
	rs, err := os.PitrRestores(ctx, svc.ID, 20)
	if err != nil {
		return nil, err
	}
	for _, r := range rs {
		v.Restores = append(v.Restores, restoreView(r))
	}
	return v, nil
}
