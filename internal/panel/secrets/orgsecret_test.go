package secrets

import (
	"bytes"
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestOrgSecretsAreBoundToTheirIdentity(t *testing.T) {
	ctx := context.Background()
	keys := newMemKeys()
	b, err := New(bytes.Repeat([]byte{7}, 32), keys)
	if err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{"org_a", "org_b"} {
		k, err := b.NewOrgKey(org)
		if err != nil {
			t.Fatal(err)
		}
		keys.put(k)
	}
	ct, nonce, err := b.SealOrgSecret(ctx, "org_a", "backup-target", "s3", []byte("s3-secret-key"))
	if err != nil {
		t.Fatal(err)
	}
	pt, err := b.OpenOrgSecret(ctx, "org_a", "backup-target", "s3", ct, nonce)
	if err != nil || string(pt) != "s3-secret-key" {
		t.Fatalf("round trip: %q %v", pt, err)
	}
	for _, c := range []struct{ org, purpose, id string }{
		{"org_b", "backup-target", "s3"},
		{"org_a", "notify", "s3"},
		{"org_a", "backup-target", "other"},
	} {
		if _, err := b.OpenOrgSecret(ctx, c.org, c.purpose, c.id, ct, nonce); err == nil {
			t.Errorf("opened with %+v", c)
		}
	}
	// A variable ciphertext of the same org never opens as an org secret and vice versa.
	v := &core.Variable{OrgID: "org_a", ProjectID: "backup-target", EnvironmentID: "s3", Key: "SECRET"}
	if err := b.EncryptVariable(ctx, v, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.OpenOrgSecret(ctx, "org_a", "backup-target", "s3", v.Ciphertext, v.Nonce); err == nil {
		t.Error("variable ciphertext opened as an org secret")
	}
}

type memKeys struct{ m map[string]*core.OrgKey }

func newMemKeys() *memKeys { return &memKeys{m: map[string]*core.OrgKey{}} }

func (k *memKeys) put(o *core.OrgKey) { k.m[o.OrgID] = o }

func (k *memKeys) OrgKey(_ context.Context, orgID string) (*core.OrgKey, error) {
	if o, ok := k.m[orgID]; ok {
		return o, nil
	}
	return nil, core.ErrNotFound
}
