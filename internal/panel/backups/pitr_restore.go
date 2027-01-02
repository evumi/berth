package backups

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Restoring a database to a point in time (docs/proposals/database-pitr.md 2.5). A restore is
// always a new database service: the source is never touched. The steps:
//
//  1. the target must lie in a range with no gap (Ranges) and a base backup must reach it
//     (PickBase);
//  2. the panel creates the service (same version and size, new credentials) and pins its volume
//     to the node;
//  3. the node's agent builds the volume from the base backup and the WAL in storage, with the
//     recovery target in berth-restore/ (the storage credentials never leave the agent);
//  4. the service deploys on that volume; its member script recovers to the target and PostgreSQL
//     promotes itself;
//  5. the panel waits for the end of recovery, then the agent sets the new password and removes
//     berth-restore/.
//
// A restore that fails is marked failed with the reason; the new service stays (its logs are
// the evidence) and can be deleted before trying again.

// PitrRestoreInput is the body of the restore call.
type PitrRestoreInput struct {
	EnvironmentID string    `json:"environment_id"`
	TargetTime    time.Time `json:"target_time"`
	Name          string    `json:"name"`
	By            string    `json:"-"`
}

// PitrRestoreView is the API shape of a restore.
type PitrRestoreView struct {
	ID              string     `json:"id"`
	SourceServiceID string     `json:"source_service_id"`
	NewServiceID    string     `json:"new_service_id"`
	TargetTime      time.Time  `json:"target_time"`
	Status          string     `json:"status"`
	ReplayedUntil   *time.Time `json:"replayed_until"`
	Error           string     `json:"error,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	FinishedAt      *time.Time `json:"finished_at"`
}

func restoreView(r store.PitrRestore) PitrRestoreView {
	v := PitrRestoreView{ID: r.ID, SourceServiceID: r.SourceServiceID, NewServiceID: r.NewServiceID, TargetTime: r.TargetTime, Status: r.Status,
		Error: r.Error, CreatedAt: r.CreatedAt}
	if !r.ReplayedUntil.IsZero() {
		t := r.ReplayedUntil
		v.ReplayedUntil = &t
	}
	if !r.FinishedAt.IsZero() {
		t := r.FinishedAt
		v.FinishedAt = &t
	}
	return v
}

// PitrRestoreView returns one restore of the org.
func (m *Manager) PitrRestoreOf(ctx context.Context, orgID, restoreID string) (*PitrRestoreView, error) {
	r, err := m.store.Org(orgID).PitrRestore(ctx, restoreID)
	if err != nil {
		return nil, err
	}
	v := restoreView(*r)
	return &v, nil
}

// slugOf is the service slug of a name (the API's rule: lower case letters and digits joined by
// single dashes, at most 32 characters).
func slugOf(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	s := b.String()
	if len(s) > 32 {
		s = s[:32]
	}
	return strings.Trim(s, "-")
}

// dataSubdir is where PG_VERSION lives below the volume's mount: PostgreSQL 18 images keep it
// in a versioned directory.
func dataSubdir(svc *core.Service) string {
	v, ok := databases.VersionOf(svc)
	if !ok || v.PGDATA == "" || v.PGDATA == v.Mount {
		return ""
	}
	if rel, err := pathRel(v.Mount, v.PGDATA); err == nil {
		return rel
	}
	return ""
}

func pathRel(base, target string) (string, error) {
	base, target = path.Clean(base), path.Clean(target)
	if target == base {
		return "", nil
	}
	rel, ok := strings.CutPrefix(target, base+"/")
	if !ok {
		return "", fmt.Errorf("%s is not below %s", target, base)
	}
	return rel, nil
}

// PitrRestore validates the target, creates the new service and starts the restore in the
// background. It returns the restore record (status preparing).
func (m *Manager) PitrRestore(ctx context.Context, orgID, serviceID string, in PitrRestoreInput) (*PitrRestoreView, error) {
	os, svc, env, err := m.pitrScope(ctx, orgID, serviceID, in.EnvironmentID)
	if err != nil {
		return nil, err
	}
	cfg, err := os.PitrConfigOf(ctx, svc.ID, env.ID)
	if err != nil {
		return nil, pitrErr(CodePitrNotEnabled, "point-in-time recovery was never enabled for this database")
	}
	target := in.TargetTime.UTC().Truncate(time.Microsecond)
	if target.IsZero() {
		return nil, &InputError{Field: "target_time", Msg: "target_time is required (RFC 3339)"}
	}
	bases, err := os.PitrBases(ctx, svc.ID, env.ID, 1000)
	if err != nil {
		return nil, err
	}
	gaps, err := os.PitrGaps(ctx, svc.ID, env.ID)
	if err != nil {
		return nil, err
	}
	base, ok := PickBase(bases, gaps, cfg.RecoverableUntil, target)
	if !ok {
		return nil, &InputError{Field: "target_time", Code: CodePitrOutOfRange, Msg: outOfRange(Ranges(bases, gaps, cfg.RecoverableUntil))}
	}
	if running, err := m.restoreRunning(ctx, os, svc.ID); err != nil {
		return nil, err
	} else if running {
		return nil, fmt.Errorf("a restore of this database is already running: %w", core.ErrConflict)
	}
	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}
	inst, err := m.primaryInstance(ctx, os, svc, env.ID)
	nodeID := ""
	if err == nil {
		nodeID = inst.NodeID
	} else if cfg.NodeID != "" && m.online(ctx, cfg.NodeID) {
		nodeID = cfg.NodeID // the database is down; the restore does not need it
	} else {
		return nil, err
	}
	if m.cfg.VolumeName == nil {
		return nil, pitrErr(CodePitrUnavailable, "restore is not configured on this panel")
	}
	dbEnv, err := m.dbs.BackupCredentials(ctx, os, svc, env.ID)
	if err != nil {
		return nil, &InputError{Msg: "the database has no credentials in this environment"}
	}
	s3, err := m.cfg.S3(t, secret)
	if err != nil {
		return nil, err
	}
	prefix := pitrPrefix(t, orgID, svc.ID, env.ID)
	objs, err := s3.List(ctx, t.Bucket, prefix+"wal/")
	if err != nil {
		m.cfg.Log.Warn("list the WAL archive", "org", orgID, "service", svc.ID, "err", err)
		return nil, pitrErr(CodePitrUnavailable, "the backup storage could not be read")
	}
	walKeys := SelectWAL(objs, prefix+"wal/", base)
	if len(walKeys) == 0 {
		return nil, pitrErr(CodePitrUnavailable, "the WAL archive holds nothing after the base backup")
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = fmt.Sprintf("%s-restore-%s", svc.Name, target.Format("20060102-1504"))
	}
	if len(name) > 64 || slugOf(name) == "" {
		return nil, &InputError{Field: "name", Msg: "name must be 1-64 characters with at least one letter or digit"}
	}
	ns := &core.Service{Name: name, Slug: slugOf(name), ProjectID: svc.ProjectID, Resources: svc.Resources, Source: svc.Source, Health: svc.Health,
		Replicas: 1, CreatedAt: m.cfg.Now().UTC()}
	ns.Defaults()
	ns.Volumes = []core.Volume{{Name: "data", SizeGB: databases.DataVolumeSize(svc)}}
	if err := databases.Normalize(ns); err != nil {
		return nil, err
	}
	creds := databases.Credentials{User: dbEnv["PGUSER"], Database: dbEnv["PGDATABASE"], Password: databases.Password(32)}
	rs := &store.PitrRestore{SourceServiceID: svc.ID, SourceEnvironmentID: env.ID, NodeID: nodeID, TargetTime: target, BaseID: base.ID,
		Status: store.PitrRestorePreparing, CreatedBy: in.By}
	err = m.store.Tx(ctx, func(tx store.Store) error {
		if m.cfg.Quota != nil {
			if err := m.cfg.Quota(ctx, orgID, ns); err != nil {
				return err
			}
		}
		if err := m.dbs.Create(ctx, tx, orgID, ns, databases.CreateOptions{Credentials: &creds, UpdatedBy: in.By}); err != nil {
			return err
		}
		tos := tx.Org(orgID)
		if err := tos.SetVolumeNode(ctx, ns.ID, env.ID, nodeID); err != nil {
			return err
		}
		rs.NewServiceID, rs.NewEnvironmentID = ns.ID, env.ID
		return tos.CreatePitrRestore(ctx, rs)
	})
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, fmt.Errorf("a service named %q already exists in the project: %w", name, core.ErrConflict)
		}
		return nil, err
	}
	job := &restoreJob{orgID: orgID, rs: *rs, base: base, walKeys: walKeys, target: t, secret: secret, prefix: prefix}
	m.wg.Go(func() { m.runRestore(job) })
	v := restoreView(*rs)
	return &v, nil
}

func outOfRange(rs []Range) string {
	if len(rs) == 0 {
		return "no time can be restored yet: the first base backup has not finished"
	}
	var parts []string
	for _, r := range rs {
		parts = append(parts, r.From.UTC().Format(time.RFC3339)+" to "+r.To.UTC().Format(time.RFC3339))
	}
	return "target_time is outside what can be restored: " + strings.Join(parts, "; ")
}

func (m *Manager) restoreRunning(ctx context.Context, os store.OrgStore, serviceID string) (bool, error) {
	list, err := os.PitrRestores(ctx, serviceID, 50)
	if err != nil {
		return false, err
	}
	for i := range list {
		if !list[i].Finished() {
			return true, nil
		}
	}
	return false, nil
}

type restoreJob struct {
	orgID   string
	rs      store.PitrRestore
	base    store.PitrBase
	walKeys []string
	target  *store.BackupTarget
	secret  string
	prefix  string
}

func (m *Manager) pitrPoll() time.Duration {
	if m.cfg.PitrPoll > 0 {
		return m.cfg.PitrPoll
	}
	return 5 * time.Second
}

// restoreLimit bounds the replay: a restore that has not finished after this is failed.
const restoreLimit = 24 * time.Hour

// runRestore carries a restore through its phases; every failure ends it as failed.
func (m *Manager) runRestore(j *restoreJob) {
	ctx, cancel := context.WithTimeout(context.Background(), restoreLimit)
	defer cancel()
	os := m.store.Org(j.orgID)
	rs := &j.rs
	fail := func(err error) {
		msg := scrubValues(err.Error(), j.secret)
		m.cfg.Log.Warn("PITR restore failed", "org", j.orgID, "restore", rs.ID, "err", msg)
		rs.Status, rs.Error, rs.FinishedAt = store.PitrRestoreFailed, msg, m.cfg.Now().UTC()
		if uerr := os.UpdatePitrRestore(context.WithoutCancel(ctx), rs); uerr != nil {
			m.cfg.Log.Error("record restore", "restore", rs.ID, "err", uerr)
		}
	}
	set := func(status string) {
		rs.Status = status
		if err := os.UpdatePitrRestore(ctx, rs); err != nil {
			m.cfg.Log.Warn("record restore", "restore", rs.ID, "err", err)
		}
	}
	ns, err := os.Service(ctx, rs.NewServiceID)
	if err != nil {
		fail(fmt.Errorf("the new database service: %w", err))
		return
	}
	if j.walKeys != nil { // not a resumed restore: build the volume
		decKeys, err := m.allDecryptionKeysForService(ctx, j.orgID, rs.SourceServiceID)
		if err != nil {
			fail(fmt.Errorf("load backup decryption keys: %w", err))
			return
		}
		defer clearEncs(decKeys)
		volume := m.cfg.VolumeName(j.orgID, ns.ID, rs.NewEnvironmentID, "data")
		cmd := &agentpb.PitrRestorePrepare{Volume: volume,
			Labels:         map[string]string{"berth.managed": "1", "berth.org": j.orgID, "berth.service": ns.ID, "berth.env": rs.NewEnvironmentID},
			Target:         &agentpb.S3Target{Endpoint: j.target.Endpoint, Region: j.target.Region, Bucket: j.target.Bucket, AccessKey: j.target.AccessKey, SecretKey: j.secret},
			BaseKey:        j.base.ObjectKey, WalKeys: j.walKeys, TargetTime: FormatTarget(rs.TargetTime), DataSubdir: dataSubdir(ns),
			DecryptionKeys: decKeys}
		pctx, pcancel := context.WithTimeout(ctx, m.cfg.Timeout)
		res, err := m.agents.Send(pctx, rs.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PitrRestorePrepare{PitrRestorePrepare: cmd}})
		pcancel()
		if err == nil && !res.GetOk() {
			err = errors.New(res.GetError())
		}
		if err != nil {
			fail(fmt.Errorf("prepare the data volume: %w", err))
			return
		}
	}
	set(store.PitrRestoreDeploying)
	if deps, err := os.Deployments(ctx, ns.ID, rs.NewEnvironmentID, 1); err != nil {
		fail(err)
		return
	} else if len(deps) == 0 {
		d := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: ns.ID, EnvironmentID: rs.NewEnvironmentID, Trigger: "manual", Status: core.DeployQueued,
			CreatedBy: rs.CreatedBy, CreatedAt: m.cfg.Now().UTC()}
		if err := os.CreateDeployment(ctx, d); err != nil {
			fail(fmt.Errorf("queue the deployment: %w", err))
			return
		}
		if m.cfg.Kick != nil {
			m.cfg.Kick()
		}
	}
	inst, err := m.waitHealthy(ctx, os, ns, rs.NewEnvironmentID)
	if err != nil {
		fail(err)
		return
	}
	set(store.PitrRestoreReplaying)
	dbEnv, err := m.dbs.BackupCredentials(ctx, os, ns, rs.NewEnvironmentID)
	if err != nil {
		fail(errors.New("the new database has no credentials"))
		return
	}
	vals := dbEnvValues(dbEnv, j.secret)
	status := func(inst *core.Instance) (*agentpb.PitrRestoreResult, error) {
		res, err := m.sendPitr(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PitrRestoreFinish{PitrRestoreFinish: &agentpb.PitrRestoreFinish{
			Op: "status", ContainerId: inst.ContainerID, DbEnv: dbEnv}}}, vals)
		if err != nil {
			return nil, err
		}
		return res.GetPitrRestore(), nil
	}
	for {
		st, err := status(inst)
		if err == nil {
			if u := st.GetReplayedUntilUnix(); u > 0 {
				rs.ReplayedUntil = time.Unix(u, 0).UTC()
			}
			if st.GetDone() {
				break
			}
			_ = os.UpdatePitrRestore(ctx, rs)
		} else {
			// The container restarted or the node blinked: look for the instance again.
			m.cfg.Log.Info("restore status", "restore", rs.ID, "err", err)
			if inst2, werr := m.waitHealthy(ctx, os, ns, rs.NewEnvironmentID); werr == nil {
				inst = inst2
			}
		}
		select {
		case <-ctx.Done():
			fail(errors.New("the restore did not finish in time"))
			return
		case <-time.After(m.pitrPoll()):
		}
	}
	set(store.PitrRestoreFinalizing)
	// The password the service's variables hold is the one the role gets: the restored data had
	// the source's.
	if _, err := m.sendPitr(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_PitrRestoreFinish{PitrRestoreFinish: &agentpb.PitrRestoreFinish{
		Op: "finish", ContainerId: inst.ContainerID, DbEnv: dbEnv}}}, vals); err != nil {
		fail(fmt.Errorf("finish the restore: %w", err))
		return
	}
	rs.Status, rs.FinishedAt, rs.Error = store.PitrRestoreSucceeded, m.cfg.Now().UTC(), ""
	if err := os.UpdatePitrRestore(ctx, rs); err != nil {
		m.cfg.Log.Error("record restore", "restore", rs.ID, "err", err)
	}
	// The new database archives on its own, in its own prefix and on its own timeline, when the
	// source did.
	if src, err := os.PitrConfigOf(ctx, rs.SourceServiceID, rs.SourceEnvironmentID); err == nil && src.Enabled {
		if _, err := m.PitrEnable(ctx, j.orgID, ns.ID, PitrEnableInput{EnvironmentID: rs.NewEnvironmentID, WindowDays: src.WindowDays, By: rs.CreatedBy}); err != nil {
			m.cfg.Log.Warn("enable PITR on the restored database", "service", ns.ID, "err", err)
		}
	}
}

// waitHealthy waits for the new service's primary instance to be healthy, or for its
// deployment to fail.
func (m *Manager) waitHealthy(ctx context.Context, os store.OrgStore, ns *core.Service, envID string) (*core.Instance, error) {
	for {
		insts, err := os.ServiceInstances(ctx, ns.ID, envID)
		if err != nil {
			return nil, err
		}
		for i := range insts {
			in := &insts[i]
			if in.Member != databases.ProxyMember && in.State == core.InstanceHealthy && in.ContainerID != "" && in.NodeID != "" {
				return in, nil
			}
		}
		if _, err := m.newDeployment(ctx, os, ns, envID); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("the new database did not become healthy in time")
		case <-time.After(m.pitrPoll()):
		}
	}
}

// waitLive is waitHealthy for a restore that writes into the running database: a healthy
// container is not enough, because its deployment still prepares it for writes (it initiates
// MongoDB's replica set, for one, and until then there is no primary to restore into).
func (m *Manager) waitLive(ctx context.Context, os store.OrgStore, ns *core.Service, envID string) (*core.Instance, error) {
	for {
		live, err := m.newDeployment(ctx, os, ns, envID)
		if err != nil {
			return nil, err
		}
		if live {
			return m.waitHealthy(ctx, os, ns, envID)
		}
		select {
		case <-ctx.Done():
			return nil, errors.New("the new database did not become ready in time")
		case <-time.After(m.pitrPoll()):
		}
	}
}

// newDeployment reports whether the new service's deployment is live; an error if it failed.
func (m *Manager) newDeployment(ctx context.Context, os store.OrgStore, ns *core.Service, envID string) (live bool, err error) {
	deps, err := os.Deployments(ctx, ns.ID, envID, 1)
	if err != nil || len(deps) == 0 {
		return false, nil // asked again at the next poll
	}
	switch d := deps[0]; d.Status {
	case core.DeployFailed, core.DeployCancelled, core.DeployRolledBack:
		msg := d.Error
		if msg == "" {
			msg = string(d.Status)
		}
		return false, fmt.Errorf("the new database did not start: %s", msg)
	case core.DeployLive:
		return true, nil
	}
	return false, nil
}

// resumeRestores continues restores a restarted panel left unfinished. One that was still
// building its volume cannot be resumed (the volume may be half written): it is failed, and
// the new service can be deleted before restoring again.
func (m *Manager) resumeRestores(ctx context.Context) {
	rs, err := m.store.System().PitrRestoresRunning(ctx)
	if err != nil {
		m.cfg.Log.Warn("unfinished restores", "err", err)
		return
	}
	for i := range rs {
		r := rs[i]
		os := m.store.Org(r.OrgID)
		if r.Status == store.PitrRestorePreparing {
			r.Status, r.Error, r.FinishedAt = store.PitrRestoreFailed, "interrupted: the panel restarted while the data was being prepared; delete the new database and restore again", m.cfg.Now().UTC()
			_ = os.UpdatePitrRestore(ctx, &r)
			continue
		}
		t, secret, err := m.target(ctx, r.OrgID)
		if err != nil {
			r.Status, r.Error, r.FinishedAt = store.PitrRestoreFailed, "the backup target is gone", m.cfg.Now().UTC()
			_ = os.UpdatePitrRestore(ctx, &r)
			continue
		}
		job := &restoreJob{orgID: r.OrgID, rs: r, target: t, secret: secret}
		m.wg.Go(func() { m.runRestore(job) })
	}
}
