package vip

import (
	"net/netip"
	"testing"
)

func TestValidLinkName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{DefaultLinkName, true},
		{"bvt0", true},
		{"a.b_c-D9", true},
		{"123456789012345", true},
		{"1234567890123456", false},
		{"", false},
		{".", false},
		{"..", false},
		{"bad name", false},
		{"bad/name", false},
		{"bäd", false},
		{"x;rm", false},
	}
	for _, tt := range tests {
		if err := validLinkName(tt.name); (err == nil) != tt.ok {
			t.Errorf("validLinkName(%q) = %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
}

func TestNewNetlinkRejectsBadName(t *testing.T) {
	if _, err := NewNetlink("bad name"); err == nil {
		t.Fatal("NewNetlink accepted an invalid name")
	}
}

func TestCheckAddr(t *testing.T) {
	tests := []struct {
		addr netip.Addr
		ok   bool
	}{
		{netip.MustParseAddr("198.18.0.1"), true},
		{netip.MustParseAddr("::1"), false},
		{netip.MustParseAddr("::ffff:198.18.0.1"), false},
		{netip.Addr{}, false},
	}
	for _, tt := range tests {
		if err := checkAddr(tt.addr); (err == nil) != tt.ok {
			t.Errorf("checkAddr(%v) = %v, want ok=%v", tt.addr, err, tt.ok)
		}
	}
}
