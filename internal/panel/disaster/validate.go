package disaster

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
)

// Validate checks that a restored data directory can run a panel: the master key decrypts the
// organization keys, the CA key matches its certificate and the database is sound. A standby
// runs it at start, so a bad restore shows before the promotion, not during it.
func Validate(ctx context.Context, dir string) error { return validateMaterial(ctx, dir) }

func validateMaterial(ctx context.Context, dir string) error {
	key, err := ReadKey(filepath.Join(dir, "master.key"))
	if err != nil {
		return errors.New("invalid restored master key")
	}
	defer clear(key)
	box, err := secrets.New(key, nil)
	if err != nil {
		return errors.New("invalid restored master key")
	}
	if err := validateOptionalKeys(dir, box); err != nil {
		return err
	}
	crt, err := os.ReadFile(filepath.Join(dir, "ca", "ca.crt"))
	if err != nil {
		return err
	}
	priv, err := os.ReadFile(filepath.Join(dir, "ca", "ca.key"))
	if err != nil {
		return err
	}
	defer clear(priv)
	if _, err = tls.X509KeyPair(crt, priv); err != nil {
		return errors.New("restored CA certificate and key do not match")
	}
	b, _ := pem.Decode(crt)
	if b == nil {
		return errors.New("invalid restored CA certificate")
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil || !cert.IsCA {
		return errors.New("restored certificate is not a CA")
	}
	db, err := openDB(filepath.Join(dir, "berth.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	var integrity string
	if err = db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&integrity); err != nil || integrity != "ok" {
		return errors.New("restored database failed its integrity check")
	}
	var tables int
	if err = db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('users','orgs','org_keys','schema_migrations')").Scan(&tables); err != nil || tables != 4 {
		return errors.New("archive does not contain a Berth control-plane database")
	}
	// This is an offline operator recovery check over the private snapshot, not a tenant API.
	rows, err := db.QueryContext(ctx, "SELECT org_id,wrapped_dek,kek_version FROM org_keys")
	if err != nil {
		return errors.New("cannot validate restored organization keys")
	}
	defer rows.Close()
	for rows.Next() {
		var k core.OrgKey
		if err = rows.Scan(&k.OrgID, &k.WrappedDEK, &k.KEKVersion); err != nil {
			return errors.New("invalid restored organization key")
		}
		if err = box.VerifyOrgKey(&k); err != nil {
			return errors.New("restored master key cannot decrypt organization keys")
		}
	}
	if err = rows.Err(); err != nil {
		return errors.New("cannot validate restored organization keys")
	}
	orgIDBySlug := map[string]string{}
	orgRows, err := db.QueryContext(ctx, "SELECT id, slug FROM orgs")
	if err != nil {
		return errors.New("cannot validate restored organizations")
	}
	defer orgRows.Close()
	for orgRows.Next() {
		var id, slug string
		if err = orgRows.Scan(&id, &slug); err != nil {
			return errors.New("invalid restored organization row")
		}
		orgIDBySlug[slug] = id
	}
	if err = orgRows.Err(); err != nil {
		return errors.New("cannot validate restored organizations")
	}
	if err = validateTelemetryTree(ctx, dir, orgIDBySlug); err != nil {
		return err
	}
	return nil
}

func validateOptionalKeys(dir string, box *secrets.Box) error {
	// Do not call gate.LoadKeyRing or registry.New here: either would generate
	// missing credentials, hiding an incomplete snapshot and changing its bytes.
	for name, size := range map[string]int{"signing.key": ed25519.SeedSize, "previous.pub": ed25519.PublicKeySize} {
		key, err := os.ReadFile(filepath.Join(dir, "gate", name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		valid := err == nil && len(key) == size
		clear(key)
		if !valid {
			return errors.New("invalid restored gate key material")
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "registry", "credentials.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("invalid restored registry credentials")
	}
	// These fields and their base64 encoding match registry.credentialsFile.
	// Registry always uses the fixed berth user, rather than the stored username.
	var credentials struct {
		CipherText string `json:"password_ct"`
		Nonce      string `json:"password_nonce"`
	}
	if err := json.Unmarshal(b, &credentials); err != nil {
		return errors.New("invalid restored registry credentials")
	}
	ciphertext, cipherErr := base64.StdEncoding.DecodeString(credentials.CipherText)
	nonce, nonceErr := base64.StdEncoding.DecodeString(credentials.Nonce)
	if cipherErr != nil || nonceErr != nil {
		return errors.New("invalid restored registry credentials")
	}
	if err := box.VerifyCertKey("system:registry-credentials", ciphertext, nonce); err != nil {
		return errors.New("restored master key cannot decrypt registry credentials")
	}
	return nil
}
