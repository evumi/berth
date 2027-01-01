package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func cloneSandbox(sb *core.Sandbox) *core.Sandbox {
	if sb == nil {
		return nil
	}
	c := *sb
	if len(sb.EnvCiphertext) > 0 {
		c.EnvCiphertext = append([]byte(nil), sb.EnvCiphertext...)
	}
	if len(sb.EnvNonce) > 0 {
		c.EnvNonce = append([]byte(nil), sb.EnvNonce...)
	}
	if sb.EnvMeta != nil {
		c.EnvMeta = slices.Clone(sb.EnvMeta)
	}
	if len(sb.EgressSecretsCiphertext) > 0 {
		c.EgressSecretsCiphertext = append([]byte(nil), sb.EgressSecretsCiphertext...)
	}
	if len(sb.EgressSecretsNonce) > 0 {
		c.EgressSecretsNonce = append([]byte(nil), sb.EgressSecretsNonce...)
	}
	if sb.Startup != nil {
		st := *sb.Startup
		st.Argv, st.Env = slices.Clone(st.Argv), slices.Clone(st.Env)
		c.Startup = &st
	}
	c.StartupEnvCiphertext = slices.Clone(sb.StartupEnvCiphertext)
	c.StartupEnvNonce = slices.Clone(sb.StartupEnvNonce)
	if sb.EgressSecretsMeta != nil {
		c.EgressSecretsMeta = slices.Clone(sb.EgressSecretsMeta)
	}
	if sb.EgressAllowlist != nil {
		c.EgressAllowlist = slices.Clone(sb.EgressAllowlist)
	}
	if sb.PreviewPorts != nil {
		c.PreviewPorts = slices.Clone(sb.PreviewPorts)
	}
	return &c
}

func cloneSandboxSnapshot(sn *core.SandboxSnapshot) *core.SandboxSnapshot {
	if sn == nil {
		return nil
	}
	c := *sn
	return &c
}

func (o *orgStore) CreateSandbox(ctx context.Context, sb *core.Sandbox) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	if sb.ProjectID != "" {
		p, ok := o.s.projects[sb.ProjectID]
		if !ok || p.OrgID != o.org {
			return notFound("project", sb.ProjectID)
		}
		if p.Deleting {
			return fmt.Errorf("project %s is being deleted: %w", sb.ProjectID, core.ErrConflict)
		}
	}
	if sb.FromSnapshotID != "" {
		sn, ok := o.s.sandboxSnapshots[sb.FromSnapshotID]
		if !ok || sn.OrgID != o.org {
			return notFound("sandbox snapshot", sb.FromSnapshotID)
		}
	}
	if sb.RegistryCredentialID != "" {
		if _, err := o.regCredLocked(sb.RegistryCredentialID); err != nil {
			return err
		}
	}
	if o.s.sandboxes == nil {
		o.s.sandboxes = map[string]*core.Sandbox{}
	}
	if _, exists := o.s.sandboxes[sb.ID]; exists {
		return core.ErrConflict
	}
	c := cloneSandbox(sb)
	c.OrgID = o.org
	if c.EnvMeta == nil {
		c.EnvMeta = []core.SandboxEnvMeta{}
	}
	if c.StorageMode == "" {
		c.StorageMode = core.SandboxStorageTmpfs
	}
	if c.WorkspaceMode == "" {
		c.WorkspaceMode = core.SandboxWorkspaceWrite
	}
	if c.LifecycleMode == "" {
		c.LifecycleMode = core.SandboxLifecycleEphemeral
	}
	if c.IdleAction == "" {
		c.IdleAction = core.SandboxIdleKill
	}
	if c.TokenEpoch <= 0 {
		c.TokenEpoch = 1
	}
	if c.CheckpointState == "" {
		c.CheckpointState = core.SandboxCheckpointNone
	}
	o.s.sandboxes[c.ID] = c
	return nil
}

func (o *orgStore) Sandbox(ctx context.Context, id string) (*core.Sandbox, error) {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return nil, notFound("sandbox", id)
	}
	return cloneSandbox(sb), nil
}

