package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetectPublicIP(t *testing.T) {
	route := func(v4, v6 string) func(string, string) (netip.Addr, bool) {
		return func(network, _ string) (netip.Addr, bool) {
			s := v4
			if network == "udp6" {
				s = v6
			}
			a, err := netip.ParseAddr(s)
			return a, err == nil
		}
	}
	for _, c := range []struct{ v4, v6, md, want string }{
		{"203.0.114.10", "", "", "203.0.114.10"},              // public IPv4 on the interface
		{"203.0.114.10", "", "198.51.100.1", "203.0.114.10"},  // the interface wins over metadata
		{"10.0.0.5", "", "34.80.1.2", "34.80.1.2"},            // NAT'd cloud VM: metadata
		{"10.0.0.5", "2a01:4f8::1", "34.80.1.2", "34.80.1.2"}, // IPv4 from metadata before IPv6
		{"10.0.0.5", "2a01:4f8::1", "", "2a01:4f8::1"},        // NAT'd IPv4, public IPv6
		{"10.0.0.5", "", "", ""},                              // NAT'd, no metadata: nothing
		{"172.16.3.4", "fd00::1", "", ""},                     // private both
		{"100.64.0.7", "", "", ""},                            // CGNAT / tailnet
		{"127.0.0.1", "::1", "", ""},                          // loopback
		{"169.254.1.1", "fe80::1", "", ""},                    // link-local
		{"", "", "", ""},                                      // no route
	} {
		md := func() string { return c.md }
		if got := detectPublicIP(route(c.v4, c.v6), md); got != c.want {
			t.Errorf("%s/%s/%s: %q, want %q", c.v4, c.v6, c.md, got, c.want)
		}
	}
	a := &agent{cfg: Config{PublicIP: "198.51.100.9"}}
	if a.publicIP() != "198.51.100.9" {
		t.Fatal("--public-ip must win")
	}
}

func TestPublicIPWatcherKeepsLastKnown(t *testing.T) {
	var md atomic.Value
	md.Store("34.80.1.2")
	w := &publicIPWatcher{
		route:    func(string, string) (netip.Addr, bool) { return netip.MustParseAddr("10.0.0.5"), true },
		metadata: func(context.Context) string { return md.Load().(string) },
	}
	if got := w.refresh(context.Background()); got != "34.80.1.2" {
		t.Fatalf("first refresh %q", got)
	}
	md.Store("") // metadata hiccup
	if got := w.refresh(context.Background()); got != "34.80.1.2" || w.get() != "34.80.1.2" {
		t.Fatalf("a failed refresh must keep the last address, got %q", got)
	}
	md.Store("34.80.9.9") // new IP after stop/start
	if got := w.refresh(context.Background()); got != "34.80.9.9" {
		t.Fatalf("changed %q", got)
	}
	ex := &publicIPWatcher{explicit: "198.51.100.9", metadata: func(context.Context) string { t.Fatal("metadata asked despite --public-ip"); return "" }}
	if ex.refresh(context.Background()) != "198.51.100.9" || ex.get() != "198.51.100.9" {
		t.Fatal("explicit")
	}
}

// fakeMetadata serves one cloud's metadata paths, like the real link-local services.
func fakeMetadata(t *testing.T, cloud string) *httptest.Server {
	t.Helper()
	const token = "tok-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case cloud == "gcp" && r.URL.Path == "/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip":
			if r.Header.Get("Metadata-Flavor") != "Google" {
				http.Error(w, "missing flavor", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("34.81.2.3"))
		case cloud == "aws" && r.URL.Path == "/latest/api/token" && r.Method == http.MethodPut:
			if r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") == "" {
				http.Error(w, "ttl", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(token))
		case cloud == "aws" && r.URL.Path == "/latest/meta-data/public-ipv4":
			if r.Header.Get("X-aws-ec2-metadata-token") != token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte("3.120.4.5\n"))
		case cloud == "private" && r.URL.Path == "/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip":
			_, _ = w.Write([]byte("10.1.2.3")) // never accepted: not public
		case cloud == "redirect":
			http.Redirect(w, r, "http://example.com/", http.StatusFound)
		case cloud == "slow":
			time.Sleep(2 * time.Second)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCloudMetadataIP(t *testing.T) {
	for cloud, want := range map[string]string{"gcp": "34.81.2.3", "aws": "3.120.4.5", "none": "", "private": "", "redirect": ""} {
		srv := fakeMetadata(t, cloud)
		if got := cloudMetadataIP(context.Background(), &http.Client{CheckRedirect: metadataClient.CheckRedirect}, srv.URL); got != want {
			t.Errorf("%s: %q, want %q", cloud, got, want)
		}
	}
	srv := fakeMetadata(t, "slow")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if got := cloudMetadataIP(ctx, srv.Client(), srv.URL); got != "" || time.Since(start) > time.Second {
		t.Fatalf("slow metadata: %q after %v", got, time.Since(start))
	}
}
