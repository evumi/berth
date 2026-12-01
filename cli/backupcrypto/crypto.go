// Package backupcrypto implements Berth's passphrase-based dual-layer streaming
// envelope encryption for database, PITR, and application volume backups.
//
// Format ("BERTHBK1", 49-byte header followed by length-prefixed XChaCha20-Poly1305 frames):
//   - [0:8]   magic ("BERTHBK1")
//   - [8:10]  format version (uint16 big-endian, currently 1)
//   - [10]    KDF ID (uint8, 1 = Argon2id)
//   - [11:13] Argon2id memory in MiB (uint16 big-endian, default 64)
//   - [13]    Argon2id iterations/time (uint8, default 3)
//   - [14]    Argon2id threads (uint8, default 1)
//   - [15:17] org key version (uint16 big-endian, >= 1)
//   - [17:33] org KDF salt (16 bytes)
//   - [33:49] stream nonce prefix (16 random bytes)
//
// Each 1 MiB plaintext chunk i gets nonce = nonce_prefix || uint64_be(i) and AAD binding
// the full 49-byte header plus (org_id, service_id, object_key). A mandatory authenticated
// 0-byte trailing frame prevents truncation attacks at chunk boundaries.
//
// Offline decryption requires only the S3 object, the organization's passphrase, and the
// object's (org_id, service_id, object_key) scope — never berth.db or master.key.
package backupcrypto

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime/debug"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const (
	// Algorithm is the stored identifier for encrypted backups.
	Algorithm = "xchacha20poly1305-v1"

	// Magic identifies a Berth encrypted backup stream.
	Magic = "BERTHBK1"

	// FormatVersion is the binary stream header version.
	FormatVersion uint16 = 1

	// KDFArgon2id identifies Argon2id key derivation in the header.
	KDFArgon2id uint8 = 1

	// ChunkSize is the plaintext chunk size (1 MiB).
	ChunkSize = 1 << 20

	// SaltSize is the org Argon2id salt length in bytes.
	SaltSize = 16

	// NoncePrefixSize is the random per-stream nonce prefix length in bytes.
	NoncePrefixSize = 16

	// KeySize is the KEK and per-service subkey length in bytes.
	KeySize = 32

	// HeaderSize is the exact size of the binary stream header in bytes.
	HeaderSize = 8 + 2 + 1 + 6 + SaltSize + NoncePrefixSize // 49 bytes

	// MinPassphraseLen is the minimum org backup encryption passphrase length.
	MinPassphraseLen = 16
	// MaxPassphraseLen bounds passphrase input.
	MaxPassphraseLen = 1024

	// Default Argon2id KDF cost parameters.
	DefaultMemMiB  uint16 = 64
	DefaultTime    uint8  = 3
	DefaultThreads uint8  = 1
)

var (
	magicBytes = []byte(Magic)

	ErrInvalidHeader   = errors.New("backupcrypto: invalid or unsupported backup header")
	ErrTruncated       = errors.New("backupcrypto: backup stream is truncated")
	ErrAuthFailed      = errors.New("backupcrypto: backup authentication failed (wrong passphrase, wrong scope, or tampered data)")
	ErrTrailingData    = errors.New("backupcrypto: unexpected trailing data after encrypted backup stream")
	ErrInvalidScope    = errors.New("backupcrypto: org_id, service_id, and object_key are required")
	ErrInvalidKey      = errors.New("backupcrypto: encryption key must be 32 bytes")
	ErrInvalidParams   = errors.New("backupcrypto: invalid KDF parameters")
	ErrWriterClosed    = errors.New("backupcrypto: writer is already closed")
)

// KDFParams are the Argon2id parameters stored in org_backup_keys and each object header.
type KDFParams struct {
	MemMiB  uint16
	Time    uint8
	Threads uint8
}

// DefaultKDFParams returns Berth's default Argon2id parameters (64 MiB, t=3, p=1).
func DefaultKDFParams() KDFParams {
	return KDFParams{MemMiB: DefaultMemMiB, Time: DefaultTime, Threads: DefaultThreads}
}