func (o *orgStore) Sandboxes(ctx context.Context, status, nodeID string, limit int) ([]core.Sandbox, error) {
	return o.SandboxesFiltered(ctx, store.SandboxFilter{Status: status, NodeID: nodeID, Limit: limit})
}

func (o *orgStore) SandboxesFiltered(ctx context.Context, f store.SandboxFilter) ([]core.Sandbox, error) {
	defer o.lock()()
	out := make([]core.Sandbox, 0)
	for _, sb := range o.s.sandboxes {
		if sb.OrgID != o.org {
			continue
		}
		if f.Status != "" && string(sb.Status) != f.Status {
			continue
		}
		if f.NodeID != "" && sb.NodeID != f.NodeID {
			continue
		}
		if f.ProjectID != "" && sb.ProjectID != f.ProjectID {
			continue
		}
		if f.ExternalUserID != "" && sb.ExternalUserID != f.ExternalUserID {
			continue
		}
		out = append(out, *cloneSandbox(sb))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (o *orgStore) UpdateSandboxRunning(ctx context.Context, id, nodeID, containerID string, expiresAt time.Time) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org || !sb.IsActive() {
		return notFound("sandbox", id)
	}
	sb.Status = core.SandboxRunning
	if nodeID != "" {
		sb.NodeID = nodeID
	}
	sb.ContainerID = containerID
	if !expiresAt.IsZero() {
		if !sb.HardExpiresAt.IsZero() && expiresAt.After(sb.HardExpiresAt) {
			expiresAt = sb.HardExpiresAt
		}
		sb.ExpiresAt = expiresAt
	}
	sb.Error = ""
	return nil
}

func (o *orgStore) UpdateSandboxState(ctx context.Context, id string, status core.SandboxStatus, containerID, errMsg string, stoppedAt time.Time) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	sb.Status = status
	if containerID != "" {
		sb.ContainerID = containerID
	}
	sb.Error = errMsg
	if !stoppedAt.IsZero() {
		sb.StoppedAt = stoppedAt
	}
	return nil
}

func (o *orgStore) SetSandboxHardExpiresAt(ctx context.Context, id string, hardExpiresAt time.Time) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	sb.HardExpiresAt = hardExpiresAt
	return nil
}

func (o *orgStore) TouchSandbox(ctx context.Context, id string, lastActivity, expiresAt time.Time, idleTimeoutSec int) (*core.Sandbox, error) {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org || !sb.IsActive() {
		return nil, notFound("sandbox", id)
	}
	if lastActivity.IsZero() {
		lastActivity = time.Now().UTC()
	}
	if sb.LastActivityAt.IsZero() || lastActivity.After(sb.LastActivityAt) {
		sb.LastActivityAt = lastActivity
	}
	if idleTimeoutSec > 0 {
		sb.IdleTimeoutSeconds = idleTimeoutSec
		if !expiresAt.IsZero() {
			if !sb.HardExpiresAt.IsZero() && expiresAt.After(sb.HardExpiresAt) {
				expiresAt = sb.HardExpiresAt
			}
			sb.ExpiresAt = expiresAt
		}
	} else {
		var cand time.Time
		if sb.IdleTimeoutSeconds > 0 && !sb.LastActivityAt.IsZero() {
			cand = sb.LastActivityAt.Add(time.Duration(sb.IdleTimeoutSeconds) * time.Second)
		}
		if !expiresAt.IsZero() && expiresAt.After(cand) {
			cand = expiresAt
		}
		if !cand.IsZero() {
			if !sb.HardExpiresAt.IsZero() && cand.After(sb.HardExpiresAt) {
				cand = sb.HardExpiresAt
			}
			if sb.ExpiresAt.IsZero() || cand.After(sb.ExpiresAt) {
				sb.ExpiresAt = cand
			}
		}
	}
	return cloneSandbox(sb), nil
}

func (o *orgStore) UpdateSandboxPreviewPorts(ctx context.Context, id string, ports []core.SandboxPreviewPort) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	if len(ports) > 0 && sb.Status != core.SandboxRunning {
		return notFound("sandbox", id)
	}
	sb.PreviewPorts = slices.Clone(ports)
	return nil
}

