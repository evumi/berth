package sandboxes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
	"google.golang.org/protobuf/proto"
)

// ---------- lightweight in-memory fakes ----------

type memStore struct {
	store.Store
	mu                    sync.Mutex
	orgs                  map[string]*core.Org
	nodes                 map[string]*core.Node
	projects              map[string]*core.Project
	settings              map[string][]byte
	removals              map[string]core.SandboxRef
	removalAt             map[string]time.Time
	sandboxes             map[string]*core.Sandbox
	snapshots             map[string]*core.SandboxSnapshot
	templates             map[string]*core.CustomSandboxTemplate
	usageSlices           map[string]*core.SandboxUsageSlice
	revokedJTIs           map[string]time.Time
	regCreds              map[string]*core.RegistryCredential
	regSecrets            map[string]store.SealedSecret
	audits                []core.AuditEntry
	prunedCalls           int
	updateRunningErr      error
	updatePreviewPortsErr error
	createSnapshotErr     error
	deleteSnapshotErr     error
}

func newMemStore() *memStore {
	return &memStore{
		orgs: map[string]*core.Org{
			"org_a": {ID: "org_a", Slug: "acme", Name: "Acme"},
			"org_b": {ID: "org_b", Slug: "beta", Name: "Beta"},
		},
		nodes:       map[string]*core.Node{},
		projects:    map[string]*core.Project{},
		settings:    map[string][]byte{},
		sandboxes:   map[string]*core.Sandbox{},
		snapshots:   map[string]*core.SandboxSnapshot{},
		templates:   map[string]*core.CustomSandboxTemplate{},
		usageSlices: map[string]*core.SandboxUsageSlice{},
		revokedJTIs: map[string]time.Time{},
		regCreds:    map[string]*core.RegistryCredential{},
		regSecrets:  map[string]store.SealedSecret{},
	}
}

func (m *memStore) Org(orgID string) store.OrgStore { return &memOrgStore{m: m, orgID: orgID} }
func (m *memStore) System() store.SystemStore       { return &memSysStore{m: m} }
func (m *memStore) Tx(_ context.Context, fn func(store.Store) error) error {
	return fn(m)
}

type memSysStore struct {
	store.SystemStore
	m *memStore
}

func (s *memSysStore) Node(_ context.Context, id string) (*core.Node, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if n, ok := s.m.nodes[id]; ok {
		if n == nil {
			return nil, core.ErrNotFound
		}
		cp := *n
		return &cp, nil
	}
	return &core.Node{ID: id, Name: id, Status: core.NodeOnline, Worker: true, Runsc: true}, nil
}

func (s *memSysStore) SystemSetting(_ context.Context, key string) ([]byte, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	v, ok := s.m.settings[key]
	if !ok {
		return nil, core.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (s *memSysStore) PutSystemSetting(_ context.Context, key string, value []byte) error {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	s.m.settings[key] = append([]byte(nil), value...)
	return nil
}

func (s *memSysStore) ExpiredSandboxes(_ context.Context, now time.Time, limit int) ([]core.SandboxRef, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var out []core.SandboxRef
	for _, x := range s.m.sandboxes {
		if !x.IsActive() {
			continue
		}
		if (!x.ExpiresAt.IsZero() && !x.ExpiresAt.After(now)) || (!x.HardExpiresAt.IsZero() && !x.HardExpiresAt.After(now)) {
			out = append(out, core.SandboxRef{ID: x.ID, OrgID: x.OrgID, NodeID: x.NodeID, ContainerID: x.ContainerID, Status: x.Status, StorageMode: x.StorageMode, CreatedAt: x.CreatedAt})
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (s *memSysStore) ActiveSandboxesByNode(_ context.Context, nodeID string) ([]core.SandboxRef, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var out []core.SandboxRef
	for _, x := range s.m.sandboxes {
		if x.IsActive() && x.NodeID == nodeID {
			out = append(out, core.SandboxRef{ID: x.ID, OrgID: x.OrgID, NodeID: x.NodeID, ContainerID: x.ContainerID, Status: x.Status, StorageMode: x.StorageMode, CreatedAt: x.CreatedAt})
		}
	}
	return out, nil
}

func (s *memSysStore) ClaimSandboxRemovals(_ context.Context, now, next time.Time, _ int) ([]core.SandboxRef, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var out []core.SandboxRef
	for id, r := range s.m.removals {
		if !s.m.removalAt[id].After(now) {
			s.m.removalAt[id] = next
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *memSysStore) SandboxRemovalsByNode(_ context.Context, nodeID string) ([]core.SandboxRef, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var out []core.SandboxRef
	for _, r := range s.m.removals {
		if r.NodeID == nodeID {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *memSysStore) PausedSandboxesByNode(_ context.Context, nodeID string) ([]core.SandboxRef, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var out []core.SandboxRef
	for _, x := range s.m.sandboxes {
		if (x.Status == core.SandboxPaused || x.Status == core.SandboxPausing) && x.NodeID == nodeID {
			out = append(out, core.SandboxRef{ID: x.ID, OrgID: x.OrgID, NodeID: x.NodeID, ContainerID: x.ContainerID, Status: x.Status, StorageMode: x.StorageMode, CreatedAt: x.CreatedAt})
		}
	}
	return out, nil
}

func (s *memSysStore) RecordRevokedSandboxJTI(_ context.Context, jti, orgID, sandboxID string, expiresAt time.Time) error {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.m.revokedJTIs == nil {
		s.m.revokedJTIs = map[string]time.Time{}
	}
	s.m.revokedJTIs[jti] = expiresAt.UTC()
	return nil
}

func (s *memSysStore) ListActiveRevokedSandboxJTIs(_ context.Context, now time.Time) (map[string]int64, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	out := map[string]int64{}
	for jti, exp := range s.m.revokedJTIs {
		if exp.After(now) {
			out[jti] = exp.Unix()
		}
	}
	return out, nil
}

func (s *memSysStore) PruneExpiredSandboxJTIs(_ context.Context, now time.Time) (int64, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var n int64
	for jti, exp := range s.m.revokedJTIs {
		if !exp.After(now) {
			delete(s.m.revokedJTIs, jti)
			n++
		}
	}
	return n, nil
}

func (s *memSysStore) ListSandboxTokenEpochs(_ context.Context) (map[string]int, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	out := map[string]int{}
	for _, x := range s.m.sandboxes {
		if x.TokenEpoch > 1 {
			out[x.ID] = x.TokenEpoch
		}
	}
	return out, nil
}

func (s *memSysStore) MeterableSandboxes(_ context.Context) ([]core.Sandbox, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var out []core.Sandbox
	for _, x := range s.m.sandboxes {
		if x.Status == core.SandboxRunning || x.Status == core.SandboxPaused || x.Status == core.SandboxPausing ||
			(x.Status == core.SandboxStopped && x.StorageMode == core.SandboxStorageVolume) {
			out = append(out, *cloneSandbox(x))
		}
	}
	return out, nil
}

func (s *memSysStore) PruneOldSandboxes(_ context.Context, before time.Time) (int64, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	s.m.prunedCalls++
	var n int64
	for id, x := range s.m.sandboxes {
		if !x.IsActive() && !x.IsRetainedStorage() && !x.StoppedAt.IsZero() && x.StoppedAt.Before(before) {
			delete(s.m.sandboxes, id)
			n++
		}
	}
	return n, nil
}

func (s *memSysStore) PruneOldSandboxUsageSlices(_ context.Context, before time.Time) (int64, error) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	var n int64
	for k, sl := range s.m.usageSlices {
		if sl.WindowStart.Before(before) {
			delete(s.m.usageSlices, k)
			n++
		}
	}
	return n, nil
}

type memOrgStore struct {
	store.OrgStore
	m     *memStore
	orgID string
}

func (o *memOrgStore) OrgID() string { return o.orgID }

func (o *memOrgStore) Get(context.Context) (*core.Org, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	org, ok := o.m.orgs[o.orgID]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := *org
	return &cp, nil
}

func (o *memOrgStore) Project(_ context.Context, id string) (*core.Project, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	p, ok := o.m.projects[id]
	if !ok || p.OrgID != o.orgID {
		return nil, core.ErrNotFound
	}
	cp := *p
	return &cp, nil
}

func (o *memOrgStore) Audit(_ context.Context, e *core.AuditEntry) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	cp := *e
	cp.OrgID = o.orgID
	o.m.audits = append(o.m.audits, cp)
	return nil
}

func (o *memOrgStore) RegistryCredential(_ context.Context, id string) (*core.RegistryCredential, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	c, ok := o.m.regCreds[id]
	if !ok || c.OrgID != o.orgID {
		return nil, core.ErrNotFound
	}
	cp := *c
	return &cp, nil
}

func (o *memOrgStore) RegistryCredentialSecret(_ context.Context, id string) (store.SealedSecret, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	c, ok := o.m.regCreds[id]
	if !ok || c.OrgID != o.orgID {
		return store.SealedSecret{}, core.ErrNotFound
	}
	return o.m.regSecrets[id], nil
}

func cloneSandbox(s *core.Sandbox) *core.Sandbox {
	cp := *s
	cp.EnvMeta = slices.Clone(s.EnvMeta)
	cp.EgressSecretsMeta = slices.Clone(s.EgressSecretsMeta)
	cp.EgressAllowlist = slices.Clone(s.EgressAllowlist)
	cp.PreviewPorts = slices.Clone(s.PreviewPorts)
	cp.EnvCiphertext = append([]byte(nil), s.EnvCiphertext...)
	cp.EnvNonce = append([]byte(nil), s.EnvNonce...)
	cp.EgressSecretsCiphertext = append([]byte(nil), s.EgressSecretsCiphertext...)
	cp.EgressSecretsNonce = append([]byte(nil), s.EgressSecretsNonce...)
	if s.Startup != nil {
		st := *s.Startup
		st.Argv, st.Env = slices.Clone(st.Argv), slices.Clone(st.Env)
		cp.Startup = &st
	}
	cp.StartupEnvCiphertext = append([]byte(nil), s.StartupEnvCiphertext...)
	cp.StartupEnvNonce = append([]byte(nil), s.StartupEnvNonce...)
	return &cp
}

func (o *memOrgStore) CreateSandbox(_ context.Context, s *core.Sandbox) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	cp := cloneSandbox(s)
	cp.OrgID = o.orgID
	o.m.sandboxes[cp.ID] = cp
	return nil
}

func (o *memOrgStore) Sandbox(_ context.Context, id string) (*core.Sandbox, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return nil, core.ErrNotFound
	}
	return cloneSandbox(s), nil
}

func (o *memOrgStore) Sandboxes(_ context.Context, status, nodeID string, limit int) ([]core.Sandbox, error) {
	return o.SandboxesFiltered(context.Background(), store.SandboxFilter{Status: status, NodeID: nodeID, Limit: limit})
}

func (o *memOrgStore) SandboxesFiltered(_ context.Context, f store.SandboxFilter) ([]core.Sandbox, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	var out []core.Sandbox
	for _, s := range o.m.sandboxes {
		if s.OrgID != o.orgID {
			continue
		}
		if f.Status != "" && string(s.Status) != f.Status {
			continue
		}
		if f.NodeID != "" && s.NodeID != f.NodeID {
			continue
		}
		if f.ProjectID != "" && s.ProjectID != f.ProjectID {
			continue
		}
		if f.ExternalUserID != "" && s.ExternalUserID != f.ExternalUserID {
			continue
		}
		out = append(out, *cloneSandbox(s))
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (o *memOrgStore) UpdateSandboxRunning(_ context.Context, id, nodeID, containerID string, expiresAt time.Time) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	if o.m.updateRunningErr != nil {
		return o.m.updateRunningErr
	}
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID || !s.IsActive() {
		return core.ErrNotFound
	}
	s.Status = core.SandboxRunning
	s.NodeID = nodeID
	s.ContainerID = containerID
	s.ExpiresAt = expiresAt
	return nil
}

func (o *memOrgStore) UpdateSandboxState(_ context.Context, id string, status core.SandboxStatus, containerID, errMsg string, stoppedAt time.Time) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	s.Status = status
	if containerID != "" {
		s.ContainerID = containerID
	}
	s.Error = errMsg
	if !stoppedAt.IsZero() {
		s.StoppedAt = stoppedAt
	}
	return nil
}

func (o *memOrgStore) SetSandboxHardExpiresAt(_ context.Context, id string, hardExpiresAt time.Time) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	s.HardExpiresAt = hardExpiresAt
	return nil
}

func (o *memOrgStore) TouchSandbox(_ context.Context, id string, lastActivity, expiresAt time.Time, idleTimeoutSec int) (*core.Sandbox, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID || !s.IsActive() {
		return nil, core.ErrNotFound
	}
	if s.LastActivityAt.IsZero() || lastActivity.After(s.LastActivityAt) {
		s.LastActivityAt = lastActivity
	}
	if idleTimeoutSec > 0 {
		s.IdleTimeoutSeconds = idleTimeoutSec
		if !s.HardExpiresAt.IsZero() && expiresAt.After(s.HardExpiresAt) {
			expiresAt = s.HardExpiresAt
		}
		s.ExpiresAt = expiresAt
	} else {
		var cand time.Time
		if s.IdleTimeoutSeconds > 0 && !s.LastActivityAt.IsZero() {
			cand = s.LastActivityAt.Add(time.Duration(s.IdleTimeoutSeconds) * time.Second)
		}
		if !expiresAt.IsZero() && expiresAt.After(cand) {
			cand = expiresAt
		}
		if !cand.IsZero() {
			if !s.HardExpiresAt.IsZero() && cand.After(s.HardExpiresAt) {
				cand = s.HardExpiresAt
			}
			if s.ExpiresAt.IsZero() || cand.After(s.ExpiresAt) {
				s.ExpiresAt = cand
			}
		}
	}
	return cloneSandbox(s), nil
}

func (o *memOrgStore) UpdateSandboxPreviewPorts(_ context.Context, id string, ports []core.SandboxPreviewPort) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	if o.m.updatePreviewPortsErr != nil && len(ports) > 0 {
		return o.m.updatePreviewPortsErr
	}
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	if len(ports) > 0 && s.Status != core.SandboxRunning {
		return core.ErrNotFound
	}
	s.PreviewPorts = slices.Clone(ports)
	return nil
}

func (o *memOrgStore) ClearSandboxSecrets(_ context.Context, id string) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	s.EnvCiphertext = nil
	s.EnvNonce = nil
	s.EgressSecretsCiphertext = nil
	s.EgressSecretsNonce = nil
	s.StartupEnvCiphertext = nil
	s.StartupEnvNonce = nil
	return nil
}

func (o *memOrgStore) ReleaseSandboxVolume(_ context.Context, id string, final core.SandboxStatus, reason string, at, retryAt time.Time) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	s.VolumeName, s.Status, s.Error, s.StoppedAt = "", final, reason, at
	s.EnvCiphertext, s.EnvNonce, s.StartupEnvCiphertext, s.StartupEnvNonce = nil, nil, nil, nil
	if o.m.removals == nil {
		o.m.removals, o.m.removalAt = map[string]core.SandboxRef{}, map[string]time.Time{}
	}
	o.m.removalAt[id] = retryAt
	o.m.removals[id] = core.SandboxRef{ID: id, OrgID: o.orgID, NodeID: s.NodeID}
	return nil
}

func (o *memOrgStore) FinishSandboxRemoval(_ context.Context, id string) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	delete(o.m.removals, id)
	return nil
}

