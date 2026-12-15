package configsrv

import (
	"bytes"
	"fmt"
	"testing"
)

func BenchmarkS3StreamRewriter(b *testing.B) {
	inKey := &s3Key{access: "AKIAOLDAPPKEY0000001", secret: "old-app-secret-key-0123456789abcdef", service: "", binding: 0}
	outKey := &s3Key{access: "AKIANEWMEMBERKEY0001", secret: "new-member-secret-key-fedcba9876543210", service: "svc-s3-1", binding: 0}
	route := &s3Route{
		keys:     map[string]*s3Key{inKey.access: inKey, outKey.access: outKey},
		bindings: [][]*s3Key{{inKey, outKey}},
	}
	member := s3Member{service: "svc-s3-1"}

	const bodySize = 32 << 10
	chunk := bytes.Repeat([]byte("S3ObjectPayloadData0123456789abcdef"), bodySize/35+1)[:bodySize]

	sr := &sigRequest{
		method:  "PUT",
		rawPath: "/bucket/uploads/archive-2026-12-15.bin",
		rawQ:    "partNumber=1&uploadId=abc123",
		headers: []sigHeader{
			{"host", "s3.berth.internal:9000"},
			{"x-amz-content-sha256", sigUnsignedBody},
			{"x-amz-date", "20261215T020137Z"},
		},
	}
	authInfo := sigAuth{
		accessKey: inKey.access,
		date:      "20261215",
		region:    "us-east-1",
		service:   "s3",
		signed:    []string{"host", "x-amz-content-sha256", "x-amz-date"},
	}
	authHeader, ok := sigAuthorization(sr, authInfo, inKey.access, inKey.secret)
	if !ok {
		b.Fatal("failed to construct test SigV4 authorization")
	}

	headZero := []byte(fmt.Sprintf(
		"PUT /bucket/uploads/archive-2026-12-15.bin?partNumber=1&uploadId=abc123 HTTP/1.1\r\n"+
			"Host: s3.berth.internal:9000\r\n"+
			"Content-Length: 0\r\n"+
			"X-Amz-Content-Sha256: %s\r\n"+
			"X-Amz-Date: 20261215T020137Z\r\n"+
			"Authorization: %s\r\n\r\n",
		sigUnsignedBody, authHeader,
	))

	b.Run("BodyChunks_32KiB", func(b *testing.B) {
		rw := newS3Rewriter(func() *s3Route { return route }, member, false)
		rw.state = rwBody
		rw.after = rwHead
		rw.remain = 1 << 60
		b.SetBytes(bodySize)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			out, refuse := rw.process(chunk)
			if refuse || len(out) != bodySize {
				b.Fatalf("unexpected result refuse=%v len=%d", refuse, len(out))
			}
		}
	})

	b.Run("ResignHead_SigV4", func(b *testing.B) {
		rw := newS3Rewriter(func() *s3Route { return route }, member, false)
		b.SetBytes(int64(len(headZero)))
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			out, refuse := rw.process(headZero)
			if refuse || len(out) == 0 {
				b.Fatalf("unexpected result refuse=%v len=%d", refuse, len(out))
			}
		}
	})
}