func (o *orgStore) ClearSandboxSecrets(ctx context.Context, id string) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	sb.EnvCiphertext = nil
	sb.EnvNonce = nil
	sb.EgressSecretsCiphertext = nil
	sb.EgressSecretsNonce = nil
	sb.StartupEnvCiphertext = nil
	sb.StartupEnvNonce = nil
	return nil
}

func (o *orgStore) ReleaseSandboxVolume(ctx context.Context, id string, final core.SandboxStatus, reason string, at, _ time.Time) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	sb.VolumeName, sb.Status, sb.Error, sb.StoppedAt = "", final, reason, at
	sb.EnvCiphertext, sb.EnvNonce, sb.EgressSecretsCiphertext, sb.EgressSecretsNonce = nil, nil, nil, nil
	sb.StartupEnvCiphertext, sb.StartupEnvNonce = nil, nil
	return nil
}

// The deploy tests never reconnect a node with a removal pending, so none is recorded.
func (o *orgStore) FinishSandboxRemoval(context.Context, string) error { return nil }
func (y *system) ClaimSandboxRemovals(context.Context, time.Time, time.Time, int) ([]core.SandboxRef, error) {
	return nil, nil
}
func (y *system) SandboxRemovalsByNode(context.Context, string) ([]core.SandboxRef, error) {
	return nil, nil
}

func (o *orgStore) UpdateSandboxImage(ctx context.Context, id, template, image, registryCredentialID string) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org || sb.Status != core.SandboxStopped || sb.StorageMode != core.SandboxStorageVolume || sb.VolumeName == "" {
		return notFound("sandbox", id)
	}
	sb.Template, sb.Image, sb.RegistryCredentialID = template, image, registryCredentialID
	return nil
}

func (o *orgStore) UpdateSandboxCheckpoint(ctx context.Context, id string, state core.SandboxCheckpointState, checkpointID, checkpointKey string, sizeBytes int64, cpuSig string) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	if state == "" {
		state = core.SandboxCheckpointNone
	}
	sb.CheckpointState = state
	sb.CheckpointID = checkpointID
	sb.CheckpointKey = checkpointKey
	sb.CheckpointSizeBytes = sizeBytes
	sb.CheckpointCPUSig = cpuSig
	return nil
}

func (o *orgStore) BumpSandboxTokenEpoch(ctx context.Context, id string) (int, error) {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return 0, notFound("sandbox", id)
	}
	if sb.TokenEpoch <= 0 {
		sb.TokenEpoch = 1
	}
	sb.TokenEpoch++
	return sb.TokenEpoch, nil
}

func (o *orgStore) UpdateSandboxMeteredAt(ctx context.Context, id string, at time.Time) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	if at.After(sb.LastMeteredAt) {
		sb.LastMeteredAt = at.UTC()
	}
	return nil
}

func (o *orgStore) RetainedSandboxUsage(ctx context.Context) (pausedCount int, storageMB int64, err error) {
	defer o.lock()()
	var ckptBytes int64
	for _, sb := range o.s.sandboxes {
		if sb.OrgID != o.org {
			continue
		}
		if sb.Status == core.SandboxPaused || sb.Status == core.SandboxPausing {
			pausedCount++
		}
		if sb.Status != core.SandboxExpired && sb.Status != core.SandboxFailed {
			if sb.StorageMode == core.SandboxStorageVolume {
				storageMB += int64(sb.DiskMB)
			}
			if sb.CheckpointState != "" && sb.CheckpointState != core.SandboxCheckpointNone {
				ckptBytes += sb.CheckpointSizeBytes
			}
		}
	}
	storageMB += (ckptBytes + (1 << 20) - 1) >> 20
	return pausedCount, storageMB, nil
}

