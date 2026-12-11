// Package disaster creates authenticated control-plane recovery archives. The recovery key
// is independent of master.key and must be kept outside the panel's data directory.
package disaster

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"os"

	"golang.org/x/crypto/chacha20poly1305"
)

const chunkSize = 1 << 20

var archiveMagic = []byte("BERTHDR1")

// ReadKey accepts only a private, regular file containing a random 32-byte key.
func ReadKey(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() != 32 {
		return nil, errors.New("recovery key must be a private regular file containing exactly 32 bytes")
	}
	return os.ReadFile(path)
}

type encryptedWriter struct {
	w      io.Writer
	a      cipher.AEAD
	header []byte
	index  uint64
	buf    []byte
}

// NewEncryptedWriter wraps w in Berth's chunked XChaCha20-Poly1305 authenticated stream
// (magic "BERTHDR1", 1 MiB frames, mandatory authenticated EOF trailer).
func NewEncryptedWriter(w io.Writer, key []byte) (io.WriteCloser, error) {
	return newEncryptedWriter(w, key)
}

// NewEncryptedReader unwraps a stream written by NewEncryptedWriter and authenticates every
// chunk including the final EOF trailer.
func NewEncryptedReader(r io.Reader, key []byte) (io.Reader, error) {
	return newEncryptedReader(r, key)
}

func newEncryptedWriter(w io.Writer, key []byte) (*encryptedWriter, error) {
	a, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	h := make([]byte, 24)
	copy(h, archiveMagic)
	if _, err := rand.Read(h[8:]); err != nil {
		return nil, err
	}
	if _, err := w.Write(h); err != nil {
		return nil, err
	}
	return &encryptedWriter{w: w, a: a, header: h, buf: make([]byte, 0, chunkSize)}, nil
}

func nonce(header []byte, index uint64) []byte {
	n := make([]byte, 24)
	copy(n, header[8:])
	binary.BigEndian.PutUint64(n[16:], index)
	return n
}

func (w *encryptedWriter) frame(p []byte) error {
	n := nonce(w.header, w.index)
	ct := w.a.Seal(nil, n, p, w.header)
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(ct)))
	if _, err := w.w.Write(size[:]); err != nil {
		return err
	}
	if _, err := w.w.Write(ct); err != nil {
		return err
	}
	w.index++
	return nil
}

func (w *encryptedWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), chunkSize-len(w.buf))
		w.buf = append(w.buf, p[:n]...)
		p = p[n:]
		total += n
		if len(w.buf) == chunkSize {
			if err := w.frame(w.buf); err != nil {
				return total, err
			}
			clear(w.buf)
			w.buf = w.buf[:0]
		}
	}
	return total, nil
}

func (w *encryptedWriter) Close() error {
	if len(w.buf) > 0 {
		if err := w.frame(w.buf); err != nil {
			return err
		}
	}
	clear(w.buf)
	// An authenticated empty frame is mandatory: truncating at a chunk boundary is an error.
	return w.frame(nil)
}

type encryptedReader struct {
	r      io.Reader
	a      cipher.AEAD
	header []byte
	index  uint64
	buf    []byte
	done   bool
}

func newEncryptedReader(r io.Reader, key []byte) (*encryptedReader, error) {
	a, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	h := make([]byte, 24)
	if _, err = io.ReadFull(r, h); err != nil {
		return nil, errors.New("incomplete recovery archive header")
	}
	if !bytes.Equal(h[:8], archiveMagic) {
		return nil, errors.New("unsupported recovery archive format")
	}
	return &encryptedReader{r: r, a: a, header: h}, nil
}

func (r *encryptedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		clear(r.buf[:n])
		r.buf = r.buf[n:]
		return n, nil
	}
	if r.done {
		return 0, io.EOF
	}
	var sz [4]byte
	if _, err := io.ReadFull(r.r, sz[:]); err != nil {
		return 0, errors.New("truncated recovery archive")
	}
	n := binary.BigEndian.Uint32(sz[:])
	if n < uint32(r.a.Overhead()) || n > chunkSize+uint32(r.a.Overhead()) {
		return 0, errors.New("invalid recovery archive chunk")
	}
	ct := make([]byte, n)
	if _, err := io.ReadFull(r.r, ct); err != nil {
		return 0, errors.New("truncated recovery archive")
	}
	plain, err := r.a.Open(nil, nonce(r.header, r.index), ct, r.header)
	if err != nil {
		return 0, errors.New("recovery archive authentication failed")
	}
	r.index++
	if len(plain) == 0 {
		var extra [1]byte
		if n, err := r.r.Read(extra[:]); n != 0 || err != io.EOF {
			return 0, errors.New("unexpected data after recovery archive")
		}
		r.done = true
		return 0, io.EOF
	}
	r.buf = plain
	return r.Read(p)
}
