package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	sandboxTemplateEnvSecretPurpose = "sandbox-template-env"
	maxSandboxTemplateDescLen       = 240
)

// CustomTemplateInput describes a request to create one org-scoped custom sandbox template.
type CustomTemplateInput struct {
	Name                 string                  `json:"name"`
	Description          string                  `json:"description,omitempty"`
	Image                string                  `json:"image"`
	RegistryCredentialID string                  `json:"registry_credential_id,omitempty"`
	CPUMilli             int                     `json:"cpu_milli,omitempty"`
	MemoryMB             int                     `json:"memory_mb,omitempty"`
	DiskMB               int                     `json:"disk_mb,omitempty"`
	PidsLimit            int                     `json:"pids_limit,omitempty"`
	NetworkMode          core.SandboxNetworkMode `json:"network_mode,omitempty"`
	EgressAllowlist      []string                `json:"egress_allowlist,omitempty"`
	RuntimeMode          core.SandboxRuntimeMode `json:"runtime_mode,omitempty"`
	RootfsMode           core.SandboxRootfsMode  `json:"rootfs_mode,omitempty"`
	IdleTimeoutSeconds   int                     `json:"idle_timeout_seconds,omitempty"`
	Env                  map[string]string       `json:"env,omitempty"`
}

// CustomTemplateUpdate describes a partial update to an org-scoped custom sandbox template.
// Nil fields keep their existing values; non-nil Env replaces the stored environment variables.
type CustomTemplateUpdate struct {
	Name                 *string                  `json:"name,omitempty"`
	Description          *string                  `json:"description,omitempty"`
	Image                *string                  `json:"image,omitempty"`
	RegistryCredentialID *string                  `json:"registry_credential_id,omitempty"`
	CPUMilli             *int                     `json:"cpu_milli,omitempty"`
	MemoryMB             *int                     `json:"memory_mb,omitempty"`
	DiskMB               *int                     `json:"disk_mb,omitempty"`
	PidsLimit            *int                     `json:"pids_limit,omitempty"`
	NetworkMode          *core.SandboxNetworkMode `json:"network_mode,omitempty"`
	EgressAllowlist      *[]string                `json:"egress_allowlist,omitempty"`
	RuntimeMode          *core.SandboxRuntimeMode `json:"runtime_mode,omitempty"`
	RootfsMode           *core.SandboxRootfsMode  `json:"rootfs_mode,omitempty"`
	IdleTimeoutSeconds   *int                     `json:"idle_timeout_seconds,omitempty"`
	Env                  *map[string]string       `json:"env,omitempty"`
}

func validSandboxTemplateDesc(desc string) bool {
	if len(desc) > maxSandboxTemplateDescLen {
		return false
	}
	return !strings.ContainsFunc(desc, unicode.IsControl)
}