// Validate checks that KDF parameters are within safe, sane bounds.
func (p KDFParams) Validate() error {
	if p.MemMiB < 1 || p.MemMiB > 512 || p.Time < 1 || p.Time > 16 || p.Threads < 1 || p.Threads > 8 {
		return ErrInvalidParams
	}
	return nil
}

// MaxEncryptedSize returns the maximum BERTHBK1 ciphertext size (header + per-chunk length &
// Poly1305 tag overhead + mandatory 0-byte trailing frame) for a plaintext of at most maxPlain bytes.
func MaxEncryptedSize(maxPlain int64) int64 {
	if maxPlain < 0 {
		return 0
	}
	frameOverhead := int64(4 + chacha20poly1305.Overhead)
	// Number of data chunks (ceiling division) + 1 mandatory trailing 0-byte frame.
	dataChunks := (maxPlain + ChunkSize - 1) / ChunkSize
	return HeaderSize + maxPlain + (dataChunks+1)*frameOverhead
}

// ValidatePassphrase enforces passphrase length bounds.
func ValidatePassphrase(passphrase string) error {
	if len(passphrase) < MinPassphraseLen {
		return fmt.Errorf("backup passphrase must be at least %d characters", MinPassphraseLen)
	}
	if len(passphrase) > MaxPassphraseLen {
		return fmt.Errorf("backup passphrase must be at most %d characters", MaxPassphraseLen)
	}
	return nil
}

// Scope binds ciphertext chunks to their exact tenant, service, and S3 object key via AEAD AAD.
type Scope struct {
	OrgID     string
	ServiceID string
	ObjectKey string
}

// Validate checks that all three scope components are non-empty.
func (s Scope) Validate() error {
	if s.OrgID == "" || s.ServiceID == "" || s.ObjectKey == "" {
		return ErrInvalidScope
	}
	return nil
}

// HeaderMeta carries the KDF metadata written into a new encrypted backup header.
type HeaderMeta struct {
	KDF        KDFParams
	KeyVersion uint16
	OrgSalt    []byte // 16 bytes
}

// Header is the decoded 49-byte header of an encrypted backup stream.
type Header struct {
	Version     uint16
	KDFID       uint8
	KDF         KDFParams
	KeyVersion  uint16
	OrgSalt     [SaltSize]byte
	NoncePrefix [NoncePrefixSize]byte
}

// Serialize encodes h into its canonical 49-byte binary representation.
func (h Header) Serialize() []byte {
	out := make([]byte, HeaderSize)
	copy(out[0:8], magicBytes)
	binary.BigEndian.PutUint16(out[8:10], h.Version)
	out[10] = h.KDFID
	binary.BigEndian.PutUint16(out[11:13], h.KDF.MemMiB)
	out[13] = h.KDF.Time
	out[14] = h.KDF.Threads
	binary.BigEndian.PutUint16(out[15:17], h.KeyVersion)
	copy(out[17:33], h.OrgSalt[:])
	copy(out[33:49], h.NoncePrefix[:])
	return out
}

// ParseHeader decodes a 49-byte header and validates its fields.
func ParseHeader(raw []byte) (Header, error) {
	if len(raw) != HeaderSize || !bytes.Equal(raw[0:8], magicBytes) {
		return Header{}, ErrInvalidHeader
	}
	var h Header
	h.Version = binary.BigEndian.Uint16(raw[8:10])
	if h.Version != FormatVersion {
		return Header{}, ErrInvalidHeader
	}
	h.KDFID = raw[10]
	if h.KDFID != KDFArgon2id {
		return Header{}, ErrInvalidHeader
	}
	h.KDF = KDFParams{
		MemMiB:  binary.BigEndian.Uint16(raw[11:13]),
		Time:    raw[13],
		Threads: raw[14],
	}
	if err := h.KDF.Validate(); err != nil {
		return Header{}, ErrInvalidHeader
	}
	h.KeyVersion = binary.BigEndian.Uint16(raw[15:17])
	if h.KeyVersion == 0 {
		return Header{}, ErrInvalidHeader
	}
	copy(h.OrgSalt[:], raw[17:33])
	copy(h.NoncePrefix[:], raw[33:49])
	return h, nil
}

