package certs

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestCloudflareDNSRequiresOriginProof(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ips   []string
		proof bool
		want  string
		calls int
	}{
		{"verified proxy", []string{"104.21.59.205", "172.67.183.137"}, true, "ok", 1},
		{"wrong proxy origin", []string{"104.21.59.205"}, false, "mismatch", 1},
		{"mixed unknown answer", []string{"104.21.59.205", "8.8.8.8"}, true, "mismatch", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := dnsTestResolver{ips: map[string][]netip.Addr{}}
			for _, ip := range tc.ips {
				r.ips["ip4:app.test"] = append(r.ips["ip4:app.test"], netip.MustParseAddr(ip))
			}
			calls := 0
			checker := DomainDNSChecker{Nodes: dnsTestNodes{{Name: "ingress", Ingress: true, Status: "online", PublicIP: "203.0.113.1"}}, Resolver: r,
				ProxyAddress: func(ip netip.Addr) bool { return ip.String() == "104.21.59.205" || ip.String() == "172.67.183.137" },
				VerifyProxy:  func(context.Context, string, []string) bool { calls++; return tc.proof },
			}
			got, err := checker.Check(context.Background(), "app.test")
			if err != nil || got.Status != tc.want || calls != tc.calls {
				t.Fatalf("result %+v err %v calls %d", got, err, calls)
			}
			if tc.want == "ok" && got.Verification != "cloudflare_proxy" {
				t.Fatalf("missing proxy verification %+v", got)
			}
		})
	}
}

func TestProxyProofResponseAndRedirectBoundaries(t *testing.T) {
	m, _, _, _, _ := newTestManager(t, true, 0)
	token, proof := "fixture-token", "independent-response"
	m.http.mu.Lock()
	m.http.mem[token] = proof
	m.http.mu.Unlock()
	srv := httptest.NewServer(m.http)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	if !readProxyProof(context.Background(), srv.Client(), host, token, proof) {
		t.Fatal("proof not accepted")
	}
	if readProxyProof(context.Background(), srv.Client(), host, token, "wrong") {
		t.Fatal("wrong proof accepted")
	}
	if readProxyProof(context.Background(), srv.Client(), host, "absent", proof) {
		t.Fatal("missing proof accepted")
	}
	client, tr := proxyProofClient("app.test", []string{"104.21.59.205"})
	defer tr.CloseIdleConnections()
	first, _ := http.NewRequest("GET", "http://app.test"+ChallengePath+token, nil)
	for _, tc := range []struct {
		url string
		ok  bool
	}{
		{"https://app.test" + ChallengePath + token, true},
		{"https://other.test" + ChallengePath + token, false},
		{"http://127.0.0.1" + ChallengePath + token, false},
		{"https://app.test:8443" + ChallengePath + token, false},
		{"https://app.test/other", false},
		{"https://user:pass@app.test" + ChallengePath + token, false},
	} {
		req, _ := http.NewRequest("GET", tc.url, nil)
		if (client.CheckRedirect(req, []*http.Request{first}) == nil) != tc.ok {
			t.Fatalf("redirect %s", tc.url)
		}
	}
}

func TestProxyProofNeverDialsPrivateAddresses(t *testing.T) {
	m, _, _, _, _ := newTestManager(t, true, 0)
	m.cfg.ProxyAddress = func(netip.Addr) bool { return true }
	for _, ip := range []string{"127.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "10.0.0.1"} {
		if m.verifyProxyRoute(context.Background(), "app.test", []string{ip}) {
			t.Fatalf("private accepted %s", ip)
		}
	}
	client, tr := proxyProofClient("app.test", []string{"127.0.0.1"})
	defer tr.CloseIdleConnections()
	if res, err := client.Get("http://app.test/"); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		t.Fatal("private dial accepted")
	}
}
