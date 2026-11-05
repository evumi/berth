package outbound

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDenyPrivate(t *testing.T) {
	tests := []struct {
		name    string
		address string
		denied  bool
	}{
		{"loopback v4", "127.0.0.1:443", true},
		{"loopback v6", "[::1]:443", true},
		{"rfc1918 10/8", "10.1.2.3:443", true},
		{"rfc1918 172.16/12", "172.31.255.255:443", true},
		{"rfc1918 192.168/16", "192.168.1.1:443", true},
		{"unique local fc00::/7", "[fd00::1]:443", true},
		{"link-local v4 metadata", "169.254.169.254:80", true},
		{"link-local v6", "[fe80::1]:443", true},
		{"unspecified v4", "0.0.0.0:80", true},
		{"unspecified v6", "[::]:80", true},
		{"multicast v4", "224.0.0.1:80", true},
		{"multicast v6 link-local", "[ff02::1]:80", true},
		{"multicast v6 interface-local", "[ff01::1]:80", true},
		{"cgnat lower bound", "100.64.0.1:443", true},
		{"cgnat upper bound", "100.127.255.254:443", true},
		{"ipv4-mapped loopback", "[::ffff:127.0.0.1]:443", true},
		{"ipv4-mapped rfc1918", "[::ffff:10.0.0.1]:443", true},
		{"not an ip", "example.com:443", true},
		{"public v4", "93.184.216.34:443", false},
		{"just below cgnat", "100.63.255.255:443", false},
		{"just above cgnat", "100.128.0.1:443", false},
		{"public v6", "[2606:4700::1111]:443", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := DenyPrivate("tcp", tc.address, nil)
			if tc.denied {
				if !errors.Is(err, ErrPrivateAddress) {
					t.Fatalf("DenyPrivate(%q) = %v, want ErrPrivateAddress", tc.address, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("DenyPrivate(%q) = %v, want nil", tc.address, err)
			}
		})
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	defer target.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer src.Close()

	c := Client(Options{Timeout: 5 * time.Second, NoRedirects: true, AllowPrivate: true})
	resp, err := c.Get(src.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusFound)
	}
	if hits.Load() != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestClientGuardRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	c := Client(Options{Timeout: 5 * time.Second})
	resp, err := c.Get(srv.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("request to loopback succeeded")
	}
	if !strings.Contains(err.Error(), ErrPrivateAddress.Error()) {
		t.Fatalf("err = %v, want private address refusal", err)
	}
}

func TestReadLimited(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		limit   int64
		want    string
		wantErr bool
	}{
		{"empty", "", 3, "", false},
		{"under limit", "ab", 3, "ab", false},
		{"exactly limit", "abc", 3, "abc", false},
		{"over limit", "abcd", 3, "", true},
		{"far over limit", strings.Repeat("x", 1000), 10, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadLimited(strings.NewReader(tc.body), tc.limit)
			if tc.wantErr {
				if !errors.Is(err, ErrTooLarge) {
					t.Fatalf("err = %v, want ErrTooLarge", err)
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
