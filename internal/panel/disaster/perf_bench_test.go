package disaster

import (
	"bytes"
	"io"
	"testing"
)

func BenchmarkXChaCha20StreamDecrypt16MiB(b *testing.B) {
	const payloadSize = 16 << 20
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i*7 + 3)
	}
	plain := make([]byte, payloadSize)
	for i := range plain {
		plain[i] = byte((i * 31) ^ (i >> 8))
	}

	var encBuf bytes.Buffer
	encBuf.Grow(payloadSize + 64<<10)
	ew, err := NewEncryptedWriter(&encBuf, key)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := ew.Write(plain); err != nil {
		b.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		b.Fatal(err)
	}
	cipherBytes := encBuf.Bytes()

	b.Run("Encrypt", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			w, err := NewEncryptedWriter(io.Discard, key)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := w.Write(plain); err != nil {
				b.Fatal(err)
			}
			if err := w.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Decrypt", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		copyBuf := make([]byte, 64<<10)
		for i := 0; i < b.N; i++ {
			r, err := NewEncryptedReader(bytes.NewReader(cipherBytes), key)
			if err != nil {
				b.Fatal(err)
			}
			n, err := io.CopyBuffer(io.Discard, r, copyBuf)
			if err != nil || n != payloadSize {
				b.Fatalf("decrypt failed: n=%d err=%v", n, err)
			}
		}
	})

	b.Run("RoundTrip", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		var buf bytes.Buffer
		buf.Grow(len(cipherBytes) + 1024)
		copyBuf := make([]byte, 64<<10)
		for i := 0; i < b.N; i++ {
			buf.Reset()
			w, err := NewEncryptedWriter(&buf, key)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := w.Write(plain); err != nil {
				b.Fatal(err)
			}
			if err := w.Close(); err != nil {
				b.Fatal(err)
			}
			r, err := NewEncryptedReader(bytes.NewReader(buf.Bytes()), key)
			if err != nil {
				b.Fatal(err)
			}
			n, err := io.CopyBuffer(io.Discard, r, copyBuf)
			if err != nil || n != payloadSize {
				b.Fatalf("roundtrip failed: n=%d err=%v", n, err)
			}
		}
	})
}
