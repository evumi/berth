package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/cli/backupcrypto"
)

func TestBackupDecryptCommandOfflineRoundTripAndErrors(t *testing.T) {
	dir := t.TempDir()
	pass := "my-offline-disaster-recovery-passphrase!"
	passFile := filepath.Join(dir, "pass.txt")
	if err := os.WriteFile(passFile, []byte(pass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	salt, err := backupcrypto.GenerateSalt()
	if err != nil {
		t.Fatal(err)
	}
	// Fast KDF params valid per backupcrypto for unit test speed while exercising full Argon2id + HKDF + XChaCha20-Poly1305.
	params := backupcrypto.KDFParams{MemMiB: 16, Time: 1, Threads: 1}
	kek, err := backupcrypto.DeriveKEK([]byte(pass), salt, params)
	if err != nil {
		t.Fatal(err)
	}
	scope := backupcrypto.Scope{
		OrgID:     "org_alpha",
		ServiceID: "svc_pg01",
		ObjectKey: "backups/org_alpha/svc_pg01/env_prod/20261201.sql.gz.enc",
	}
	subkey, err := backupcrypto.DeriveServiceKey(kek, scope.OrgID, scope.ServiceID)
	if err != nil {
		t.Fatal(err)
	}

	plaintext := bytes.Repeat([]byte("CREATE TABLE t (id int); INSERT INTO t VALUES (1);\n"), 1024)
	encPath := filepath.Join(dir, "backup.sql.gz.enc")
	var encBuf bytes.Buffer
	ew, err := backupcrypto.NewEncryptWriter(&encBuf, subkey, backupcrypto.HeaderMeta{
		KDF:        params,
		KeyVersion: 3,
		OrgSalt:    salt,
	}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write(plaintext); err != nil {
		t.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(encPath, encBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Successful offline decryption.
	outPath := filepath.Join(dir, "backup.sql.gz")
	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), []string{
		"backup", "decrypt",
		"--passphrase-file", passFile,
		"--org", scope.OrgID,
		"--service", scope.ServiceID,
		"--key", scope.ObjectKey,
		"--in", encPath,
		"--out", outPath,
	}, &stdout, &stderr, "test")
	if err != nil {
		t.Fatalf("berth backup decrypt failed: %v (stderr=%s)", err, stderr.String())
	}
	got, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("decrypted content mismatch: got %d bytes, want %d bytes", len(got), len(plaintext))
	}
	var summary struct {
		OK         bool   `json:"ok"`
		KeyVersion int    `json:"key_version"`
		Bytes      int64  `json:"bytes"`
		Algorithm  string `json:"algorithm"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
		t.Fatalf("summary JSON: %v (%s)", err, stdout.String())
	}
	if !summary.OK || summary.KeyVersion != 3 || summary.Bytes != int64(len(plaintext)) || summary.Algorithm != backupcrypto.Algorithm {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	// 2. Wrong passphrase fails and does NOT leave output file behind.
	wrongPassFile := filepath.Join(dir, "wrong.txt")
	_ = os.WriteFile(wrongPassFile, []byte("wrong-passphrase-that-should-fail!"), 0o600)
	badOut := filepath.Join(dir, "should-not-exist.sql.gz")
	if err := Run(context.Background(), []string{
		"backup", "decrypt",
		"--passphrase-file", wrongPassFile,
		"--org", scope.OrgID,
		"--service", scope.ServiceID,
		"--key", scope.ObjectKey,
		"--in", encPath,
		"--out", badOut,
	}, &stdout, &stderr, "test"); err == nil {
		t.Fatal("expected error with wrong passphrase")
	}
	if _, err := os.Stat(badOut); !os.IsNotExist(err) {
		t.Fatal("failed decrypt must not leave partial output file")
	}

	// 3. Wrong AAD (swapped object key or service) fails.
	if err := Run(context.Background(), []string{
		"backup", "decrypt",
		"--passphrase-file", passFile,
		"--org", scope.OrgID,
		"--service", "svc_other",
		"--key", scope.ObjectKey,
		"--in", encPath,
		"--out", badOut,
	}, &stdout, &stderr, "test"); err == nil {
		t.Fatal("expected error with wrong service scope")
	}

	// 4. Truncated ciphertext fails.
	truncPath := filepath.Join(dir, "truncated.enc")
	_ = os.WriteFile(truncPath, encBuf.Bytes()[:len(encBuf.Bytes())-10], 0o600)
	if err := Run(context.Background(), []string{
		"backup", "decrypt",
		"--passphrase-file", passFile,
		"--org", scope.OrgID,
		"--service", scope.ServiceID,
		"--key", scope.ObjectKey,
		"--in", truncPath,
		"--out", badOut,
	}, &stdout, &stderr, "test"); err == nil {
		t.Fatal("expected error on truncated ciphertext")
	}
}
