package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestDeriveTrustedProxiesOnlyForwardHeaders(t *testing.T) {
	cases := []struct {
		name string
		in   core.WAFClientIP
		want []string
	}{
		{"direct", core.WAFClientIP{Mode: "direct", TrustedCIDRs: []string{"10.0.0.0/8"}}, nil},
		{"cloudflare", core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{"173.245.48.0/20"}}, nil},
		{"custom true-client-ip", core.WAFClientIP{Mode: "custom", Header: "True-Client-IP", TrustedCIDRs: []string{"10.0.0.0/8"}}, nil},
		{"custom fastly", core.WAFClientIP{Mode: "custom", Header: "Fastly-Client-IP", TrustedCIDRs: []string{"10.0.0.0/8"}}, nil},
		{"custom x-forwarded-for", core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"10.0.0.0/8"}}, []string{"10.0.0.0/8"}},
		{"custom x-real-ip", core.WAFClientIP{Mode: "custom", Header: "X-Real-IP", TrustedCIDRs: []string{"10.0.0.0/8"}}, []string{"10.0.0.0/8"}},
		{"zero value", core.WAFClientIP{}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveTrustedProxies(tc.in)
			if !equalStrings(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestDeriveTrustedProxiesNormalizesSortsAndDedupes(t *testing.T) {
	in := core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{
		"10.1.2.3/24", // host bits set: normalises to 10.1.2.0/24
		"10.1.2.0/24", // duplicate after normalisation
		"192.168.0.0/16",
		"not-a-cidr",
	}}
	got := deriveTrustedProxies(in)
	want := []string{"10.1.2.0/24", "192.168.0.0/16"}
	if !equalStrings(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func wafHost(host string, c core.WAFClientIP) *agentpb.EdgeHost {
	p := core.WAFProfile{ID: "x", ClientIP: c}
	b, _ := json.Marshal(p)
	return &agentpb.EdgeHost{Host: host, WafProfileJson: b}
}
func geoHost(host string, c core.WAFClientIP) *agentpb.EdgeHost {
	p := core.GeoProfile{ClientIP: c}
	b, _ := json.Marshal(p)
	return &agentpb.EdgeHost{Host: host, GeoProfileJson: b}
}

func TestClientIPFromRoutesReadsWAFOrGeoProfile(t *testing.T) {
	custom := core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"10.0.0.0/8"}}

	t.Run("from WAF profile", func(t *testing.T) {
		req := &agentpb.ApplyRoutes{Edge: &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{wafHost("a.example", custom)}}}
		got := clientIPFromRoutes(req)
		if got.Mode != "custom" || got.Header != "X-Forwarded-For" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("from Geo profile when WAF absent", func(t *testing.T) {
		req := &agentpb.ApplyRoutes{Edge: &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{geoHost("a.example", custom)}}}
		got := clientIPFromRoutes(req)
		if got.Mode != "custom" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("no WAF or Geo anywhere: zero value", func(t *testing.T) {
		req := &agentpb.ApplyRoutes{Edge: &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "a.example"}}}}
		got := clientIPFromRoutes(req)
		if got.Mode != "" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("nil edge table", func(t *testing.T) {
		got := clientIPFromRoutes(&agentpb.ApplyRoutes{})
		if got.Mode != "" {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("malformed profile JSON is ignored, not fatal", func(t *testing.T) {
		req := &agentpb.ApplyRoutes{Edge: &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{
			{Host: "bad.example", WafProfileJson: []byte("{not json")},
			wafHost("good.example", custom),
		}}}
		got := clientIPFromRoutes(req)
		if got.Mode != "custom" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestWriteTrustedProxiesFileWriteNoWriteRemove(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, trustedProxiesFile)

	changed, err := writeTrustedProxiesFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("writing an empty set when no file exists should not be a change")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file should not have been created")
	}

	changed, err = writeTrustedProxiesFile(dir, []string{"10.0.0.0/8", "192.168.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("first write should be a change")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "10.0.0.0/8\n192.168.0.0/16\n" {
		t.Fatalf("content %q", b)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0644 {
		t.Fatalf("mode %v", fi.Mode())
	}

	// Same content again: no write.
	changed, err = writeTrustedProxiesFile(dir, []string{"10.0.0.0/8", "192.168.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("rewriting identical content should not be a change")
	}

	// Different content: a write.
	changed, err = writeTrustedProxiesFile(dir, []string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("different content should be a change")
	}

	// Empty set: removes the file.
	changed, err = writeTrustedProxiesFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("removing an existing file should be a change")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("file should have been removed")
	}

	// Removing again when already absent: no-op, no error.
	changed, err = writeTrustedProxiesFile(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("removing an already-absent file should not be a change")
	}
}

func TestReadTrustedProxiesFile(t *testing.T) {
	dir := t.TempDir()
	if got := readTrustedProxiesFile(dir); got != nil {
		t.Fatalf("missing file: got %v", got)
	}
	if _, err := writeTrustedProxiesFile(dir, []string{"10.0.0.0/8", "192.168.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	got := readTrustedProxiesFile(dir)
	want := []string{"10.0.0.0/8", "192.168.0.0/16"}
	if !equalStrings(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestGlobalClientIPPolicy(t *testing.T) {
	policy := core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"10.0.0.0/8"}}
	b, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	req := &agentpb.ApplyRoutes{ClientIpPolicy: b}
	if err := validateRouteClientIP(req); err != nil {
		t.Fatal(err)
	}
	if got := clientIPFromRoutes(req); !reflect.DeepEqual(got, policy) {
		t.Fatalf("got %#v", got)
	}
	if got := deriveTrustedProxies(clientIPFromRoutes(req)); !reflect.DeepEqual(got, []string{"10.0.0.0/8"}) {
		t.Fatal(got)
	}
	req.ClientIpPolicy = []byte(`{"mode":"invalid"}`)
	if validateRouteClientIP(req) == nil {
		t.Fatal("invalid policy accepted")
	}
	req.ClientIpPolicy = nil
	if validateRouteClientIP(req) != nil {
		t.Fatal("legacy route rejected")
	}
}
