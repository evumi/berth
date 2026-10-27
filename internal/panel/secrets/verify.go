package secrets

import "github.com/evumi/berth/internal/core"

// VerifyCertKey authenticates KEK-sealed recovery material without exposing its
// plaintext to the caller. It uses the same purpose binding as OpenCertKey.
func (b *Box) VerifyCertKey(id string, ciphertext, nonce []byte) error {
	if b == nil || b.kek == nil || id == "" {
		return ErrDecrypt
	}
	plain, err := b.OpenCertKey(id, ciphertext, nonce)
	clear(plain)
	return err
}

// VerifyOrgKey checks that a backup's wrapped key belongs to its org and can be
// opened with this KEK. It never returns or caches the unwrapped key.
func (b *Box) VerifyOrgKey(k *core.OrgKey) error {
	if b == nil || b.kek == nil || k == nil || k.OrgID == "" || k.KEKVersion != KEKVersion {
		return ErrDecrypt
	}
	ns := b.kek.NonceSize()
	if len(k.WrappedDEK) != ns+keySize+b.kek.Overhead() {
		return ErrDecrypt
	}
	dek, err := open(b.kek, k.WrappedDEK[:ns], k.WrappedDEK[ns:], dekAAD(k.OrgID))
	if err != nil {
		return err
	}
	defer clear(dek)
	if len(dek) != keySize {
		return ErrDecrypt
	}
	return nil
}
