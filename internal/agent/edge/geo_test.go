package edge

import (
	"encoding/json"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

type geoFunc func(netip.Addr) string

func (f geoFunc) Country(a netip.Addr) string { return f(a) }

type geoTransport func(*http.Request) (*http.Response, error)

func (f geoTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestGeoHealthyPoolAndWeights(t *testing.T) {
	us1 := &backend{node: "us1", region: "us", weight: 3}
	us2 := &backend{node: "us2", region: "us", weight: 1}
	sg := &backend{node: "sg", region: "sg", weight: 1}
	control := &backend{node: "control", region: "hk", weight: 1}
	p := newPool([]*backend{us1, us2, sg, control}, "/health")
	now := time.Now()
	choice := &geoChoice{regions: []string{"us", "sg"}, defaultNode: "control"}
	counts := map[string]int{}
	for range 40 {
		counts[p.pickGeo(now, nil, choice).node]++
	}
	if counts["us1"] != 30 || counts["us2"] != 10 {
		t.Fatal(counts)
	}
	p.setHealthy(us1, false)
	p.markDown(us2, now.Add(time.Minute))
	if p.pickGeo(now, nil, choice) != sg {
		t.Fatal("did not use next region")
	}
	p.setHealthy(sg, false)
	if p.pickGeo(now, nil, choice) != control {
		t.Fatal("did not use default node")
	}
	p.setHealthy(us1, true)
	if got := p.pickGeo(now, nil, &geoChoice{defaultNode: "missing"}); got != us1 && got != control {
		t.Fatal("missing default has no healthy fallback")
	}
	p.setHealthy(us1, false)
	p.setHealthy(control, false)
	if p.pickGeo(now, nil, choice) != nil {
		t.Fatal("geo retried unhealthy backends")
	}
	if p.pick(now, nil) != nil {
		t.Fatal("ordinary pool retried unhealthy backends")
	}
}
func TestGeoProxyLocalLookupAndFallback(t *testing.T) {
	calls := 0
	srv := New(Config{Geo: geoFunc(func(ip netip.Addr) string {
		calls++
		if ip.String() == "203.0.113.4" {
			return "US"
		}
		return ""
	}), Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(r.URL.Host)), Request: r}, nil
	})})
	profile, _ := json.Marshal(core.GeoProfile{DefaultNode: "control", Rules: []core.GeoRule{{Country: "US", Regions: []string{"us"}}}, ClientIP: core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{"173.245.48.0/20"}}})
	table := &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example", GeoProfileJson: profile, Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", NodeId: "us", Region: "us", Weight: 1}, {Url: "http://127.0.0.1:9002", NodeId: "control", Region: "hk", Weight: 1}}}}}
	if err := srv.Apply(table); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ name, xff, cf, want string }{{"direct", "203.0.113.4", "", "127.0.0.1:9001"}, {"cloudflare", "173.245.48.1", "203.0.113.4", "127.0.0.1:9001"}, {"spoof", "198.51.100.1", "203.0.113.4", "127.0.0.1:9002"}} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://app.example/", nil)
			r.RemoteAddr = "127.0.0.1:1234"
			r.Header.Set("X-Forwarded-For", tt.xff)
			r.Header.Set("CF-Connecting-IP", tt.cf)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != tt.want {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	if calls != 6 {
		t.Fatal("expected lookups for routing and backend headers", calls)
	}
	pool := srv.pools["app.example"]
	if err := srv.Apply(table); err != nil {
		t.Fatal(err)
	}
	if srv.pools["app.example"] != pool {
		t.Fatal("health pool was duplicated")
	}
	for _, b := range pool.backends {
		pool.setHealthy(b, false)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "http://app.example/", nil))
	if w.Code != 503 {
		t.Fatal("all unhealthy", w.Code)
	}
}

