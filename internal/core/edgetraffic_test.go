package core

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"
)

func TestHLLAccuracyAndUnion(t *testing.T) {
	hash := func(i int) uint64 {
		sum := sha256.Sum256([]byte(fmt.Sprintf("visitor-%d", i)))
		return binary.BigEndian.Uint64(sum[:8])
	}
	var a, b []byte
	// Node A sees visitors [0..799], Node B sees [400..1199] -> union is 1200 unique visitors.
	for i := 0; i < 800; i++ {
		a = AddHLL(a, hash(i))
	}
	for i := 400; i < 1200; i++ {
		b = AddHLL(b, hash(i))
	}
	merged := MergeHLL(append([]byte(nil), a...), b)
	est := EstimateHLL(merged)
	relErr := math.Abs(float64(est-1200)) / 1200.0
	if relErr > 0.12 {
		t.Fatalf("merged HLL estimate %d too far from 1200 (relErr=%.3f)", est, relErr)
	}
	if EstimateHLL(nil) != 0 {
		t.Fatalf("empty HLL must estimate 0, got %d", EstimateHLL(nil))
	}
}

func TestNormalizeEdgeRedirect(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		target  string
		code    int
		wantSrc string
		wantDst string
		wantCod int
		wantErr bool
	}{
		{name: "default 301 normalized path", src: "/old-pricing/", target: "/pricing", code: 0, wantSrc: "/old-pricing", wantDst: "/pricing", wantCod: 301},
		{name: "collapse double slash", src: "//blog//old/", target: "/blog/new?utm=1", code: 302, wantSrc: "/blog/old", wantDst: "/blog/new?utm=1", wantCod: 302},
		{name: "external https url", src: "/docs", target: "https://docs.example.com/start", code: 308, wantSrc: "/docs", wantDst: "https://docs.example.com/start", wantCod: 308},
		{name: "root redirect", src: "/", target: "/app", code: 307, wantSrc: "/", wantDst: "/app", wantCod: 307},
		{name: "missing leading slash", src: "old", target: "/new", code: 301, wantErr: true},
		{name: "query in source", src: "/old?a=1", target: "/new", code: 301, wantErr: true},
		{name: "internal berth prefix", src: "/_berth/login", target: "/login", code: 301, wantErr: true},
		{name: "protocol relative target", src: "/old", target: "//evil.example/phish", code: 301, wantErr: true},
		{name: "javascript scheme", src: "/old", target: "javascript:alert(1)", code: 301, wantErr: true},
		{name: "self loop", src: "/same/", target: "/same", code: 301, wantErr: true},
		{name: "invalid status code", src: "/old", target: "/new", code: 200, wantErr: true},
		{name: "header injection crlf", src: "/old", target: "/new\r\nX-Injected: 1", code: 301, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, dst, code, err := NormalizeEdgeRedirect(tc.src, tc.target, tc.code)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("expected ErrInvalid, got err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if src != tc.wantSrc || dst != tc.wantDst || code != tc.wantCod {
				t.Fatalf("got (%q, %q, %d), want (%q, %q, %d)", src, dst, code, tc.wantSrc, tc.wantDst, tc.wantCod)
			}
		})
	}
}