func (o *memOrgStore) UpdateSandboxImage(_ context.Context, id, template, image, credID string) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID || s.Status != core.SandboxStopped || s.StorageMode != core.SandboxStorageVolume || s.VolumeName == "" {
		return core.ErrNotFound
	}
	s.Template, s.Image, s.RegistryCredentialID = template, image, credID
	return nil
}

func (o *memOrgStore) UpdateSandboxCheckpoint(_ context.Context, id string, state core.SandboxCheckpointState, checkpointID, checkpointKey string, sizeBytes int64, cpuSig string) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	s.CheckpointState = state
	s.CheckpointID = checkpointID
	s.CheckpointKey = checkpointKey
	s.CheckpointSizeBytes = sizeBytes
	s.CheckpointCPUSig = cpuSig
	return nil
}

func (o *memOrgStore) BumpSandboxTokenEpoch(_ context.Context, id string) (int, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return 0, core.ErrNotFound
	}
	if s.TokenEpoch <= 0 {
		s.TokenEpoch = 1
	}
	s.TokenEpoch++
	return s.TokenEpoch, nil
}

func (o *memOrgStore) UpdateSandboxMeteredAt(_ context.Context, id string, at time.Time) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	if at.After(s.LastMeteredAt) {
		s.LastMeteredAt = at.UTC()
	}
	return nil
}

func (o *memOrgStore) RetainedSandboxUsage(context.Context) (pausedCount int, storageMB int64, err error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	var ckptBytes int64
	for _, s := range o.m.sandboxes {
		if s.OrgID != o.orgID {
			continue
		}
		if s.Status == core.SandboxPaused || s.Status == core.SandboxPausing {
			pausedCount++
		}
		if s.Status != core.SandboxExpired && s.Status != core.SandboxFailed {
			if s.StorageMode == core.SandboxStorageVolume {
				storageMB += int64(s.DiskMB)
			}
			if s.CheckpointState != "" && s.CheckpointState != core.SandboxCheckpointNone {
				ckptBytes += s.CheckpointSizeBytes
			}
		}
	}
	storageMB += (ckptBytes + (1 << 20) - 1) >> 20
	return pausedCount, storageMB, nil
}

func (o *memOrgStore) InsertSandboxUsageSlice(_ context.Context, slice *core.SandboxUsageSlice) (bool, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	if o.m.usageSlices == nil {
		o.m.usageSlices = map[string]*core.SandboxUsageSlice{}
	}
	win := slice.WindowStart.UTC().Truncate(time.Second)
	k := fmt.Sprintf("%s|%d", slice.SandboxID, win.UnixNano())
	if _, exists := o.m.usageSlices[k]; exists {
		return false, nil
	}
	cp := *slice
	cp.OrgID = o.orgID
	cp.WindowStart = win
	o.m.usageSlices[k] = &cp
	return true, nil
}

func (o *memOrgStore) QuerySandboxUsage(_ context.Context, q store.SandboxUsageQuery) ([]core.SandboxUsageBucket, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	agg := map[string]*core.SandboxUsageBucket{}
	for _, sl := range o.m.usageSlices {
		if sl.OrgID != o.orgID {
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
		bkt := sl.WindowStart.UTC().Format("2006-01-02")
		if q.Granularity == "hour" {
			bkt = sl.WindowStart.UTC().Truncate(time.Hour).Format("2006-01-02T15:00:00Z")
		}
		row := agg[bkt]
		if row == nil {
			row = &core.SandboxUsageBucket{Bucket: bkt}
			agg[bkt] = row
		}
		row.ActiveSeconds += sl.DurationSeconds
		row.VCPUSeconds += sl.VCPUSeconds
		row.CPUCoreSeconds += sl.CPUCoreSeconds
		row.MemoryGiBSeconds += sl.MemoryGiBSeconds
		row.StorageGiBHours += sl.StorageGiBSeconds / 3600.0
		row.ExecCount += sl.ExecCount
	}
	out := make([]core.SandboxUsageBucket, 0, len(agg))
	for _, v := range agg {
		out = append(out, *v)
	}
	return out, nil
}

func (o *memOrgStore) ListSandboxUsageSlices(_ context.Context, q store.SandboxUsageQuery) ([]core.SandboxUsageSlice, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	out := []core.SandboxUsageSlice{}
	for _, sl := range o.m.usageSlices {
		if sl.OrgID != o.orgID {
			continue
		}
		if !q.From.IsZero() && sl.WindowStart.Before(q.From.UTC()) {
			continue
		}
		if !q.To.IsZero() && sl.WindowStart.After(q.To.UTC()) {
			continue
		}
		out = append(out, *sl)
	}
	return out, nil
}

func (o *memOrgStore) DeleteSandbox(_ context.Context, id string) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	s, ok := o.m.sandboxes[id]
	if !ok || s.OrgID != o.orgID {
		return core.ErrNotFound
	}
	delete(o.m.sandboxes, id)
	return nil
}

func (o *memOrgStore) ActiveSandboxUsage(context.Context) (count, cpuMilli, memoryMB int, err error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	for _, s := range o.m.sandboxes {
		if s.OrgID == o.orgID && s.IsActive() {
			count++
			cpuMilli += s.CPUMilli
			memoryMB += s.MemoryMB
		}
	}
	return count, cpuMilli, memoryMB, nil
}

func (o *memOrgStore) CreateSandboxSnapshot(_ context.Context, snap *core.SandboxSnapshot) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	if o.m.createSnapshotErr != nil {
		return o.m.createSnapshotErr
	}
	cp := *snap
	cp.OrgID = o.orgID
	o.m.snapshots[cp.ID] = &cp
	return nil
}

func (o *memOrgStore) SandboxSnapshot(_ context.Context, id string) (*core.SandboxSnapshot, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	sn, ok := o.m.snapshots[id]
	if !ok || sn.OrgID != o.orgID {
		return nil, core.ErrNotFound
	}
	cp := *sn
	return &cp, nil
}

func (o *memOrgStore) SandboxSnapshots(context.Context) ([]core.SandboxSnapshot, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	var out []core.SandboxSnapshot
	for _, sn := range o.m.snapshots {
		if sn.OrgID == o.orgID {
			out = append(out, *sn)
		}
	}
	return out, nil
}

func (o *memOrgStore) DeleteSandboxSnapshot(_ context.Context, id string) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	if o.m.deleteSnapshotErr != nil {
		return o.m.deleteSnapshotErr
	}
	sn, ok := o.m.snapshots[id]
	if !ok || sn.OrgID != o.orgID {
		return core.ErrNotFound
	}
	delete(o.m.snapshots, id)
	return nil
}

func cloneCustomTemplate(t *core.CustomSandboxTemplate) *core.CustomSandboxTemplate {
	cp := *t
	cp.EgressAllowlist = slices.Clone(t.EgressAllowlist)
	cp.EnvMeta = slices.Clone(t.EnvMeta)
	cp.EnvCiphertext = append([]byte(nil), t.EnvCiphertext...)
	cp.EnvNonce = append([]byte(nil), t.EnvNonce...)
	return &cp
}

func (o *memOrgStore) CreateSandboxTemplate(_ context.Context, tpl *core.CustomSandboxTemplate) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	orgCount := 0
	for _, ex := range o.m.templates {
		if ex.OrgID != o.orgID {
			continue
		}
		orgCount++
		if strings.EqualFold(ex.Name, tpl.Name) {
			return core.ErrConflict
		}
	}
	if orgCount >= core.MaxCustomSandboxTemplatesPerOrg {
		return core.ErrQuotaExceeded
	}
	cp := cloneCustomTemplate(tpl)
	cp.OrgID = o.orgID
	o.m.templates[cp.ID] = cp
	return nil
}

func (o *memOrgStore) SandboxTemplate(_ context.Context, id string) (*core.CustomSandboxTemplate, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	tpl, ok := o.m.templates[id]
	if !ok || tpl.OrgID != o.orgID {
		return nil, core.ErrNotFound
	}
	return cloneCustomTemplate(tpl), nil
}

func (o *memOrgStore) SandboxTemplates(context.Context) ([]core.CustomSandboxTemplate, error) {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	var out []core.CustomSandboxTemplate
	for _, tpl := range o.m.templates {
		if tpl.OrgID == o.orgID {
			out = append(out, *cloneCustomTemplate(tpl))
		}
	}
	return out, nil
}

func (o *memOrgStore) UpdateSandboxTemplate(_ context.Context, tpl *core.CustomSandboxTemplate) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	cur, ok := o.m.templates[tpl.ID]
	if !ok || cur.OrgID != o.orgID {
		return core.ErrNotFound
	}
	for _, ex := range o.m.templates {
		if ex.OrgID == o.orgID && ex.ID != tpl.ID && strings.EqualFold(ex.Name, tpl.Name) {
			return core.ErrConflict
		}
	}
	cp := cloneCustomTemplate(tpl)
	cp.OrgID = o.orgID
	o.m.templates[cp.ID] = cp
	return nil
}

func (o *memOrgStore) DeleteSandboxTemplate(_ context.Context, id string) error {
	o.m.mu.Lock()
	defer o.m.mu.Unlock()
	tpl, ok := o.m.templates[id]
	if !ok || tpl.OrgID != o.orgID {
		return core.ErrNotFound
	}
	delete(o.m.templates, id)
	return nil
}

type fakeSecrets struct {
	mu      sync.Mutex
	sealed  map[string][]byte
	counter int
}

func newFakeSecrets() *fakeSecrets { return &fakeSecrets{sealed: map[string][]byte{}} }

func (f *fakeSecrets) SealOrgSecret(_ context.Context, orgID, purpose, id string, value []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counter++
	key := orgID + "|" + purpose + "|" + id
	ct := append([]byte("enc:"), value...)
	nonce := []byte("nonce1234567")
	f.sealed[key] = append([]byte(nil), ct...)
	return ct, nonce, nil
}

func (f *fakeSecrets) OpenOrgSecret(_ context.Context, orgID, purpose, id string, ct, _ []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), bytesTrimPrefix(ct, "enc:")...), nil
}

func bytesTrimPrefix(b []byte, p string) []byte {
	if strings.HasPrefix(string(b), p) {
		return b[len(p):]
	}
	return b
}

type sentCall struct {
	nodeID string
	msg    *agentpb.PanelMessage
}

type fakeAgent struct {
	mu          sync.Mutex
	calls       []sentCall
	connected   []string
	sbxNodes    map[string]bool
	runscNodes  map[string]bool
	usage       map[string]core.SandboxLiveUsage
	sendFn      func(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	openExecFn  func(ctx context.Context, nodeID string, start *agentpb.SandboxExecStart) (core.SandboxExecStream, error)
	lastExecReq *agentpb.SandboxExecStart
}

func (f *fakeAgent) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, sentCall{nodeID: nodeID, msg: cmd})
	fn := f.sendFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, nodeID, cmd)
	}
	switch {
	case cmd.GetCreateSandbox() != nil:
		return &agentpb.CommandResult{
			Ok:     true,
			Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cmd.GetCreateSandbox().GetSandboxId()}},
		}, nil
	case cmd.GetSandboxExposePort() != nil:
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_SandboxExposePort{
				SandboxExposePort: &agentpb.SandboxExposePortResult{
					HostPort:    41000 + cmd.GetSandboxExposePort().GetContainerPort(),
					BackendAddr: "100.64.0.2:41000",
				},
			},
		}, nil
	case cmd.GetSandboxSnapshotOp() != nil:
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_SandboxSnapshot{
				SandboxSnapshot: &agentpb.SandboxSnapshotResult{SizeBytes: 12345, Sha256: "deadbeef"},
			},
		}, nil
	default:
		return &agentpb.CommandResult{Ok: true}, nil
	}
}

func (f *fakeAgent) OpenSandboxExec(ctx context.Context, nodeID string, start *agentpb.SandboxExecStart) (core.SandboxExecStream, error) {
	f.mu.Lock()
	f.lastExecReq = start
	fn := f.openExecFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, nodeID, start)
	}
	return newFakeExecStream([]core.SandboxExecEvent{
		{Stream: "stdout", Data: []byte("ok\n")},
		{End: &core.SandboxExecEnd{ExitCode: 0, DurationMS: 12}},
	}), nil
}

func (f *fakeAgent) ConnectedNodes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.connected)
}

func (f *fakeAgent) Sandboxes(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sbxNodes[nodeID]
}

func (f *fakeAgent) HasRunsc(nodeID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runscNodes[nodeID]
}

func (f *fakeAgent) SandboxUsage(nodeID, sandboxID string) (core.SandboxLiveUsage, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usage == nil {
		return core.SandboxLiveUsage{}, false
	}
	u, ok := f.usage[nodeID+":"+sandboxID]
	return u, ok
}

type fakeExecStream struct {
	events    chan core.SandboxExecEvent
	cancelled bool
	closed    bool
	mu        sync.Mutex
}

