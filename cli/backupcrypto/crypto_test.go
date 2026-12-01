package backupcrypto

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
)

func testKDF() KDFParams {
	// Low memory cost for fast unit tests; production uses DefaultKDFParams (64 MiB, t=3, p=1).
	return KDFParams{MemMiB: 1, Time: 1, Threads: 1}
}

func encryptTestBytes(t *testing.T, plaintext []byte, passphrase string, keyVer uint16, scope Scope) ([]byte, []byte, []byte) {
	t.Helper()
	salt, err := GenerateSalt()
	if err != nil {
		t.Fatal(err)
	}
	kdf := testKDF()
	kek, err := DeriveKEK([]byte(passphrase), salt, kdf)
	if err != nil {
		t.Fatal(err)
	}
	subkey, err := DeriveServiceKey(kek, scope.OrgID, scope.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ew, err := NewEncryptWriter(&out, subkey, HeaderMeta{KDF: kdf, KeyVersion: keyVer, OrgSalt: salt}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(plaintext) > 0 {
		if _, err := ew.Write(plaintext); err != nil {
			t.Fatal(err)
		}
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), kek, subkey
}

func TestRoundTripSizes(t *testing.T) {
	scope := Scope{OrgID: "org_alpha", ServiceID: "svc_pg1", ObjectKey: "org_alpha/svc_pg1/env_prod/2026.sql.gz.enc"}
	pass := "correct-horse-battery-staple-2026"

	sizes := []int{0, 1, 17, 4096, ChunkSize - 1, ChunkSize, ChunkSize + 1, 2*ChunkSize + 123}
	for _, sz := range sizes {
		plain := make([]byte, sz)
		if sz > 0 {
			if _, err := rand.Read(plain); err != nil {
				t.Fatal(err)
			}
		}
		enc, _, subkey := encryptTestBytes(t, plain, pass, 1, scope)

		// Decrypt via derived subkey.
		dr, err := NewDecryptReader(bytes.NewReader(enc), subkey, scope)
		if err != nil {
			t.Fatalf("size %d: NewDecryptReader: %v", sz, err)
		}
		if dr.Header().KeyVersion != 1 || dr.Header().Version != FormatVersion {
			t.Fatalf("size %d: unexpected header %+v", sz, dr.Header())
		}
		got, err := io.ReadAll(dr)
		if err != nil {
			t.Fatalf("size %d: ReadAll(subkey): %v", sz, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: subkey plaintext mismatch", sz)
		}

		// Offline decrypt via passphrase alone (no DB/master.key).
		drPass, err := NewDecryptReaderWithPassphrase(bytes.NewReader(enc), []byte(pass), scope)
		if err != nil {
			t.Fatalf("size %d: NewDecryptReaderWithPassphrase: %v", sz, err)
		}
		gotPass, err := io.ReadAll(drPass)
		if err != nil {
			t.Fatalf("size %d: ReadAll(passphrase): %v", sz, err)
		}
		if !bytes.Equal(gotPass, plain) {
			t.Fatalf("size %d: passphrase plaintext mismatch", sz)
		}
	}
}

func TestTamperDetection(t *testing.T) {
	scope := Scope{OrgID: "org_a", ServiceID: "svc_1", ObjectKey: "k/1.sql.gz.enc"}
	plain := bytes.Repeat([]byte("secret database row\n"), 1000)
	enc, _, subkey := encryptTestBytes(t, plain, "a-very-strong-passphrase-1234", 1, scope)

	// Flip a byte in header (salt or key_version).
	badHdr := bytes.Clone(enc)
	badHdr[20] ^= 0x01
	dr, err := NewDecryptReader(bytes.NewReader(badHdr), subkey, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("tampered header: got %v, want ErrAuthFailed", err)
	}

	// Flip a byte in ciphertext payload.
	badBody := bytes.Clone(enc)
	badBody[HeaderSize+20] ^= 0x80
	dr, err = NewDecryptReader(bytes.NewReader(badBody), subkey, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("tampered ciphertext: got %v, want ErrAuthFailed", err)
	}

	// Append trailing data after the authenticated empty frame.
	withExtra := append(bytes.Clone(enc), 'X')
	dr, err = NewDecryptReader(bytes.NewReader(withExtra), subkey, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrTrailingData) {
		t.Fatalf("trailing data: got %v, want ErrTrailingData", err)
	}
}

func TestTruncationRejectedAtChunkBoundary(t *testing.T) {
	scope := Scope{OrgID: "org_a", ServiceID: "svc_1", ObjectKey: "k/exact.sql.gz.enc"}
	plain := make([]byte, ChunkSize)
	_, _ = rand.Read(plain)
	enc, _, subkey := encryptTestBytes(t, plain, "strong-passphrase-truncation-test", 1, scope)

	// Strip the mandatory trailing empty frame (4B length + 16B Poly1305 tag = 20B).
	truncated := enc[:len(enc)-20]
	dr, err := NewDecryptReader(bytes.NewReader(truncated), subkey, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrTruncated) {
		t.Fatalf("truncated at chunk boundary: got %v, want ErrTruncated", err)
	}

	// Truncated mid-chunk.
	mid := enc[:HeaderSize+100]
	dr, err = NewDecryptReader(bytes.NewReader(mid), subkey, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrTruncated) {
		t.Fatalf("truncated mid-chunk: got %v, want ErrTruncated", err)
	}
}

func TestWrongAADAndWrongPassphrase(t *testing.T) {
	scope := Scope{OrgID: "org_alpha", ServiceID: "svc_a", ObjectKey: "org_alpha/svc_a/env/1.sql.gz.enc"}
	enc, _, subkey := encryptTestBytes(t, []byte("hello world"), "my-super-secret-passphrase-123", 1, scope)

	// Cross-org swap attempt.
	for name, badScope := range map[string]Scope{
		"wrong org":        {OrgID: "org_beta", ServiceID: scope.ServiceID, ObjectKey: scope.ObjectKey},
		"wrong service":    {OrgID: scope.OrgID, ServiceID: "svc_b", ObjectKey: scope.ObjectKey},
		"wrong object key": {OrgID: scope.OrgID, ServiceID: scope.ServiceID, ObjectKey: "org_alpha/svc_a/env/2.sql.gz.enc"},
	} {
		t.Run(name, func(t *testing.T) {
			dr, err := NewDecryptReader(bytes.NewReader(enc), subkey, badScope)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(dr); !errors.Is(err, ErrAuthFailed) {
				t.Fatalf("%s: got %v, want ErrAuthFailed", name, err)
			}
		})
	}

	// Wrong passphrase offline.
	dr, err := NewDecryptReaderWithPassphrase(bytes.NewReader(enc), []byte("wrong-passphrase-000000"), scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("wrong passphrase: got %v, want ErrAuthFailed", err)
	}
}

func TestKeyRotationMultiVersion(t *testing.T) {
	scope1 := Scope{OrgID: "org_rot", ServiceID: "svc_1", ObjectKey: "org_rot/svc_1/1.sql.gz.enc"}
	scope2 := Scope{OrgID: "org_rot", ServiceID: "svc_1", ObjectKey: "org_rot/svc_1/2.sql.gz.enc"}

	enc1, _, sub1 := encryptTestBytes(t, []byte("backup version 1"), "first-passphrase-16chars", 1, scope1)
	enc2, _, sub2 := encryptTestBytes(t, []byte("backup version 2"), "second-passphrase-16chars", 2, scope2)

	keys := map[uint16][]byte{1: sub1, 2: sub2}
	lookup := func(ver uint16) ([]byte, error) {
		k, ok := keys[ver]
		if !ok {
			return nil, errors.New("unknown version")
		}
		return k, nil
	}

	dr1, err := NewDecryptReaderByVersion(bytes.NewReader(enc1), lookup, scope1)
	if err != nil {
		t.Fatal(err)
	}
	p1, err := io.ReadAll(dr1)
	if err != nil || string(p1) != "backup version 1" || dr1.Header().KeyVersion != 1 {
		t.Fatalf("v1 decrypt: got %q ver=%d err=%v", p1, dr1.Header().KeyVersion, err)
	}

	dr2, err := NewDecryptReaderByVersion(bytes.NewReader(enc2), lookup, scope2)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := io.ReadAll(dr2)
	if err != nil || string(p2) != "backup version 2" || dr2.Header().KeyVersion != 2 {
		t.Fatalf("v2 decrypt: got %q ver=%d err=%v", p2, dr2.Header().KeyVersion, err)
	}
}

func TestPeekEncrypted(t *testing.T) {
	scope := Scope{OrgID: "org_1", ServiceID: "svc_1", ObjectKey: "k"}
	enc, _, _ := encryptTestBytes(t, []byte("hello"), "passphrase-peek-test-1234", 1, scope)

	isEnc, replay, err := PeekEncrypted(bytes.NewReader(enc))
	if err != nil || !isEnc {
		t.Fatalf("encrypted stream: isEnc=%v err=%v", isEnc, err)
	}
	replayed, _ := io.ReadAll(replay)
	if !bytes.Equal(replayed, enc) {
		t.Fatal("replayed bytes mismatch")
	}

	plain := []byte{0x1f, 0x8b, 0x08, 0x00, 0x01}
	isEnc, replay, err = PeekEncrypted(bytes.NewReader(plain))
	if err != nil || isEnc {
		t.Fatalf("plain gzip stream: isEnc=%v err=%v", isEnc, err)
	}
	replayed, _ = io.ReadAll(replay)
	if !bytes.Equal(replayed, plain) {
		t.Fatal("plain replayed bytes mismatch")
	}
}

func TestDefaultKDFParamsAndPassphraseValidation(t *testing.T) {
	if err := DefaultKDFParams().Validate(); err != nil {
		t.Fatalf("DefaultKDFParams invalid: %v", err)
	}
	if err := ValidatePassphrase("short"); err == nil {
		t.Fatal("expected error for short passphrase")
	}
	if err := ValidatePassphrase("exactly16chars!!"); err != nil {
		t.Fatalf("expected 16-char passphrase to pass: %v", err)
	}
	// Safer KDF ceiling checks (P1-10).
	for _, bad := range []KDFParams{
		{MemMiB: 513, Time: 3, Threads: 1},
		{MemMiB: 64, Time: 17, Threads: 1},
		{MemMiB: 64, Time: 3, Threads: 9},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidParams) {
			t.Fatalf("expected ErrInvalidParams for %+v, got %v", bad, err)
		}
	}
}

type zeroThenEOFReader struct {
	r      io.Reader
	zeroed bool
}

func (z *zeroThenEOFReader) Read(p []byte) (int, error) {
	n, err := z.r.Read(p)
	if errors.Is(err, io.EOF) && !z.zeroed {
		z.zeroed = true
		return 0, nil // valid io.Reader behavior before returning EOF
	}
	return n, err
}

type trailingIOErrReader struct {
	r   io.Reader
	err error
}

func (e *trailingIOErrReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		return 0, e.err
	}
	return n, err
}

func TestDecryptReaderHandlesZeroReadAndIOErrorAfterFinalFrame(t *testing.T) {
	scope := Scope{OrgID: "org_1", ServiceID: "svc_1", ObjectKey: "k.enc"}
	enc, _, subkey := encryptTestBytes(t, []byte("hello world"), "zero-read-regression-pass!", 1, scope)

	// (0, nil) followed by EOF after the final frame must NOT be misclassified as ErrTrailingData.
	dr, err := NewDecryptReader(&zeroThenEOFReader{r: bytes.NewReader(enc)}, subkey, scope)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(dr)
	if err != nil || string(plain) != "hello world" {
		t.Fatalf("got (%q, %v), want (hello world, nil)", plain, err)
	}

	// Non-EOF I/O error after final frame must surface the underlying error (not ErrTrailingData)
	// and latch on subsequent reads.
	netErr := errors.New("connection reset by peer")
	dr2, err := NewDecryptReader(&trailingIOErrReader{r: bytes.NewReader(enc), err: netErr}, subkey, scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dr2); !errors.Is(err, netErr) {
		t.Fatalf("expected underlying netErr, got %v", err)
	}
	if _, err := dr2.Read(make([]byte, 16)); !errors.Is(err, netErr) {
		t.Fatalf("expected latched netErr on second Read, got %v", err)
	}
}
