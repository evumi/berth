package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

const (
	testPass   = "a long enough passphrase"
	testAPI    = "berth.dev/v1"
	testDigest = "d1"
)

func TestExportEnvelopeRoundTrip(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.set(t, e.a, "", "TOKEN", "alpha-secret-token-value", false)
	b := e.set(t, e.a, e.a.svc, "DB_URL", "postgres://u:p@h/db", true)
	refs := []ExportRef{{Ref: "p/production/*/TOKEN", EnvironmentID: e.a.prod, VariableID: a.ID}, {Ref: "p/production/web/DB_URL", EnvironmentID: e.a.prod, VariableID: b.ID}}
	env, err := e.box.SealExport(ctx, e.db.Org(e.a.org), refs, testPass, testAPI, testDigest)
	must(t, err)
	j, _ := json.Marshal(env)
	if bytes.Contains(j, []byte("alpha-secret")) || bytes.Contains(j, []byte("postgres://")) {
		t.Fatal("envelope holds plaintext")
	}
	// Another org's store cannot seal org A's rows; a short passphrase is refused.
	if _, err := e.box.SealExport(ctx, e.db.Org(e.b.org), refs, testPass, testAPI, testDigest); err == nil {
		t.Fatal("cross-org seal")
	}
	if _, err := e.box.SealExport(ctx, e.db.Org(e.a.org), refs, "short", testAPI, testDigest); !errors.Is(err, core.ErrInvalid) {
		t.Fatal("short passphrase accepted")
	}
	for _, bad := range []struct{ pass, api string }{{"the wrong passphrase", testAPI}, {testPass, "berth.dev/v2"}} {
		if _, err := OpenExport(ctx, env, bad.pass, bad.api, testDigest); !errors.Is(err, core.ErrInvalid) || errors.Is(err, ErrExportEdited) {
			t.Fatalf("opened with %+v: %v", bad, err)
		}
	}
	// The right passphrase with changed settings: the values are refused, distinctly.
	if _, err := OpenExport(ctx, env, testPass, testAPI, "d2"); !errors.Is(err, ErrExportEdited) {
		t.Fatalf("edited document opened: %v", err)
	}
	tampered := *env
	tampered.Ciphertext = append([]byte(nil), env.Ciphertext...)
	tampered.Ciphertext[0] ^= 1
	if _, err := OpenExport(ctx, &tampered, testPass, testAPI, testDigest); err == nil {
		t.Fatal("tampered envelope opened")
	}
	// Only the parameters an export produces are accepted.
	for _, mod := range []func(*KDF){func(k *KDF) { k.N = 1 << 18 }, func(k *KDF) { k.P = 4 }, func(k *KDF) { k.N = 1 << 14 }, func(k *KDF) { k.R = 16 }} {
		other := *env
		mod(&other.KDF)
		if _, err := OpenExport(ctx, &other, testPass, testAPI, testDigest); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("cost %+v accepted", other.KDF)
		}
	}

	o, err := OpenExport(ctx, env, testPass, testAPI, testDigest)
	must(t, err)
	defer o.Close()
	if o.Len() != 2 || !o.Has("p/production/web/DB_URL") || o.Has("missing") || o.Size("p/production/web/DB_URL") != len("postgres://u:p@h/db") {
		t.Fatal("refs")
	}
	// Into org B, re-encrypted with org B's key.
	dst := &core.Variable{OrgID: e.b.org, ProjectID: e.b.project, EnvironmentID: e.b.prod, Key: "TOKEN"}
	must(t, e.box.StoreImported(ctx, o, "p/production/*/TOKEN", dst))
	must(t, e.db.Org(e.b.org).SetVariable(ctx, dst))
	same, err := e.box.ImportedEqual(ctx, o, "p/production/*/TOKEN", dst)
	if err != nil || !same {
		t.Fatalf("equal %v %v", same, err)
	}
	if same, _ := e.box.ImportedEqual(ctx, o, "p/production/web/DB_URL", dst); same {
		t.Fatal("different values compared equal")
	}
	got, err := e.box.RevealVariable(ctx, e.db.Org(e.b.org), e.b.prod, dst.ID)
	if err != nil || got != "alpha-secret-token-value" {
		t.Fatalf("stored %q %v", got, err)
	}
	o.Close()
	if o.Has("p/production/*/TOKEN") {
		t.Fatal("Close kept values")
	}
}

func TestExportKDFIsBounded(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	env, err := e.box.SealExport(ctx, e.db.Org(e.a.org), nil, testPass, testAPI, testDigest)
	must(t, err)
	// Concurrent opens all succeed while sharing the slots.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := OpenExport(ctx, env, testPass, testAPI, testDigest); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	// With every slot taken, a derivation waits and gives up with its request.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for range cap(kdfSlots) {
		kdfSlots <- struct{}{}
	}
	_, err = OpenExport(cancelled, env, testPass, testAPI, testDigest)
	for range cap(kdfSlots) {
		<-kdfSlots
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a waiting derivation ignored its context: %v", err)
	}
}

func TestExportDigestRequired(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.set(t, e.a, "", "TOKEN", "alpha-secret-token-value", false)
	refs := []ExportRef{{Ref: "p/production/*/TOKEN", EnvironmentID: e.a.prod, VariableID: a.ID}}
	if _, err := e.box.SealExport(ctx, e.db.Org(e.a.org), refs, testPass, testAPI, ""); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("sealed without a digest: %v", err)
	}
	env, err := e.box.SealExport(ctx, e.db.Org(e.a.org), refs, testPass, testAPI, testDigest)
	must(t, err)
	if _, err := OpenExport(ctx, env, testPass, testAPI, ""); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("opened without a digest: %v", err)
	}
	// An envelope sealed before the digest existed (no digest inside) counts as edited.
	legacy := &Envelope{Alg: EnvelopeAlg, KDF: env.KDF}
	key, err := deriveExportKey(ctx, testPass, env.KDF)
	must(t, err)
	aead, err := newAEAD(key)
	must(t, err)
	plain, _ := json.Marshal(map[string]any{"values": map[string]string{"p/production/*/TOKEN": "x"}})
	legacy.Nonce, legacy.Ciphertext, err = seal(aead, plain, envelopeAAD(testAPI))
	must(t, err)
	if _, err := OpenExport(ctx, legacy, testPass, testAPI, testDigest); !errors.Is(err, ErrExportEdited) {
		t.Fatalf("legacy envelope: %v", err)
	}
}

func TestSealExportDerivesBeforeDecrypting(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for range cap(kdfSlots) {
		kdfSlots <- struct{}{}
	}
	// The reference does not exist: decrypting first would answer not found.
	_, err := e.box.SealExport(cancelled, e.db.Org(e.a.org), []ExportRef{{Ref: "x", EnvironmentID: e.a.prod, VariableID: "var_missing"}}, testPass, testAPI, testDigest)
	for range cap(kdfSlots) {
		<-kdfSlots
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("decrypted before waiting for a slot: %v", err)
	}
}

func TestSealExportRefusesPlatformVariables(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	os := e.db.Org(e.a.org)
	svc := &core.Service{ProjectID: e.a.project, Slug: "valkey", Name: "valkey", Platform: core.PlatformValkey}
	svc.Defaults()
	must(t, os.CreateService(ctx, svc))
	v := e.set(t, e.a, svc.ID, "VALKEY_PASSWORD", "platform-password-value", false)
	_, err := e.box.SealExport(ctx, os, []ExportRef{{Ref: "x", EnvironmentID: e.a.prod, VariableID: v.ID}}, testPass, "v", testDigest)
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("platform variable sealed: %v", err)
	}
}