func newFakeExecStream(evs []core.SandboxExecEvent) *fakeExecStream {
	ch := make(chan core.SandboxExecEvent, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return &fakeExecStream{events: ch}
}

func (s *fakeExecStream) Events() <-chan core.SandboxExecEvent { return s.events }
func (s *fakeExecStream) Cancel() {
	s.mu.Lock()
	s.cancelled = true
	s.mu.Unlock()
}
func (s *fakeExecStream) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

type fakePicker struct {
	node    core.Node
	err     error
	lastReq scheduler.SandboxPlacementRequest
}

func (p *fakePicker) PickSandboxNode(_ context.Context, req scheduler.SandboxPlacementRequest) (core.Node, error) {
	p.lastReq = req
	if p.err != nil {
		return core.Node{}, p.err
	}
	return p.node, nil
}

type fakeQuota struct {
	err error
}

func (q *fakeQuota) CheckSandbox(context.Context, store.OrgStore, int, int) error { return q.err }

type fakeRoutes struct {
	mu    sync.Mutex
	calls int
}

func (r *fakeRoutes) RefreshRoutes(context.Context) error {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	return nil
}

type fakeCerts struct {
	mu    sync.Mutex
	calls int
}

func (c *fakeCerts) DomainsChanged() {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
}

type fakeSnapS3 struct {
	mu          sync.Mutex
	target      *SnapshotS3Target
	err         error
	deletedKeys []string
	onDelete    func(objectKey string) error
}

func (s *fakeSnapS3) DeleteSnapshotObject(_ context.Context, _, objectKey string) error {
	s.mu.Lock()
	s.deletedKeys = append(s.deletedKeys, objectKey)
	fn := s.onDelete
	s.mu.Unlock()
	if fn != nil {
		return fn(objectKey)
	}
	return nil
}

func (s *fakeSnapS3) ResolveSnapshotS3(context.Context, string, string) (*SnapshotS3Target, error) {
	if s.err != nil {
		return nil, s.err
	}
	// Return fresh clones so tests can inspect clearing behavior safely.
	cp := &SnapshotS3Target{
		KeyPrefix: s.target.KeyPrefix,
	}
	if s.target.Target != nil {
		cp.Target = proto.Clone(s.target.Target).(*agentpb.S3Target)
	}
	if s.target.Encryption != nil {
		cp.Encryption = proto.Clone(s.target.Encryption).(*agentpb.BackupEncryption)
	}
	for _, dk := range s.target.DecryptionKeys {
		cp.DecryptionKeys = append(cp.DecryptionKeys, proto.Clone(dk).(*agentpb.BackupEncryption))
	}
	return cp, nil
}

type testFixture struct {
	st           *memStore
	sec          *fakeSecrets
	agents       *fakeAgent
	picker       *fakePicker
	quota        *fakeQuota
	routes       *fakeRoutes
	certs        *fakeCerts
	snaps        *fakeSnapS3
	registryAddr string
	now          time.Time
	mgr          *Manager
}

func newFixture(t *testing.T) *testFixture {
	t.Helper()
	st := newMemStore()
	sec := newFakeSecrets()
	ag := &fakeAgent{
		connected:  []string{"node_1", "node_old"},
		sbxNodes:   map[string]bool{"node_1": true},
		runscNodes: map[string]bool{"node_1": true},
	}
	pk := &fakePicker{node: core.Node{ID: "node_1", Name: "w1", Runsc: true, Worker: true, Status: core.NodeOnline}}
	qt := &fakeQuota{}
	rt := &fakeRoutes{}
	cr := &fakeCerts{}
	sn := &fakeSnapS3{target: &SnapshotS3Target{
		Target:     &agentpb.S3Target{Endpoint: "https://s3.example.com", Bucket: "bkt", AccessKey: "ak-secret-access", SecretKey: "sk-super-secret-key"},
		KeyPrefix:  "berth",
		Encryption: &agentpb.BackupEncryption{Key: []byte("0123456789abcdef0123456789abcdef"), KeyVersion: 1, OrgId: "org_a"},
		DecryptionKeys: []*agentpb.BackupEncryption{
			{Key: []byte("0123456789abcdef0123456789abcdef"), KeyVersion: 1, OrgId: "org_a"},
		},
	}}
	f := &testFixture{
		st: st, sec: sec, agents: ag, picker: pk, quota: qt, routes: rt, certs: cr, snaps: sn,
		registryAddr: "registry.internal.berth:5000",
		now:          time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
	}
	f.mgr = New(Config{
		Store:        st,
		Secrets:      sec,
		Agents:       ag,
		Nodes:        pk,
		Quota:        qt,
		Routes:       rt,
		Certs:        cr,
		Snapshots:    sn,
		BaseDomain:   "apps.example.com",
		PublicIP:     "203.0.113.10",
		RegistryAddr: func() string { return f.registryAddr },
		Now:          func() time.Time { return f.now },
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return f
}

// ---------- tests ----------

func TestTemplatesCatalog(t *testing.T) {
	tpls := Templates()
	if len(tpls) != 15 {
		t.Fatalf("got %d templates, want 15", len(tpls))
	}
	want := map[string]string{
		"code-interpreter": "ghcr.io/evumi/berth-sandbox-code-interpreter:latest",
		"claude-code":      "docker/sandbox-templates:claude-code-minimal",
		"codex":            "docker/sandbox-templates:codex",
		"alpine":           "alpine:3.21",
		"void":             "ghcr.io/void-linux/void-musl:latest",
		"debian":           "debian:bookworm-slim",
		"arch":             "archlinux:base",
		"base":             "ubuntu:24.04",
		"python":           "python:3.13-slim",
		"node":             "node:22-slim",
		"bun":              "oven/bun:1-slim",
		"go":               "golang:1.25-alpine",
		"rust":             "rust:1.86-slim",
	}
	for k, img := range want {
		got, ok := LookupTemplate(strings.ToUpper(k))
		if !ok || got.Image != img || got.Key != k || got.Category == "" {
			t.Fatalf("LookupTemplate(%q) = (%+v, %v), want image %q", k, got, ok, img)
		}
	}
	// Mutating returned slice or nested slices must not affect catalog.
	tpls[0].Image = "mutated"
	if len(tpls[0].DefaultEgressAllowlist) > 0 {
		tpls[0].DefaultEgressAllowlist[0] = "evil.invalid"
	}
	if got, _ := LookupTemplate("claude-code"); got.Image != "docker/sandbox-templates:claude-code-minimal" || len(got.DefaultEgressAllowlist) == 0 || got.DefaultEgressAllowlist[0] != "api.anthropic.com" {
		t.Fatalf("Templates() did not return a defensive copy: %+v", got)
	}
	if _, ok := LookupTemplate("nonexistent"); ok {
		t.Fatal("unexpected match for nonexistent template")
	}
}

func TestPlatformSettingsValidationAndPoolSync(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	got, err := f.mgr.PlatformSettings(ctx)
	if err != nil || got.AllowStandardRuntime || len(got.PrepullTemplates) != 0 || len(got.WarmPool) != 0 {
		t.Fatalf("default settings = (%+v, %v)", got, err)
	}

	if err := f.mgr.UpdatePlatformSettings(ctx, core.SandboxPlatformSettings{PrepullTemplates: []string{"unknown"}}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("unknown prepull err = %v", err)
	}
	if err := f.mgr.UpdatePlatformSettings(ctx, core.SandboxPlatformSettings{WarmPool: map[string]int{"python": -1}}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("negative warm pool err = %v", err)
	}
	if err := f.mgr.UpdatePlatformSettings(ctx, core.SandboxPlatformSettings{WarmPool: map[string]int{"unknown": 1}}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("unknown warm pool tpl err = %v", err)
	}

	err = f.mgr.UpdatePlatformSettings(ctx, core.SandboxPlatformSettings{
		AllowStandardRuntime: true,
		PrepullTemplates:     []string{"node", "python", "node"},
		WarmPool:             map[string]int{"python": 2, "alpine": 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err = f.mgr.PlatformSettings(ctx)
	if err != nil || !got.AllowStandardRuntime || !slices.Equal(got.PrepullTemplates, []string{"node", "python"}) || got.WarmPool["python"] != 2 || len(got.WarmPool) != 1 {
		t.Fatalf("stored settings = %+v, err=%v", got, err)
	}

	// Only node_1 (sandbox-capable) should receive SandboxPoolSync; node_old must not.
	if len(f.agents.calls) != 1 || f.agents.calls[0].nodeID != "node_1" {
		t.Fatalf("pool sync calls = %+v", f.agents.calls)
	}
	ps := f.agents.calls[0].msg.GetSandboxPoolSync()
	if ps == nil || !ps.GetUseRunsc() || ps.GetWarmPool()["python:3.13-slim"] != 2 || !slices.Equal(ps.GetPrepullImages(), []string{"node:22-slim", "python:3.13-slim"}) {
		t.Fatalf("unexpected SandboxPoolSync: %+v", ps)
	}
}

func TestCreateLifecycleSecretsAndValidation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Validation rejections.
	badInputs := []struct {
		name string
		in   CreateInput
		want error
	}{
		{"neither template nor image", CreateInput{}, core.ErrInvalid},
		{"both template and image", CreateInput{Template: "python", Image: "alpine:3.21"}, core.ErrInvalid},
		{"unknown template", CreateInput{Template: "ruby"}, core.ErrInvalid},
		{"reserved berth image", CreateInput{Image: "berth/svc_other:latest"}, core.ErrInvalid},
		{"image id refused", CreateInput{Image: "sha256:0123456789abcdef"}, core.ErrInvalid},
		{"panel registry refused", CreateInput{Image: "registry.internal.berth/org/app:1"}, core.ErrInvalid},
		{"cpu too low", CreateInput{Template: "alpine", CPUMilli: 10}, core.ErrInvalid},
		{"mem too high", CreateInput{Template: "alpine", MemoryMB: 99999}, core.ErrInvalid},
		{"allowlist without domains", CreateInput{Template: "alpine", NetworkMode: core.SandboxNetworkAllowlist}, core.ErrInvalid},
		{"allowlist on isolated", CreateInput{Template: "alpine", NetworkMode: core.SandboxNetworkIsolated, EgressAllowlist: []string{"pypi.org"}}, core.ErrInvalid},
		{"invalid allowlist domain", CreateInput{Template: "alpine", NetworkMode: core.SandboxNetworkAllowlist, EgressAllowlist: []string{"127.0.0.1"}}, core.ErrInvalid},
		{"standard runtime blocked by policy", CreateInput{Template: "alpine", RuntimeMode: core.SandboxRuntimeStandard}, core.ErrForbidden},
		{"reserved BERTH_ env key", CreateInput{Template: "alpine", Env: map[string]string{"BERTH_TOKEN": "x"}}, core.ErrInvalid},
		{"idle timeout out of bounds", CreateInput{Template: "alpine", IdleTimeoutSeconds: 10}, core.ErrInvalid},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.mgr.Create(ctx, "org_a", "usr_1", tc.in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	// Quota exceeded stops before agent call.
	f.quota.err = core.ErrQuotaExceeded
	if _, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "python"}); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("quota err = %v", err)
	}
	if len(f.agents.calls) != 0 {
		t.Fatal("agent was called despite quota exceeded")
	}
	f.quota.err = nil

	// Happy path with secret env + public PORT variable.
	secretVal := "sk-live-supersecretvalue-1234"
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Name:     "py-agent",
		Template: "python",
		Env: map[string]string{
			"API_KEY": secretVal,
			"PORT":    "8080",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sbx.ID, "sbx_") || sbx.Status != core.SandboxRunning || sbx.Image != "python:3.13-slim" || sbx.ContainerID != "ctr_"+sbx.ID {
		t.Fatalf("unexpected sandbox: %+v", sbx)
	}
	if sbx.NetworkMode != core.SandboxNetworkIsolated || sbx.RuntimeMode != core.SandboxRuntimeRunsc || sbx.RootfsMode != core.SandboxRootfsReadonly {
		t.Fatalf("unexpected defaults: %+v", sbx)
	}
	if len(sbx.EnvCiphertext) != 0 || len(sbx.EnvNonce) != 0 {
		t.Fatal("returned sandbox must not expose ciphertext/nonce")
	}
	if len(sbx.EnvMeta) != 2 || sbx.EnvMeta[0].Key != "API_KEY" || sbx.EnvMeta[0].Last4 != "1234" || sbx.EnvMeta[1].Key != "PORT" {
		t.Fatalf("unexpected EnvMeta: %+v", sbx.EnvMeta)
	}
	// Verify stored row has sealed env and agent received Redact with API_KEY (not PORT).
	stored := f.st.sandboxes[sbx.ID]
	if len(stored.EnvCiphertext) == 0 || len(stored.EnvNonce) == 0 {
		t.Fatal("expected sealed env persisted in store")
	}
	cs := f.agents.calls[0].msg.GetCreateSandbox()
	if !slices.Contains(cs.GetRedact(), secretVal) || slices.Contains(cs.GetRedact(), "8080") {
		t.Fatalf("unexpected Redact list: %v", cs.GetRedact())
	}
	if !cs.GetUseRunsc() || !cs.GetReadonlyRootfs() || cs.GetHardDeadlineUnix() != f.now.Add(24*time.Hour).Unix() {
		t.Fatalf("unexpected CreateSandbox flags: %+v", cs)
	}
	// Audit entry must not contain the secret value.
	if len(f.st.audits) != 1 || strings.Contains(f.st.audits[0].Meta, secretVal) {
		t.Fatalf("unexpected audit entry: %+v", f.st.audits)
	}

	// Cross-org Get returns ErrNotFound.
	if _, err := f.mgr.Get(ctx, "org_b", sbx.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org Get err = %v, want ErrNotFound", err)
	}
}

func TestCreateWithRegistryCredentialAndFailureRedaction(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Seed a private registry credential for org_a on ghcr.io.
	f.st.regCreds["rcr_1"] = &core.RegistryCredential{
		ID: "rcr_1", OrgID: "org_a", Name: "gh", Server: "ghcr.io", Username: "bot",
	}
	ct, nonce, _ := f.sec.SealOrgSecret(ctx, "org_a", registryCredSecretPurpose, "rcr_1", []byte("ghp_verysecretpassword"))
	f.st.regSecrets["rcr_1"] = store.SealedSecret{Cipher: ct, Nonce: nonce}

	// Cross-org access to credential must fail with ErrNotFound.
	if _, err := f.mgr.Create(ctx, "org_b", "usr_2", CreateInput{
		Image: "ghcr.io/acme/private:v1", RegistryCredentialID: "rcr_1",
	}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org reg cred err = %v", err)
	}

	// Host mismatch must fail with ErrInvalid.
	if _, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Image: "docker.io/acme/private:v1", RegistryCredentialID: "rcr_1",
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("host mismatch err = %v", err)
	}

	// Simulate registry auth denial; verify failed row, cleared secrets, and no password leak.
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cs := cmd.GetCreateSandbox(); cs != nil {
			if cs.GetRegistryAuth().GetPassword() != "ghp_verysecretpassword" {
				t.Errorf("expected decrypted registry password on mTLS RPC")
			}
			return &agentpb.CommandResult{Ok: false, Error: "unauthorized: denied for ghp_verysecretpassword"}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Image:                "ghcr.io/acme/private:v1",
		RegistryCredentialID: "rcr_1",
		Env:                  map[string]string{"SECRET": "my-secret-value-123456"},
	})
	if err == nil || strings.Contains(err.Error(), "ghp_verysecretpassword") {
		t.Fatalf("create failure leaked secret or succeeded: %v", err)
	}
	// Stored row must be failed with secrets cleared.
	if len(f.st.sandboxes) != 1 {
		t.Fatalf("expected 1 failed sandbox row, got %d", len(f.st.sandboxes))
	}
	for _, s := range f.st.sandboxes {
		if s.Status != core.SandboxFailed || len(s.EnvCiphertext) != 0 || strings.Contains(s.Error, "ghp_verysecretpassword") {
			t.Fatalf("unexpected failed sandbox row: %+v", s)
		}
	}
}

func TestExecAndFileOperations(t *testing.T) {
	f := newFixture(t)
	ctx := WithActor(context.Background(), "usr_1")

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "python"})
	if err != nil {
		t.Fatal(err)
	}

	// Advance clock by 2m and run sync Exec; verify stdout/stderr, truncation, and activity touch.
	f.now = f.now.Add(2 * time.Minute)
	f.agents.openExecFn = func(_ context.Context, _ string, start *agentpb.SandboxExecStart) (core.SandboxExecStream, error) {
		return newFakeExecStream([]core.SandboxExecEvent{
			{Stream: "stdout", Data: []byte("hello ")},
			{Stream: "stderr", Data: []byte("warn!")},
			{Stream: "stdout", Data: []byte("overflow-tail")},
			{End: &core.SandboxExecEnd{ExitCode: 3, DurationMS: 45}},
		}), nil
	}

	res, err := f.mgr.Exec(ctx, "org_a", sbx.ID, core.SandboxExecRequest{
		Argv:           []string{"python3", "-c", "print('hi')"},
		MaxOutputBytes: 11,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "hello " || res.Stderr != "warn!" || !res.Truncated || res.ExitCode != 3 || res.DurationMS != 45 {
		t.Fatalf("unexpected exec result: %+v", res)
	}
	if got, _ := f.mgr.Get(ctx, "org_a", sbx.ID); !got.LastActivityAt.Equal(f.now) {
		t.Fatalf("expected LastActivityAt updated to %v, got %v", f.now, got.LastActivityAt)
	}

	// Exec validation errors.
	if _, err := f.mgr.Exec(ctx, "org_a", sbx.ID, core.SandboxExecRequest{Argv: []string{"ls"}, Cmd: "ls"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("both argv & cmd err = %v", err)
	}
	if _, err := f.mgr.Exec(ctx, "org_a", sbx.ID, core.SandboxExecRequest{Cmd: "ls", Cwd: "relative/dir"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("relative cwd err = %v", err)
	}

	// File operations + validation.
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		op := cmd.GetSandboxFileOp()
		if op == nil {
			return &agentpb.CommandResult{Ok: true}, nil
		}
		switch op.GetOp() {
		case "read":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxFile{
				SandboxFile: &agentpb.SandboxFileResult{Data: []byte("print(1)\n"), Size: 9},
			}}, nil
		case "write":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxFile{
				SandboxFile: &agentpb.SandboxFileResult{Size: int64(len(op.GetData()))},
			}}, nil
		case "list":
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxFile{
				SandboxFile: &agentpb.SandboxFileResult{
					Entries: []*agentpb.SandboxFileEntry{{Name: "app.py", Path: "/home/user/app.py", Size: 9, Mode: "-rw-r--r--", ModTimeUnix: f.now.Unix()}},
				},
			}}, nil
		case "delete":
			return &agentpb.CommandResult{Ok: true}, nil
		}
		return &agentpb.CommandResult{Ok: false, Error: "unknown"}, nil
	}

	if _, err := f.mgr.WriteFile(ctx, "org_a", sbx.ID, "/home/user/app.py", []byte("print(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rd, err := f.mgr.ReadFile(ctx, "org_a", sbx.ID, "/home/user/app.py")
	if err != nil || string(rd.Data) != "print(1)\n" {
		t.Fatalf("ReadFile = (%+v, %v)", rd, err)
	}
	ls, err := f.mgr.ListFiles(ctx, "org_a", sbx.ID, "", 0)
	if err != nil || len(ls.Entries) != 1 || ls.Entries[0].Name != "app.py" {
		t.Fatalf("ListFiles = (%+v, %v)", ls, err)
	}
	if err := f.mgr.DeleteFile(ctx, "org_a", sbx.ID, "/home/user/app.py"); err != nil {
		t.Fatal(err)
	}

	// Forbidden delete paths.
	for _, bad := range []string{"/", "/home", "/home/user", "/tmp", "/etc/passwd", "/home/user/../../etc/passwd", "relative.txt"} {
		if err := f.mgr.DeleteFile(ctx, "org_a", sbx.ID, bad); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("DeleteFile(%q) err = %v, want ErrInvalid", bad, err)
		}
	}
	// Oversized write rejected.
	if _, err := f.mgr.WriteFile(ctx, "org_a", sbx.ID, "/home/user/big", make([]byte, core.MaxSandboxFileBytes+1), 0o644); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("oversized write err = %v", err)
	}
}

