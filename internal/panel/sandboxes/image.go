package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// UpdateInput changes the image of a stopped sandbox. Nil fields keep their value; exactly one of
// Template, TemplateID and Image may be set.
type UpdateInput struct {
	Template             *string `json:"template,omitempty"`
	TemplateID           *string `json:"template_id,omitempty"`
	Image                *string `json:"image,omitempty"`
	RegistryCredentialID *string `json:"registry_credential_id,omitempty"`
	// IfCredentialID, when set, is the saved credential the caller's permission was checked against.
	IfCredentialID *string `json:"-"`
}

type imageSelection struct {
	template             string
	image                string
	registryCredentialID string
	builtin              *core.SandboxTemplate
	custom               *core.CustomSandboxTemplate
}

// selectImage resolves a built-in template, a custom template or an image reference.
// current is the image the sandbox has, empty for a new one.
func (m *Manager) selectImage(ctx context.Context, os store.OrgStore, tplKey, tplID, image, regCredID, current string) (imageSelection, error) {
	sources := 0
	for _, s := range []string{tplKey, tplID, image} {
		if s != "" {
			sources++
		}
	}
	if sources == 0 {
		return imageSelection{}, invalid("template", "one of template, template_id, or image is required")
	}
	if sources > 1 {
		return imageSelection{}, invalid("image", "specify only one of template, template_id, or image")
	}
	sel := imageSelection{image: image, registryCredentialID: strings.TrimSpace(regCredID)}
	switch {
	case tplID != "":
		custom, err := os.SandboxTemplate(ctx, tplID)
		if err != nil {
			return imageSelection{}, err
		}
		sel.custom, sel.template, sel.image = custom, custom.Name, custom.Image
		if sel.registryCredentialID == "" {
			sel.registryCredentialID = custom.RegistryCredentialID
		}
	case tplKey != "":
		tpl, ok := LookupTemplate(tplKey)
		if !ok {
			return imageSelection{}, invalid("template", fmt.Sprintf("unknown sandbox template %q", tplKey))
		}
		if sel.registryCredentialID != "" {
			return imageSelection{}, invalid("registry_credential_id", "registry_credential_id cannot be used with a built-in template")
		}
		sel.builtin, sel.template, sel.image = &tpl, tpl.Key, m.pinTemplateImage(ctx, tpl, current)
		return sel, nil
	}
	if !validSandboxImage(sel.image, m.currentRegistryAddr()) {
		return imageSelection{}, invalid("image", "invalid or reserved container image reference")
	}
	return sel, nil
}

// checkRegistryCredential loads an org-scoped pull credential and verifies it belongs to the
// registry of image.
func checkRegistryCredential(ctx context.Context, os store.OrgStore, image, credID string) (*core.RegistryCredential, error) {
	cred, err := os.RegistryCredential(ctx, credID)
	if err != nil {
		return nil, err
	}
	host, ok := core.ImageRegistryHost(image)
	if !ok || !strings.EqualFold(host, cred.Server) {
		return nil, invalid("registry_credential_id", "the image registry host does not match the selected registry credential")
	}
	return cred, nil
}

func (m *Manager) openRegistryAuth(ctx context.Context, os store.OrgStore, orgID, image, credID string) (*agentpb.RegistryAuth, error) {
	if credID == "" {
		return nil, nil
	}
	cred, err := checkRegistryCredential(ctx, os, image, credID)
	if err != nil {
		return nil, err
	}
	if m.secrets == nil {
		return nil, &UnavailableError{Message: "registry credential decryption is unavailable"}
	}
	sealed, err := os.RegistryCredentialSecret(ctx, cred.ID)
	if err != nil {
		return nil, err
	}
	pw, err := m.secrets.OpenOrgSecret(ctx, orgID, registryCredSecretPurpose, cred.ID, sealed.Cipher, sealed.Nonce)
	if err != nil {
		return nil, fmt.Errorf("decrypt registry credential: %w", err)
	}
	auth := &agentpb.RegistryAuth{Username: cred.Username, Password: string(pw)}
	clear(pw)
	return auth, nil
}

