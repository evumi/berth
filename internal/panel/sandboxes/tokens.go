package sandboxes

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/sandboxtoken"
)

const (
	defaultSandboxTokenTTLSec = 900   // 15 minutes
	minSandboxTokenTTLSec     = 60    // 1 minute
	maxSandboxTokenTTLSec     = 14400 // 4 hours (sandboxtoken.MaxTTL)
	maxActiveRevokedJTIs      = 4096
)

// IssueTokenInput configures one short-lived single-sandbox scoped token (bst_v1.*).
type IssueTokenInput struct {
	Capabilities   []string `json:"capabilities,omitempty"`
	TTLSeconds     int      `json:"ttl_seconds,omitempty"`
	ExternalUserID string   `json:"external_user_id,omitempty"`
}

// sandboxDataPortSource is optionally implemented by AgentClient (*agentsrv.Registry).
type sandboxDataPortSource interface {
	SandboxDataPort(nodeID string) int
}

func (m *Manager) dataPlaneDomain() string {
	if d := strings.TrimSpace(m.dataDomain); d != "" {
		return strings.ToLower(d)
	}
	if b := strings.TrimSpace(m.baseDomain); b != "" {
		return "sbx." + strings.ToLower(b)
	}
	return ""
}

func (m *Manager) sandboxDataURL(nodeID, sandboxID string) string {
	dom := m.dataPlaneDomain()
	if dom == "" || nodeID == "" || sandboxID == "" || m.agents == nil {
		return ""
	}
	src, ok := m.agents.(sandboxDataPortSource)
	if !ok || src.SandboxDataPort(nodeID) <= 0 {
		return ""
	}
	return fmt.Sprintf("https://%s/v1/n/%s/sandboxes/%s", dom, nodeID, sandboxID)
}

func normalizeTokenCapabilities(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{
			sandboxtoken.CapExec,
			sandboxtoken.CapFilesRead,
			sandboxtoken.CapFilesWrite,
			sandboxtoken.CapStats,
		}, nil
	}
	caps, err := sandboxtoken.NormalizeCapabilities(in)
	if err != nil {
		return nil, invalid("capabilities", err.Error())
	}
	return caps, nil
}