func TestExtendTimeoutClampKillAndDelete(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	// Move near the 24h hard deadline and extend by 1 hour: expires_at must clamp to hard_expires_at.
	f.now = sbx.HardExpiresAt.Add(-10 * time.Minute)
	ext, err := f.mgr.ExtendTimeout(ctx, "org_a", sbx.ID, 3600)
	if err != nil {
		t.Fatal(err)
	}
	if !ext.ExpiresAt.Equal(sbx.HardExpiresAt) || ext.IdleTimeoutSeconds != 3600 {
		t.Fatalf("expected expires_at clamped to %v, got %v (idle=%d)", sbx.HardExpiresAt, ext.ExpiresAt, ext.IdleTimeoutSeconds)
	}

	// Kill succeeds even if node is offline, marks stopped, clears secrets.
	f.agents.sendFn = func(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, agentsrv.ErrNodeOffline
	}
	killed, err := f.mgr.Kill(ctx, "org_a", sbx.ID, "user requested")
	if err != nil || killed.Status != core.SandboxStopped || killed.Error != "user requested" {
		t.Fatalf("Kill = (%+v, %v)", killed, err)
	}
	// Exec on stopped sandbox fails with StateError (ErrConflict).
	if _, err := f.mgr.Exec(ctx, "org_a", sbx.ID, core.SandboxExecRequest{Cmd: "ls"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("exec on stopped err = %v, want ErrConflict", err)
	}
	// Delete removes the record.
	if err := f.mgr.Delete(ctx, "org_a", sbx.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mgr.Get(ctx, "org_a", sbx.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("Get after delete err = %v", err)
	}
}

func TestExposeAndUnexposePreviewPorts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Isolated sandbox refuses ExposePort.
	iso, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkIsolated})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.mgr.ExposePort(ctx, "org_a", iso.ID, 5173, true); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expose on isolated err = %v, want ErrInvalid", err)
	}

	// Internet sandbox exposes up to 2 preview ports.
	netSbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet})
	if err != nil {
		t.Fatal(err)
	}
	res1, err := f.mgr.ExposePort(ctx, "org_a", netSbx.ID, 5173, true)
	if err != nil {
		t.Fatal(err)
	}
	wantSuffix := "-5173.acme.preview.apps.example.com"
	if !strings.HasSuffix(res1.Port.Hostname, wantSuffix) || res1.URL != "https://"+res1.Port.Hostname || !res1.Port.Protected {
		t.Fatalf("unexpected ExposePort result: %+v", res1)
	}
	if !strings.HasPrefix(res1.AccessToken, "bsx_") || len(res1.Port.TokenHash) != 64 {
		t.Fatalf("expected protected ExposePort to issue bsx_ access token and sha256 token hash, got token=%q hash=%q", res1.AccessToken, res1.Port.TokenHash)
	}
	if f.routes.calls != 1 {
		t.Fatalf("expected 1 route refresh, got %d", f.routes.calls)
	}

	// Second port (unprotected) succeeds without issuing an access token; third port exceeds MaxSandboxPreviewPorts (2).
	res2, err := f.mgr.ExposePort(ctx, "org_a", netSbx.ID, 3000, false)
	if err != nil {
		t.Fatal(err)
	}
	if res2.AccessToken != "" || res2.Port.TokenHash != "" {
		t.Fatalf("unprotected port must not issue access token: %+v", res2)
	}
	if _, err := f.mgr.ExposePort(ctx, "org_a", netSbx.ID, 8080, true); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("3rd port err = %v, want ErrInvalid", err)
	}

	// Unexpose port removes it and refreshes routes.
	if err := f.mgr.UnexposePort(ctx, "org_a", netSbx.ID, 5173); err != nil {
		t.Fatal(err)
	}
	got, _ := f.mgr.Get(ctx, "org_a", netSbx.ID)
	if len(got.PreviewPorts) != 1 || got.PreviewPorts[0].ContainerPort != 3000 {
		t.Fatalf("remaining ports = %+v", got.PreviewPorts)
	}

	// Kill clears remaining preview port and refreshes routes.
	beforeRefresh := f.routes.calls
	if _, err := f.mgr.Kill(ctx, "org_a", netSbx.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if f.routes.calls <= beforeRefresh {
		t.Fatal("Kill did not refresh routes when sandbox had preview ports")
	}

	// sslip.io fallback when BaseDomain is empty.
	f.mgr.baseDomain = ""
	netSbx2, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet})
	if err != nil {
		t.Fatal(err)
	}
	resSslip, err := f.mgr.ExposePort(ctx, "org_a", netSbx2.ID, 5173, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(resSslip.Port.Hostname, "-5173.203.0.113.10.sslip.io") {
		t.Fatalf("unexpected sslip.io hostname: %q", resSslip.Port.Hostname)
	}
}

func TestSnapshotsCreateRestoreAndDelete(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "python"})
	if err != nil {
		t.Fatal(err)
	}

	snap, err := f.mgr.CreateSnapshot(ctx, "org_a", "usr_1", sbx.ID, "installed-deps")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(snap.ID, "sbs_") || snap.SizeBytes != 12345 || snap.SHA256 != "deadbeef" || !strings.HasSuffix(snap.StorageKey, ".tar.gz.enc") {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	list, err := f.mgr.ListSnapshots(ctx, "org_a")
	if err != nil || len(list) != 1 || list[0].ID != snap.ID {
		t.Fatalf("ListSnapshots = (%+v, %v)", list, err)
	}

	// Cross-org restore must fail with ErrNotFound.
	if _, err := f.mgr.Create(ctx, "org_b", "usr_2", CreateInput{FromSnapshotID: snap.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org restore err = %v", err)
	}

	// Same-org restore omitting template inherits snap.Template and passes S3 target & keys.
	var sawSnapKey string
	var sawEncKeyLen, sawDecKeys int
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cs := cmd.GetCreateSandbox(); cs != nil {
			sawSnapKey = cs.GetSnapshotKey()
			sawEncKeyLen = len(cs.GetSnapshotEncryption().GetKey())
			sawDecKeys = len(cs.GetSnapshotDecryptionKeys())
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_restored"}}}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	restored, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{FromSnapshotID: snap.ID})
	if err != nil {
		t.Fatal(err)
	}
	if restored.Template != "python" || restored.FromSnapshotID != snap.ID || sawSnapKey != snap.StorageKey || sawEncKeyLen != 32 || sawDecKeys != 1 {
		t.Fatalf("unexpected snapshot restore: sbx=%+v key=%q encLen=%d decKeys=%d", restored, sawSnapKey, sawEncKeyLen, sawDecKeys)
	}

	if err := f.mgr.DeleteSnapshot(ctx, "org_a", snap.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.snaps.deletedKeys, []string{snap.StorageKey}) {
		t.Fatalf("expected remote S3 object %q deleted, got %v", snap.StorageKey, f.snaps.deletedKeys)
	}
	if list, _ := f.mgr.ListSnapshots(ctx, "org_a"); len(list) != 0 {
		t.Fatalf("expected snapshot deleted, got %+v", list)
	}
}

func TestLifecycleReaperReconcileAndDrain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 1) Reaper destroys expired sandboxes (including clearing preview ports) and prunes old rows.
	expSbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet, Env: map[string]string{"K": "secret-val-1234567890"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.mgr.ExposePort(ctx, "org_a", expSbx.ID, 3000, true); err != nil {
		t.Fatal(err)
	}
	oldStopped := &core.Sandbox{
		ID:        "sbx_oldterminal",
		OrgID:     "org_a",
		Status:    core.SandboxStopped,
		StoppedAt: f.now.Add(-8 * 24 * time.Hour),
	}
	f.st.sandboxes[oldStopped.ID] = oldStopped

	f.now = expSbx.ExpiresAt.Add(time.Second)
	routesBefore := f.routes.calls
	f.mgr.ReapOnce(ctx)

	gotExp := f.st.sandboxes[expSbx.ID]
	if gotExp.Status != core.SandboxExpired || len(gotExp.EnvCiphertext) != 0 || len(gotExp.PreviewPorts) != 0 {
		t.Fatalf("reaper did not clean up expired sandbox: %+v", gotExp)
	}
	if f.routes.calls <= routesBefore {
		t.Fatal("reaper did not refresh routes after expiring sandbox with preview port")
	}
	if _, exists := f.st.sandboxes[oldStopped.ID]; exists {
		t.Fatal("reaper did not prune terminal sandbox older than 7 days")
	}

	// 2) ReconcileHello stops unknown orphans but keeps their volumes, stops exited containers, marks vanished stopped, and triggers pool sync.
	settingsJSON, _ := json.Marshal(core.SandboxPlatformSettings{PrepullTemplates: []string{"alpine"}})
	f.st.settings[SystemSettingKey] = settingsJSON

	keepSbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	exitedSbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	vanishedSbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	f.agents.mu.Lock()
	f.agents.calls = nil
	f.agents.mu.Unlock()
	// Advance clock past the 15s running grace window so vanishedSbx is reconciled as missing.
	f.now = f.now.Add(20 * time.Second)

	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1", Runsc: true}, &agentpb.Hello{
		Sandboxes: true,
		Runsc:     true,
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: keepSbx.ID, OrgId: "org_a", ContainerId: keepSbx.ContainerID, State: "running"},
			{SandboxId: exitedSbx.ID, OrgId: "org_a", ContainerId: exitedSbx.ContainerID, State: "exited"},
			{SandboxId: "sbx_orphan", OrgId: "org_a", ContainerId: "ctr_orphan", State: "running"},
		},
	})

	if f.st.sandboxes[keepSbx.ID].Status != core.SandboxRunning {
		t.Fatalf("healthy running sandbox was modified: %+v", f.st.sandboxes[keepSbx.ID])
	}
	if f.st.sandboxes[exitedSbx.ID].Status != core.SandboxStopped {
		t.Fatalf("exited sandbox was not marked stopped: %+v", f.st.sandboxes[exitedSbx.ID])
	}
	if f.st.sandboxes[vanishedSbx.ID].Status != core.SandboxStopped {
		t.Fatalf("vanished sandbox was not marked stopped: %+v", f.st.sandboxes[vanishedSbx.ID])
	}

	var destroyedIDs []string
	var sawPoolSync bool
	for _, c := range f.agents.calls {
		if ds := c.msg.GetDestroySandbox(); ds != nil {
			destroyedIDs = append(destroyedIDs, ds.GetSandboxId())
		}
		if ps := c.msg.GetSandboxPoolSync(); ps != nil {
			sawPoolSync = slices.Equal(ps.GetPrepullImages(), []string{"alpine:3.21"})
		}
	}
	if d, kept := f.agents.volumeCommands("sbx_orphan"); d != 0 || kept != 1 || !slices.Contains(destroyedIDs, exitedSbx.ID) || slices.Contains(destroyedIDs, keepSbx.ID) {
		t.Fatalf("unexpected destroyed IDs during ReconcileHello: %v", destroyedIDs)
	}
	if !sawPoolSync {
		t.Fatal("expected SandboxPoolSync on Hello when prepull is configured")
	}

	// 3) DrainNode destroys remaining active sandboxes on node_1 with "node drained".
	if err := f.mgr.DrainNode(ctx, "node_1"); err != nil {
		t.Fatal(err)
	}
	if got := f.st.sandboxes[keepSbx.ID]; got.Status != core.SandboxStopped || got.Error != "node drained" {
		t.Fatalf("DrainNode did not stop active sandbox: %+v", got)
	}
}

