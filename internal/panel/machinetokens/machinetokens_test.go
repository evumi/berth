package machinetokens

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

func TestGenerateTokenFormatsAndHashes(t *testing.T) {
	raw, hash, last4 := NewMachineSecret()
	if !strings.HasPrefix(raw, MachinePrefix) || len(raw) != len(MachinePrefix)+43 || !ValidFormat(MachinePrefix, raw) {
		t.Fatalf("unexpected machine token format: len=%d val=%q", len(raw), raw)
	}
	if len(hash) != 32 || last4 != raw[len(raw)-4:] {
		t.Fatalf("unexpected hash/last4: len=%d last4=%q", len(hash), last4)
	}

	hRaw, hHash, hLast4 := NewDeployHookSecret()
	if !strings.HasPrefix(hRaw, DeployHookPrefix) || len(hRaw) != len(DeployHookPrefix)+43 || !ValidFormat(DeployHookPrefix, hRaw) {
		t.Fatalf("unexpected hook token format: len=%d val=%q", len(hRaw), hRaw)
	}
	if len(hHash) != 32 || hLast4 != hRaw[len(hRaw)-4:] {
		t.Fatalf("unexpected hook hash/last4: len=%d last4=%q", len(hHash), hLast4)
	}
}

func TestAllowedAndRefusedScopes(t *testing.T) {
	allowed := []string{
		oauth.ScopeOrgRead, oauth.ScopeProjectsRead, oauth.ScopeProjectsWrite,
		oauth.ScopeServicesRead, oauth.ScopeServicesWrite, oauth.ScopeDeploy,
		oauth.ScopeLogsRead, oauth.ScopeVariablesRead, oauth.ScopeVariablesWrite,
		oauth.ScopeCapabilitiesRead, oauth.ScopeCapabilitiesWrite, oauth.ScopePreviewsAccess,
		oauth.ScopeSandboxesRead, oauth.ScopeSandboxesWrite,
	}
	for _, sc := range allowed {
		if !AllowedScope(sc) {
			t.Errorf("expected scope %q to be allowed", sc)
		}
	}
	refused := []string{
		oauth.ScopePlatformAdmin, oauth.ScopeOrgAdmin, oauth.ScopeProjectsDelete,
		oauth.ScopeTerminal, oauth.ScopeSecretsReveal, oauth.ScopeDatabasesRead,
		oauth.ScopeDatabasesQuery, oauth.ScopeDeployApprove, oauth.ScopeAPITokensWrite,
		oauth.ScopeAccountRead, "unknown:scope", "",
	}
	for _, sc := range refused {
		if AllowedScope(sc) {
			t.Errorf("expected high-risk/unknown scope %q to be refused", sc)
		}
	}
}

func TestAuthenticatorThrottlesLastUsedAt(t *testing.T) {
	ctx := context.Background()
	ms := memstore.New()
	if err := ms.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", nil); err != nil {
		t.Fatal(err)
	}
	raw, hash, last4 := NewMachineSecret()

	var mu sync.Mutex
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	tok := &store.MachineToken{
		Name: "ci", Role: core.RoleMember, Scopes: []string{oauth.ScopeDeploy},
		Hash: hash, Last4: last4, ExpiresAt: now.Add(24 * time.Hour), CreatedBy: "usr_1", CreatedAt: now,
	}
	if err := ms.Org("org_1").CreateMachineToken(ctx, tok, 50); err != nil {
		t.Fatal(err)
	}

	auth := New(ms, clk)
	b1, err := auth.AuthenticateBearer(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	b1.OnAuthenticated(ctx)
	got1, err := ms.Org("org_1").MachineToken(ctx, tok.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got1.LastUsedAt.Equal(now) {
		t.Fatalf("first touch: got %v want %v", got1.LastUsedAt, now)
	}

	// Within 60s window: touch is throttled, LastUsedAt does not change.
	advance(30 * time.Second)
	b2, err := auth.AuthenticateBearer(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	b2.OnAuthenticated(ctx)
	got2, err := ms.Org("org_1").MachineToken(ctx, tok.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got2.LastUsedAt.Equal(got1.LastUsedAt) {
		t.Fatalf("expected throttled touch within 60s: got %v want %v", got2.LastUsedAt, got1.LastUsedAt)
	}

	// After 60s window: touch writes new timestamp.
	advance(35 * time.Second)
	b3, err := auth.AuthenticateBearer(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	b3.OnAuthenticated(ctx)
	got3, err := ms.Org("org_1").MachineToken(ctx, tok.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got3.LastUsedAt.Equal(clk()) {
		t.Fatalf("expected touch after 60s: got %v want %v", got3.LastUsedAt, clk())
	}
}
