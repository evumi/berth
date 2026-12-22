package backups

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// VolumeBackupManifest is stored in store.Backup.ManifestJSON for volume backups so restore
// and download know every volume object, its digest, and the settings used when captured.
type VolumeBackupManifest struct {
	ConsistencyMode string             `json:"consistency_mode"`
	ExcludeGlobs    []string           `json:"exclude_globs,omitempty"`
	Generation      int                `json:"generation"`
	NodeID          string             `json:"node_id"`
	Volumes         []VolumeBackupItem `json:"volumes"`
}

// VolumeBackupItem describes one archived named volume inside a VolumeBackupManifest.
type VolumeBackupItem struct {
	Name       string `json:"name"`
	MountPath  string `json:"mount_path"`
	VolumeName string `json:"volume_name"`
	ObjectKey  string `json:"object_key"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
}

// ServiceBackupSettingsInput is the PUT body for /services/{service}/backup-settings.
type ServiceBackupSettingsInput struct {
	ConsistencyMode string   `json:"consistency_mode"`
	ExcludeGlobs    []string `json:"exclude_globs"`
}

// BackupNodeOption is an online schedulable worker node selectable as a restore target.
type BackupNodeOption struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Region string `json:"region,omitempty"`
}

// ServiceBackupSettingsView is returned by GET /services/{service}/backup-settings.
type ServiceBackupSettingsView struct {
	ServiceID         string             `json:"service_id"`
	EnvironmentID     string             `json:"environment_id"`
	BackupType        string             `json:"backup_type"`
	ConsistencyMode   string             `json:"consistency_mode"`
	ExcludeGlobs      []string           `json:"exclude_globs"`
	VolumeGeneration  int                `json:"volume_generation"`
	VolumeNodeID      string             `json:"volume_node_id,omitempty"`
	Volumes           []core.Volume      `json:"volumes"`
	ScheduleHour      int                `json:"schedule_hour"`
	Schedule          ScheduleView       `json:"schedule"`
	TargetConfigured  bool               `json:"target_configured"`
	EncryptionEnabled bool               `json:"encryption_enabled"`
	EncryptionVersion int                `json:"encryption_key_version,omitempty"`
	AvailableNodes    []BackupNodeOption `json:"available_nodes"`
}

// IsBackupable reports whether svc supports logical database backups or named-volume backups.
func IsBackupable(svc *core.Service) bool {
	if svc == nil {
		return false
	}
	if databases.IsDatabase(svc) {
		return true
	}
	return svc.HasOwnVolumes() && svc.Platform == "" && svc.OwnerServiceID == ""
}

// IsVolumeBackupService reports whether svc is backed up via named-volume snapshots. Only its own
// volumes are: a volume it mounts from another service is that owner's to back up.
func IsVolumeBackupService(svc *core.Service) bool {
	return svc != nil && !databases.IsDatabase(svc) && svc.HasOwnVolumes() && svc.Platform == "" && svc.OwnerServiceID == ""
}

// GetServiceBackupSettings returns backup configuration, schedule, and volume state for svc.
func (m *Manager) GetServiceBackupSettings(ctx context.Context, orgID, serviceID, envID string) (*ServiceBackupSettingsView, error) {
	os := m.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if !IsBackupable(svc) {
		return nil, &InputError{Msg: "only database services or services with named volumes support backups"}
	}
	env, err := m.environment(ctx, os, svc, envID)
	if err != nil {
		return nil, err
	}
	v := &ServiceBackupSettingsView{
		ServiceID:       svc.ID,
		EnvironmentID:   env.ID,
		BackupType:      store.BackupTypeVolume,
		ConsistencyMode: store.BackupConsistencyOnline,
		ExcludeGlobs:    []string{},
		Volumes:         svc.OwnVolumes(),
		ScheduleHour:    -1,
		AvailableNodes:  []BackupNodeOption{},
	}
	if databases.IsDatabase(svc) {
		v.BackupType = store.BackupTypeLogical
	}
	if v.Volumes == nil {
		v.Volumes = []core.Volume{}
	}
	if st, err := os.ServiceBackupSettingsOf(ctx, svc.ID); err == nil {
		if st.ConsistencyMode != "" {
			v.ConsistencyMode = st.ConsistencyMode
		}
		if len(st.ExcludeGlobs) > 0 {
			v.ExcludeGlobs = append([]string(nil), st.ExcludeGlobs...)
		}
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if gen, err := os.VolumeGeneration(ctx, svc.ID, env.ID); err == nil {
		v.VolumeGeneration = gen
	} else {
		return nil, err
	}
	if pin, err := os.VolumeNode(ctx, svc.ID, env.ID); err == nil {
		v.VolumeNodeID = pin
	} else {
		return nil, err
	}
	if sc, err := os.BackupScheduleOf(ctx, svc.ID); err == nil {
		v.ScheduleHour = sc.Hour
		v.Schedule = ViewSchedule(Decode(sc.Hour, sc.Spec), m.cfg.Now())
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	} else {
		v.Schedule = ViewSchedule(Decode(-1, ""), m.cfg.Now())
	}
	if nodes, err := m.store.System().ListNodes(ctx); err == nil {
		for _, n := range nodes {
			if n.Worker && !n.Cordoned && !n.Ephemeral && n.Status == core.NodeOnline && n.OfflineState == core.NodeInService {
				name := n.Name
				if name == "" {
					name = n.ID
				}
				v.AvailableNodes = append(v.AvailableNodes, BackupNodeOption{ID: n.ID, Name: name, Region: n.Region})
			}
		}
	}
	if _, err := os.BackupTarget(ctx); err == nil {
		v.TargetConfigured = true
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if k, err := os.LatestOrgBackupKey(ctx); err == nil && k.Active {
		v.EncryptionEnabled = true
		v.EncryptionVersion = k.KeyVersion
	} else if err != nil && !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	return v, nil
}

// PutServiceBackupSettings validates and persists per-service volume backup settings.
func (m *Manager) PutServiceBackupSettings(ctx context.Context, orgID, serviceID string, in ServiceBackupSettingsInput) (*store.ServiceBackupSettings, error) {
	os := m.store.Org(orgID)
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if !IsBackupable(svc) {
		return nil, &InputError{Msg: "only database services or services with named volumes support backup settings"}
	}
	mode := strings.TrimSpace(in.ConsistencyMode)
	if mode == "" {
		mode = store.BackupConsistencyOnline
	}
	if mode != store.BackupConsistencyOnline && mode != store.BackupConsistencyQuiesce {
		return nil, &InputError{Field: "consistency_mode", Msg: "consistency_mode must be online or quiesce"}
	}
	globs := make([]string, 0, len(in.ExcludeGlobs))
	for _, g := range in.ExcludeGlobs {
		g = strings.TrimSpace(g)
		if g != "" {
			globs = append(globs, g)
		}
	}
	if err := volcopy.ValidateExcludeGlobs(globs); err != nil {
		return nil, &InputError{Field: "exclude_globs", Msg: err.Error()}
	}
	st := &store.ServiceBackupSettings{
		ServiceID:       svc.ID,
		ConsistencyMode: mode,
		ExcludeGlobs:    globs,
		UpdatedAt:       m.cfg.Now().UTC(),
	}
	if err := os.PutServiceBackupSettings(ctx, st); err != nil {
		return nil, err
	}
	return st, nil
}

// volumeNameGen builds the engine volume name for a service volume at generation gen.
func (m *Manager) volumeNameGen(orgID, serviceID, envID, name string, gen int) string {
	if m.cfg.VolumeNameGen != nil {
		return m.cfg.VolumeNameGen(orgID, serviceID, envID, name, gen)
	}
	if m.cfg.VolumeName != nil {
		base := m.cfg.VolumeName(orgID, serviceID, envID, name)
		if gen > 0 {
			return base + "-g" + strconv.Itoa(gen)
		}
		return base
	}
	base := "berth-" + strings.ToLower(orgID) + "-" + strings.ToLower(serviceID) + "-" + strings.ToLower(envID) + "-" + name
	if gen > 0 {
		return base + "-g" + strconv.Itoa(gen)
	}
	return base
}

func (m *Manager) runVolumeBackup(ctx context.Context, os store.OrgStore, svc *core.Service, opt RunOptions) (*store.Backup, error) {
	orgID := os.OrgID()
	env, err := m.environment(ctx, os, svc, opt.EnvironmentID)
	if err != nil {
		return nil, err
	}
	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}
	nodeID, err := m.volumeNodeOnline(ctx, os, svc, env.ID)
	if err != nil {
		return nil, err
	}
	mode := store.BackupConsistencyOnline
	var excludeGlobs []string
	if st, err := os.ServiceBackupSettingsOf(ctx, svc.ID); err == nil {
		if st.ConsistencyMode != "" {
			mode = st.ConsistencyMode
		}
		excludeGlobs = append([]string(nil), st.ExcludeGlobs...)
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if mode == store.BackupConsistencyQuiesce && m.cfg.Lifecycle == nil {
		return nil, &InputError{Msg: "quiesced volume backups are not configured on this panel"}
	}
	enc, err := m.encryptionForService(ctx, orgID, svc.ID)
	if err != nil {
		return nil, err
	}
	gen, err := os.VolumeGeneration(ctx, svc.ID, env.ID)
	if err != nil {
		clearEnc(enc)
		return nil, err
	}

	k := svc.ID + "|" + env.ID
	rk := "volrestore|" + k
	m.mu.Lock()
	if m.running[k] {
		m.mu.Unlock()
		clearEnc(enc)
		return nil, fmt.Errorf("a backup of this service is already running: %w", core.ErrConflict)
	}
	if m.running[rk] {
		m.mu.Unlock()
		clearEnc(enc)
		return nil, fmt.Errorf("a volume restore for this service is currently running: %w", core.ErrConflict)
	}
	m.running[k] = true
	m.mu.Unlock()

	now := m.cfg.Now().UTC()
	trigger := opt.Trigger
	if trigger == "" {
		trigger = "manual"
	}
	bakID := ids.New("bak")
	volPrefix := objectPrefix(t, orgID, svc.ID, env.ID) + "volumes/" + bakID + "/"
	suffix := ".tar.gz"
	encAlg := ""
	keyVer := 0
	if enc != nil {
		suffix = ".tar.gz.enc"
		encAlg = backupcrypto.Algorithm
		keyVer = int(enc.GetKeyVersion())
	}

	entries := make([]*agentpb.VolumeBackupEntry, 0, len(svc.Volumes))
	mountByName := make(map[string]string, len(svc.Volumes))
	dockerVolByName := make(map[string]string, len(svc.Volumes))
	for _, v := range svc.OwnVolumes() { // a shared volume is backed up with its owner
		mountByName[v.Name] = v.MountPath
		dv := m.volumeNameGen(orgID, svc.ID, env.ID, v.Name, gen)
		dockerVolByName[v.Name] = dv
		entries = append(entries, &agentpb.VolumeBackupEntry{
			Name:         v.Name,
			DockerVolume: dv,
			ObjectKey:    volPrefix + v.Name + suffix,
		})
	}

	b := &store.Backup{
		ID:            bakID,
		ServiceID:     svc.ID,
		EnvironmentID: env.ID,
		BackupType:    store.BackupTypeVolume,
		Status:        store.BackupRunning,
		Trigger:       trigger,
		ObjectKey:     volPrefix,
		Encryption:    encAlg,
		KeyVersion:    keyVer,
		CreatedBy:     opt.By,
		At:            now,
	}
	if err := os.CreateBackup(ctx, b); err != nil {
		m.done(k)
		clearEnc(enc)
		return nil, err
	}
	cmd := &agentpb.RunVolumeBackup{
		ConsistencyMode: mode,
		ExcludeGlobs:    excludeGlobs,
		Volumes:         entries,
		Target:          &agentpb.S3Target{Endpoint: t.Endpoint, Region: t.Region, Bucket: t.Bucket, AccessKey: t.AccessKey, SecretKey: secret},
		Encryption:      enc,
	}
	out := *b
	m.wg.Go(func() {
		defer m.done(k)
		defer clearEnc(enc)
		m.executeVolumeBackup(orgID, svc, env, nodeID, gen, mountByName, dockerVolByName, b, t, secret, cmd)
	})
	return &out, nil
}

// volumeNodeOnline locates the online node holding the service's volumes: prefers a live
// healthy instance's node, falling back to the persisted volume pin (allows backing up paused
// or dormant stateful services while their node is online).
func (m *Manager) volumeNodeOnline(ctx context.Context, os store.OrgStore, svc *core.Service, envID string) (string, error) {
	insts, err := os.ServiceInstances(ctx, svc.ID, envID)
	if err != nil {
		return "", err
	}
	for i := range insts {
		if insts[i].State == core.InstanceHealthy && insts[i].NodeID != "" && m.online(ctx, insts[i].NodeID) {
			return insts[i].NodeID, nil
		}
	}
	pin, err := os.VolumeNode(ctx, svc.ID, envID)
	if err != nil {
		return "", err
	}
	if pin != "" && m.online(ctx, pin) {
		return pin, nil
	}
	return "", &InputError{Msg: "the service's volumes are not on an online node; deploy it first"}
}

func (m *Manager) executeVolumeBackup(orgID string, svc *core.Service, env *core.Environment, nodeID string, gen int, mountByName, dockerVolByName map[string]string, b *store.Backup, t *store.BackupTarget, secret string, cmd *agentpb.RunVolumeBackup) {
	ctx, cancel := context.WithTimeout(context.Background(), m.cfg.Timeout+time.Minute)
	defer cancel()
	os := m.store.Org(orgID)

	var err error
	if cmd.GetConsistencyMode() == store.BackupConsistencyQuiesce {
		resume, qerr := m.cfg.Lifecycle.HoldQuiesce(ctx, orgID, svc.ID, env.ID, "quiesced volume backup "+b.ID)
		if qerr != nil {
			err = fmt.Errorf("quiesce service before volume backup: %w", qerr)
		} else {
			defer func() {
				if rerr := resume(context.Background()); rerr != nil {
					m.cfg.Log.Error("resume service after quiesced volume backup", "org", orgID, "service", svc.ID, "backup", b.ID, "err", rerr)
				}
			}()
		}
	}

	var res *agentpb.CommandResult
	if err == nil {
		res, err = m.agents.Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunVolumeBackup{RunVolumeBackup: cmd}})
		switch {
		case err != nil:
		case !res.GetOk():
			err = errors.New(res.GetError())
		case res.GetVolumeBackup() == nil:
			err = errors.New("the agent returned no volume backup result")
		}
	}

	b.FinishedAt = m.cfg.Now().UTC()
	if err != nil {
		b.Status, b.Error = store.BackupFailed, scrubValues(err.Error(), secret)
		if storageTransportError(b.Error) {
			m.cfg.Log.Warn("volume backup storage unreachable", "org", orgID, "service", svc.ID, "backup", b.ID, "err", b.Error)
			b.Error = CodeUnreachable + ": " + ErrUnreachable.Msg
		}
	} else {
		vr := res.GetVolumeBackup()
		manifest := VolumeBackupManifest{
			ConsistencyMode: cmd.GetConsistencyMode(),
			ExcludeGlobs:    cmd.GetExcludeGlobs(),
			Generation:      gen,
			NodeID:          nodeID,
			Volumes:         make([]VolumeBackupItem, 0, len(vr.GetItems())),
		}
		var total int64
		for _, item := range vr.GetItems() {
			total += item.GetSizeBytes()
			manifest.Volumes = append(manifest.Volumes, VolumeBackupItem{
				Name:       item.GetName(),
				MountPath:  mountByName[item.GetName()],
				VolumeName: dockerVolByName[item.GetName()],
				ObjectKey:  item.GetObjectKey(),
				SizeBytes:  item.GetSizeBytes(),
				SHA256:     item.GetSha256(),
			})
		}
		raw, merr := json.Marshal(manifest)
		if merr != nil {
			b.Status, b.Error = store.BackupFailed, "marshal volume backup manifest: "+merr.Error()
		} else {
			b.Status = store.BackupSucceeded
			b.SizeBytes = total
			b.ManifestJSON = string(raw)
			b.SHA256 = manifestDigest(manifest.Volumes)
			if vr.GetEncryption() != "" {
				b.Encryption = vr.GetEncryption()
				b.KeyVersion = int(vr.GetKeyVersion())
			}
		}
	}
	if uerr := os.UpdateBackup(ctx, b); uerr != nil {
		m.cfg.Log.Error("record volume backup", "backup", b.ID, "err", uerr)
	}
	if b.Status != store.BackupSucceeded {
		m.cfg.Log.Warn("volume backup failed", "org", orgID, "service", svc.ID, "backup", b.ID, "err", b.Error)
		if m.notify != nil {
			project := ""
			if p, perr := os.Project(ctx, svc.ProjectID); perr == nil {
				project = p.Name
			}
			m.notify(notify.Event{Kind: notify.BackupFailed, OrgID: orgID, Project: project, Service: svc.Name, ServiceID: svc.ID,
				Environment: env.Name, Detail: b.Error})
		}
		return
	}
	if rerr := m.retain(ctx, orgID, svc.ID, env, t, secret); rerr != nil {
		m.cfg.Log.Warn("volume backup retention", "org", orgID, "service", svc.ID, "err", rerr)
	}
}

func manifestDigest(vols []VolumeBackupItem) string {
	if len(vols) == 1 {
		return vols[0].SHA256
	}
	sorted := append([]VolumeBackupItem(nil), vols...)
	slices.SortFunc(sorted, func(a, b VolumeBackupItem) int { return strings.Compare(a.Name, b.Name) })
	h := sha256.New()
	for _, v := range sorted {
		fmt.Fprintf(h, "%s:%s\n", v.Name, v.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func parseVolumeManifest(b *store.Backup) (*VolumeBackupManifest, error) {
	if b.ManifestJSON == "" {
		return nil, &InputError{Msg: "volume backup manifest is missing"}
	}
	var m VolumeBackupManifest
	if err := json.Unmarshal([]byte(b.ManifestJSON), &m); err != nil {
		return nil, &InputError{Msg: "volume backup manifest is unreadable"}
	}
	if len(m.Volumes) == 0 {
		return nil, &InputError{Msg: "volume backup contains no volumes"}
	}
	return &m, nil
}
