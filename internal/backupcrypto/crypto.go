// Package backupcrypto provides Berth's passphrase-based dual-layer streaming envelope
// encryption for backups. The implementation lives in github.com/evumi/berth/cli/backupcrypto
// so the panel, node agent, and standalone offline CLI share one single source of truth.
package backupcrypto

import (
	"context"
	"io"

	bc "github.com/evumi/berth/cli/backupcrypto"
)

const (
	Algorithm        = bc.Algorithm
	Magic            = bc.Magic
	FormatVersion    = bc.FormatVersion
	KDFArgon2id      = bc.KDFArgon2id
	ChunkSize        = bc.ChunkSize
	SaltSize         = bc.SaltSize
	NoncePrefixSize  = bc.NoncePrefixSize
	KeySize          = bc.KeySize
	HeaderSize       = bc.HeaderSize
	MinPassphraseLen = bc.MinPassphraseLen
	MaxPassphraseLen = bc.MaxPassphraseLen
	DefaultMemMiB    = bc.DefaultMemMiB
	DefaultTime      = bc.DefaultTime
	DefaultThreads   = bc.DefaultThreads
)

var (
	ErrInvalidHeader = bc.ErrInvalidHeader
	ErrTruncated     = bc.ErrTruncated
	ErrAuthFailed    = bc.ErrAuthFailed
	ErrTrailingData  = bc.ErrTrailingData
	ErrInvalidScope  = bc.ErrInvalidScope
	ErrInvalidKey    = bc.ErrInvalidKey
	ErrInvalidParams = bc.ErrInvalidParams
	ErrWriterClosed  = bc.ErrWriterClosed
)

type (
	KDFParams     = bc.KDFParams
	Scope         = bc.Scope
	HeaderMeta    = bc.HeaderMeta
	Header        = bc.Header
	EncryptWriter = bc.EncryptWriter
	DecryptReader = bc.DecryptReader
)

func DefaultKDFParams() KDFParams                       { return bc.DefaultKDFParams() }
func ValidatePassphrase(passphrase string) error        { return bc.ValidatePassphrase(passphrase) }
func MaxEncryptedSize(maxPlain int64) int64             { return bc.MaxEncryptedSize(maxPlain) }
func GenerateSalt() ([]byte, error)                     { return bc.GenerateSalt() }
func ParseHeader(raw []byte) (Header, error)            { return bc.ParseHeader(raw) }
func ReadHeader(r io.Reader) (Header, []byte, error)    { return bc.ReadHeader(r) }
func PeekEncrypted(r io.Reader) (bool, io.Reader, error) { return bc.PeekEncrypted(r) }
func DeriveKEK(passphrase, salt []byte, p KDFParams) ([]byte, error) {
	return bc.DeriveKEK(passphrase, salt, p)
}
func DeriveKEKContext(ctx context.Context, passphrase, salt []byte, p KDFParams) ([]byte, error) {
	return bc.DeriveKEKContext(ctx, passphrase, salt, p)
}
func DeriveServiceKey(kek []byte, orgID, serviceID string) ([]byte, error) {
	return bc.DeriveServiceKey(kek, orgID, serviceID)
}
func NewEncryptWriter(w io.Writer, subkey []byte, meta HeaderMeta, scope Scope) (*EncryptWriter, error) {
	return bc.NewEncryptWriter(w, subkey, meta, scope)
}
func NewDecryptReader(r io.Reader, subkey []byte, scope Scope) (*DecryptReader, error) {
	return bc.NewDecryptReader(r, subkey, scope)
}
func NewDecryptReaderByVersion(r io.Reader, keyForVersion func(keyVersion uint16) ([]byte, error), scope Scope) (*DecryptReader, error) {
	return bc.NewDecryptReaderByVersion(r, keyForVersion, scope)
}
func NewDecryptReaderWithPassphrase(r io.Reader, passphrase []byte, scope Scope) (*DecryptReader, error) {
	return bc.NewDecryptReaderWithPassphrase(r, passphrase, scope)
}
