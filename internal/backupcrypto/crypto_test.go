package backupcrypto

import (
	"bytes"
	"io"
	"testing"
)

func TestWrapperRoundTrip(t *testing.T) {
	salt, err := GenerateSalt()
	if err != nil {
		t.Fatal(err)
	}
	kdf := KDFParams{MemMiB: 1, Time: 1, Threads: 1}
	pass := []byte("wrapper-roundtrip-passphrase-1234")
	scope := Scope{OrgID: "org_w", ServiceID: "svc_w", ObjectKey: "org_w/svc_w/env/dump.sql.gz.enc"}
	kek, err := DeriveKEK(pass, salt, kdf)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := DeriveServiceKey(kek, scope.OrgID, scope.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := NewEncryptWriter(&buf, sub, HeaderMeta{KDF: kdf, KeyVersion: 3, OrgSalt: salt}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello wrapped crypto")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := NewDecryptReaderWithPassphrase(bytes.NewReader(buf.Bytes()), pass, scope)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "hello wrapped crypto" || r.Header().KeyVersion != 3 {
		t.Fatalf("got %q ver=%d err=%v", got, r.Header().KeyVersion, err)
	}
}