func (o *orgStore) InsertSandboxUsageSlice(ctx context.Context, slice *core.SandboxUsageSlice) (bool, error) {
	defer o.lock()()
	if slice == nil || slice.SandboxID == "" || slice.WindowStart.IsZero() {
		return false, core.ErrInvalid
	}
	if o.s.sandboxUsageSlices == nil {
		o.s.sandboxUsageSlices = map[string]*core.SandboxUsageSlice{}
	}
	win := slice.WindowStart.UTC().Truncate(time.Second)
	k := fmt.Sprintf("%s|%d", slice.SandboxID, win.UnixNano())
	if _, exists := o.s.sandboxUsageSlices[k]; exists {
		return false, nil
	}
	cp := *slice
	cp.OrgID = o.org
	cp.WindowStart = win
	if cp.StorageMode == "" {
		cp.StorageMode = core.SandboxStorageTmpfs
	}
	o.s.sandboxUsageSlices[k] = &cp
	return true, nil
}

func (o *orgStore) QuerySandboxUsage(ctx context.Context, q store.SandboxUsageQuery) ([]core.SandboxUsageBucket, error) {
	defer o.lock()()
	gran := q.Granularity
	if gran == "" {
		gran = "day"
	}
	groupBy := q.GroupBy
	if groupBy == "" {
		groupBy = "org"
	}
	agg := map[string]*core.SandboxUsageBucket{}
	for _, sl := range o.s.sandboxUsageSlices {
		if sl.OrgID != o.org {
			continue
		}
		if !q.From.IsZero() && sl.WindowStart.Before(q.From.UTC()) {
			continue
		}
		if !q.To.IsZero() && sl.WindowStart.After(q.To.UTC()) {
			continue
		}
		if q.ProjectID != "" && sl.ProjectID != q.ProjectID {
			continue
		}
		if q.ExternalUserID != "" && sl.ExternalUserID != q.ExternalUserID {
			continue
		}
		if q.Template != "" && sl.Template != q.Template {
			continue
		}
		var bkt string
		switch gran {
		case "hour":
			bkt = sl.WindowStart.UTC().Truncate(time.Hour).Format("2006-01-02T15:00:00Z")
		case "day":
			bkt = sl.WindowStart.UTC().Format("2006-01-02")
		default:
			return nil, core.ErrInvalid
		}
		var dim string
		switch groupBy {
		case "org":
		case "project":
			dim = sl.ProjectID
		case "external_user":
			dim = sl.ExternalUserID
		case "template":
			dim = sl.Template
		case "sandbox":
			dim = sl.SandboxID
		default:
			return nil, core.ErrInvalid
		}
		key := bkt + "|" + dim
		row := agg[key]
		if row == nil {
			row = &core.SandboxUsageBucket{Bucket: bkt}
			switch groupBy {
			case "project":
				row.ProjectID = dim
			case "external_user":
				row.ExternalUserID = dim
			case "template":
				row.Template = dim
			case "sandbox":
				row.SandboxID = dim
			}
			agg[key] = row
		}
		switch sl.State {
		case core.SandboxPaused, core.SandboxPausing:
			row.PausedSeconds += sl.DurationSeconds
		case core.SandboxStopped:
			row.StoppedSeconds += sl.DurationSeconds
		default:
			row.ActiveSeconds += sl.DurationSeconds
		}
		row.VCPUSeconds += sl.VCPUSeconds
		row.CPUCoreSeconds += sl.CPUCoreSeconds
		row.MemoryGiBSeconds += sl.MemoryGiBSeconds
		row.StorageGiBHours += sl.StorageGiBSeconds / 3600.0
		row.NetRxBytes += sl.NetRxBytes
		row.NetTxBytes += sl.NetTxBytes
		row.DataRxBytes += sl.DataRxBytes
		row.DataTxBytes += sl.DataTxBytes
		row.ExecCount += sl.ExecCount
	}
	keys := make([]string, 0, len(agg))
	for k := range agg {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]core.SandboxUsageBucket, 0, len(keys))
	for _, k := range keys {
		out = append(out, *agg[k])
	}
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (o *orgStore) ListSandboxUsageSlices(ctx context.Context, q store.SandboxUsageQuery) ([]core.SandboxUsageSlice, error) {
	defer o.lock()()
	out := []core.SandboxUsageSlice{}
	for _, sl := range o.s.sandboxUsageSlices {
		if sl.OrgID != o.org {
			continue
		}
		if !q.From.IsZero() && sl.WindowStart.Before(q.From.UTC()) {
			continue
		}
		if !q.To.IsZero() && sl.WindowStart.After(q.To.UTC()) {
			continue
		}
		if q.ProjectID != "" && sl.ProjectID != q.ProjectID {
			continue
		}
		if q.ExternalUserID != "" && sl.ExternalUserID != q.ExternalUserID {
			continue
		}
		if q.Template != "" && sl.Template != q.Template {
			continue
		}
		out = append(out, *sl)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].WindowStart.Equal(out[j].WindowStart) {
			return out[i].WindowStart.Before(out[j].WindowStart)
		}
		return out[i].SandboxID < out[j].SandboxID
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func (o *orgStore) DeleteSandbox(ctx context.Context, id string) error {
	defer o.lock()()
	sb, ok := o.s.sandboxes[id]
	if !ok || sb.OrgID != o.org {
		return notFound("sandbox", id)
	}
	delete(o.s.sandboxes, id)
	return nil
}

func (o *orgStore) ActiveSandboxUsage(ctx context.Context) (count, cpuMilli, memoryMB int, err error) {
	defer o.lock()()
	for _, sb := range o.s.sandboxes {
		if sb.OrgID != o.org || !sb.IsActive() {
			continue
		}
		count++
		cpuMilli += sb.CPUMilli
		memoryMB += sb.MemoryMB
	}
	return count, cpuMilli, memoryMB, nil
}

func (o *orgStore) CreateSandboxSnapshot(ctx context.Context, snap *core.SandboxSnapshot) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	if snap.SandboxID != "" {
		sb, ok := o.s.sandboxes[snap.SandboxID]
		if !ok || sb.OrgID != o.org {
			return notFound("sandbox", snap.SandboxID)
		}
	}
	if o.s.sandboxSnapshots == nil {
		o.s.sandboxSnapshots = map[string]*core.SandboxSnapshot{}
	}
	if _, exists := o.s.sandboxSnapshots[snap.ID]; exists {
		return core.ErrConflict
	}
	c := cloneSandboxSnapshot(snap)
	c.OrgID = o.org
	o.s.sandboxSnapshots[c.ID] = c
	return nil
}

