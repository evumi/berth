package vipdns

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestResolvConf(t *testing.T) {
	const systemd = "# systemd upstream\nnameserver 10.0.0.2\nnameserver 2001:db8::53\nnameserver 127.0.0.1\nsearch example.internal\n"
	tests := []struct {
		name         string
		resolv       *string // nil: file missing
		systemd      *string
		wantUp       []string
		wantFallback []string
	}{
		{
			name:         "plain with comments options ipv6",
			resolv:       new("# generated\n; old style comment\nnameserver 1.1.1.1 # trailing\noptions edns0 trust-ad\nnameserver 2606:4700::1111\nnameserver bogus\nsearch lan\nnameserver 8.8.8.8\nnameserver 1.1.1.1\n"),
			systemd:      new(systemd),
			wantUp:       []string{"1.1.1.1:53", "[2606:4700::1111]:53", "8.8.8.8:53"},
			wantFallback: []string{"1.1.1.1", "8.8.8.8"},
		},
		{
			name:         "stub resolver falls back to systemd",
			resolv:       new("nameserver 127.0.0.53\noptions edns0\n"),
			systemd:      new(systemd),
			wantUp:       []string{"127.0.0.53:53", "10.0.0.2:53", "[2001:db8::53]:53"},
			wantFallback: []string{"10.0.0.2"},
		},
		{
			name:         "stub without systemd file",
			resolv:       new("nameserver 127.0.0.53\n"),
			wantUp:       []string{"127.0.0.53:53"},
			wantFallback: nil,
		},
		{
			name:         "mixed loopback and real does not consult systemd",
			resolv:       new("nameserver 127.0.0.1\nnameserver 192.168.1.1\n"),
			systemd:      new(systemd),
			wantUp:       []string{"127.0.0.1:53", "192.168.1.1:53"},
			wantFallback: []string{"192.168.1.1"},
		},
		{
			name:         "ipv6-only real servers give no container fallback",
			resolv:       new("nameserver ::1\nnameserver fe80::1%eth0\n"),
			systemd:      new(systemd),
			wantUp:       []string{"[::1]:53", "[fe80::1%eth0]:53"},
			wantFallback: nil,
		},
		{
			name:         "missing resolv.conf uses systemd",
			systemd:      new(systemd),
			wantUp:       []string{"10.0.0.2:53", "[2001:db8::53]:53"},
			wantFallback: []string{"10.0.0.2"},
		},
		{
			name: "nothing at all",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			rp := write(t, dir, "resolv.conf", tc.resolv)
			sp := write(t, dir, "systemd.conf", tc.systemd)
			if got := HostUpstreams(rp, sp); !slices.Equal(got, tc.wantUp) {
				t.Errorf("HostUpstreams = %v, want %v", got, tc.wantUp)
			}
			var fb []string
			for _, a := range ContainerFallback(rp, sp) {
				fb = append(fb, a.String())
			}
			if !slices.Equal(fb, tc.wantFallback) {
				t.Errorf("ContainerFallback = %v, want %v", fb, tc.wantFallback)
			}
		})
	}
}

func TestParseNameserversUnmaps(t *testing.T) {
	got := parseNameservers("nameserver ::ffff:10.1.2.3\n")
	if len(got) != 1 || got[0] != netip.MustParseAddr("10.1.2.3") {
		t.Errorf("got %v", got)
	}
}

//go:fix inline
func ptr(s string) *string { return new(s) }

func write(t *testing.T, dir, name string, content *string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if content != nil {
		if err := os.WriteFile(p, []byte(*content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return p
}