func TestReconcileHelloPrunesStalePreviewPorts(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet})
	if err != nil {
		t.Fatal(err)
	}
	p1, err := f.mgr.ExposePort(ctx, "org_a", sbx.ID, 5173, true)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := f.mgr.ExposePort(ctx, "org_a", sbx.ID, 3000, false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Hello reports only p1 still live (p2 lost after partial restart or mismatched HostPort/BackendAddr).
	routesBefore := f.routes.calls
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1", Runsc: true}, &agentpb.Hello{
		Sandboxes: true,
		Runsc:     true,
		SandboxesRunning: []*agentpb.RunningSandbox{
			{
				SandboxId:   sbx.ID,
				OrgId:       "org_a",
				ContainerId: sbx.ContainerID,
				State:       "running",
				Previews: []*agentpb.RunningSandboxPreview{
					{ContainerPort: int32(p1.Port.ContainerPort), HostPort: int32(p1.Port.HostPort), BackendAddr: p1.Port.BackendAddr},
					// Wrong host port for p2 -> must be pruned!
					{ContainerPort: int32(p2.Port.ContainerPort), HostPort: int32(p2.Port.HostPort + 1), BackendAddr: p2.Port.BackendAddr},
				},
			},
		},
	})
	got, _ := f.mgr.Get(ctx, "org_a", sbx.ID)
	if len(got.PreviewPorts) != 1 || got.PreviewPorts[0].ContainerPort != 5173 {
		t.Fatalf("expected only port 5173 kept, got %+v", got.PreviewPorts)
	}
	if f.routes.calls != routesBefore+1 {
		t.Fatalf("expected route refresh after pruning stale port, calls=%d before=%d", f.routes.calls, routesBefore)
	}

	// 2. Hello after full agent restart reports zero live previews -> all remaining preview ports pruned.
	routesBefore = f.routes.calls
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1", Runsc: true}, &agentpb.Hello{
		Sandboxes: true,
		Runsc:     true,
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: sbx.ID, OrgId: "org_a", ContainerId: sbx.ContainerID, State: "running"},
		},
	})
	got, _ = f.mgr.Get(ctx, "org_a", sbx.ID)
	if len(got.PreviewPorts) != 0 {
		t.Fatalf("expected all preview ports pruned after agent restart, got %+v", got.PreviewPorts)
	}
	if f.routes.calls != routesBefore+1 {
		t.Fatalf("expected route refresh after wiping preview ports, calls=%d before=%d", f.routes.calls, routesBefore)
	}
}

func TestFilePathConfinementAndReadAudit(t *testing.T) {
	f := newFixture(t)
	ctx := WithActor(context.Background(), "usr_1")

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "python"})
	if err != nil {
		t.Fatal(err)
	}
	secretContent := "TOP-SECRET-FILE-PAYLOAD-XYZ"
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if op := cmd.GetSandboxFileOp(); op != nil {
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_SandboxFile{
					SandboxFile: &agentpb.SandboxFileResult{Data: []byte(secretContent), Size: int64(len(secretContent))},
				},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	// Paths outside /home/user and /tmp are rejected on ReadFile, ListFiles, WriteFile, DeleteFile.
	outsidePaths := []string{
		"/proc/1/environ",
		"/sys/kernel/notes",
		"/etc/passwd",
		"/home/user2/secret",
		"/tmp2/secret",
		"/home/user/../../etc/passwd",
		"/tmp/../etc/shadow",
		"/",
		"/home",
	}
	for _, p := range outsidePaths {
		if _, err := f.mgr.ReadFile(ctx, "org_a", sbx.ID, p); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("ReadFile(%q) err = %v, want ErrInvalid", p, err)
		}
		if _, err := f.mgr.ListFiles(ctx, "org_a", sbx.ID, p, 1); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("ListFiles(%q) err = %v, want ErrInvalid", p, err)
		}
		if _, err := f.mgr.WriteFile(ctx, "org_a", sbx.ID, p, []byte("x"), 0o644); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("WriteFile(%q) err = %v, want ErrInvalid", p, err)
		}
		if err := f.mgr.DeleteFile(ctx, "org_a", sbx.ID, p); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("DeleteFile(%q) err = %v, want ErrInvalid", p, err)
		}
	}

	// Roots /home/user and /tmp are allowed for ListFiles/ReadFile, rejected for WriteFile/DeleteFile.
	for _, root := range []string{"/home/user", "/tmp"} {
		if _, err := f.mgr.ListFiles(ctx, "org_a", sbx.ID, root, 1); err != nil {
			t.Fatalf("ListFiles(%q) unexpected err = %v", root, err)
		}
		if _, err := f.mgr.WriteFile(ctx, "org_a", sbx.ID, root, []byte("x"), 0o644); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("WriteFile(%q) err = %v, want ErrInvalid", root, err)
		}
		if err := f.mgr.DeleteFile(ctx, "org_a", sbx.ID, root); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("DeleteFile(%q) err = %v, want ErrInvalid", root, err)
		}
	}

	// Allowed ReadFile records sandbox.file_read audit entry with metadata and NEVER contents.
	f.st.mu.Lock()
	f.st.audits = nil
	f.st.mu.Unlock()
	res, err := f.mgr.ReadFile(ctx, "org_a", sbx.ID, "/tmp/data.txt")
	if err != nil || string(res.Data) != secretContent {
		t.Fatalf("ReadFile(/tmp/data.txt) = (%+v, %v)", res, err)
	}
	f.st.mu.Lock()
	audits := slices.Clone(f.st.audits)
	f.st.mu.Unlock()
	if len(audits) != 1 || audits[0].Action != "sandbox.file_read" || audits[0].ActorID != "usr_1" {
		t.Fatalf("unexpected audits: %+v", audits)
	}
	if strings.Contains(audits[0].Meta, secretContent) {
		t.Fatalf("audit meta leaked file contents: %s", audits[0].Meta)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(audits[0].Meta), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["sandbox_id"] != sbx.ID || meta["path"] != "/tmp/data.txt" || int(meta["size"].(float64)) != len(secretContent) {
		t.Fatalf("unexpected audit meta: %+v", meta)
	}
}

func TestReconcileHelloCreateRaceAndGraceWindows(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 1. In-flight Create racing with ReconcileHello must NOT destroy container or fail row.
	inCreate := make(chan string, 1)
	releaseCreate := make(chan struct{})
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cs := cmd.GetCreateSandbox(); cs != nil {
			inCreate <- cs.GetSandboxId()
			<-releaseCreate
			return &agentpb.CommandResult{
				Ok:     true,
				Result: &agentpb.CommandResult_CreateSandbox{CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cs.GetSandboxId()}},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	createDone := make(chan *core.Sandbox, 1)
	createErr := make(chan error, 1)
	go func() {
		sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
		createDone <- sbx
		createErr <- err
	}()

	creatingID := <-inCreate
	// Advance clock by 5 minutes (even past 2m grace!) while Create is still in flight in m.creating.
	f.now = f.now.Add(5 * time.Minute)
	// First Hello reports the container in "created" state (mid-start) AND then a Hello omits it entirely.
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{
		Sandboxes: true,
		SandboxesRunning: []*agentpb.RunningSandbox{
			{SandboxId: creatingID, OrgId: "org_a", ContainerId: "ctr_mid", State: "created"},
		},
	})
	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{Sandboxes: true})

	close(releaseCreate)
	sbx := <-createDone
	if err := <-createErr; err != nil {
		t.Fatalf("Create failed during concurrent ReconcileHello: %v", err)
	}
	if sbx.Status != core.SandboxRunning {
		t.Fatalf("expected running sandbox after race, got %+v", sbx)
	}
	f.agents.mu.Lock()
	for _, c := range f.agents.calls {
		if ds := c.msg.GetDestroySandbox(); ds != nil && ds.GetSandboxId() == creatingID {
			t.Fatalf("ReconcileHello destroyed in-flight sandbox %s", creatingID)
		}
	}
	f.agents.mu.Unlock()

	// 2. Grace windows when NOT in m.creating:
	// - Freshly running (<15s) missing from Hello stays running.
	// - Recent creating (<2m) missing from Hello stays creating.
	// - Stale creating (>=2m) missing from Hello is marked failed and secrets cleared.
	f.agents.sendFn = nil
	base := f.now
	f.st.mu.Lock()
	f.st.sandboxes["sbx_fresh_run"] = &core.Sandbox{
		ID: "sbx_fresh_run", OrgID: "org_a", NodeID: "node_1", Status: core.SandboxRunning, CreatedAt: base.Add(-10 * time.Second),
	}
	f.st.sandboxes["sbx_recent_creating"] = &core.Sandbox{
		ID: "sbx_recent_creating", OrgID: "org_a", NodeID: "node_1", Status: core.SandboxCreating, CreatedAt: base.Add(-90 * time.Second),
		EnvCiphertext: []byte("keep"), EnvNonce: []byte("keep"),
	}
	f.st.sandboxes["sbx_stale_creating"] = &core.Sandbox{
		ID: "sbx_stale_creating", OrgID: "org_a", NodeID: "node_1", Status: core.SandboxCreating, CreatedAt: base.Add(-3 * time.Minute),
		EnvCiphertext: []byte("wipe"), EnvNonce: []byte("wipe"),
	}
	f.st.mu.Unlock()

	f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{Sandboxes: true})

	f.st.mu.Lock()
	defer f.st.mu.Unlock()
	if f.st.sandboxes["sbx_fresh_run"].Status != core.SandboxRunning {
		t.Fatalf("fresh running (<15s) was prematurely stopped: %+v", f.st.sandboxes["sbx_fresh_run"])
	}
	if f.st.sandboxes["sbx_recent_creating"].Status != core.SandboxCreating {
		t.Fatalf("recent creating (<2m) was prematurely failed: %+v", f.st.sandboxes["sbx_recent_creating"])
	}
	stale := f.st.sandboxes["sbx_stale_creating"]
	if stale.Status != core.SandboxFailed || len(stale.EnvCiphertext) != 0 || len(stale.EnvNonce) != 0 {
		t.Fatalf("stale creating (>=2m) was not failed + secrets cleared: %+v", stale)
	}
}

func TestPreviewPortsConcurrencyAndRollbackUnexpose(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet})
	if err != nil {
		t.Fatal(err)
	}

	// Concurrent ExposePort on two different ports must NOT lose either port via unlocked RMW.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, port := range []int{3000, 5173} {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			_, err := f.mgr.ExposePort(ctx, "org_a", sbx.ID, p, true)
			errs <- err
		}(port)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ExposePort error: %v", err)
		}
	}
	got, _ := f.mgr.Get(ctx, "org_a", sbx.ID)
	if len(got.PreviewPorts) != 2 {
		t.Fatalf("concurrent ExposePort lost a port: %+v", got.PreviewPorts)
	}
	// Verify per-sandbox lock map cleaned up with 0 leaked entries.
	f.mgr.sbxLocksMu.Lock()
	leakedLocks := len(f.mgr.sbxLocks)
	f.mgr.sbxLocksMu.Unlock()
	if leakedLocks != 0 {
		t.Fatalf("expected 0 entries in sbxLocks after unlock, got %d", leakedLocks)
	}

	// If UpdateSandboxPreviewPorts fails after agent expose succeeded, ExposePort rolls back via unexpose!
	sbx2, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet})
	if err != nil {
		t.Fatal(err)
	}
	f.st.mu.Lock()
	f.st.updatePreviewPortsErr = core.ErrNotFound
	f.st.mu.Unlock()
	f.agents.mu.Lock()
	f.agents.calls = nil
	f.agents.mu.Unlock()

	if _, err := f.mgr.ExposePort(ctx, "org_a", sbx2.ID, 8080, true); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected StateError/ErrConflict on failed persist, got %v", err)
	}
	sawExpose, sawUnexpose := false, false
	f.agents.mu.Lock()
	for _, c := range f.agents.calls {
		if ep := c.msg.GetSandboxExposePort(); ep != nil && ep.GetSandboxId() == sbx2.ID && ep.GetContainerPort() == 8080 {
			if ep.GetOp() == "expose" {
				sawExpose = true
			}
			if ep.GetOp() == "unexpose" {
				sawUnexpose = true
			}
		}
	}
	f.agents.mu.Unlock()
	if !sawExpose || !sawUnexpose {
		t.Fatalf("expected expose followed by rollback unexpose, got expose=%v unexpose=%v", sawExpose, sawUnexpose)
	}
}

