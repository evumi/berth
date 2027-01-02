package backups

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// DBRestoreInput is the request to restore a logical database backup into a brand-new database
// service (in-place overwrite of databases is never allowed).
type DBRestoreInput struct {
	Name         string `json:"name"`
	Version      string `json:"version,omitempty"`
	TargetNodeID string `json:"target_node_id,omitempty"`
	By           string `json:"-"`
}

// VolumeRestoreInput is the request to restore a volume backup either via Blue-Green volume
// generation swap (mode="in_place") or into a brand-new cloned service (mode="clone"),
// optionally onto a chosen healthy target node for cross-node disaster recovery.
type VolumeRestoreInput struct {
	Confirm        string `json:"confirm"`
	Mode           string `json:"mode"` // "in_place" | "clone"
	TargetNodeID   string `json:"target_node_id,omitempty"`
	NewServiceName string `json:"new_service_name,omitempty"`
	By             string `json:"-"`
}

// BackupRestoreView is the API representation of a backup restore job.
type BackupRestoreView struct {
	ID                  string     `json:"id"`
	BackupID            string     `json:"backup_id"`
	SourceServiceID     string     `json:"source_service_id"`
	SourceEnvironmentID string     `json:"source_environment_id"`
	TargetServiceID     string     `json:"target_service_id,omitempty"`
	TargetEnvironmentID string     `json:"target_environment_id,omitempty"`
	TargetNodeID        string     `json:"target_node_id,omitempty"`
	Kind                string     `json:"kind"` // database | volume_in_place | volume_clone
	Status              string     `json:"status"`
	PreviousGeneration  int        `json:"previous_generation,omitempty"`
	NewGeneration       int        `json:"new_generation,omitempty"`
	RestoredBytes       int64      `json:"restored_bytes,omitempty"`
	Error               string     `json:"error,omitempty"`
	CreatedBy           string     `json:"created_by,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	FinishedAt          *time.Time `json:"finished_at,omitempty"`
}

// BackupRestoreViewOf converts a store.BackupRestore into its API shape.
func BackupRestoreViewOf(r store.BackupRestore) BackupRestoreView {
	v := BackupRestoreView{
		ID:                  r.ID,
		BackupID:            r.BackupID,
		SourceServiceID:     r.SourceServiceID,
		SourceEnvironmentID: r.SourceEnvironmentID,
		TargetServiceID:     r.TargetServiceID,
		TargetEnvironmentID: r.TargetEnvironmentID,
		TargetNodeID:        r.TargetNodeID,
		Kind:                r.Kind,
		Status:              r.Status,
		PreviousGeneration:  r.PreviousGeneration,
		NewGeneration:       r.NewGeneration,
		RestoredBytes:       r.RestoredBytes,
		Error:               r.Error,
		CreatedBy:           r.CreatedBy,
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
	}
	if !r.FinishedAt.IsZero() {
		ts := r.FinishedAt
		v.FinishedAt = &ts
	}
	return v
}

// ListBackupRestores returns restore attempts for a backup belonging to (orgID, serviceID).
func (m *Manager) ListBackupRestores(ctx context.Context, orgID, serviceID, backupID string, limit int) ([]BackupRestoreView, error) {
	os := m.store.Org(orgID)
	bak, err := os.Backup(ctx, backupID)
	if err != nil {
		return nil, err
	}
	if bak.ServiceID != serviceID {
		return nil, fmt.Errorf("backup %s: %w", backupID, core.ErrNotFound)
	}
	rows, err := os.BackupRestores(ctx, serviceID, backupID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]BackupRestoreView, 0, len(rows))
	for _, r := range rows {
		out = append(out, BackupRestoreViewOf(r))
	}
	return out, nil
}

// GetBackupRestore returns a single restore record verified to belong to (orgID, serviceID, backupID).
func (m *Manager) GetBackupRestore(ctx context.Context, orgID, serviceID, backupID, restoreID string) (*BackupRestoreView, error) {
	os := m.store.Org(orgID)
	r, err := os.BackupRestore(ctx, restoreID)
	if err != nil {
		return nil, err
	}
	if r.SourceServiceID != serviceID || r.BackupID != backupID {
		return nil, fmt.Errorf("restore %s: %w", restoreID, core.ErrNotFound)
	}
	v := BackupRestoreViewOf(*r)
	return &v, nil
}

// RestoreDatabase creates a brand-new database service in the same project and restores a
// logical backup into it directly on the target node's agent (zero panel disk staging).
func (m *Manager) RestoreDatabase(ctx context.Context, orgID, serviceID, backupID string, in DBRestoreInput) (*BackupRestoreView, error) {
	os := m.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if !databases.IsDatabase(svc) || svc.Platform != "" {
		return nil, &InputError{Msg: "database restore is only available for user database services"}
	}
	bak, err := os.Backup(ctx, backupID)
	if err != nil {
		return nil, err
	}
	if bak.ServiceID != svc.ID {
		return nil, fmt.Errorf("backup %s: %w", backupID, core.ErrNotFound)
	}
	if bak.Status != store.BackupSucceeded {
		return nil, &InputError{Msg: "only succeeded backups can be restored"}
	}
	if bak.BackupType != "" && bak.BackupType != store.BackupTypeLogical {
		return nil, &InputError{Msg: "this backup is not a logical database backup"}
	}
	if bak.ObjectKey == "" {
		return nil, &InputError{Msg: "backup has no storage object key"}
	}

	srcEnv, err := m.environment(ctx, os, svc, bak.EnvironmentID)
	if err != nil {
		return nil, err
	}
	// Always target the project's production environment for the newly created standalone
	// database service (matching PitrRestore) so databases.Create applies opt.Credentials and
	// provisions dedicated credentials even when restoring from a preview/non-prod backup.
	targetEnv, err := m.environment(ctx, os, svc, "")
	if err != nil {
		return nil, err
	}
	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}

	var enc *agentpb.BackupEncryption
	if bak.Encryption != "" {
		// Derive the decryption subkey using the SOURCE service ID (the AAD bound at encryption time).
		enc, err = m.decryptionKeyForVersion(ctx, orgID, svc.ID, bak.KeyVersion)
		if err != nil {
			return nil, err
		}
	}
	cleanupEnc := true
	defer func() {
		if cleanupEnc {
			clearEnc(enc)
		}
	}()

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = fmt.Sprintf("%s-restore-%s", svc.Name, m.cfg.Now().UTC().Format("20060102-1504"))
	}
	if len(name) > 64 || slugOf(name) == "" {
		return nil, &InputError{Field: "name", Msg: "name must be 1-64 characters with at least one letter or digit"}
	}

	src := svc.Source
	src.DatabaseDataDir = ""
	if v := strings.TrimSpace(in.Version); v != "" {
		src.DatabaseVersion = v
		src.DatabaseCustomImage = false
		src.Image = ""
	}
	ns := &core.Service{
		Name:      name,
		Slug:      slugOf(name),
		ProjectID: svc.ProjectID,
		Resources: svc.Resources,
		Source:    src,
		Health:    svc.Health,
		Replicas:  1,
		CreatedAt: m.cfg.Now().UTC(),
	}
	ns.Defaults()
	ns.Volumes = []core.Volume{{Name: "data", SizeGB: databases.DataVolumeSize(svc)}}
	if err := databases.Normalize(ns); err != nil {
		var fe *databases.FieldError
		if errors.As(err, &fe) {
			return nil, &InputError{Field: fe.Field, Msg: fe.Message}
		}
		return nil, &InputError{Msg: err.Error()}
	}

	// Pick an online worker node (mandatory upfront for redis pre-start RDB restore; pins
	// locality for SQL/MongoDB too).
	targetNodeID, err := m.pickRestoreNode(ctx, os, svc, srcEnv.ID, in.TargetNodeID, true)
	if err != nil {
		return nil, err
	}

	// Fresh credentials with brand-new passwords, preserving PG/MySQL user & database names when
	// known so SQL dumps with OWNER/USE statements replay cleanly.
	var credsOpt *databases.Credentials
	if ns.Source.DatabaseKind != "libsql" && ns.Source.DatabaseKind != "redis" {
		c := databases.Generate(ns.Source.DatabaseKind)
		if srcCreds, serr := m.dbs.BackupCredentials(ctx, os, svc, srcEnv.ID); serr == nil {
			switch ns.Source.DatabaseKind {
			case "postgres":
				if u := srcCreds["PGUSER"]; u != "" {
					c.User = u
				}
				if d := srcCreds["PGDATABASE"]; d != "" {
					c.Database = d
				}
			case "mysql":
				if d := srcCreds["BERTH_DB_NAME"]; d != "" {
					c.Database = d
				}
			}
		}
		if ns.Source.DatabaseKind == "mongodb" {
			// Keep the source's naming: a MongoDB without the marker restores without it,
			// so the URL of the applications linked to the restored copy stays the same.
			d, derr := m.dbs.ApplicationDatabase(ctx, os, svc, srcEnv.ID)
			if derr != nil {
				return nil, derr
			}
			c.Database = d
		}
		credsOpt = &c
	}
	if ns.Source.DatabaseKind == "redis" {
		// The source's memory limit, or none: an automatic one could be below the restored data.
		c := databases.Generate("redis")
		if c.MaxMemory, err = m.dbs.RedisMaxMemory(ctx, os, svc, srcEnv.ID); err != nil {
			return nil, err
		}
		credsOpt = &c
	}

	now := m.cfg.Now().UTC()
	rec := &store.BackupRestore{
		ID:                  ids.New("rst"),
		BackupID:            bak.ID,
		SourceServiceID:     svc.ID,
		SourceEnvironmentID: srcEnv.ID,
		TargetEnvironmentID: targetEnv.ID,
		TargetNodeID:        targetNodeID,
		Kind:                store.RestoreKindDatabase,
		Status:              store.BackupRestorePreparing,
		CreatedBy:           in.By,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	err = m.store.Tx(ctx, func(tx store.Store) error {
		if m.cfg.Quota != nil {
			if err := m.cfg.Quota(ctx, orgID, ns); err != nil {
				return err
			}
		}
		if err := m.dbs.Create(ctx, tx, orgID, ns, databases.CreateOptions{Credentials: credsOpt, UpdatedBy: in.By}); err != nil {
			return err
		}
		tos := tx.Org(orgID)
		if ns.Source.DatabaseKind == "redis" {
			// The copy holds the keys of the source's other projects too.
			if err := tos.CopyForeignRedisIndexes(ctx, svc.ID, ns.ID); err != nil {
				return err
			}
		}
		if targetNodeID != "" {
			if err := tos.SetVolumeNode(ctx, ns.ID, targetEnv.ID, targetNodeID); err != nil {
				return err
			}
			if ns.Source.DatabaseKind == "redis" {
				if err := tos.PutDBMember(ctx, &core.DBMember{
					OrgID:         orgID,
					ServiceID:     ns.ID,
					EnvironmentID: targetEnv.ID,
					Ordinal:       0,
					NodeID:        targetNodeID,
					Role:          core.DBPrimary,
					CreatedAt:     now,
				}); err != nil {
					return err
				}
			}
		}
		rec.TargetServiceID = ns.ID
		return tos.CreateBackupRestore(ctx, rec)
	})
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, fmt.Errorf("a service named %q already exists in the project: %w", name, core.ErrConflict)
		}
		return nil, err
	}

	cleanupEnc = false
	bakCopy := *bak
	recCopy := *rec
	m.wg.Go(func() {
		defer clearEnc(enc)
		m.executeDBRestore(orgID, ns, targetEnv, &bakCopy, &recCopy, t, secret, enc)
	})
	v := BackupRestoreViewOf(*rec)
	return &v, nil
}

func (m *Manager) executeDBRestore(orgID string, ns *core.Service, env *core.Environment, bak *store.Backup, rec *store.BackupRestore, t *store.BackupTarget, secret string, enc *agentpb.BackupEncryption) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout+5*time.Minute)
	defer cancel()
	os := m.store.Org(orgID)

	fail := func(err error, extraVals ...string) {
		vals := append([]string{secret}, extraVals...)
		msg := scrubValues(err.Error(), vals...)
		if storageTransportError("upload to " + msg) {
			msg = CodeUnreachable + ": " + ErrUnreachable.Msg
		}
		m.cfg.Log.Warn("database backup restore failed", "org", orgID, "restore", rec.ID, "backup", bak.ID, "err", msg)
		now := m.cfg.Now().UTC()
		rec.Status, rec.Error, rec.UpdatedAt, rec.FinishedAt = store.BackupRestoreFailed, msg, now, now
		if uerr := os.UpdateBackupRestore(context.WithoutCancel(ctx), rec); uerr != nil {
			m.cfg.Log.Error("record backup restore failure", "restore", rec.ID, "err", uerr)
		}
	}
	setStatus := func(st string) {
		rec.Status = st
		rec.UpdatedAt = m.cfg.Now().UTC()
		if uerr := os.UpdateBackupRestore(ctx, rec); uerr != nil {
			m.cfg.Log.Warn("update backup restore status", "restore", rec.ID, "status", st, "err", uerr)
		}
	}

	kind := ns.Source.DatabaseKind
	s3Target := &agentpb.S3Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: t.AccessKey, SecretKey: secret}

	queueAndWait := func() (*core.Instance, error) {
		setStatus(store.BackupRestoreDeploying)
		d := &core.Deployment{
			ID:            ids.New(ids.Deployment),
			OrgID:         orgID,
			ProjectID:     ns.ProjectID,
			ServiceID:     ns.ID,
			EnvironmentID: env.ID,
			Trigger:       "manual",
			Status:        core.DeployQueued,
			CreatedBy:     rec.CreatedBy,
			CreatedAt:     m.cfg.Now().UTC(),
		}
		if err := os.CreateDeployment(ctx, d); err != nil {
			return nil, fmt.Errorf("queue deployment for restored database: %w", err)
		}
		if m.cfg.Kick != nil {
			m.cfg.Kick()
		}
		return m.waitLive(ctx, os, ns, env.ID)
	}

	if kind == "redis" {
		// Redis/Valkey: populate dump.rdb (+ appendonlydir manifest) into fresh volume BEFORE
		// container start, then deploy with fresh REDIS_PASSWORD.
		setStatus(store.BackupRestoreRestoring)
		volName := m.volumeNameGen(orgID, ns.ID, env.ID, "data", 0)
		cmd := &agentpb.RunRestore{
			Kind:           kind,
			VolumeName:     volName,
			VolumeLabels:   map[string]string{"berth.managed": "1", "berth.org": orgID, "berth.service": ns.ID, "berth.env": env.ID},
			ObjectKey:      bak.ObjectKey,
			ExpectedSha256: bak.SHA256,
			Target:         s3Target,
			Encryption:     enc,
		}
		res, err := m.agents.Send(ctx, rec.TargetNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunRestore{RunRestore: cmd}})
		if err == nil && !res.GetOk() {
			err = errors.New(res.GetError())
		}
		if err != nil {
			fail(fmt.Errorf("restore redis volume: %w", err))
			return
		}
		if rr := res.GetRestore(); rr != nil {
			rec.RestoredBytes = rr.GetAppliedBytes()
			if rec.RestoredBytes == 0 {
				rec.RestoredBytes = rr.GetDownloadedBytes()
			}
		}
		inst, err := queueAndWait()
		if err != nil {
			fail(err)
			return
		}
		if inst.NodeID != rec.TargetNodeID {
			fail(fmt.Errorf("restored redis started on node %s instead of pinned node %s", inst.NodeID, rec.TargetNodeID))
			return
		}
	} else {
		// PostgreSQL, MySQL, MongoDB, libSQL: start fresh empty database first, then stream
		// decrypted backup directly from S3 into the new container on its host agent.
		inst, err := queueAndWait()
		if err != nil {
			fail(err)
			return
		}
		rec.TargetNodeID = inst.NodeID
		dbEnv, err := m.dbs.RestoreCredentials(ctx, os, ns, env.ID)
		if err != nil {
			fail(errors.New("the restored database has no credentials"))
			return
		}
		vals := dbEnvValues(dbEnv, secret)
		setStatus(store.BackupRestoreRestoring)
		cmd := &agentpb.RunRestore{
			ContainerId:    inst.ContainerID,
			Kind:           kind,
			DbEnv:          dbEnv,
			ObjectKey:      bak.ObjectKey,
			ExpectedSha256: bak.SHA256,
			Target:         s3Target,
			Encryption:     enc,
		}
		res, err := m.agents.Send(ctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunRestore{RunRestore: cmd}})
		if err == nil && !res.GetOk() {
			err = errors.New(res.GetError())
		}
		if err != nil {
			fail(fmt.Errorf("restore %s backup: %w", kind, err), vals...)
			return
		}
		if rr := res.GetRestore(); rr != nil {
			rec.RestoredBytes = rr.GetAppliedBytes()
			if rec.RestoredBytes == 0 {
				rec.RestoredBytes = rr.GetDownloadedBytes()
			}
		}
	}

	now := m.cfg.Now().UTC()
	rec.Status, rec.Error, rec.UpdatedAt, rec.FinishedAt = store.BackupRestoreSucceeded, "", now, now
	if err := os.UpdateBackupRestore(ctx, rec); err != nil {
		m.cfg.Log.Error("record backup restore success", "restore", rec.ID, "err", err)
	}
}

// RestoreVolume restores an application volume backup either via Blue-Green volume generation
// swap ("in_place") or into a brand-new cloned service ("clone"), supporting cross-node DR.
func (m *Manager) RestoreVolume(ctx context.Context, orgID, serviceID, backupID string, in VolumeRestoreInput) (*BackupRestoreView, error) {
	os := m.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if !IsVolumeBackupService(svc) {
		return nil, &InputError{Msg: "volume restore is only available for services with named volumes"}
	}
	bak, err := os.Backup(ctx, backupID)
	if err != nil {
		return nil, err
	}
	if bak.ServiceID != svc.ID {
		return nil, fmt.Errorf("backup %s: %w", backupID, core.ErrNotFound)
	}
	if bak.Status != store.BackupSucceeded {
		return nil, &InputError{Msg: "only succeeded backups can be restored"}
	}
	if bak.BackupType != store.BackupTypeVolume {
		return nil, &InputError{Msg: "this backup is not a volume backup"}
	}
	if strings.TrimSpace(in.Confirm) != svc.Slug {
		return nil, &InputError{Field: "confirm", Msg: fmt.Sprintf("confirm must match the service slug %q", svc.Slug)}
	}

	manifest, err := parseVolumeManifest(bak)
	if err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(in.Mode)
	if mode == "" {
		mode = "in_place"
	}
	if mode != "in_place" && mode != "clone" {
		return nil, &InputError{Field: "mode", Msg: "mode must be in_place or clone"}
	}
	if mode == "in_place" && m.cfg.Lifecycle == nil {
		return nil, &InputError{Msg: "in-place volume swap is not configured on this panel"}
	}

	env, err := m.environment(ctx, os, svc, bak.EnvironmentID)
	if err != nil {
		return nil, err
	}
	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}

	var enc *agentpb.BackupEncryption
	if bak.Encryption != "" {
		enc, err = m.decryptionKeyForVersion(ctx, orgID, svc.ID, bak.KeyVersion)
		if err != nil {
			return nil, err
		}
	}
	cleanupEnc := true
	defer func() {
		if cleanupEnc {
			clearEnc(enc)
		}
	}()

	targetNodeID, err := m.pickRestoreNode(ctx, os, svc, env.ID, in.TargetNodeID, mode == "clone")
	if err != nil {
		return nil, err
	}

	now := m.cfg.Now().UTC()
	if mode == "in_place" {
		if err := m.checkInPlaceShareNode(ctx, os, svc, env.ID, targetNodeID); err != nil {
			return nil, err
		}
		// Prevent overlapping in-place restores and volume backups on the same service/env.
		bk := svc.ID + "|" + env.ID
		rk := "volrestore|" + bk
		m.mu.Lock()
		if m.running[rk] {
			m.mu.Unlock()
			return nil, fmt.Errorf("a volume restore for this service is already running: %w", core.ErrConflict)
		}
		if m.running[bk] {
			m.mu.Unlock()
			return nil, fmt.Errorf("a backup of this service is currently running: %w", core.ErrConflict)
		}
		m.running[rk] = true
		m.mu.Unlock()

		curGen, newGen, err := os.AllocateVolumeGeneration(ctx, svc.ID, env.ID)
		if err != nil {
			m.done(rk)
			return nil, err
		}

		rec := &store.BackupRestore{
			ID:                  ids.New("rst"),
			BackupID:            bak.ID,
			SourceServiceID:     svc.ID,
			SourceEnvironmentID: env.ID,
			TargetServiceID:     svc.ID,
			TargetEnvironmentID: env.ID,
			TargetNodeID:        targetNodeID,
			Kind:                store.RestoreKindVolumeInPlace,
			Status:              store.BackupRestoreRestoring,
			PreviousGeneration:  curGen,
			NewGeneration:       newGen,
			CreatedBy:           in.By,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if err := os.CreateBackupRestore(ctx, rec); err != nil {
			m.done(rk)
			return nil, err
		}
		cleanupEnc = false
		recCopy := *rec
		m.wg.Go(func() {
			defer m.done(rk)
			defer clearEnc(enc)
			m.executeVolumeRestoreInPlace(orgID, svc, env, manifest, &recCopy, t, secret, enc)
		})
		v := BackupRestoreViewOf(*rec)
		return &v, nil
	}

	// Clone / cross-node DR into a new service.
	name := strings.TrimSpace(in.NewServiceName)
	if name == "" {
		name = fmt.Sprintf("%s-restore-%s", svc.Name, now.Format("20060102-1504"))
	}
	if len(name) > 64 || slugOf(name) == "" {
		return nil, &InputError{Field: "new_service_name", Msg: "new_service_name must be 1-64 characters with at least one letter or digit"}
	}
	ns := &core.Service{
		Name:               name,
		Slug:               slugOf(name),
		ProjectID:          svc.ProjectID,
		Source:             svc.Source,
		Kind:               svc.Kind,
		Build:              cloneBuild(svc.Build),
		Port:               svc.Port,
		ExtraPorts:         slices.Clone(svc.ExtraPorts),
		Command:            slices.Clone(svc.Command),
		Entrypoint:         slices.Clone(svc.Entrypoint),
		User:               svc.User,
		Resources:          svc.Resources,
		Health:             svc.Health,
		Volumes:            append([]core.Volume(nil), svc.OwnVolumes()...),
		Replicas:           1,
		Strategy:           svc.Strategy,
		Stateful:           true,
		VolumeOverlap:      svc.VolumeOverlap,
		DuckDB:             cloneDuckDB(svc.DuckDB),
		InstanceAddressing: svc.InstanceAddressing,
		Public:             svc.Public,
		DrainSecs:          svc.DrainSecs,
		StopGrace:          svc.StopGrace,
		CreatedAt:          now,
	}
	ns.Defaults()

	rec := &store.BackupRestore{
		ID:                  ids.New("rst"),
		BackupID:            bak.ID,
		SourceServiceID:     svc.ID,
		SourceEnvironmentID: env.ID,
		TargetEnvironmentID: env.ID,
		TargetNodeID:        targetNodeID,
		Kind:                store.RestoreKindVolumeClone,
		Status:              store.BackupRestoreRestoring,
		CreatedBy:           in.By,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	err = m.store.Tx(ctx, func(tx store.Store) error {
		if m.cfg.Quota != nil {
			if err := m.cfg.Quota(ctx, orgID, ns); err != nil {
				return err
			}
		}
		tos := tx.Org(orgID)
		if err := tos.CreateService(ctx, ns); err != nil {
			return err
		}
		if err := tos.SetVolumeNode(ctx, ns.ID, env.ID, targetNodeID); err != nil {
			return err
		}
		rec.TargetServiceID = ns.ID
		return tos.CreateBackupRestore(ctx, rec)
	})
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, fmt.Errorf("a service named %q already exists in the project: %w", name, core.ErrConflict)
		}
		return nil, err
	}

	cleanupEnc = false
	recCopy := *rec
	m.wg.Go(func() {
		defer clearEnc(enc)
		m.executeVolumeRestoreClone(orgID, svc, ns, env, manifest, &recCopy, t, secret, enc)
	})
	v := BackupRestoreViewOf(*rec)
	return &v, nil
}

func (m *Manager) executeVolumeRestoreInPlace(orgID string, svc *core.Service, env *core.Environment, manifest *VolumeBackupManifest, rec *store.BackupRestore, t *store.BackupTarget, secret string, enc *agentpb.BackupEncryption) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout+10*time.Minute)
	defer cancel()
	os := m.store.Org(orgID)

	fail := func(err error) {
		msg := scrubValues(err.Error(), secret)
		m.cfg.Log.Warn("volume restore failed", "org", orgID, "restore", rec.ID, "service", svc.ID, "err", msg)
		now := m.cfg.Now().UTC()
		rec.Status, rec.Error, rec.UpdatedAt, rec.FinishedAt = store.BackupRestoreFailed, msg, now, now
		if uerr := os.UpdateBackupRestore(context.WithoutCancel(ctx), rec); uerr != nil {
			m.cfg.Log.Error("record volume restore failure", "restore", rec.ID, "err", uerr)
		}
	}

	// Step 1: Stream-download, decrypt, and verify SHA-256 of EVERY volume into brand-new
	// generation g(newGen) while the existing application keeps running undisturbed.
	entries := make([]*agentpb.VolumeRestoreEntry, 0, len(manifest.Volumes))
	for _, item := range manifest.Volumes {
		entries = append(entries, &agentpb.VolumeRestoreEntry{
			Name:           item.Name,
			DockerVolume:   m.volumeNameGen(orgID, svc.ID, env.ID, item.Name, rec.NewGeneration),
			ObjectKey:      item.ObjectKey,
			ExpectedSha256: item.SHA256,
		})
	}
	cmd := &agentpb.RunVolumeRestore{
		Volumes:    entries,
		Labels:     map[string]string{"berth.managed": "1", "berth.org": orgID, "berth.service": svc.ID, "berth.env": env.ID},
		Target:     &agentpb.S3Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: t.AccessKey, SecretKey: secret},
		Encryption: enc,
	}
	res, err := m.agents.Send(ctx, rec.TargetNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunVolumeRestore{RunVolumeRestore: cmd}})
	if err == nil && !res.GetOk() {
		err = errors.New(res.GetError())
	}
	if err != nil {
		fail(fmt.Errorf("restore generation %d volumes: %w", rec.NewGeneration, err))
		return
	}
	if vr := res.GetVolumeRestore(); vr != nil {
		rec.RestoredBytes = vr.GetTotalBytes()
	}

	// Step 2: Only after 100% of volumes are restored & SHA-256 verified, atomically swap the
	// active volume generation and restart the service (preserving previous gen for rollback).
	rec.Status = store.BackupRestoreSwitching
	rec.UpdatedAt = m.cfg.Now().UTC()
	_ = os.UpdateBackupRestore(ctx, rec)

	if err := m.cfg.Lifecycle.SwapVolumeGeneration(ctx, orgID, svc.ID, env.ID, rec.NewGeneration, rec.TargetNodeID, rec.CreatedBy); err != nil {
		fail(err)
		return
	}

	now := m.cfg.Now().UTC()
	rec.Status, rec.Error, rec.UpdatedAt, rec.FinishedAt = store.BackupRestoreSucceeded, "", now, now
	if err := os.UpdateBackupRestore(ctx, rec); err != nil {
		m.cfg.Log.Error("record volume restore success", "restore", rec.ID, "err", err)
	}
}

func (m *Manager) executeVolumeRestoreClone(orgID string, srcSvc, ns *core.Service, env *core.Environment, manifest *VolumeBackupManifest, rec *store.BackupRestore, t *store.BackupTarget, secret string, enc *agentpb.BackupEncryption) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout+10*time.Minute)
	defer cancel()
	os := m.store.Org(orgID)

	fail := func(err error) {
		msg := scrubValues(err.Error(), secret)
		m.cfg.Log.Warn("volume clone restore failed", "org", orgID, "restore", rec.ID, "service", ns.ID, "err", msg)
		now := m.cfg.Now().UTC()
		rec.Status, rec.Error, rec.UpdatedAt, rec.FinishedAt = store.BackupRestoreFailed, msg, now, now
		if uerr := os.UpdateBackupRestore(context.WithoutCancel(ctx), rec); uerr != nil {
			m.cfg.Log.Error("record volume clone restore failure", "restore", rec.ID, "err", uerr)
		}
	}

	entries := make([]*agentpb.VolumeRestoreEntry, 0, len(manifest.Volumes))
	for _, item := range manifest.Volumes {
		entries = append(entries, &agentpb.VolumeRestoreEntry{
			Name:           item.Name,
			DockerVolume:   m.volumeNameGen(orgID, ns.ID, env.ID, item.Name, 0),
			ObjectKey:      item.ObjectKey,
			ExpectedSha256: item.SHA256,
		})
	}
	cmd := &agentpb.RunVolumeRestore{
		Volumes:    entries,
		Labels:     map[string]string{"berth.managed": "1", "berth.org": orgID, "berth.service": ns.ID, "berth.env": env.ID},
		Target:     &agentpb.S3Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: t.AccessKey, SecretKey: secret},
		Encryption: enc,
	}
	res, err := m.agents.Send(ctx, rec.TargetNodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunVolumeRestore{RunVolumeRestore: cmd}})
	if err == nil && !res.GetOk() {
		err = errors.New(res.GetError())
	}
	if err != nil {
		fail(fmt.Errorf("restore cloned volumes: %w", err))
		return
	}
	if vr := res.GetVolumeRestore(); vr != nil {
		rec.RestoredBytes = vr.GetTotalBytes()
	}

	rec.Status = store.BackupRestoreDeploying
	rec.UpdatedAt = m.cfg.Now().UTC()
	_ = os.UpdateBackupRestore(ctx, rec)

	d := &core.Deployment{
		ID:            ids.New(ids.Deployment),
		OrgID:         orgID,
		ProjectID:     ns.ProjectID,
		ServiceID:     ns.ID,
		EnvironmentID: env.ID,
		Trigger:       "manual",
		Status:        core.DeployQueued,
		CreatedBy:     rec.CreatedBy,
		CreatedAt:     m.cfg.Now().UTC(),
	}
	if live, lerr := os.LiveDeployment(ctx, srcSvc.ID, env.ID); lerr == nil && live != nil && live.Image != "" {
		d.CommitSHA = live.CommitSHA
		d.CommitMessage = live.CommitMessage
	}
	if err := os.CreateDeployment(ctx, d); err != nil {
		fail(fmt.Errorf("queue deployment for cloned service: %w", err))
		return
	}
	if m.cfg.Kick != nil {
		m.cfg.Kick()
	}
	if _, err := m.waitHealthy(ctx, os, ns, env.ID); err != nil {
		fail(err)
		return
	}
	now := m.cfg.Now().UTC()
	rec.Status, rec.Error, rec.UpdatedAt, rec.FinishedAt = store.BackupRestoreSucceeded, "", now, now
	if err := os.UpdateBackupRestore(ctx, rec); err != nil {
		m.cfg.Log.Error("record volume clone restore success", "restore", rec.ID, "err", err)
	}
}

// pickRestoreNode selects and validates the online worker node that will receive the restored data.
// When requested is non-empty, that exact node must be online and schedulable. Otherwise it prefers
// the source service's volume node (if online); when allowFallback is true, it falls back to any
// online schedulable worker node.
func (m *Manager) pickRestoreNode(ctx context.Context, os store.OrgStore, svc *core.Service, envID, requested string, allowFallback bool) (string, error) {
	regionEligible := func(n *core.Node) bool {
		return len(svc.DeploymentRegions) == 0 || core.InRegions(n.Region, svc.DeploymentRegions) || n.Region != ""
	}
	if requested != "" {
		n, err := m.store.System().Node(ctx, requested)
		if err != nil {
			return "", &InputError{Field: "target_node_id", Msg: "target node not found"}
		}
		if !n.Worker || n.Cordoned || n.Status != core.NodeOnline || n.OfflineState != core.NodeInService {
			return "", &InputError{Field: "target_node_id", Msg: "target node is not an online, schedulable worker"}
		}
		if n.Ephemeral {
			return "", &InputError{Field: "target_node_id", Msg: "target node is a temporary cloud machine; the restored data would be deleted with it"}
		}
		if !regionEligible(n) {
			return "", &InputError{Field: "target_node_id", Msg: "target node has no region, and the service is restricted to deployment regions"}
		}
		return n.ID, nil
	}
	if insts, err := os.ServiceInstances(ctx, svc.ID, envID); err == nil {
		for _, i := range insts {
			if i.State == core.InstanceHealthy && i.NodeID != "" && m.online(ctx, i.NodeID) {
				return i.NodeID, nil
			}
		}
	}
	if pin, err := os.VolumeNode(ctx, svc.ID, envID); err == nil && pin != "" && m.online(ctx, pin) {
		return pin, nil
	}
	if !allowFallback {
		return "", &InputError{Field: "target_node_id", Msg: "the service's current volume node is offline; choose an online target_node_id for cross-node recovery"}
	}
	nodes, err := m.store.System().ListNodes(ctx)
	if err != nil {
		return "", err
	}
	for i := range nodes {
		n := &nodes[i]
		if n.Worker && !n.Cordoned && !n.Ephemeral && n.Status == core.NodeOnline && n.OfflineState == core.NodeInService && regionEligible(n) {
			return n.ID, nil
		}
	}
	return "", &InputError{Msg: "no online worker node is available for restore"}
}

// checkInPlaceShareNode enforces shared-volume co-location rules before an in-place volume
// restore pins or moves a service across nodes.
func (m *Manager) checkInPlaceShareNode(ctx context.Context, os store.OrgStore, svc *core.Service, envID, targetNodeID string) error {
	currentNode := func(serviceID string) (string, error) {
		pin, err := os.VolumeNode(ctx, serviceID, envID)
		if err != nil {
			return "", err
		}
		if pin != "" {
			return pin, nil
		}
		insts, err := os.ServiceInstances(ctx, serviceID, envID)
		if err != nil {
			return "", err
		}
		for _, i := range insts {
			if i.State == core.InstanceHealthy && i.NodeID != "" {
				return i.NodeID, nil
			}
		}
		return "", nil
	}
	if svc.SharesVolumes() {
		ownerPin, err := currentNode(svc.VolumeOwner())
		if err != nil {
			return err
		}
		if ownerPin == "" || targetNodeID != ownerPin {
			return &InputError{Field: "target_node_id", Msg: "in-place restore of a service that shares volumes must run on the shared volume owner's node; restore there or clone into a new service"}
		}
	}
	all, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	followers := core.VolumeFollowers(svc.ID, all)
	if len(followers) == 0 {
		return nil
	}
	prevPin, err := currentNode(svc.ID)
	if err != nil {
		return err
	}
	if prevPin == "" || targetNodeID == prevPin {
		return nil
	}
	for _, f := range followers {
		if f.HasOwnVolumes() {
			return &InputError{Field: "target_node_id", Msg: fmt.Sprintf("cannot restore onto another node: follower service %s has its own volumes pinned to %s; clone into a new service instead", f.Name, prevPin)}
		}
		ports, err := os.ServicePublicPorts(ctx, f.ID)
		if err != nil {
			return err
		}
		if dbexternal.HasDirectPorts(ports) {
			return &InputError{Field: "target_node_id", Msg: fmt.Sprintf("cannot restore onto another node: follower service %s uses direct public ports pinned to %s; clone into a new service instead", f.Name, prevPin)}
		}
	}
	return nil
}

func cloneBuild(b core.Build) core.Build {
	if b.Actions != nil {
		a := *b.Actions
		a.RunsOn.Labels = append([]string(nil), b.Actions.RunsOn.Labels...)
		b.Actions = &a
	}
	return b
}

func cloneDuckDB(d *core.DuckDB) *core.DuckDB {
	if d == nil {
		return nil
	}
	cp := *d
	if d.R2 != nil {
		r2 := *d.R2
		cp.R2 = &r2
	}
	return &cp
}
