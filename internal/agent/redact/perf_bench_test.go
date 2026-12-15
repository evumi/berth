package redact

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func benchmarkSecrets() ([]string, []string) {
	strict := make([]string, 0, 32)
	for i := range 32 {
		strict = append(strict, fmt.Sprintf("sk_live_berth_%02d_A9fK2mP8qR4tW7xZ1bN5vC3dE6gH", i))
	}
	strict = append(strict,
		"postgres://appuser:SuperSecretPassw0rd!99@db.internal:5432/prod?sslmode=require",
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkJlcnRoIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
		"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7o9x2K3L5mN8p\nQ1rS4tU7vW0xY3zA6bC9dE2fG5hI8jK1lM4nO7pQ0rS3tU6vW9xY2zA5bC8dE1fG\n-----END PRIVATE KEY-----",
	)
	tok := []string{"alpha7", "bravo8", "delta9", "gamma4", "omega5"}
	return strict, tok
}

func makeLogPayload(size int, withMatches bool, secrets []string) []byte {
	var buf bytes.Buffer
	buf.Grow(size + 256)
	lineNo := 0
	for buf.Len() < size {
		if withMatches && lineNo%20 == 7 {
			sec := secrets[(lineNo/20)%len(secrets)]
			fmt.Fprintf(&buf, "2026-12-15T02:01:37.123Z level=INFO req=req_%06d method=POST path=/api/v1/deploy token=%s status=200 dur=14.2ms\n", lineNo, sec)
		} else {
			fmt.Fprintf(&buf, "2026-12-15T02:01:37.123Z level=INFO req=req_%06d method=GET path=/api/v1/services/srv-prod-api/metrics status=200 bytes=4096 dur=3.4ms\n", lineNo)
		}
		lineNo++
	}
	return buf.Bytes()[:size]
}

func BenchmarkRedactorThroughput(b *testing.B) {
	strict, tok := benchmarkSecrets()
	r := NewSplit(strict, tok)
	const payloadSize = 64 << 10
	cleanPayload := makeLogPayload(payloadSize, false, strict)
	matchPayload := makeLogPayload(payloadSize, true, strict)
	cleanStr := string(cleanPayload)
	matchStr := string(matchPayload)

	b.Run("Redact_NoMatch_64KiB", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_ = r.Redact(cleanPayload)
		}
	})

	b.Run("Redact_Match_64KiB", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_ = r.Redact(matchPayload)
		}
	})

	b.Run("String_NoMatch_64KiB", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_ = r.String(cleanStr)
		}
	})

	b.Run("String_Match_64KiB", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_ = r.String(matchStr)
		}
	})

	b.Run("LineWriter_NoMatch_64KiB", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		w := NewLineWriter(r, func([]byte) {})
		b.ResetTimer()
		for range b.N {
			_, _ = w.Write(cleanPayload)
			w.Flush()
		}
	})

	b.Run("LineWriter_Match_64KiB", func(b *testing.B) {
		b.SetBytes(payloadSize)
		b.ReportAllocs()
		w := NewLineWriter(r, func([]byte) {})
		b.ResetTimer()
		for range b.N {
			_, _ = w.Write(matchPayload)
			w.Flush()
		}
	})

	b.Run("String_ShortLine_NoMatch", func(b *testing.B) {
		line := strings.Repeat("INFO request completed ok path=/v1/healthz latency=1.2ms ", 2)
		b.SetBytes(int64(len(line)))
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			_ = r.String(line)
		}
	})
}