func (m *Manager) validateCustomTemplateFields(ctx context.Context, os store.OrgStore, tpl *core.CustomSandboxTemplate) error {
	tpl.Name = strings.TrimSpace(tpl.Name)
	if tpl.Name == "" || !validSandboxName(tpl.Name) {
		return invalid("name", fmt.Sprintf("name is required and must be at most %d characters with no control characters", maxSandboxNameLen))
	}
	if _, ok := LookupTemplate(tpl.Name); ok {
		return invalid("name", fmt.Sprintf("template name %q is reserved for a built-in template", tpl.Name))
	}
	if strings.HasPrefix(strings.ToLower(tpl.Name), ids.SandboxTemplate+"_") {
		return invalid("name", fmt.Sprintf("template name cannot start with %q", ids.SandboxTemplate+"_"))
	}
	tpl.Description = strings.TrimSpace(tpl.Description)
	if !validSandboxTemplateDesc(tpl.Description) {
		return invalid("description", fmt.Sprintf("description must be at most %d characters with no control characters", maxSandboxTemplateDescLen))
	}
	tpl.Image = strings.TrimSpace(tpl.Image)
	if !validSandboxImage(tpl.Image, m.currentRegistryAddr()) {
		return invalid("image", "invalid or reserved container image reference")
	}
	tpl.RegistryCredentialID = strings.TrimSpace(tpl.RegistryCredentialID)
	if tpl.RegistryCredentialID != "" {
		cred, err := os.RegistryCredential(ctx, tpl.RegistryCredentialID)
		if err != nil {
			return err
		}
		host, ok := core.ImageRegistryHost(tpl.Image)
		if !ok || !strings.EqualFold(host, cred.Server) {
			return invalid("registry_credential_id", "the image registry host does not match the selected registry credential")
		}
	}

	if tpl.CPUMilli == 0 {
		tpl.CPUMilli = core.DefaultSandboxCPUMilli
	}
	if tpl.CPUMilli < core.MinSandboxCPUMilli || tpl.CPUMilli > core.MaxSandboxCPUMilliLimit {
		return invalid("cpu_milli", fmt.Sprintf("cpu_milli must be between %d and %d", core.MinSandboxCPUMilli, core.MaxSandboxCPUMilliLimit))
	}
	if tpl.MemoryMB == 0 {
		tpl.MemoryMB = core.DefaultSandboxMemoryMB
	}
	if tpl.MemoryMB < core.MinSandboxMemoryMB || tpl.MemoryMB > core.MaxSandboxMemoryMBLimit {
		return invalid("memory_mb", fmt.Sprintf("memory_mb must be between %d and %d", core.MinSandboxMemoryMB, core.MaxSandboxMemoryMBLimit))
	}
	if tpl.DiskMB == 0 {
		tpl.DiskMB = min(core.DefaultSandboxDiskMB, core.MaxSandboxTmpfsDiskMB(tpl.MemoryMB))
	}
	if tpl.DiskMB < core.MinSandboxDiskMB || tpl.DiskMB > core.MaxSandboxDiskMBLimit {
		return invalid("disk_mb", fmt.Sprintf("disk_mb must be between %d and %d", core.MinSandboxDiskMB, core.MaxSandboxDiskMBLimit))
	}
	if maxTmpfs := core.MaxSandboxTmpfsDiskMB(tpl.MemoryMB); tpl.DiskMB > maxTmpfs {
		return invalid("disk_mb", fmt.Sprintf("disk_mb (%d MB) exceeds the tmpfs limit (%d MB, 75%% of %d MB memory_mb); increase memory_mb", tpl.DiskMB, maxTmpfs, tpl.MemoryMB))
	}
	if tpl.PidsLimit == 0 {
		tpl.PidsLimit = core.DefaultSandboxPids
	}
	if tpl.PidsLimit < core.MinSandboxPids || tpl.PidsLimit > core.MaxSandboxPids {
		return invalid("pids_limit", fmt.Sprintf("pids_limit must be between %d and %d", core.MinSandboxPids, core.MaxSandboxPids))
	}
	if tpl.NetworkMode == "" {
		tpl.NetworkMode = core.SandboxNetworkIsolated
	}
	if !core.ValidSandboxNetworkMode(tpl.NetworkMode) {
		return invalid("network_mode", "network_mode must be isolated, internet, or allowlist")
	}
	allowlist := core.NormalizeEgressAllowlist(tpl.EgressAllowlist)
	if tpl.NetworkMode == core.SandboxNetworkAllowlist {
		if len(allowlist) == 0 {
			return invalid("egress_allowlist", "egress_allowlist requires at least one domain when network_mode is allowlist")
		}
		if len(allowlist) > core.MaxSandboxEgressDomains {
			return invalid("egress_allowlist", fmt.Sprintf("at most %d egress domains are allowed", core.MaxSandboxEgressDomains))
		}
		for _, dom := range allowlist {
			if !validEgressPattern(dom) {
				return invalid("egress_allowlist", fmt.Sprintf("invalid egress domain pattern %q", dom))
			}
		}
		tpl.EgressAllowlist = allowlist
	} else if len(allowlist) > 0 {
		return invalid("egress_allowlist", "egress_allowlist is only allowed when network_mode is allowlist")
	} else {
		tpl.EgressAllowlist = nil
	}

	if tpl.RuntimeMode == "" {
		tpl.RuntimeMode = core.SandboxRuntimeRunsc
	}
	if !core.ValidSandboxRuntimeMode(tpl.RuntimeMode) {
		return invalid("runtime_mode", "runtime_mode must be runsc or standard")
	}
	if tpl.RootfsMode == "" {
		tpl.RootfsMode = core.SandboxRootfsReadonly
	}
	if !core.ValidSandboxRootfsMode(tpl.RootfsMode) {
		return invalid("rootfs_mode", "rootfs_mode must be readonly or writable")
	}
	if tpl.IdleTimeoutSeconds == 0 {
		tpl.IdleTimeoutSeconds = core.DefaultSandboxIdleTimeoutSeconds
	}
	if tpl.IdleTimeoutSeconds < core.MinSandboxIdleTimeoutSeconds || tpl.IdleTimeoutSeconds > core.MaxSandboxIdleTimeoutSeconds {
		return invalid("idle_timeout_seconds", fmt.Sprintf("idle_timeout_seconds must be between %d and %d", core.MinSandboxIdleTimeoutSeconds, core.MaxSandboxIdleTimeoutSeconds))
	}
	return nil
}

