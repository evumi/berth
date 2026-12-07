package sandboxtoken

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/gatetoken"
)

func TestSignVerifyRotateAndRevoke(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	kr, err := LoadKeyRing(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	tok, err := Sign(kr.Signer(), Claims{
		Org:            "org_a",
		Sandbox:        "sbx_1",
		Node:           "nod_1",
		Capabilities:   []string{CapExec, CapFilesRead, CapExec},
		Epoch:          1,
		Sub:            "usr_1",
		ExternalUserID: "enduser_42",
		IAT:            now.Unix(),
		Exp:            now.Add(15 * time.Minute).Unix(),
		JTI:            "bst_jti1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, Prefix) {
		t.Fatalf("token missing prefix: %q", tok)
	}

	c, err := Verify(tok, kr.Keys(), now.Add(time.Minute))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if c.Org != "org_a" || c.Sandbox != "sbx_1" || c.Node != "nod_1" || c.ExternalUserID != "enduser_42" || c.Epoch != 1 {
		t.Fatalf("unexpected claims: %+v", c)
	}
	if !c.HasCapability(CapExec) || !c.HasCapability(CapFilesRead) || c.HasCapability(CapFilesWrite) {
		t.Fatalf("unexpected capabilities: %v", c.Capabilities)
	}

	// Domain separation: a gatetoken signed with the exact same Ed25519 key must not verify as a sandbox token.
	gt, err := gatetoken.Sign(kr.Signer(), gatetoken.Claims{
		Type: gatetoken.TypeShare,
		Org:  "org_a",
		Env:  "sbx_1",
		IAT:  now.Unix(),
		Exp:  now.Add(time.Hour).Unix(),
		JTI:  "j1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(Prefix+strings.TrimPrefix(gt, "v1."), kr.Keys(), now); !errors.Is(err, ErrSignature) {
		t.Fatalf("expected ErrSignature for cross-domain gatetoken, got %v", err)
	}

	// Key rotation keeps previous tokens valid until a second rotation.
	if err := kr.Rotate(); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(tok, kr.Keys(), now.Add(time.Minute)); err != nil {
		t.Fatalf("token failed after first rotation: %v", err)
	}
	if err := kr.Rotate(); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(tok, kr.Keys(), now.Add(time.Minute)); !errors.Is(err, ErrSignature) {
		t.Fatalf("expected ErrSignature after second rotation, got %v", err)
	}

	// Expiration check.
	if _, err := Verify(tok, NewKeys(kr.PublicKeys()...), now.Add(20*time.Minute)); err == nil {
		t.Fatal("expired token verified")
	}

	// Revocation by JTI and by epoch.
	rev := NewRevocationList()
	if err := rev.Check(c, now); err != nil {
		t.Fatalf("unexpected revoke error: %v", err)
	}
	rev.RevokeJTI("bst_jti1", now.Add(time.Hour).Unix())
	if err := rev.Check(c, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expected ErrRevoked for JTI, got %v", err)
	}

	rev2 := NewRevocationList()
	rev2.SetEpoch("sbx_1", 2)
	if err := rev2.Check(c, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expected ErrRevoked for older epoch, got %v", err)
	}
	c2 := *c
	c2.Epoch = 2
	if err := rev2.Check(&c2, now); err != nil {
		t.Fatalf("expected current epoch valid, got %v", err)
	}
}