func TestExposePortToggleProtectionGeneratesAndClearsToken(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet})
	if err != nil {
		t.Fatal(err)
	}
	// Expose initially unprotected.
	r1, err := f.mgr.ExposePort(ctx, "org_a", sbx.ID, 3000, false)
	if err != nil || r1.Port.Protected || r1.AccessToken != "" || r1.Port.TokenHash != "" {
		t.Fatalf("initial unprotected expose = (%+v, %v)", r1, err)
	}
	// Toggle false -> true MUST generate a fresh bsx_ token and store its TokenHash!
	r2, err := f.mgr.ExposePort(ctx, "org_a", sbx.ID, 3000, true)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Port.Protected || !strings.HasPrefix(r2.AccessToken, "bsx_") || len(r2.Port.TokenHash) != 64 {
		t.Fatalf("false->true toggle did not issue token: %+v", r2)
	}
	stored, _ := f.mgr.Get(ctx, "org_a", sbx.ID)
	if len(stored.PreviewPorts) != 1 || !stored.PreviewPorts[0].Protected || stored.PreviewPorts[0].TokenHash != r2.Port.TokenHash {
		t.Fatalf("stored port after false->true = %+v", stored.PreviewPorts)
	}
	// Toggle true -> false MUST clear TokenHash.
	r3, err := f.mgr.ExposePort(ctx, "org_a", sbx.ID, 3000, false)
	if err != nil {
		t.Fatal(err)
	}
	if r3.Port.Protected || r3.AccessToken != "" || r3.Port.TokenHash != "" {
		t.Fatalf("true->false toggle did not clear token: %+v", r3)
	}
	stored, _ = f.mgr.Get(ctx, "org_a", sbx.ID)
	if len(stored.PreviewPorts) != 1 || stored.PreviewPorts[0].Protected || stored.PreviewPorts[0].TokenHash != "" {
		t.Fatalf("stored port after true->false = %+v", stored.PreviewPorts)
	}
}

func TestPreviewHostnameIPv6AndCertNotification(t *testing.T) {
	cases := []struct {
		name     string
		publicIP string
		want     string
		wantErr  bool
	}{
		{"ipv4", "203.0.113.10", "abcd1234-5173.203.0.113.10.sslip.io", false},
		{"ipv4-mapped-v6", "::ffff:203.0.113.10", "abcd1234-5173.203.0.113.10.sslip.io", false},
		{"ipv6 loopback", "::1", "abcd1234-5173.0-0-0-0-0-0-0-1.sslip.io", false},
		{"ipv6 compressed", "2001:db8::1", "abcd1234-5173.2001-db8-0-0-0-0-0-1.sslip.io", false},
		{"invalid ip", "not-an-ip", "", true},
		{"ip with port", "203.0.113.10:8080", "", true},
		{"ipv6 with zone", "fe80::1%eth0", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := previewHostname("sbx_abcd1234ef", 5173, "acme", "", tc.publicIP)
			if tc.wantErr {
				var ue *UnavailableError
				if !errors.As(err, &ue) {
					t.Fatalf("err = %v, want UnavailableError", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("previewHostname(%q) = (%q, %v), want %q", tc.publicIP, got, err, tc.want)
			}
		})
	}

	// ExposePort and UnexposePort must call Certs.DomainsChanged().
	f := newFixture(t)
	ctx := context.Background()
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "node", NetworkMode: core.SandboxNetworkInternet})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.mgr.ExposePort(ctx, "org_a", sbx.ID, 5173, true); err != nil {
		t.Fatal(err)
	}
	if f.certs.calls != 1 {
		t.Fatalf("expected Certs.DomainsChanged called once on ExposePort, got %d", f.certs.calls)
	}
	if err := f.mgr.UnexposePort(ctx, "org_a", sbx.ID, 5173); err != nil {
		t.Fatal(err)
	}
	if f.certs.calls != 2 {
		t.Fatalf("expected Certs.DomainsChanged called again on UnexposePort, got %d", f.certs.calls)
	}
}

func TestCreateUpdateRunningFailureCleansUpQuotaAndSecrets(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.st.updateRunningErr = errors.New("db write failed with sk-env-secret-9999")

	_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "alpine",
		Env:      map[string]string{"API_KEY": "sk-env-secret-9999"},
	})
	if err == nil {
		t.Fatal("expected Create error when UpdateSandboxRunning fails")
	}
	if strings.Contains(err.Error(), "sk-env-secret-9999") {
		t.Fatalf("error leaked env secret: %v", err)
	}
	// Quota usage must be 0, row marked failed, secrets cleared, and agent received DestroySandbox.
	cnt, _, _, _ := f.st.Org("org_a").ActiveSandboxUsage(ctx)
	if cnt != 0 {
		t.Fatalf("active sandbox usage leaked: cnt=%d", cnt)
	}
	if len(f.st.sandboxes) != 1 {
		t.Fatalf("expected 1 sandbox row, got %d", len(f.st.sandboxes))
	}
	for _, s := range f.st.sandboxes {
		if s.Status != core.SandboxFailed || len(s.EnvCiphertext) != 0 || len(s.EnvNonce) != 0 || strings.Contains(s.Error, "sk-env-secret-9999") {
			t.Fatalf("row not cleaned up properly: %+v", s)
		}
	}
	sawDestroy := false
	for _, c := range f.agents.calls {
		if c.msg.GetDestroySandbox() != nil {
			sawDestroy = true
		}
	}
	if !sawDestroy {
		t.Fatal("expected DestroySandbox called on UpdateSandboxRunning failure")
	}
}

func TestDynamicRegistryAddrAndPortStripping(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Dynamic change of registry address (simulating mesh registry address assigned after startup).
	f.registryAddr = "100.64.0.1:5000"
	for _, blocked := range []string{
		"100.64.0.1:5000/org/app:v1",
		"100.64.0.1/org/app:v1",
		"100.64.0.1:5001/org/app:v1",
	} {
		if _, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Image: blocked}); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("expected internal registry image %q rejected, got %v", blocked, err)
		}
	}
	// Changing registry address dynamically allows previous address if not current and blocks the new one.
	f.registryAddr = "reg.mesh.internal"
	if _, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Image: "reg.mesh.internal:5000/app:1"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected port-qualified match on bare registry host rejected, got %v", err)
	}
	if _, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Image: "ghcr.io/acme/ok:v1"}); err != nil {
		t.Fatalf("expected public image allowed, got %v", err)
	}
}

func TestTouchActivityMonotonicWithExtendTimeout(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine", IdleTimeoutSeconds: 300})
	if err != nil {
		t.Fatal(err)
	}
	// Extend timeout to 1800s.
	ext, err := f.mgr.ExtendTimeout(ctx, "org_a", sbx.ID, 1800)
	if err != nil {
		t.Fatal(err)
	}
	// Call touchActivity with the stale pre-extend sbx snapshot (IdleTimeoutSeconds=300):
	// expires_at MUST NOT shrink below ext.ExpiresAt.
	f.now = f.now.Add(10 * time.Second)
	if err := f.mgr.touchActivity(ctx, "org_a", sbx); err != nil {
		t.Fatal(err)
	}
	got, _ := f.mgr.Get(ctx, "org_a", sbx.ID)
	if got.ExpiresAt.Before(ext.ExpiresAt) || got.IdleTimeoutSeconds != 1800 {
		t.Fatalf("touchActivity shrank expires_at: got=%v (idle=%d), extended=%v", got.ExpiresAt, got.IdleTimeoutSeconds, ext.ExpiresAt)
	}
}

func TestSecretScrubbingAndOrphanSnapshotCleanup(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "python"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Agent failure containing S3 SecretKey and AccessKey must be scrubbed in returned error.
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cmd.GetSandboxSnapshotOp() != nil {
			return &agentpb.CommandResult{
				Ok:    false,
				Error: "s3 put failed for ak-secret-access with sk-super-secret-key",
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	_, err = f.mgr.CreateSnapshot(ctx, "org_a", "usr_1", sbx.ID, "snap-fail")
	if err == nil {
		t.Fatal("expected CreateSnapshot failure")
	}
	if strings.Contains(err.Error(), "sk-super-secret-key") || strings.Contains(err.Error(), "ak-secret-access") {
		t.Fatalf("CreateSnapshot error leaked S3 credentials: %v", err)
	}

	// 2. DB persist failure after agent S3 upload triggers orphan S3 object deletion.
	f.agents.sendFn = nil
	f.st.createSnapshotErr = errors.New("sqlite disk full")
	_, err = f.mgr.CreateSnapshot(ctx, "org_a", "usr_1", sbx.ID, "snap-orphan")
	if err == nil {
		t.Fatal("expected CreateSnapshot failure on DB error")
	}
	f.snaps.mu.Lock()
	deleted := slices.Clone(f.snaps.deletedKeys)
	f.snaps.mu.Unlock()
	if len(deleted) != 1 || !strings.HasPrefix(deleted[0], "berth/sandboxes/org_a/sbs_") {
		t.Fatalf("expected orphan S3 object cleaned up, got deleted=%v", deleted)
	}

	// 3. Create failure scrubs private in.Env values and S3 secrets as well.
	f.st.createSnapshotErr = nil
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cmd.GetCreateSandbox() != nil {
			return &agentpb.CommandResult{
				Ok:    false,
				Error: "container env leak: super-private-env-token-42",
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	_, err = f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "alpine",
		Env:      map[string]string{"MY_TOKEN": "super-private-env-token-42"},
	})
	if err == nil || strings.Contains(err.Error(), "super-private-env-token-42") {
		t.Fatalf("Create error leaked private env value: %v", err)
	}
}

func TestBuildPoolSyncRespectsNodeRunscCapability(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	f.agents.connected = []string{"node_runsc", "node_std"}
	f.agents.sbxNodes = map[string]bool{"node_runsc": true, "node_std": true}
	f.agents.runscNodes = map[string]bool{"node_runsc": true, "node_std": false}

	// 1. AllowStandardRuntime=false: runsc node gets UseRunsc=true + WarmPool; non-runsc node gets empty WarmPool and UseRunsc=true.
	if err := f.mgr.UpdatePlatformSettings(ctx, core.SandboxPlatformSettings{
		AllowStandardRuntime: false,
		PrepullTemplates:     []string{"alpine"},
		WarmPool:             map[string]int{"python": 2},
	}); err != nil {
		t.Fatal(err)
	}
	gotByNode := map[string]*agentpb.SandboxPoolSync{}
	for _, c := range f.agents.calls {
		if ps := c.msg.GetSandboxPoolSync(); ps != nil {
			gotByNode[c.nodeID] = ps
		}
	}
	if ps := gotByNode["node_runsc"]; ps == nil || !ps.GetUseRunsc() || ps.GetWarmPool()["python:3.13-slim"] != 2 {
		t.Fatalf("node_runsc pool sync = %+v, want UseRunsc=true and warm python=2", ps)
	}
	if ps := gotByNode["node_std"]; ps == nil || !ps.GetUseRunsc() || len(ps.GetWarmPool()) != 0 || !slices.Equal(ps.GetPrepullImages(), []string{"alpine:3.21"}) {
		t.Fatalf("node_std (standard disabled) pool sync = %+v, want empty WarmPool and UseRunsc=true", ps)
	}

	// 2. AllowStandardRuntime=true: runsc node STILL gets UseRunsc=true; non-runsc node gets UseRunsc=false + WarmPool!
	f.agents.calls = nil
	if err := f.mgr.UpdatePlatformSettings(ctx, core.SandboxPlatformSettings{
		AllowStandardRuntime: true,
		PrepullTemplates:     []string{"alpine"},
		WarmPool:             map[string]int{"python": 2},
	}); err != nil {
		t.Fatal(err)
	}
	gotByNode = map[string]*agentpb.SandboxPoolSync{}
	for _, c := range f.agents.calls {
		if ps := c.msg.GetSandboxPoolSync(); ps != nil {
			gotByNode[c.nodeID] = ps
		}
	}
	if ps := gotByNode["node_runsc"]; ps == nil || !ps.GetUseRunsc() || ps.GetWarmPool()["python:3.13-slim"] != 2 {
		t.Fatalf("node_runsc (standard enabled) pool sync = %+v, want UseRunsc=true", ps)
	}
	if ps := gotByNode["node_std"]; ps == nil || ps.GetUseRunsc() || ps.GetWarmPool()["python:3.13-slim"] != 2 {
		t.Fatalf("node_std (standard enabled) pool sync = %+v, want UseRunsc=false and warm python=2", ps)
	}
}

func TestCustomSandboxTemplatesLifecycleAndLaunch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 1. Create custom template with allowlist and encrypted env.
	tpl, err := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_owner", CustomTemplateInput{
		Name:               "arch-ml",
		Description:        "Minimal Arch Linux with PyPI allowlist",
		Image:              "archlinux:base",
		CPUMilli:           1500,
		MemoryMB:           1024,
		DiskMB:             512,
		PidsLimit:          512,
		NetworkMode:        core.SandboxNetworkAllowlist,
		EgressAllowlist:    []string{"pypi.org", "archlinux.org"},
		RootfsMode:         core.SandboxRootfsWritable,
		IdleTimeoutSeconds: 600,
		Env: map[string]string{
			"API_SECRET": "tpl-secret-1234",
			"MODE":       "eval",
		},
	})
	if err != nil {
		t.Fatalf("CreateCustomTemplate: %v", err)
	}
	if tpl.ID == "" || tpl.Image != "archlinux:base" || tpl.CPUMilli != 1500 || tpl.MemoryMB != 1024 {
		t.Fatalf("unexpected template: %+v", tpl)
	}
	if len(tpl.EnvCiphertext) != 0 || len(tpl.EnvNonce) != 0 || len(tpl.EnvMeta) != 2 {
		t.Fatalf("template response leaked ciphertext or dropped env meta: %+v", tpl)
	}

	// Duplicate case-insensitive name fails with ErrConflict.
	if _, err := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_owner", CustomTemplateInput{
		Name:  "ARCH-ML",
		Image: "alpine:3.21",
	}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate name err = %v, want ErrConflict", err)
	}
	// Cross-tenant get/launch fails with ErrNotFound.
	if _, err := f.mgr.GetCustomTemplate(ctx, "org_b", tpl.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org GetCustomTemplate = %v, want ErrNotFound", err)
	}
	if _, err := f.mgr.Create(ctx, "org_b", "usr_other", CreateInput{TemplateID: tpl.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org launch from template_id = %v, want ErrNotFound", err)
	}

	// 2. Launch sandbox from custom template, overriding memory and one env var.
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_owner", CreateInput{
		Name:       "run-from-custom",
		TemplateID: tpl.ID,
		MemoryMB:   768,
		Env: map[string]string{
			"MODE":  "override",
			"EXTRA": "val-9999",
		},
	})
	if err != nil {
		t.Fatalf("Create from template_id: %v", err)
	}
	if sbx.Image != "archlinux:base" || sbx.Template != "arch-ml" || sbx.CPUMilli != 1500 || sbx.MemoryMB != 768 || sbx.DiskMB != 512 || sbx.RootfsMode != core.SandboxRootfsWritable || sbx.IdleTimeoutSeconds != 600 {
		t.Fatalf("sandbox did not inherit/override custom template fields: %+v", sbx)
	}
	if !slices.Equal(sbx.EgressAllowlist, []string{"pypi.org", "archlinux.org"}) {
		t.Fatalf("sandbox allowlist = %v", sbx.EgressAllowlist)
	}
	var lastCreate *agentpb.CreateSandbox
	for _, c := range f.agents.calls {
		if cs := c.msg.GetCreateSandbox(); cs != nil && cs.GetSandboxId() == sbx.ID {
			lastCreate = cs
		}
	}
	if lastCreate == nil {
		t.Fatal("missing CreateSandbox agent call")
	}
	if lastCreate.GetTemplate() != "" {
		t.Fatalf("custom template must not pass Template to agent warm pool, got %q", lastCreate.GetTemplate())
	}
	if lastCreate.GetEnv()["API_SECRET"] != "tpl-secret-1234" || lastCreate.GetEnv()["MODE"] != "override" || lastCreate.GetEnv()["EXTRA"] != "val-9999" {
		t.Fatalf("merged env sent to agent = %+v", lastCreate.GetEnv())
	}

	// 3. Custom template with runtime_mode=standard is still blocked when allow_standard_runtime=false.
	stdTpl, err := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_owner", CustomTemplateInput{
		Name:        "std-custom",
		Image:       "debian:bookworm-slim",
		RuntimeMode: core.SandboxRuntimeStandard,
	})
	if err != nil {
		t.Fatalf("create standard custom template: %v", err)
	}
	if _, err := f.mgr.Create(ctx, "org_a", "usr_owner", CreateInput{TemplateID: stdTpl.ID}); !errors.Is(err, core.ErrForbidden) {
		t.Fatalf("standard custom template launch while disabled = %v, want ErrForbidden", err)
	}

	// 4. Partial update: switch network_mode to isolated (clears allowlist) and clear env.
	iso := core.SandboxNetworkIsolated
	emptyEnv := map[string]string{}
	desc := "Updated description"
	updated, err := f.mgr.UpdateCustomTemplate(ctx, "org_a", "usr_owner", tpl.ID, CustomTemplateUpdate{
		Description: &desc,
		NetworkMode: &iso,
		Env:         &emptyEnv,
	})
	if err != nil {
		t.Fatalf("UpdateCustomTemplate: %v", err)
	}
	if updated.Description != desc || updated.NetworkMode != core.SandboxNetworkIsolated || len(updated.EgressAllowlist) != 0 || len(updated.EnvMeta) != 0 {
		t.Fatalf("unexpected updated template: %+v", updated)
	}

	// 5. Delete custom template.
	if err := f.mgr.DeleteCustomTemplate(ctx, "org_a", "usr_owner", tpl.ID); err != nil {
		t.Fatalf("DeleteCustomTemplate: %v", err)
	}
	if _, err := f.mgr.GetCustomTemplate(ctx, "org_a", tpl.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted template still readable: %v", err)
	}
}