// IssueToken mints a short-lived Ed25519 single-sandbox token (bst_v1.*) that can be handed to
// downstream end users or untrusted agent runners to access only this one sandbox's data plane.
func (m *Manager) IssueToken(ctx context.Context, orgID, actorUserID, sandboxID string, in IssueTokenInput) (*core.SandboxTokenIssueResult, error) {
	if m.keyRing == nil {
		return nil, &UnavailableError{Message: "sandbox token signing is unavailable"}
	}
	caps, err := normalizeTokenCapabilities(in.Capabilities)
	if err != nil {
		return nil, err
	}
	ttl := in.TTLSeconds
	if ttl == 0 {
		ttl = defaultSandboxTokenTTLSec
	}
	if ttl < minSandboxTokenTTLSec || ttl > maxSandboxTokenTTLSec {
		return nil, invalid("ttl_seconds", fmt.Sprintf("ttl_seconds must be between %d and %d", minSandboxTokenTTLSec, maxSandboxTokenTTLSec))
	}
	extUser := strings.TrimSpace(in.ExternalUserID)
	if !validExternalUserID(extUser) {
		return nil, invalid("external_user_id", "external_user_id must be at most 128 characters with no control characters")
	}

	sbx, err := m.store.Org(orgID).Sandbox(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if !sbx.IsActive() {
		return nil, &StateError{Message: fmt.Sprintf("sandbox is %s; tokens can only be issued for active sandboxes", sbx.Status)}
	}
	if extUser == "" {
		extUser = sbx.ExternalUserID
	}
	epoch := sbx.TokenEpoch
	if epoch <= 0 {
		epoch = 1
	}

	now := m.now()
	exp := now.Add(time.Duration(ttl) * time.Second)
	jti := ids.New(ids.SandboxToken)
	claims := sandboxtoken.Claims{
		Org:            orgID,
		Sandbox:        sbx.ID,
		Node:           sbx.NodeID,
		Capabilities:   caps,
		Epoch:          epoch,
		Sub:            actorUserID,
		ExternalUserID: extUser,
		IAT:            now.Unix(),
		Exp:            exp.Unix(),
		JTI:            jti,
	}
	tok, err := sandboxtoken.Sign(m.keyRing.Signer(), claims)
	if err != nil {
		return nil, fmt.Errorf("sign sandbox token: %w", err)
	}

	m.recordAudit(ctx, orgID, actorUserID, "sandbox.token_issue", audit.Target("sandbox", sbx.ID), map[string]any{
		"jti":              jti,
		"capabilities":     caps,
		"ttl_seconds":      ttl,
		"epoch":            epoch,
		"external_user_id": extUser,
	})

	return &core.SandboxTokenIssueResult{
		Token:        tok,
		JTI:          jti,
		ExpiresAt:    exp,
		Capabilities: caps,
		Epoch:        epoch,
		DataURL:      m.sandboxDataURL(sbx.NodeID, sbx.ID),
		FallbackURL:  fmt.Sprintf("/api/v1/orgs/%s/sandboxes/%s", orgID, sbx.ID),
	}, nil
}

// hydrateRevocations loads persisted token epochs and active revoked JTIs from the DB once after startup
// (or refreshes them when force is true) so a panel restart never drops revocations.
func (m *Manager) hydrateRevocations(ctx context.Context, force bool) {
	if m == nil || m.store == nil || m.revocations == nil {
		return
	}
	m.revHydrateMu.Lock()
	if !force && m.revHydrated {
		m.revHydrateMu.Unlock()
		return
	}
	m.revHydrateMu.Unlock()

	now := m.now()
	sys := m.store.System()
	epochs, errE := sys.ListSandboxTokenEpochs(ctx)
	if errE != nil {
		m.log.Warn("load sandbox token epochs", "err", errE)
	}
	jtis, errJ := sys.ListActiveRevokedSandboxJTIs(ctx, now)
	if errJ != nil {
		m.log.Warn("load revoked sandbox jtis", "err", errJ)
	}
	if errE == nil || errJ == nil {
		m.revocations.Merge(epochs, jtis, now)
	}
	if errE == nil && errJ == nil {
		m.revHydrateMu.Lock()
		m.revHydrated = true
		m.revHydrateMu.Unlock()
	}
}

// RevokeTokens revokes either a single sandbox token by JTI or all tokens for sandboxID by
// incrementing its token_epoch, and pushes the update to the hosting worker node immediately.
func (m *Manager) RevokeTokens(ctx context.Context, orgID, actorUserID, sandboxID, jti string, revokeAll bool) (int, error) {
	jti = strings.TrimSpace(jti)
	if !revokeAll && jti == "" {
		revokeAll = true
	}
	if jti != "" && !ids.Valid(ids.SandboxToken, jti) {
		return 0, invalid("jti", "jti must be a valid sandbox token id")
	}
	os := m.store.Org(orgID)
	sbx, err := os.Sandbox(ctx, sandboxID)
	if err != nil {
		return 0, err
	}
	m.hydrateRevocations(ctx, false)
	epoch := sbx.TokenEpoch
	if epoch <= 0 {
		epoch = 1
	}
	now := m.now()
	if !revokeAll && jti != "" && m.revocations != nil && m.revocations.ActiveJTICount(now) >= maxActiveRevokedJTIs {
		// Prevent unbounded JTI deny-list growth by falling back to a per-sandbox epoch bump.
		revokeAll = true
	}
	if revokeAll {
		epoch, err = os.BumpSandboxTokenEpoch(ctx, sandboxID)
		if err != nil {
			return 0, err
		}
		if m.revocations != nil {
			m.revocations.SetEpoch(sandboxID, epoch)
		}
	} else if jti != "" {
		exp := now.Add(sandboxtoken.MaxTTL + time.Hour)
		if err := m.store.System().RecordRevokedSandboxJTI(ctx, jti, orgID, sandboxID, exp); err != nil {
			return 0, fmt.Errorf("persist revoked sandbox jti: %w", err)
		}
		if m.revocations != nil {
			m.revocations.RevokeJTI(jti, exp.Unix())
		}
	}
	if sbx.NodeID != "" {
		m.SyncAuthToNode(ctx, sbx.NodeID)
	}
	m.recordAudit(ctx, orgID, actorUserID, "sandbox.token_revoke", audit.Target("sandbox", sbx.ID), map[string]any{
		"all":   revokeAll,
		"jti":   jti,
		"epoch": epoch,
	})
	return epoch, nil
}

// SyncAuthToNode pushes the current Ed25519 verification keys and revocation state to nodeID.
func (m *Manager) SyncAuthToNode(ctx context.Context, nodeID string) {
	if m.agents == nil || m.keyRing == nil || nodeID == "" {
		return
	}
	if !m.agents.Sandboxes(nodeID) {
		return
	}
	m.hydrateRevocations(ctx, true)
	pubKeys := m.keyRing.PublicKeys()
	var tokenEpochs map[string]int32
	var revoked []*agentpb.RevokedSandboxJTI
	if m.revocations != nil {
		rawEpochs, rawJTIs := m.revocations.Snapshot(m.now())
		if len(rawEpochs) > 0 {
			tokenEpochs = make(map[string]int32, len(rawEpochs))
			for id, ep := range rawEpochs {
				tokenEpochs[id] = int32(ep)
			}
		}
		for jti, exp := range rawJTIs {
			revoked = append(revoked, &agentpb.RevokedSandboxJTI{Jti: jti, ExpiresUnix: exp})
		}
	}
	msg := &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SyncSandboxAuth{
			SyncSandboxAuth: &agentpb.SyncSandboxAuth{
				PublicKeys:  pubKeys,
				TokenEpochs: tokenEpochs,
				RevokedJtis: revoked,
			},
		},
	}
	var lastErr error
	for attempt := range 2 {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_, lastErr = m.agents.Send(sctx, nodeID, msg)
		cancel()
		if lastErr == nil {
			return
		}
		if attempt == 0 {
			select {
			case <-ctx.Done():
				m.log.Warn("sync sandbox auth to node failed", "node", nodeID, "err", lastErr)
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	m.log.Warn("sync sandbox auth to node failed after retry", "node", nodeID, "err", lastErr)
}

// AuthenticateBearer implements auth.BearerAuthenticator for per-sandbox bst_v1.* tokens on the Panel.
func (m *Manager) AuthenticateBearer(ctx context.Context, rawToken string) (*auth.Bearer, error) {
	if m.keyRing == nil || !strings.HasPrefix(rawToken, sandboxtoken.Prefix) {
		return nil, core.ErrUnauthorized
	}
	now := m.now()
	claims, err := sandboxtoken.Verify(rawToken, m.keyRing.Keys(), now)
	if err != nil {
		return nil, core.ErrUnauthorized
	}
	m.hydrateRevocations(ctx, false)
	if m.revocations != nil {
		if err := m.revocations.Check(claims, now); err != nil {
			return nil, core.ErrUnauthorized
		}
	}
	// Org-scoped DB lookup enforces live status and cross-restart epoch revocation (Hard Rule 2).
	sbx, err := m.store.Org(claims.Org).Sandbox(ctx, claims.Sandbox)
	if err != nil {
		return nil, core.ErrUnauthorized
	}
	if !sbx.IsActive() {
		return nil, core.ErrUnauthorized
	}
	minEpoch := sbx.TokenEpoch
	if minEpoch <= 0 {
		minEpoch = 1
	}
	if claims.Epoch < minEpoch {
		return nil, core.ErrUnauthorized
	}
	return &auth.Bearer{
		User: &core.User{
			ID:   "sandbox_token:" + claims.JTI,
			Name: "sandbox:" + claims.Sandbox,
		},
		OrgIDs:              []string{claims.Org},
		SandboxID:           claims.Sandbox,
		SandboxNodeID:       sbx.NodeID,
		SandboxCaps:         claims.Capabilities,
		SandboxEpoch:        claims.Epoch,
		SandboxJTI:          claims.JTI,
		SandboxExternalUser: claims.ExternalUserID,
	}, nil
}

// KeyRing returns the manager's Ed25519 key ring (for diagnostics/tests).
func (m *Manager) KeyRing() *sandboxtoken.KeyRing { return m.keyRing }
