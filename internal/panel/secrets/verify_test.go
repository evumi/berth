package secrets

import (
	"bytes"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestVerifyOrgKey(t *testing.T) {
	kek := bytes.Repeat([]byte{3}, keySize)
	box, err := New(kek, nil)
	must(t, err)
	key, err := box.NewOrgKey("org_backup")
	must(t, err)
	verifier, err := New(kek, nil)
	must(t, err)
	wrong, err := New(bytes.Repeat([]byte{9}, keySize), nil)
	must(t, err)

	tests := []struct {
		name string
		box  *Box
		edit func(*core.OrgKey)
		bad  bool
	}{
		{name: "valid", box: verifier},
		{name: "wrong master key", box: wrong, bad: true},
		{name: "wrong org", box: verifier, edit: func(k *core.OrgKey) { k.OrgID = "org_other" }, bad: true},
		{name: "missing org", box: verifier, edit: func(k *core.OrgKey) { k.OrgID = "" }, bad: true},
		{name: "unsupported version", box: verifier, edit: func(k *core.OrgKey) { k.KEKVersion++ }, bad: true},
		{name: "missing version", box: verifier, edit: func(k *core.OrgKey) { k.KEKVersion = 0 }, bad: true},
		{name: "corrupt nonce", box: verifier, edit: func(k *core.OrgKey) { k.WrappedDEK[0] ^= 1 }, bad: true},
		{name: "corrupt ciphertext", box: verifier, edit: func(k *core.OrgKey) { k.WrappedDEK[len(k.WrappedDEK)-1] ^= 1 }, bad: true},
		{name: "truncated wrap", box: verifier, edit: func(k *core.OrgKey) { k.WrappedDEK = k.WrappedDEK[:len(k.WrappedDEK)-1] }, bad: true},
		{name: "extended wrap", box: verifier, edit: func(k *core.OrgKey) { k.WrappedDEK = append(k.WrappedDEK, 0) }, bad: true},
		{name: "missing wrap", box: verifier, edit: func(k *core.OrgKey) { k.WrappedDEK = nil }, bad: true},
		{name: "nil box", bad: true},
		{name: "empty box", box: &Box{}, bad: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k := *key
			k.WrappedDEK = bytes.Clone(key.WrappedDEK)
			if tt.edit != nil {
				tt.edit(&k)
			}
			before := bytes.Clone(k.WrappedDEK)
			err := tt.box.VerifyOrgKey(&k)
			if tt.bad && !errors.Is(err, ErrDecrypt) {
				t.Fatalf("got %v, want ErrDecrypt", err)
			}
			if !tt.bad && err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, k.WrappedDEK) {
				t.Fatal("verification modified the wrapped key")
			}
		})
	}
	if err := verifier.VerifyOrgKey(nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("nil key: %v", err)
	}
	if len(verifier.deks) != 0 || len(wrong.deks) != 0 {
		t.Fatal("verification cached an org key")
	}
	// A valid authenticated wrap must still contain an AES-256 DEK.
	nonce, ct, err := seal(box.kek, bytes.Repeat([]byte{1}, 16), dekAAD(key.OrgID))
	must(t, err)
	short := &core.OrgKey{OrgID: key.OrgID, KEKVersion: KEKVersion, WrappedDEK: append(nonce, ct...)}
	if err := verifier.VerifyOrgKey(short); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("short DEK: %v", err)
	}
}

func TestVerifyCertKeyAuthenticatesWithoutMutatingMaterial(t *testing.T) {
	box, err := New(bytes.Repeat([]byte{3}, keySize), nil)
	must(t, err)
	wrong, err := New(bytes.Repeat([]byte{4}, keySize), nil)
	must(t, err)
	const purpose = "system:registry-credentials"
	ct, nonce, err := box.SealCertKey(purpose, []byte("recovery-registry-value"))
	must(t, err)
	for _, tt := range []struct {
		name      string
		box       *Box
		purpose   string
		ct, nonce []byte
		bad       bool
	}{
		{"valid", box, purpose, ct, nonce, false},
		{"wrong master", wrong, purpose, ct, nonce, true},
		{"wrong purpose", box, "system:another-credential", ct, nonce, true},
		{"missing purpose", box, "", ct, nonce, true},
		{"short nonce", box, purpose, ct, nonce[:len(nonce)-1], true},
		{"short ciphertext", box, purpose, ct[:len(ct)-1], nonce, true},
		{"empty box", &Box{}, purpose, ct, nonce, true},
		{"nil box", nil, purpose, ct, nonce, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			beforeCT, beforeNonce := bytes.Clone(tt.ct), bytes.Clone(tt.nonce)
			err := tt.box.VerifyCertKey(tt.purpose, tt.ct, tt.nonce)
			if tt.bad && !errors.Is(err, ErrDecrypt) {
				t.Fatalf("got %v, want ErrDecrypt", err)
			}
			if !tt.bad && err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforeCT, tt.ct) || !bytes.Equal(beforeNonce, tt.nonce) {
				t.Fatal("verification modified the sealed material")
			}
		})
	}
}