// G6: a host whose geo (or WAF) profile fails to decode - e.g. a newer panel talking to an
// older agent, outside its validation limits - must not take the rest of the table down with
// it. It is served plain (no geo), every other host is unaffected.
func TestGeoInvalidProfileDoesNotRejectOtherHosts(t *testing.T) {
	srv := New(Config{Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(r.URL.Host)), Request: r}, nil
	})})
	good, _ := json.Marshal(core.GeoProfile{DefaultNode: "control", Rules: []core.GeoRule{{Country: "US", Regions: []string{"us"}}}, ClientIP: core.WAFClientIP{Mode: "direct"}})
	bad := []byte(`{"default_node":"control","rules":[{"country":"usa","regions":["us"]}],"client_ip":{"mode":"direct"}}`) // not a 2-letter code
	table := &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{
		{Host: "good.example", GeoProfileJson: good, Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", NodeId: "us", Region: "us", Weight: 1}}},
		{Host: "bad.example", GeoProfileJson: bad, Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9002", NodeId: "x", Weight: 1}}},
	}}
	if err := srv.Apply(table); err != nil {
		t.Fatalf("one invalid geo profile rejected the whole table: %v", err)
	}
	if srv.pools["good.example"] == nil || srv.pools["bad.example"] == nil {
		t.Fatal("a host was dropped instead of just losing its profile")
	}
	if srv.tab.Load().hosts["bad.example"].geo != nil {
		t.Fatal("the invalid profile was applied anyway")
	}
	if srv.tab.Load().hosts["good.example"].geo == nil {
		t.Fatal("an unrelated host's valid geo profile was dropped too")
	}
	r := httptest.NewRequest("GET", "http://bad.example/", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("bad.example lost routing entirely: %d", w.Code)
	}
}
func BenchmarkGeoPool(b *testing.B) {
	bs := make([]*backend, 24)
	for i := range bs {
		bs[i] = &backend{weight: 1, region: []string{"hk", "sg", "us"}[i%3]}
	}
	p := newPool(bs, "")
	choice := &geoChoice{regions: []string{"us", "sg"}}
	now := time.Now()
	b.ReportAllocs()
	for b.Loop() {
		p.pickGeo(now, nil, choice)
	}
}

// Issue #104: replicas in Singapore and on the panel's node in US East (the default node,
// as the platform picks it when the admin leaves it empty). A visitor no rule places (China,
// no CN rule) whom DNS sent to the Singapore ingress is served by the Singapore replica,
// not shipped back across the Pacific to the default node.
func TestGeoUnmatchedPrefersLocalReplicaOverDefaultNode(t *testing.T) {
	sg := &backend{node: "sg", region: "sg", weight: 1}
	usEast := &backend{node: "control", region: "us-east", weight: 1}
	usWest := &backend{node: "usw", region: "us-west", weight: 1}
	now := time.Now()
	cases := []struct {
		name   string
		choice *geoChoice
		down   []*backend
		want   *backend
	}{
		{"no rule, at the Singapore ingress", &geoChoice{defaultNode: "control", localNode: "sg"}, nil, sg},
		{"no rule, at an ingress without a replica", &geoChoice{defaultNode: "control", localNode: "eu"}, nil, usEast},
		{"rule wins over the local replica", &geoChoice{regions: []string{"us-west"}, defaultNode: "control", localNode: "sg"}, nil, usWest},
		{"rule region down, local replica next", &geoChoice{regions: []string{"us-west"}, defaultNode: "control", localNode: "sg"}, []*backend{usWest}, sg},
		{"local replica down, default node next", &geoChoice{defaultNode: "control", localNode: "sg"}, []*backend{sg}, usEast},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			p := newPool([]*backend{sg, usEast, usWest}, "/health")
			for _, b := range []*backend{sg, usEast, usWest} {
				p.setHealthy(b, true)
			}
			for _, b := range tt.down {
				p.setHealthy(b, false)
			}
			for range 5 {
				if got := p.pickGeo(now, nil, tt.choice); got != tt.want {
					t.Fatalf("picked %s, want %s", got.node, tt.want.node)
				}
			}
		})
	}
}

// The local preference applies only over an automatically picked default node. An admin's
// explicit default node (say an EU node for data residency) keeps winning, and a profile
// from an older panel (no flag) keeps the old order.
func TestGeoLocalPreferenceOnlyOverAutoDefault(t *testing.T) {
	backends := []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", NodeId: "sg", Region: "sg", Weight: 1}, {Url: "http://127.0.0.1:9002", NodeId: "eu", Region: "eu", Weight: 1}}
	for _, tt := range []struct {
		name    string
		profile string
		want    string
	}{
		{"auto-picked default: local replica", `{"default_node":"eu","default_node_auto":true,"rules":[],"client_ip":{"mode":"direct"}}`, "127.0.0.1:9001"},
		{"explicit default: default node", `{"default_node":"eu","rules":[],"client_ip":{"mode":"direct"}}`, "127.0.0.1:9002"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := New(Config{NodeID: "sg", Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(r.URL.Host)), Request: r}, nil
			})})
			if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example", GeoProfileJson: []byte(tt.profile), Backends: backends}}}); err != nil {
				t.Fatal(err)
			}
			for range 4 {
				r := httptest.NewRequest("GET", "http://app.example/", nil)
				r.RemoteAddr = "127.0.0.1:1234"
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				if w.Code != 200 || w.Body.String() != tt.want {
					t.Fatalf("%d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