func (o *orgStore) SandboxSnapshot(ctx context.Context, id string) (*core.SandboxSnapshot, error) {
	defer o.lock()()
	sn, ok := o.s.sandboxSnapshots[id]
	if !ok || sn.OrgID != o.org {
		return nil, notFound("sandbox snapshot", id)
	}
	return cloneSandboxSnapshot(sn), nil
}

func (o *orgStore) SandboxSnapshots(ctx context.Context) ([]core.SandboxSnapshot, error) {
	defer o.lock()()
	out := make([]core.SandboxSnapshot, 0)
	for _, sn := range o.s.sandboxSnapshots {
		if sn.OrgID != o.org {
			continue
		}
		out = append(out, *cloneSandboxSnapshot(sn))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (o *orgStore) DeleteSandboxSnapshot(ctx context.Context, id string) error {
	defer o.lock()()
	sn, ok := o.s.sandboxSnapshots[id]
	if !ok || sn.OrgID != o.org {
		return notFound("sandbox snapshot", id)
	}
	delete(o.s.sandboxSnapshots, id)
	return nil
}

func cloneSandboxTemplate(t *core.CustomSandboxTemplate) *core.CustomSandboxTemplate {
	if t == nil {
		return nil
	}
	cp := *t
	cp.EgressAllowlist = append([]string(nil), t.EgressAllowlist...)
	cp.EnvCiphertext = append([]byte(nil), t.EnvCiphertext...)
	cp.EnvNonce = append([]byte(nil), t.EnvNonce...)
	cp.EnvMeta = append([]core.SandboxEnvMeta(nil), t.EnvMeta...)
	return &cp
}

func (o *orgStore) CreateSandboxTemplate(ctx context.Context, tpl *core.CustomSandboxTemplate) error {
	defer o.lock()()
	if _, ok := o.s.orgs[o.org]; !ok {
		return notFound("org", o.org)
	}
	if tpl.RegistryCredentialID != "" {
		if _, err := o.regCredLocked(tpl.RegistryCredentialID); err != nil {
			return err
		}
	}
	if o.s.sandboxTemplates == nil {
		o.s.sandboxTemplates = map[string]*core.CustomSandboxTemplate{}
	}
	if _, exists := o.s.sandboxTemplates[tpl.ID]; exists {
		return core.ErrConflict
	}
	orgCount := 0
	for _, existing := range o.s.sandboxTemplates {
		if existing.OrgID != o.org {
			continue
		}
		orgCount++
		if strings.EqualFold(existing.Name, tpl.Name) {
			return core.ErrConflict
		}
	}
	if orgCount >= core.MaxCustomSandboxTemplatesPerOrg {
		return fmt.Errorf("at most %d custom sandbox templates per organization: %w", core.MaxCustomSandboxTemplatesPerOrg, core.ErrQuotaExceeded)
	}
	c := cloneSandboxTemplate(tpl)
	c.OrgID = o.org
	o.s.sandboxTemplates[c.ID] = c
	return nil
}

func (o *orgStore) SandboxTemplate(ctx context.Context, id string) (*core.CustomSandboxTemplate, error) {
	defer o.lock()()
	tpl, ok := o.s.sandboxTemplates[id]
	if !ok || tpl.OrgID != o.org {
		return nil, notFound("sandbox template", id)
	}
	return cloneSandboxTemplate(tpl), nil
}

func (o *orgStore) SandboxTemplates(ctx context.Context) ([]core.CustomSandboxTemplate, error) {
	defer o.lock()()
	out := make([]core.CustomSandboxTemplate, 0)
	for _, tpl := range o.s.sandboxTemplates {
		if tpl.OrgID != o.org {
			continue
		}
		out = append(out, *cloneSandboxTemplate(tpl))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (o *orgStore) UpdateSandboxTemplate(ctx context.Context, tpl *core.CustomSandboxTemplate) error {
	defer o.lock()()
	cur, ok := o.s.sandboxTemplates[tpl.ID]
	if !ok || cur.OrgID != o.org {
		return notFound("sandbox template", tpl.ID)
	}
	if tpl.RegistryCredentialID != "" {
		if _, err := o.regCredLocked(tpl.RegistryCredentialID); err != nil {
			return err
		}
	}
	for _, existing := range o.s.sandboxTemplates {
		if existing.OrgID == o.org && existing.ID != tpl.ID && strings.EqualFold(existing.Name, tpl.Name) {
			return core.ErrConflict
		}
	}
	c := cloneSandboxTemplate(tpl)
	c.OrgID = o.org
	o.s.sandboxTemplates[c.ID] = c
	return nil
}

func (o *orgStore) DeleteSandboxTemplate(ctx context.Context, id string) error {
	defer o.lock()()
	tpl, ok := o.s.sandboxTemplates[id]
	if !ok || tpl.OrgID != o.org {
		return notFound("sandbox template", id)
	}
	delete(o.s.sandboxTemplates, id)
	return nil
}

func (y *system) ExpiredSandboxes(ctx context.Context, now time.Time, limit int) ([]core.SandboxRef, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.SandboxRef
	for _, sb := range s.sandboxes {
		if !sb.IsActive() {
			continue
		}
		if (!sb.ExpiresAt.IsZero() && !sb.ExpiresAt.After(now)) || (!sb.HardExpiresAt.IsZero() && !sb.HardExpiresAt.After(now)) {
			out = append(out, core.SandboxRef{
				ID: sb.ID, OrgID: sb.OrgID, NodeID: sb.NodeID, ContainerID: sb.ContainerID, Status: sb.Status, StorageMode: sb.StorageMode, CreatedAt: sb.CreatedAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (y *system) ActiveSandboxesByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.SandboxRef
	for _, sb := range s.sandboxes {
		if sb.NodeID == nodeID && sb.IsActive() {
			out = append(out, core.SandboxRef{
				ID: sb.ID, OrgID: sb.OrgID, NodeID: sb.NodeID, ContainerID: sb.ContainerID, Status: sb.Status, StorageMode: sb.StorageMode, CreatedAt: sb.CreatedAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (y *system) PausedSandboxesByNode(ctx context.Context, nodeID string) ([]core.SandboxRef, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.SandboxRef
	for _, sb := range s.sandboxes {
		if sb.NodeID == nodeID && (sb.Status == core.SandboxPaused || sb.Status == core.SandboxPausing) {
			out = append(out, core.SandboxRef{
				ID: sb.ID, OrgID: sb.OrgID, NodeID: sb.NodeID, ContainerID: sb.ContainerID, Status: sb.Status, StorageMode: sb.StorageMode, CreatedAt: sb.CreatedAt,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (y *system) AllActiveSandboxPreviewRoutes(ctx context.Context) ([]core.SandboxPreviewRoute, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.SandboxPreviewRoute
	for _, sb := range s.sandboxes {
		if sb.Status != core.SandboxRunning || len(sb.PreviewPorts) == 0 {
			continue
		}
		for _, p := range sb.PreviewPorts {
			if p.Hostname == "" || p.BackendAddr == "" {
				continue
			}
			out = append(out, core.SandboxPreviewRoute{
				SandboxID:   sb.ID,
				OrgID:       sb.OrgID,
				NodeID:      sb.NodeID,
				Hostname:    p.Hostname,
				BackendAddr: p.BackendAddr,
				Protected:   p.Protected,
				TokenHash:   p.TokenHash,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hostname < out[j].Hostname })
	return out, nil
}

func (y *system) MeterableSandboxes(ctx context.Context) ([]core.Sandbox, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Sandbox
	for _, sb := range s.sandboxes {
		if sb.Status == core.SandboxRunning || sb.Status == core.SandboxPaused || sb.Status == core.SandboxPausing ||
			(sb.Status == core.SandboxStopped && sb.StorageMode == core.SandboxStorageVolume) {
			out = append(out, *cloneSandbox(sb))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (y *system) PruneOldSandboxes(ctx context.Context, before time.Time) (int64, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for id, sb := range s.sandboxes {
		if sb.IsActive() || sb.IsRetainedStorage() {
			continue
		}
		ref := sb.StoppedAt
		if ref.IsZero() {
			ref = sb.CreatedAt
		}
		if ref.Before(before) {
			delete(s.sandboxes, id)
			n++
		}
	}
	return n, nil
}

func (y *system) PruneOldSandboxUsageSlices(ctx context.Context, before time.Time) (int64, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, sl := range s.sandboxUsageSlices {
		if sl.WindowStart.Before(before) {
			delete(s.sandboxUsageSlices, k)
			n++
		}
	}
	return n, nil
}

func (y *system) RecordRevokedSandboxJTI(ctx context.Context, jti, orgID, sandboxID string, expiresAt time.Time) error {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sandboxRevokedJTIs == nil {
		s.sandboxRevokedJTIs = map[string]time.Time{}
	}
	if cur, ok := s.sandboxRevokedJTIs[jti]; !ok || expiresAt.After(cur) {
		s.sandboxRevokedJTIs[jti] = expiresAt.UTC()
	}
	return nil
}

func (y *system) ListActiveRevokedSandboxJTIs(ctx context.Context, now time.Time) (map[string]int64, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int64{}
	for jti, exp := range s.sandboxRevokedJTIs {
		if exp.After(now) {
			out[jti] = exp.Unix()
		}
	}
	return out, nil
}

func (y *system) PruneExpiredSandboxJTIs(ctx context.Context, now time.Time) (int64, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for jti, exp := range s.sandboxRevokedJTIs {
		if !exp.After(now) {
			delete(s.sandboxRevokedJTIs, jti)
			n++
		}
	}
	return n, nil
}

func (y *system) ListSandboxTokenEpochs(ctx context.Context) (map[string]int, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for _, sb := range s.sandboxes {
		if sb.TokenEpoch > 1 {
			out[sb.ID] = sb.TokenEpoch
		}
	}
	return out, nil
}