func (m *Manager) sealCustomTemplateEnv(ctx context.Context, orgID, tplID string, env map[string]string) (cipherText, nonce []byte, meta []core.SandboxEnvMeta, err error) {
	meta, _, err = validateEnv(env, "env")
	if err != nil {
		return nil, nil, nil, err
	}
	if len(env) == 0 {
		return nil, nil, []core.SandboxEnvMeta{}, nil
	}
	if m.secrets == nil {
		return nil, nil, nil, &UnavailableError{Message: "secret encryption is unavailable"}
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode sandbox template env: %w", err)
	}
	ct, nc, err := m.secrets.SealOrgSecret(ctx, orgID, sandboxTemplateEnvSecretPurpose, tplID, raw)
	clear(raw)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("seal sandbox template env: %w", err)
	}
	return ct, nc, meta, nil
}

func (m *Manager) openCustomTemplateEnv(ctx context.Context, orgID string, tpl *core.CustomSandboxTemplate) (map[string]string, error) {
	if tpl == nil || len(tpl.EnvCiphertext) == 0 {
		return nil, nil
	}
	if m.secrets == nil {
		return nil, &UnavailableError{Message: "secret decryption is unavailable"}
	}
	plain, err := m.secrets.OpenOrgSecret(ctx, orgID, sandboxTemplateEnvSecretPurpose, tpl.ID, tpl.EnvCiphertext, tpl.EnvNonce)
	if err != nil {
		return nil, fmt.Errorf("decrypt sandbox template env: %w", err)
	}
	defer clear(plain)
	out := map[string]string{}
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, fmt.Errorf("decode sandbox template env: %w", err)
	}
	return out, nil
}

// ListCustomTemplates lists org-scoped custom sandbox templates, newest first.
func (m *Manager) ListCustomTemplates(ctx context.Context, orgID string) ([]core.CustomSandboxTemplate, error) {
	list, err := m.store.Org(orgID).SandboxTemplates(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].EnvCiphertext = nil
		list[i].EnvNonce = nil
		if list[i].EnvMeta == nil {
			list[i].EnvMeta = []core.SandboxEnvMeta{}
		}
	}
	return list, nil
}

// GetCustomTemplate loads one org-scoped custom sandbox template without decrypted env values.
func (m *Manager) GetCustomTemplate(ctx context.Context, orgID, id string) (*core.CustomSandboxTemplate, error) {
	tpl, err := m.store.Org(orgID).SandboxTemplate(ctx, id)
	if err != nil {
		return nil, err
	}
	tpl.EnvCiphertext = nil
	tpl.EnvNonce = nil
	if tpl.EnvMeta == nil {
		tpl.EnvMeta = []core.SandboxEnvMeta{}
	}
	return tpl, nil
}