// ReadHeader reads and parses the 49-byte header from r, returning both the parsed
// struct and the exact raw bytes for AAD construction.
func ReadHeader(r io.Reader) (Header, []byte, error) {
	raw := make([]byte, HeaderSize)
	if _, err := io.ReadFull(r, raw); err != nil {
		return Header{}, nil, ErrInvalidHeader
	}
	h, err := ParseHeader(raw)
	if err != nil {
		return Header{}, nil, err
	}
	return h, raw, nil
}

// PeekEncrypted peeks up to 8 bytes from r and reports whether r begins with Magic ("BERTHBK1").
// The returned io.Reader replays the peeked bytes seamlessly.
func PeekEncrypted(r io.Reader) (bool, io.Reader, error) {
	var buf [8]byte
	n, err := io.ReadFull(r, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil, err
	}
	isEnc := n == len(magicBytes) && bytes.Equal(buf[:n], magicBytes)
	return isEnc, io.MultiReader(bytes.NewReader(buf[:n]), r), nil
}

// GenerateSalt returns a fresh 16-byte cryptographic salt.
func GenerateSalt() ([]byte, error) {
	salt := make([]byte, SaltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("backupcrypto: generate salt: %w", err)
	}
	return salt, nil
}

// Serialize Argon2id derivations so concurrent passphrase updates never spike panel RSS,
// matching internal/panel/auth/password.go.
var (
	kdfSlot    = make(chan struct{}, 1)
	idKey      = argon2.IDKey
	freeMemory = debug.FreeOSMemory
)

// DeriveKEK derives a 32-byte Org Backup KEK from a passphrase and 16-byte salt using Argon2id.
// Runs serialized and releases the Argon2id work area back to the OS immediately.
func DeriveKEK(passphrase, salt []byte, p KDFParams) ([]byte, error) {
	return DeriveKEKContext(context.Background(), passphrase, salt, p)
}