func TestBuiltinAgentTemplateSmartDefaultsAndStats(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Launching claude-code without explicit network_mode inherits allowlist + elevated defaults.
	claude, err := f.mgr.Create(ctx, "org_a", "usr_owner", CreateInput{Template: "claude-code"})
	if err != nil {
		t.Fatalf("Create claude-code: %v", err)
	}
	if claude.NetworkMode != core.SandboxNetworkAllowlist || claude.CPUMilli != 2000 || claude.MemoryMB != 1024 || claude.DiskMB != 512 {
		t.Fatalf("claude-code did not apply smart presets: %+v", claude)
	}
	if !slices.Contains(claude.EgressAllowlist, "api.anthropic.com") {
		t.Fatalf("claude-code allowlist = %v, want api.anthropic.com", claude.EgressAllowlist)
	}

	// Explicit isolated override on codex must be respected (zero surprise egress).
	codexIso, err := f.mgr.Create(ctx, "org_a", "usr_owner", CreateInput{
		Template:    "codex",
		NetworkMode: core.SandboxNetworkIsolated,
	})
	if err != nil {
		t.Fatalf("Create codex isolated: %v", err)
	}
	if codexIso.NetworkMode != core.SandboxNetworkIsolated || len(codexIso.EgressAllowlist) != 0 {
		t.Fatalf("explicit isolated override ignored: %+v", codexIso)
	}

	// Live Stats returns agent-reported CPU/RAM/mounts and degrades gracefully when unavailable.
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if u := cmd.GetSandboxUsage(); u != nil {
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_SandboxUsage{
					SandboxUsage: &agentpb.SandboxUsageResult{
						CpuMilli: 45,
						MemoryMb: 128,
						Mounts: []*agentpb.SandboxMountUsage{
							{Path: "/home/user", Label: "workspace", Fstype: "tmpfs", ReadOnly: false, UsedBytes: 10240, LimitBytes: 512 << 20},
							{Path: "/tmp", Label: "tmp", Fstype: "tmpfs", ReadOnly: false, UsedBytes: 4096, LimitBytes: 64 << 20},
							{Path: "/", Label: "rootfs", Fstype: "overlay", ReadOnly: true, UsedBytes: -1, LimitBytes: 0},
						},
					},
				},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	stats, err := f.mgr.Stats(ctx, "org_a", claude.ID)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.CPUMilli != 45 || stats.MemoryMB != 128 || len(stats.Mounts) != 3 || stats.Mounts[0].UsedBytes != 10240 {
		t.Fatalf("unexpected live stats: %+v", stats)
	}
	// Cross-org stats lookup returns ErrNotFound.
	if _, err := f.mgr.Stats(ctx, "org_b", claude.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org Stats err = %v, want ErrNotFound", err)
	}
}

func TestReaperSkipsCreatingAndTerminatedCreateReturnsConflict(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 1. Slow create with min idle timeout (60s): creating ExpiresAt must be >= createTimeout+reconcileCreatingGrace,
	//    AND ReapOnce must skip in-flight creates even if clock jumps past ExpiresAt!
	inCreate := make(chan string, 1)
	releaseCreate := make(chan struct{})
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cs := cmd.GetCreateSandbox(); cs != nil {
			inCreate <- cs.GetSandboxId()
			<-releaseCreate
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_CreateSandbox{
					CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cs.GetSandboxId()},
				},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	startNow := f.now
	doneCh := make(chan *core.Sandbox, 1)
	errCh := make(chan error, 1)
	go func() {
		sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
			Template:           "alpine",
			IdleTimeoutSeconds: core.MinSandboxIdleTimeoutSeconds, // 60s
		})
		doneCh <- sbx
		errCh <- err
	}()

	sbxID := <-inCreate
	f.st.mu.Lock()
	creatingRow := *f.st.sandboxes[sbxID]
	f.st.mu.Unlock()
	wantMinExp := startNow.Add(f.mgr.createTimeout + reconcileCreatingGrace)
	if creatingRow.ExpiresAt.Before(wantMinExp) {
		t.Fatalf("creating ExpiresAt = %v, want >= %v", creatingRow.ExpiresAt, wantMinExp)
	}

	// Jump clock 2 minutes (past 60s idle) AND even past creatingRow.ExpiresAt: reaper MUST skip isCreating.
	f.now = creatingRow.ExpiresAt.Add(time.Minute)
	f.mgr.ReapOnce(ctx)
	f.st.mu.Lock()
	if f.st.sandboxes[sbxID].Status != core.SandboxCreating {
		t.Fatalf("reaper killed actively creating sandbox: %+v", f.st.sandboxes[sbxID])
	}
	f.st.mu.Unlock()

	// Finish create; UpdateSandboxRunning resets ExpiresAt to startedAt + idleDur (60s).
	finishNow := startNow.Add(90 * time.Second)
	f.now = finishNow
	close(releaseCreate)
	sbx := <-doneCh
	if err := <-errCh; err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	wantRunExp := finishNow.Add(time.Duration(core.MinSandboxIdleTimeoutSeconds) * time.Second)
	if !sbx.ExpiresAt.Equal(wantRunExp) {
		t.Fatalf("running ExpiresAt = %v, want %v", sbx.ExpiresAt, wantRunExp)
	}

	// 2. If sandbox is killed mid-create before UpdateSandboxRunning, Create returns StateError (409), NOT ErrNotFound (404).
	inCreate2 := make(chan string, 1)
	releaseCreate2 := make(chan struct{})
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cs := cmd.GetCreateSandbox(); cs != nil {
			inCreate2 <- cs.GetSandboxId()
			<-releaseCreate2
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_CreateSandbox{
					CreateSandbox: &agentpb.CreateSandboxResult{ContainerId: "ctr_" + cs.GetSandboxId()},
				},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	errCh2 := make(chan error, 1)
	go func() {
		_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
		errCh2 <- err
	}()
	sbxID2 := <-inCreate2
	if _, err := f.mgr.Kill(ctx, "org_a", sbxID2, "cancelled by user"); err != nil {
		t.Fatalf("Kill mid-create: %v", err)
	}
	close(releaseCreate2)
	err := <-errCh2
	var se *StateError
	if !errors.As(err, &se) || !errors.Is(err, core.ErrConflict) || errors.Is(err, core.ErrNotFound) {
		t.Fatalf("terminated create err = %v, want *StateError (ErrConflict), not ErrNotFound", err)
	}
	if got := f.st.sandboxes[sbxID2]; got.Status != core.SandboxStopped {
		t.Fatalf("killed sandbox status clobbered: %+v", got)
	}
}

func TestPlacementErrorSanitization(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "insufficient memory strips node name and free MB",
			err:  fmt.Errorf("node secret-worker-eu-1 has 1234 MB free memory, need 8192 MB: %w: %w", scheduler.ErrInsufficientSandboxMemory, scheduler.ErrNoNode),
			want: scheduler.ErrInsufficientSandboxMemory.Error(),
		},
		{
			name: "runsc strips node label",
			err:  fmt.Errorf("node prod-worker-9 does not have gVisor (runsc): %w: %w", scheduler.ErrNoRunscNode, scheduler.ErrNoNode),
			want: scheduler.ErrNoRunscNode.Error(),
		},
		{
			name: "egress strips node label",
			err:  fmt.Errorf("node prod-worker-9 does not enforce sandbox egress isolation: %w: %w", scheduler.ErrNoSandboxEgressNode, scheduler.ErrNoNode),
			want: scheduler.ErrNoSandboxEgressNode.Error(),
		},
		{
			name: "outside regions strips node label and region",
			err:  fmt.Errorf("%w: node prod-worker-9 (region eu-west) is outside the deployment regions us-east: %w", scheduler.ErrOutsideRegions, scheduler.ErrNoNode),
			want: scheduler.ErrOutsideRegions.Error(),
		},
		{
			name: "not isolated strips node names and iptables reason",
			err:  fmt.Errorf("%w (prod-worker-9: iptables missing): %w", scheduler.ErrNotIsolated, scheduler.ErrNoNode),
			want: scheduler.ErrNotIsolated.Error(),
		},
		{
			name: "cordoned node strips node name",
			err:  fmt.Errorf("node prod-worker-9 is not schedulable: %w", scheduler.ErrNoNode),
			want: scheduler.ErrNoNode.Error(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.picker.err = tc.err
			_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
			var ue *UnavailableError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v, want *UnavailableError", err)
			}
			if ue.Message != tc.want {
				t.Fatalf("message = %q, want %q", ue.Message, tc.want)
			}
			for _, leaked := range []string{"secret-worker-eu-1", "prod-worker-9", "1234", "8192", "iptables"} {
				if strings.Contains(ue.Message, leaked) {
					t.Fatalf("placement error leaked %q: %q", leaked, ue.Message)
				}
			}
		})
	}
}

func TestCreateProjectValidationOrderAndDeletingProject(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	f.st.projects["prj_a"] = &core.Project{ID: "prj_a", OrgID: "org_a", Name: "Alpha"}
	f.st.projects["prj_a_del"] = &core.Project{ID: "prj_a_del", OrgID: "org_a", Name: "Dying", Deleting: true}
	f.st.projects["prj_b"] = &core.Project{ID: "prj_b", OrgID: "org_b", Name: "Beta"}

	// Cross-org ProjectID MUST return ErrNotFound even when runtime_mode=standard (403),
	// quota would fail (429), and node picker would fail (503).
	f.quota.err = core.ErrQuotaExceeded
	f.picker.err = scheduler.ErrNoNode
	if _, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		ProjectID:   "prj_b",
		Template:    "alpine",
		RuntimeMode: core.SandboxRuntimeStandard,
	}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org ProjectID err = %v, want ErrNotFound", err)
	}

	// Deleting project returns StateError (409) before runtime_mode/quota/placement checks.
	_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		ProjectID:   "prj_a_del",
		Template:    "alpine",
		RuntimeMode: core.SandboxRuntimeStandard,
	})
	var se *StateError
	if !errors.As(err, &se) || !errors.Is(err, core.ErrConflict) {
		t.Fatalf("deleting ProjectID err = %v, want *StateError", err)
	}

	// Valid org_a project succeeds once quota and picker are clear.
	f.quota.err = nil
	f.picker.err = nil
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		ProjectID: "prj_a",
		Template:  "alpine",
	})
	if err != nil || sbx.ProjectID != "prj_a" {
		t.Fatalf("valid ProjectID create = (%+v, %v)", sbx, err)
	}
}

