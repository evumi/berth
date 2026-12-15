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
	header [24]byte
	nonce  [24]byte
	index  uint64
	buf    []byte
	out    []byte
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
	ew := &encryptedWriter{w: w, a: a}
	copy(ew.header[:], archiveMagic)
	if _, err := rand.Read(ew.header[8:]); err != nil {
		return nil, err
	}
	copy(ew.nonce[:16], ew.header[8:])
	if _, err := w.Write(ew.header[:]); err != nil {
		return nil, err
	}
	return ew, nil
}

func (w *encryptedWriter) frame(p []byte) error {
	binary.BigEndian.PutUint64(w.nonce[16:], w.index)
	ctLen := len(p) + w.a.Overhead()
	need := 4 + ctLen
	if cap(w.out) < need {
		w.out = make([]byte, need)
	}
	frame := w.out[:4]
	binary.BigEndian.PutUint32(frame, uint32(ctLen))
	frame = w.a.Seal(frame, w.nonce[:], p, w.header[:])
	if _, err := w.w.Write(frame); err != nil {
		return err
	}
	w.index++
	return nil
}

func (w *encryptedWriter) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		if len(w.buf) == 0 && len(p) >= chunkSize {
			if err := w.frame(p[:chunkSize]); err != nil {
				return total, err
			}
			p = p[chunkSize:]
			total += chunkSize
			continue
		}
		if w.buf == nil {
			w.buf = make([]byte, 0, chunkSize)
		}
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
			clear(w.buf)
			return err
		}
		clear(w.buf)
		w.buf = w.buf[:0]
	}
	// An authenticated empty frame is mandatory: truncating at a chunk boundary is an error.
	err := w.frame(nil)
	clear(w.out)
	return err
}

type encryptedReader struct {
	r      io.Reader
	a      cipher.AEAD
	header [24]byte
	nonce  [24]byte
	index  uint64
	raw    []byte
	buf    []byte
	done   bool
}

func newEncryptedReader(r io.Reader, key []byte) (*encryptedReader, error) {
	a, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	er := &encryptedReader{r: r, a: a}
	if _, err = io.ReadFull(r, er.header[:]); err != nil {
		return nil, errors.New("incomplete recovery archive header")
	}
	if !bytes.Equal(er.header[:8], archiveMagic) {
		return nil, errors.New("unsupported recovery archive format")
	}
	copy(er.nonce[:16], er.header[8:])
	return er, nil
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
	if cap(r.raw) < int(n) {
		r.raw = make([]byte, n)
	}
	ct := r.raw[:n]
	if _, err := io.ReadFull(r.r, ct); err != nil {
		return 0, errors.New("truncated recovery archive")
	}
	binary.BigEndian.PutUint64(r.nonce[16:], r.index)
	// Decrypt in-place into ct[:0] to reuse the chunk buffer across frames.
	plain, err := r.a.Open(ct[:0], r.nonce[:], ct, r.header[:])
	if err != nil {
		clear(ct)
		return 0, errors.New("recovery archive authentication failed")
	}
	r.index++
	if len(plain) == 0 {
		clear(r.raw)
		var extra [1]byte
		if n, err := r.r.Read(extra[:]); n != 0 || err != io.EOF {
			return 0, errors.New("unexpected data after recovery archive")
		}
		r.done = true
		return 0, io.EOF
	}
	copied := copy(p, plain)
	clear(plain[:copied])
	r.buf = plain[copied:]
	return copied, nil
}