// DeriveKEKContext is DeriveKEK with context cancellation while waiting for the serialized KDF slot.
func DeriveKEKContext(ctx context.Context, passphrase, salt []byte, p KDFParams) ([]byte, error) {
	if len(salt) != SaltSize {
		return nil, fmt.Errorf("backupcrypto: salt must be %d bytes", SaltSize)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	select {
	case kdfSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-kdfSlot }()
	kek := idKey(passphrase, salt, uint32(p.Time), uint32(p.MemMiB)*1024, p.Threads, KeySize)
	freeMemory()
	return kek, nil
}

// DeriveServiceKey derives a 32-byte per-service backup subkey from the Org Backup KEK using
// HKDF-SHA256 with domain separation info = "berth-backup-v1|" + orgID + "|" + serviceID.
func DeriveServiceKey(kek []byte, orgID, serviceID string) ([]byte, error) {
	if len(kek) != KeySize {
		return nil, ErrInvalidKey
	}
	if orgID == "" || serviceID == "" {
		return nil, ErrInvalidScope
	}
	info := "berth-backup-v1|" + orgID + "|" + serviceID
	r := hkdf.New(sha256.New, kek, nil, []byte(info))
	subkey := make([]byte, KeySize)
	if _, err := io.ReadFull(r, subkey); err != nil {
		return nil, fmt.Errorf("backupcrypto: derive service key: %w", err)
	}
	return subkey, nil
}

func buildAAD(rawHeader []byte, scope Scope) ([]byte, error) {
	if len(rawHeader) != HeaderSize {
		return nil, ErrInvalidHeader
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	size := len(rawHeader) + 4 + len(scope.OrgID) + 4 + len(scope.ServiceID) + 4 + len(scope.ObjectKey)
	aad := make([]byte, 0, size)
	aad = append(aad, rawHeader...)
	appendField := func(s string) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		aad = append(aad, l[:]...)
		aad = append(aad, s...)
	}
	appendField(scope.OrgID)
	appendField(scope.ServiceID)
	appendField(scope.ObjectKey)
	return aad, nil
}

func chunkNonce(prefix [NoncePrefixSize]byte, index uint64) []byte {
	var n [chacha20poly1305.NonceSizeX]byte
	copy(n[0:16], prefix[:])
	binary.BigEndian.PutUint64(n[16:24], index)
	return n[:]
}

// EncryptWriter streams plaintext chunks into an authenticated XChaCha20-Poly1305 backup stream.
type EncryptWriter struct {
	w      io.Writer
	aead   cipher.AEAD
	header Header
	aad    []byte
	index  uint64
	buf    []byte
	closed bool
}

// NewEncryptWriter writes the 49-byte header to w and returns a streaming encryptor.
// Callers must call Close() to emit the mandatory trailing 0-byte authenticated frame.
func NewEncryptWriter(w io.Writer, subkey []byte, meta HeaderMeta, scope Scope) (*EncryptWriter, error) {
	if len(subkey) != KeySize {
		return nil, ErrInvalidKey
	}
	if len(meta.OrgSalt) != SaltSize {
		return nil, fmt.Errorf("backupcrypto: org salt must be %d bytes", SaltSize)
	}
	if err := meta.KDF.Validate(); err != nil {
		return nil, err
	}
	if meta.KeyVersion == 0 {
		return nil, ErrInvalidHeader
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(subkey)
	if err != nil {
		return nil, err
	}
	h := Header{
		Version:    FormatVersion,
		KDFID:      KDFArgon2id,
		KDF:        meta.KDF,
		KeyVersion: meta.KeyVersion,
	}
	copy(h.OrgSalt[:], meta.OrgSalt)
	if _, err := rand.Read(h.NoncePrefix[:]); err != nil {
		return nil, fmt.Errorf("backupcrypto: generate nonce prefix: %w", err)
	}
	rawHeader := h.Serialize()
	aad, err := buildAAD(rawHeader, scope)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(rawHeader); err != nil {
		return nil, err
	}
	return &EncryptWriter{
		w:      w,
		aead:   aead,
		header: h,
		aad:    aad,
		buf:    make([]byte, 0, ChunkSize),
	}, nil
}

func (ew *EncryptWriter) writeFrame(plain []byte) error {
	if ew.index == math.MaxUint64 {
		return errors.New("backupcrypto: chunk counter overflow")
	}
	n := chunkNonce(ew.header.NoncePrefix, ew.index)
	ct := ew.aead.Seal(nil, n, plain, ew.aad)
	var sz [4]byte
	binary.BigEndian.PutUint32(sz[:], uint32(len(ct)))
	if _, err := ew.w.Write(sz[:]); err != nil {
		return err
	}
	if _, err := ew.w.Write(ct); err != nil {
		return err
	}
	ew.index++
	return nil
}

// Write encrypts p in 1 MiB chunks.
func (ew *EncryptWriter) Write(p []byte) (int, error) {
	if ew.closed {
		return 0, ErrWriterClosed
	}
	total := 0
	for len(p) > 0 {
		n := min(len(p), ChunkSize-len(ew.buf))
		ew.buf = append(ew.buf, p[:n]...)
		p = p[n:]
		total += n
		if len(ew.buf) == ChunkSize {
			if err := ew.writeFrame(ew.buf); err != nil {
				return total, err
			}
			clear(ew.buf)
			ew.buf = ew.buf[:0]
		}
	}
	return total, nil
}

// Close flushes any buffered plaintext and writes the mandatory authenticated 0-byte trailing frame.
func (ew *EncryptWriter) Close() error {
	if ew.closed {
		return nil
	}
	ew.closed = true
	defer func() {
		clear(ew.buf)
		ew.buf = nil
		clear(ew.aad)
		ew.aad = nil
	}()
	if len(ew.buf) > 0 {
		if err := ew.writeFrame(ew.buf); err != nil {
			return err
		}
		clear(ew.buf)
		ew.buf = ew.buf[:0]
	}
	return ew.writeFrame(nil)
}

// DecryptReader streams and authenticates plaintext chunks from an encrypted backup stream.
type DecryptReader struct {
	r      io.Reader
	aead   cipher.AEAD
	header Header
	aad    []byte
	index  uint64
	buf    []byte
	done   bool
	err    error
}

// Header returns the parsed header of the stream.
func (dr *DecryptReader) Header() Header { return dr.header }

// NewDecryptReader opens an encrypted backup stream using a pre-derived 32-byte per-service subkey.
func NewDecryptReader(r io.Reader, subkey []byte, scope Scope) (*DecryptReader, error) {
	if len(subkey) != KeySize {
		return nil, ErrInvalidKey
	}
	return NewDecryptReaderByVersion(r, func(uint16) ([]byte, error) {
		return subkey, nil
	}, scope)
}

// NewDecryptReaderByVersion parses the stream header, asks keyForVersion for the 32-byte
// per-service subkey matching Header.KeyVersion, and returns a streaming decryptor.
func NewDecryptReaderByVersion(r io.Reader, keyForVersion func(keyVersion uint16) ([]byte, error), scope Scope) (*DecryptReader, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	h, rawHeader, err := ReadHeader(r)
	if err != nil {
		return nil, err
	}
	subkey, err := keyForVersion(h.KeyVersion)
	if err != nil {
		return nil, err
	}
	if len(subkey) != KeySize {
		return nil, ErrInvalidKey
	}
	aead, err := chacha20poly1305.NewX(subkey)
	if err != nil {
		return nil, err
	}
	aad, err := buildAAD(rawHeader, scope)
	if err != nil {
		return nil, err
	}
	return &DecryptReader{
		r:      r,
		aead:   aead,
		header: h,
		aad:    aad,
	}, nil
}

// NewDecryptReaderWithPassphrase opens an encrypted backup stream offline using only the
// org passphrase and object scope. Derived key material is cleared from memory immediately.
func NewDecryptReaderWithPassphrase(r io.Reader, passphrase []byte, scope Scope) (*DecryptReader, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	h, rawHeader, err := ReadHeader(r)
	if err != nil {
		return nil, err
	}
	kek, err := DeriveKEK(passphrase, h.OrgSalt[:], h.KDF)
	if err != nil {
		return nil, err
	}
	defer clear(kek)
	subkey, err := DeriveServiceKey(kek, scope.OrgID, scope.ServiceID)
	if err != nil {
		return nil, err
	}
	defer clear(subkey)
	aead, err := chacha20poly1305.NewX(subkey)
	if err != nil {
		return nil, err
	}
	aad, err := buildAAD(rawHeader, scope)
	if err != nil {
		return nil, err
	}
	return &DecryptReader{
		r:      r,
		aead:   aead,
		header: h,
		aad:    aad,
	}, nil
}

// Read authenticates and returns plaintext bytes. Returns io.EOF only after authenticating
// the mandatory 0-byte trailing frame and verifying no extra bytes follow.
func (dr *DecryptReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if dr.err != nil {
		return 0, dr.err
	}
	if len(dr.buf) > 0 {
		n := copy(p, dr.buf)
		clear(dr.buf[:n])
		dr.buf = dr.buf[n:]
		return n, nil
	}
	if dr.done {
		return 0, io.EOF
	}
	var sz [4]byte
	if _, err := io.ReadFull(dr.r, sz[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			dr.err = ErrTruncated
		} else {
			dr.err = err
		}
		return 0, dr.err
	}
	n := binary.BigEndian.Uint32(sz[:])
	overhead := uint32(dr.aead.Overhead())
	if n < overhead || n > ChunkSize+overhead {
		dr.err = ErrAuthFailed
		return 0, dr.err
	}
	ct := make([]byte, n)
	if _, err := io.ReadFull(dr.r, ct); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			dr.err = ErrTruncated
		} else {
			dr.err = err
		}
		return 0, dr.err
	}
	plain, err := dr.aead.Open(nil, chunkNonce(dr.header.NoncePrefix, dr.index), ct, dr.aad)
	if err != nil {
		dr.err = ErrAuthFailed
		return 0, dr.err
	}
	dr.index++
	if len(plain) == 0 {
		var extra [1]byte
		rn, rerr := io.ReadFull(dr.r, extra[:])
		if rn > 0 {
			dr.err = ErrTrailingData
			return 0, dr.err
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			dr.err = rerr
			return 0, dr.err
		}
		dr.done = true
		clear(dr.aad)
		dr.aad = nil
		return 0, io.EOF
	}
	dr.buf = plain
	return dr.Read(p)
}
