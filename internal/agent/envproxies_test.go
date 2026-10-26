package agent

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestBackendRanges(t *testing.T) {
	ifaces := func(ps ...string) func() ([]netip.Prefix, error) {
		return func() ([]netip.Prefix, error) {
			var out []netip.Prefix
			for _, p := range ps {
				out = append(out, netip.MustParsePrefix(p))
			}
			return out, nil
		}
	}
	none := ifaces("127.0.0.1/8")
	broken := func() ([]netip.Prefix, error) { return nil, errors.New("no netlink") }
	tests := []struct {
		ip, cidr string
		ifaces   func() ([]netip.Prefix, error)
		want     string // ranges joined
		partial  bool
		err      bool
	}{
		{"127.0.0.1", "", none, "", false, false},
		{"100.64.0.7", "", none, "", false, false}, // mesh: covered by the mesh drop
		// The interface's real prefix, not a /24 guess.
		{"192.168.10.12", "", ifaces("192.168.10.12/23"), "192.168.10.0/23", false, false},
		{"192.168.10.12", "", ifaces("192.168.10.12/24"), "192.168.10.0/24", false, false},
		{"10.1.2.3", "", ifaces("10.1.2.3/16"), "10.1.0.0/16", false, false},
		{"172.31.5.9", "", ifaces("172.31.0.0/12", "172.31.5.9/20"), "172.31.0.0/20", true, false},
		// A cloud subnet (10/8, /24 interface) is narrower than the VPC: dropped, but partial.
		{"10.1.2.3", "", ifaces("10.1.2.3/24"), "10.1.2.0/24", true, false},
		// No interface carries it (NAT, or the lookup failed): a guess, and partial when narrow.
		{"10.1.2.3", "", none, "10.1.2.0/24", true, false},
		{"192.168.10.12", "", broken, "192.168.10.0/24", false, false},
		{"fd12:3456::9", "", ifaces("fd12:3456::9/48"), "fd12:3456::/48", false, false},
		{"fd12:3456::9", "", none, "fd12:3456::/64", true, false},
		{"203.0.113.5", "", none, "", true, false}, // public backend: cannot guess the range
		{"", "", none, "", true, false},
		{"203.0.113.5", "10.0.0.0/16, 10.1.0.0/16", none, "10.0.0.0/16,10.1.0.0/16", false, false},
		{"10.1.2.3", "10.0.0.0/16", ifaces("10.1.2.3/24"), "10.0.0.0/16", false, false},
		{"192.168.10.12", "off", none, "", false, false},
		{"192.168.10.12", "not-a-cidr", none, "", false, true},
	}
	for _, tt := range tests {
		rs, partial, err := backendRanges(tt.ip, tt.cidr, tt.ifaces)
		if (err != nil) != tt.err {
			t.Errorf("%s %q: err %v", tt.ip, tt.cidr, err)
			continue
		}
		if tt.err {
			continue
		}
		var got []string
		for _, r := range rs {
			got = append(got, r.String())
		}
		if g := strings.Join(got, ","); g != tt.want {
			t.Errorf("backendRanges(%q, %q) = %s, want %s", tt.ip, tt.cidr, g, tt.want)
		}
		if (partial != "") != tt.partial {
			t.Errorf("backendRanges(%q, %q) partial = %q, want partial=%v", tt.ip, tt.cidr, partial, tt.partial)
		}
		if partial != "" && !strings.Contains(partial, "--backend-cidr") {
			t.Errorf("partial reason does not say how to fix it: %q", partial)
		}
	}
}

func TestHostPrefixesHasLoopback(t *testing.T) {
	ps, err := hostPrefixes()
	if err != nil {
		t.Skip(err)
	}
	for _, p := range ps {
		if p.Addr().IsLoopback() && p.Addr().Is4() && p.Bits() == 8 {
			return
		}
	}
	t.Logf("no 127.0.0.1/8 among %v (unusual host)", ps)
}