// UpdateImage changes the image a stopped volume sandbox uses from its next start. The image is
// not pulled here: a failed pull surfaces from Start, which leaves the volume alone.
func (m *Manager) UpdateImage(ctx context.Context, orgID, actorUserID, sandboxID string, in UpdateInput) (*core.Sandbox, error) {
	unlock := m.lockSandbox(sandboxID)
	defer unlock()

	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if sbx.StorageMode != core.SandboxStorageVolume {
		return nil, &StateError{Message: "the image can only be changed for storage_mode=volume sandboxes"}
	}
	if sbx.Status != core.SandboxStopped {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s; stop it before changing its image", sbx.Status)}
	}
	if in.IfCredentialID != nil && *in.IfCredentialID != sbx.RegistryCredentialID {
		return nil, &StateError{Message: "the sandbox changed meanwhile; try again"}
	}
	if sbx.VolumeName == "" {
		return nil, &StateError{Message: "sandbox was killed and its workspace volume was removed"}
	}

	field := func(p *string) string {
		if p == nil {
			return ""
		}
		return strings.TrimSpace(*p)
	}
	tplKey, tplID, image := field(in.Template), field(in.TemplateID), field(in.Image)
	if tplID == "" && strings.HasPrefix(tplKey, ids.SandboxTemplate+"_") {
		tplKey, tplID = "", tplKey
	}
	if _, scoped := projectScopeFromContext(ctx); scoped && tplID != "" {
		return nil, fmt.Errorf("sandbox template: %w", core.ErrNotFound)
	}
	credID := field(in.RegistryCredentialID)
	sel := imageSelection{template: sbx.Template, image: sbx.Image, registryCredentialID: credID}
	if tplKey != "" || tplID != "" || image != "" {
		if sel, err = m.selectImage(ctx, os, tplKey, tplID, image, credID, sbx.Image); err != nil {
			return nil, err
		}
		if in.RegistryCredentialID == nil && sel.registryCredentialID == "" && sel.builtin == nil &&
			sbx.RegistryCredentialID != "" && sameRegistry(sbx.Image, sel.image) {
			// Same registry: keep pulling with the credential the sandbox already has.
			sel.registryCredentialID = sbx.RegistryCredentialID
		}
	} else if in.RegistryCredentialID == nil {
		return nil, invalid("image", "one of image, template, template_id, or registry_credential_id is required")
	} else if credID != "" {
		if tpl, ok := LookupTemplate(sbx.Template); ok && isTemplateImage(tpl, sbx.Image) {
			return nil, invalid("registry_credential_id", "registry_credential_id cannot be used with a built-in template")
		}
	}
	if sel.registryCredentialID != "" {
		if _, err := checkRegistryCredential(ctx, os, sel.image, sel.registryCredentialID); err != nil {
			return nil, err
		}
	}
	if arches := imageArchitectures(sel.image); len(arches) > 0 {
		// The volume pins the sandbox to its node, so the image has to fit that node.
		node, err := m.store.System().Node(ctx, sbx.NodeID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if err != nil || !slices.Contains(arches, node.Arch) {
			return nil, &StateError{Message: fmt.Sprintf("this image runs only on %s nodes, and the sandbox volume is on another one", strings.Join(arches, ", "))}
		}
	}
	if err := os.UpdateSandboxImage(ctx, sbx.ID, sel.template, sel.image, sel.registryCredentialID); err != nil {
		return nil, err
	}
	m.recordAudit(ctx, orgID, actorUserID, "sandbox.update", audit.Target("sandbox", sbx.ID), map[string]any{
		"image":                  sel.image,
		"template":               sel.template,
		"registry_credential_id": sel.registryCredentialID,
		"previous_image":         sbx.Image,
		"previous_template":      sbx.Template,
	})
	return m.Get(ctx, orgID, sbx.ID)
}

func sameRegistry(a, b string) bool {
	ha, okA := core.ImageRegistryHost(a)
	hb, okB := core.ImageRegistryHost(b)
	return okA && okB && strings.EqualFold(ha, hb)
}
