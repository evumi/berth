package outbound

import (
	"errors"
	"net/netip"
	"testing"
)

func TestPublicGuard(t *testing.T) {
	g := PublicGuard{
		LocalAddrs: func() []netip.Addr {
			return []netip.Addr{netip.MustParseAddr("203.0.114.7"), netip.MustParseAddr("2a01:4f8::7")}
		},
		LocalPorts: []int{80, 443},
	}
	tests := []struct {
		addr string
		ok   bool
	}{
		{"93.184.216.34:443", true},
		{"[2606:4700::1111]:443", true},
		{"127.0.0.1:80", false},
		{"[::1]:443", false},
		{"10.1.2.3:443", false},
		{"172.20.0.5:80", false},
		{"192.168.1.1:80", false},
		{"100.64.0.10:443", false},         // CGNAT / node mesh
		{"100.100.100.200:80", false},      // Alibaba metadata, inside CGNAT
		{"168.63.129.16:80", false},        // Azure WireServer
		{"169.254.169.254:80", false},      // cloud metadata
		{"[fd00:ec2::254]:80", false},      // AWS IPv6 metadata (ULA)
		{"[fd7a:115c:a1e0::1]:443", false}, // tailnet IPv6
		{"[fe80::1]:443", false},
		{"0.0.0.0:80", false},
		{"198.18.0.1:80", false},
		{"240.0.0.1:80", false},
		{"224.0.0.1:80", false},
		{"[::ffff:127.0.0.1]:80", false}, // IPv4-mapped loopback
		{"[::ffff:10.0.0.1]:80", false},
		{"[64:ff9b::a00:1]:80", false}, // NAT64 of 10.0.0.1
		{"[2002:a00:1::1]:80", false},  // 6to4 of 10.0.0.1
		{"[2001::1]:80", false},        // Teredo
		{"203.0.114.7:443", true},      // the host's own ingress
		{"203.0.114.7:80", true},
		{"203.0.114.7:7000", false}, // the panel's own listener
		{"[2a01:4f8::7]:22", false},
		{"not-an-address:80", false},
		{"93.184.216.34", false},
	}
	for _, tc := range tests {
		t.Run(tc.addr, func(t *testing.T) {
			err := g.Control("tcp", tc.addr, nil)
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.ok && !errors.Is(err, ErrPrivateAddress) {
				t.Fatalf("allowed (err %v)", err)
			}
		})
	}
}
