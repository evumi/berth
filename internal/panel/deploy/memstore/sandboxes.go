package memstore

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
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
	defer o.lock()()
	out := make([]core.Sandbox, 0)
	for _, sb := range o.s.sandboxes {
		if sb.OrgID != o.org {
			continue
		}
		if status != "" && string(sb.Status) != status {
			continue
		}
		if nodeID != "" && sb.NodeID != nodeID {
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
	if limit > 0 && len(out) > limit {
		out = out[:limit]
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
	return nil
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
				ID: sb.ID, OrgID: sb.OrgID, NodeID: sb.NodeID, ContainerID: sb.ContainerID, Status: sb.Status, CreatedAt: sb.CreatedAt,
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
				ID: sb.ID, OrgID: sb.OrgID, NodeID: sb.NodeID, ContainerID: sb.ContainerID, Status: sb.Status, CreatedAt: sb.CreatedAt,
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

func (y *system) PruneOldSandboxes(ctx context.Context, before time.Time) (int64, error) {
	s := y.st()
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for id, sb := range s.sandboxes {
		if sb.IsActive() {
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