// CreateCustomTemplate validates, seals default env vars, and saves a custom sandbox template.
func (m *Manager) CreateCustomTemplate(ctx context.Context, orgID, actorUserID string, in CustomTemplateInput) (*core.CustomSandboxTemplate, error) {
	os := m.store.Org(orgID)
	now := m.now()
	tpl := &core.CustomSandboxTemplate{
		ID:                   ids.New(ids.SandboxTemplate),
		OrgID:                orgID,
		CreatedBy:            actorUserID,
		Name:                 in.Name,
		Description:          in.Description,
		Image:                in.Image,
		RegistryCredentialID: in.RegistryCredentialID,
		CPUMilli:             in.CPUMilli,
		MemoryMB:             in.MemoryMB,
		DiskMB:               in.DiskMB,
		PidsLimit:            in.PidsLimit,
		NetworkMode:          in.NetworkMode,
		EgressAllowlist:      in.EgressAllowlist,
		RuntimeMode:          in.RuntimeMode,
		RootfsMode:           in.RootfsMode,
		IdleTimeoutSeconds:   in.IdleTimeoutSeconds,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := m.validateCustomTemplateFields(ctx, os, tpl); err != nil {
		return nil, err
	}
	ct, nc, meta, err := m.sealCustomTemplateEnv(ctx, orgID, tpl.ID, in.Env)
	if err != nil {
		return nil, err
	}
	tpl.EnvCiphertext = ct
	tpl.EnvNonce = nc
	tpl.EnvMeta = meta

	unlock := quota.Lock(orgID)
	err = os.CreateSandboxTemplate(ctx, tpl)
	unlock()
	if err != nil {
		if errors.Is(err, core.ErrQuotaExceeded) {
			return nil, &quota.Error{Msg: fmt.Sprintf("organization has reached the limit of %d custom sandbox templates", core.MaxCustomSandboxTemplatesPerOrg)}
		}
		return nil, err
	}
	m.recordAudit(ctx, orgID, actorUserID, "sandbox_template.create", audit.Target("sandbox_template", tpl.ID), map[string]any{
		"name":         tpl.Name,
		"image":        tpl.Image,
		"network_mode": tpl.NetworkMode,
		"env_count":    len(tpl.EnvMeta),
	})
	out := *tpl
	out.EnvCiphertext = nil
	out.EnvNonce = nil
	return &out, nil
}

// UpdateCustomTemplate applies a partial update to an org-scoped custom sandbox template.
func (m *Manager) UpdateCustomTemplate(ctx context.Context, orgID, actorUserID, id string, patch CustomTemplateUpdate) (*core.CustomSandboxTemplate, error) {
	os := m.store.Org(orgID)
	tpl, err := os.SandboxTemplate(ctx, id)
	if err != nil {
		return nil, err
	}
	if patch.Name != nil {
		tpl.Name = *patch.Name
	}
	if patch.Description != nil {
		tpl.Description = *patch.Description
	}
	if patch.Image != nil {
		tpl.Image = *patch.Image
	}
	if patch.RegistryCredentialID != nil {
		tpl.RegistryCredentialID = *patch.RegistryCredentialID
	}
	if patch.CPUMilli != nil {
		tpl.CPUMilli = *patch.CPUMilli
	}
	if patch.MemoryMB != nil {
		tpl.MemoryMB = *patch.MemoryMB
	}
	if patch.DiskMB != nil {
		tpl.DiskMB = *patch.DiskMB
	}
	if patch.PidsLimit != nil {
		tpl.PidsLimit = *patch.PidsLimit
	}
	if patch.NetworkMode != nil {
		tpl.NetworkMode = *patch.NetworkMode
		// Switching away from allowlist without an explicit list clears the old allowlist cleanly.
		if *patch.NetworkMode != core.SandboxNetworkAllowlist && patch.EgressAllowlist == nil {
			tpl.EgressAllowlist = nil
		}
	}
	if patch.EgressAllowlist != nil {
		tpl.EgressAllowlist = *patch.EgressAllowlist
	}
	if patch.RuntimeMode != nil {
		tpl.RuntimeMode = *patch.RuntimeMode
	}
	if patch.RootfsMode != nil {
		tpl.RootfsMode = *patch.RootfsMode
	}
	if patch.IdleTimeoutSeconds != nil {
		tpl.IdleTimeoutSeconds = *patch.IdleTimeoutSeconds
	}
	if err := m.validateCustomTemplateFields(ctx, os, tpl); err != nil {
		return nil, err
	}
	if patch.Env != nil {
		ct, nc, meta, err := m.sealCustomTemplateEnv(ctx, orgID, tpl.ID, *patch.Env)
		if err != nil {
			return nil, err
		}
		tpl.EnvCiphertext = ct
		tpl.EnvNonce = nc
		tpl.EnvMeta = meta
	}
	tpl.UpdatedAt = m.now()
	if err := os.UpdateSandboxTemplate(ctx, tpl); err != nil {
		return nil, err
	}
	m.recordAudit(ctx, orgID, actorUserID, "sandbox_template.update", audit.Target("sandbox_template", tpl.ID), map[string]any{
		"name":         tpl.Name,
		"image":        tpl.Image,
		"network_mode": tpl.NetworkMode,
		"env_count":    len(tpl.EnvMeta),
	})
	out := *tpl
	out.EnvCiphertext = nil
	out.EnvNonce = nil
	return &out, nil
}

// DeleteCustomTemplate removes an org-scoped custom sandbox template.
func (m *Manager) DeleteCustomTemplate(ctx context.Context, orgID, actorUserID, id string) error {
	os := m.store.Org(orgID)
	tpl, err := os.SandboxTemplate(ctx, id)
	if err != nil {
		return err
	}
	if err := os.DeleteSandboxTemplate(ctx, id); err != nil {
		return err
	}
	m.recordAudit(ctx, orgID, actorUserID, "sandbox_template.delete", audit.Target("sandbox_template", id), map[string]any{
		"name": tpl.Name,
	})
	return nil
}