func TestCustomTemplateNameCollisionsAndSnapshotRestoreSafety(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Reject built-in names (case-insensitive) and stpl_-prefixed names on create.
	for _, badName := range []string{"claude-code", "CLAUDE-CODE", "codex", "python", "Alpine", "stpl_1234", "STPL_evil"} {
		if _, err := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_1", CustomTemplateInput{
			Name:  badName,
			Image: "alpine:3.21",
		}); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("CreateCustomTemplate(%q) = %v, want ErrInvalid", badName, err)
		}
	}

	// Reject renaming an existing custom template to a built-in name or stpl_ prefix.
	tpl, err := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_1", CustomTemplateInput{
		Name:  "my-custom",
		Image: "alpine:3.21",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, badName := range []string{"codex", "stpl_renamed"} {
		n := badName
		if _, err := f.mgr.UpdateCustomTemplate(ctx, "org_a", "usr_1", tpl.ID, CustomTemplateUpdate{Name: &n}); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("UpdateCustomTemplate(%q) = %v, want ErrInvalid", badName, err)
		}
	}

	// Snapshot whose Template matches a built-in name ("claude-code") but whose Image does NOT
	// match the built-in image must restore using snap.Image and isolated network mode (no silent allowlist elevation).
	legacySnap := &core.SandboxSnapshot{
		ID:         "sbs_legacy",
		OrgID:      "org_a",
		Name:       "from-legacy-custom",
		Template:   "claude-code",
		Image:      "ghcr.io/acme/custom-agent:v1",
		StorageKey: "berth/sandboxes/org_a/sbs_legacy.tar.gz.enc",
	}
	f.st.snapshots[legacySnap.ID] = legacySnap

	restored, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{FromSnapshotID: legacySnap.ID})
	if err != nil {
		t.Fatalf("restore legacy snapshot: %v", err)
	}
	if restored.Image != "ghcr.io/acme/custom-agent:v1" {
		t.Fatalf("restored image = %q, want custom snapshot image", restored.Image)
	}
	if restored.NetworkMode != core.SandboxNetworkIsolated || len(restored.EgressAllowlist) != 0 {
		t.Fatalf("restored legacy snapshot inherited built-in egress policy: mode=%q allowlist=%v", restored.NetworkMode, restored.EgressAllowlist)
	}
}

func TestCreateFailureRaceAndTypedDiagnostics(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 1. Failing Create racing with concurrent Kill must NOT overwrite SandboxStopped with SandboxFailed.
	inCreate := make(chan string, 1)
	releaseFail := make(chan struct{})
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cs := cmd.GetCreateSandbox(); cs != nil {
			inCreate <- cs.GetSandboxId()
			<-releaseFail
			return &agentpb.CommandResult{Ok: false, Error: "container exited during startup"}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
		errCh <- err
	}()
	sbxID := <-inCreate
	if _, err := f.mgr.Kill(ctx, "org_a", sbxID, "operator stop"); err != nil {
		t.Fatal(err)
	}
	close(releaseFail)
	<-errCh
	if got := f.st.sandboxes[sbxID]; got.Status != core.SandboxStopped || got.Error != "operator stop" {
		t.Fatalf("failing Create clobbered concurrent Kill: %+v", got)
	}

	// 2. Typed non-500 errors on user-actionable pull failures & timeouts.
	t.Run("manifest unknown returns InputError on image", func(t *testing.T) {
		f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
			if cmd.GetCreateSandbox() != nil {
				return &agentpb.CommandResult{Ok: false, Error: "manifest unknown: manifest unknown"}, nil
			}
			return &agentpb.CommandResult{Ok: true}, nil
		}
		_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Image: "ghcr.io/acme/nope:v99"})
		var ie *InputError
		if !errors.As(err, &ie) || ie.Field != "image" || !strings.Contains(ie.Message, "image not found on registry ghcr.io") {
			t.Fatalf("err = %v, want *InputError on image", err)
		}
	})

	t.Run("registry auth error with credential returns InputError on registry_credential_id", func(t *testing.T) {
		f.st.regCreds["rcr_a"] = &core.RegistryCredential{ID: "rcr_a", OrgID: "org_a", Name: "gh", Server: "ghcr.io", Username: "bot"}
		ct, nc, _ := f.sec.SealOrgSecret(ctx, "org_a", registryCredSecretPurpose, "rcr_a", []byte("ghp_secretpass123"))
		f.st.regSecrets["rcr_a"] = store.SealedSecret{Cipher: ct, Nonce: nc}
		f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
			if cmd.GetCreateSandbox() != nil {
				return &agentpb.CommandResult{Ok: false, Error: "unauthorized: 401"}, nil
			}
			return &agentpb.CommandResult{Ok: true}, nil
		}
		_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Image: "ghcr.io/acme/priv:v1", RegistryCredentialID: "rcr_a"})
		var ie *InputError
		if !errors.As(err, &ie) || ie.Field != "registry_credential_id" || !strings.Contains(ie.Message, "refused access") {
			t.Fatalf("err = %v, want *InputError on registry_credential_id", err)
		}
	})

	t.Run("create timeout returns UnavailableError without node ID", func(t *testing.T) {
		f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
			if cmd.GetCreateSandbox() != nil {
				return nil, context.DeadlineExceeded
			}
			return &agentpb.CommandResult{Ok: true}, nil
		}
		_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
		var ue *UnavailableError
		if !errors.As(err, &ue) || strings.Contains(ue.Message, "node_1") {
			t.Fatalf("timeout err = %v, want *UnavailableError without node ID", err)
		}
	})
}

func TestSecretHygieneBasicAuthUTF8AuditSummaryAndCustomTemplateAudit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// 1. Base64 HTTP Basic Auth ("bot:ghp_topsecretpassword") is scrubbed from create failure diagnostics.
	f.st.regCreds["rcr_basic"] = &core.RegistryCredential{ID: "rcr_basic", OrgID: "org_a", Name: "gh", Server: "ghcr.io", Username: "bot"}
	ct, nc, _ := f.sec.SealOrgSecret(ctx, "org_a", registryCredSecretPurpose, "rcr_basic", []byte("ghp_topsecretpassword"))
	f.st.regSecrets["rcr_basic"] = store.SealedSecret{Cipher: ct, Nonce: nc}
	basicB64 := base64.StdEncoding.EncodeToString([]byte("bot:ghp_topsecretpassword"))

	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cmd.GetCreateSandbox() != nil {
			return &agentpb.CommandResult{Ok: false, Error: "transport header Authorization: Basic " + basicB64 + " failed"}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	_, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Image:                "ghcr.io/acme/priv:v1",
		RegistryCredentialID: "rcr_basic",
	})
	if err == nil || strings.Contains(err.Error(), basicB64) || strings.Contains(err.Error(), "ghp_topsecretpassword") {
		t.Fatalf("Create error leaked Basic Auth secret: %v", err)
	}
	for _, s := range f.st.sandboxes {
		if strings.Contains(s.Error, basicB64) || strings.Contains(s.Error, "ghp_topsecretpassword") {
			t.Fatalf("persisted sandbox Error leaked Basic Auth secret: %q", s.Error)
		}
	}

	// 2. auditExecSummary scrubs private req.Env values (respecting PublicLogVariable and shared-value rule)
	//    and truncates multi-byte UTF-8 safely without splitting runes.
	sum := auditExecSummary(core.SandboxExecRequest{
		Cmd: "curl -H 'Authorization: Bearer sk-exec-secret-999' -p 8080 " + strings.Repeat("世", 120),
		Env: map[string]string{
			"API_TOKEN": "sk-exec-secret-999",
			"PORT":      "8080",
		},
	})
	if strings.Contains(sum, "sk-exec-secret-999") {
		t.Fatalf("auditExecSummary leaked private env value: %q", sum)
	}
	if !strings.Contains(sum, "8080") {
		t.Fatalf("auditExecSummary should preserve public PORT value: %q", sum)
	}
	if len(sum) > maxAuditCmdSummaryLen || !utf8.ValidString(sum) {
		t.Fatalf("auditExecSummary invalid UTF-8 or over limit (len=%d, valid=%v): %q", len(sum), utf8.ValidString(sum), sum)
	}
	// Shared value with a private variable IS redacted (Hard Rule 5).
	shared := auditExecSummary(core.SandboxExecRequest{
		Cmd: "echo /data/shared",
		Env: map[string]string{
			"DATA_DIR":   "/data/shared",
			"SECRET_NUM": "/data/shared",
		},
	})
	if strings.Contains(shared, "/data/shared") {
		t.Fatalf("auditExecSummary did not redact value shared with private variable: %q", shared)
	}

	// 3. Custom template create/update/delete use m.recordAudit with target "sandbox_template:<id>" even when m.audit == nil.
	f.st.audits = nil
	tpl, err := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_owner", CustomTemplateInput{
		Name:  "audited-tpl",
		Image: "alpine:3.21",
	})
	if err != nil {
		t.Fatal(err)
	}
	desc := "updated"
	if _, err := f.mgr.UpdateCustomTemplate(ctx, "org_a", "usr_owner", tpl.ID, CustomTemplateUpdate{Description: &desc}); err != nil {
		t.Fatal(err)
	}
	if err := f.mgr.DeleteCustomTemplate(ctx, "org_a", "usr_owner", tpl.ID); err != nil {
		t.Fatal(err)
	}
	wantTarget := "sandbox_template:" + tpl.ID
	gotActions := map[string]string{}
	for _, a := range f.st.audits {
		gotActions[a.Action] = a.Target
	}
	for _, act := range []string{"sandbox_template.create", "sandbox_template.update", "sandbox_template.delete"} {
		if gotActions[act] != wantTarget {
			t.Fatalf("audit %q target = %q, want %q (all=%+v)", act, gotActions[act], wantTarget, f.st.audits)
		}
	}

	// 4. Template cap returns *quota.Error wrapping core.ErrQuotaExceeded.
	for i := range core.MaxCustomSandboxTemplatesPerOrg {
		if _, err := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_owner", CustomTemplateInput{
			Name:  fmt.Sprintf("cap-%02d", i),
			Image: "alpine:3.21",
		}); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	_, capErr := f.mgr.CreateCustomTemplate(ctx, "org_a", "usr_owner", CustomTemplateInput{
		Name:  "cap-overflow",
		Image: "alpine:3.21",
	})
	var qe *quota.Error
	if !errors.As(capErr, &qe) || !errors.Is(capErr, core.ErrQuotaExceeded) {
		t.Fatalf("template cap err = %v, want *quota.Error / ErrQuotaExceeded", capErr)
	}
}

func TestStatsCPUFallbackWindowAndDeleteSnapshotOrder(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{Template: "alpine"})
	if err != nil {
		t.Fatal(err)
	}

	// Agent SandboxUsage returns CpuMilli=0; Manager.Stats falls back to heartbeat CPU only when 0 <= age < 20s.
	f.agents.sendFn = func(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if cmd.GetSandboxUsage() != nil {
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_SandboxUsage{
					SandboxUsage: &agentpb.SandboxUsageResult{CpuMilli: 0, MemoryMb: 96},
				},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	f.agents.usage = map[string]core.SandboxLiveUsage{
		"node_1:" + sbx.ID: {CPUMilli: 77, MemoryMB: 96, SampledAt: f.now.Add(-5 * time.Second)},
	}
	st, err := f.mgr.Stats(ctx, "org_a", sbx.ID)
	if err != nil || st.CPUMilli != 77 {
		t.Fatalf("fresh heartbeat CPU fallback = (%+v, %v), want 77", st, err)
	}
	// Future-skewed SampledAt must NOT trigger fallback.
	f.agents.usage["node_1:"+sbx.ID] = core.SandboxLiveUsage{CPUMilli: 77, MemoryMB: 96, SampledAt: f.now.Add(5 * time.Second)}
	st, err = f.mgr.Stats(ctx, "org_a", sbx.ID)
	if err != nil || st.CPUMilli != 0 {
		t.Fatalf("future-skewed heartbeat CPU fallback = (%+v, %v), want 0", st, err)
	}
	// Stale (>= 20s) SampledAt must NOT trigger fallback.
	f.agents.usage["node_1:"+sbx.ID] = core.SandboxLiveUsage{CPUMilli: 77, MemoryMB: 96, SampledAt: f.now.Add(-25 * time.Second)}
	st, err = f.mgr.Stats(ctx, "org_a", sbx.ID)
	if err != nil || st.CPUMilli != 0 {
		t.Fatalf("stale heartbeat CPU fallback = (%+v, %v), want 0", st, err)
	}

	// DeleteSnapshot deletes DB row BEFORE deleting S3 object (and skips S3 delete if DB delete fails).
	snap := &core.SandboxSnapshot{
		ID:         "sbs_ord1",
		OrgID:      "org_a",
		Name:       "order-check",
		Image:      "alpine:3.21",
		StorageKey: "berth/sandboxes/org_a/sbs_ord1.tar.gz.enc",
	}
	f.st.snapshots[snap.ID] = snap

	// If DB delete fails, S3 object must remain untouched.
	f.st.deleteSnapshotErr = errors.New("db busy")
	if err := f.mgr.DeleteSnapshot(ctx, "org_a", snap.ID); err == nil {
		t.Fatal("expected DeleteSnapshot error on DB failure")
	}
	if len(f.snaps.deletedKeys) != 0 {
		t.Fatalf("S3 object was deleted despite DB delete failure: %v", f.snaps.deletedKeys)
	}
	f.st.deleteSnapshotErr = nil

	// On success, DB row is already removed by the time S3 DeleteSnapshotObject runs.
	sawRowGoneDuringS3Delete := false
	f.snaps.onDelete = func(key string) error {
		f.st.mu.Lock()
		_, stillThere := f.st.snapshots[snap.ID]
		f.st.mu.Unlock()
		sawRowGoneDuringS3Delete = !stillThere
		return nil
	}
	if err := f.mgr.DeleteSnapshot(ctx, "org_a", snap.ID); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if !sawRowGoneDuringS3Delete || !slices.Equal(f.snaps.deletedKeys, []string{snap.StorageKey}) {
		t.Fatalf("expected DB deleted before S3 delete: rowGone=%v deletedKeys=%v", sawRowGoneDuringS3Delete, f.snaps.deletedKeys)
	}
}

func TestCreateSandboxTmpfsDiskMemoryBounds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Implicit default disk_mb auto-clamps to 75% of memory_mb (256 MB -> 192 MB).
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "alpine",
		MemoryMB: 256,
	})
	if err != nil {
		t.Fatalf("implicit disk clamp failed: %v", err)
	}
	if sbx.DiskMB != 192 {
		t.Fatalf("DiskMB = %d, want 192 (75%% of 256 MB)", sbx.DiskMB)
	}

	// Explicit disk_mb exceeding 75% of memory_mb in tmpfs mode is rejected with a field error on disk_mb.
	_, err = f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "alpine",
		MemoryMB: 512,
		DiskMB:   1024,
	})
	var ie *InputError
	if !errors.As(err, &ie) || ie.Field != "disk_mb" {
		t.Fatalf("expected InputError on disk_mb, got %v", err)
	}
}
