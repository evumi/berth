package edge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// cityGeo is a GeoLocator that is also a CityLocator.
type cityGeo struct {
	enabled bool
	country string
	loc     core.ClientLocation
	ok      bool
}

func (g cityGeo) Country(netip.Addr) string                   { return g.country }
func (g cityGeo) CityEnabled() bool                           { return g.enabled }
func (g cityGeo) City(netip.Addr) (core.ClientLocation, bool) { return g.loc, g.ok }

var cityHeaders = []string{ClientCityHeader, ClientRegionHeader, ClientLatitudeHeader, ClientLongitudeHeader}

func TestEncodeLocationName(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		ok             bool
	}{
		{"ascii", "Sydney", "Sydney", true},
		{"unreserved kept", "a-b.c_d~e9", "a-b.c_d~e9", true},
		{"space", "New York", "New%20York", true},
		{"non-ASCII", "Zürich", "Z%C3%BCrich", true},
		{"CJK", "東京都", "%E6%9D%B1%E4%BA%AC%E9%83%BD", true},
		{"reserved characters", "a/b?c=d&e%f", "a%2Fb%3Fc%3Dd%26e%25f", true},
		{"apostrophe and comma", "St. John's, NL", "St.%20John%27s%2C%20NL", true},
		{"outer space trimmed", "  Lima  ", "Lima", true},
		{"empty", "", "", false},
		{"blank", "   ", "", false},
		{"newline", "Lon\ndon", "", false},
		{"carriage return", "Lon\rdon", "", false},
		{"NUL", "Lon\x00don", "", false},
		{"DEL", "Lon\x7fdon", "", false},
		{"C1 control", "Lon\u0085don", "", false},
		{"invalid UTF-8", "Z\xfcrich", "", false},
		{"replacement character", "Z�rich", "", false},
		{"at the cap", strings.Repeat("a", maxLocationName), strings.Repeat("a", maxLocationName), true},
		{"over the cap", strings.Repeat("a", maxLocationName+1), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := encodeLocationName(tc.in)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("encodeLocationName(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
			}
			for i := 0; i < len(got); i++ {
				if got[i] <= 0x20 || got[i] >= 0x7f {
					t.Fatalf("raw byte %#x in %q", got[i], got)
				}
			}
		})
	}
}

func TestParseCoordinate(t *testing.T) {
	for _, tc := range []struct {
		in    string
		limit float64
		want  string // formatCoordinate of the value, "" when invalid
	}{
		{"-33.8688", 90, "-33.8688"},
		{"151.2093", 180, "151.2093"},
		{"47.376888", 90, "47.3769"}, // at most 4 decimals
		{"12", 90, "12"},
		{"12.5000", 90, "12.5"},
		{"0", 90, "0"},
		{"-0.00001", 90, "0"},
		{"90", 90, "90"},
		{"-90.0", 90, "-90"},
		{"90.0001", 90, ""},
		{"-180.5", 180, ""},
		{"181", 180, ""},
		{"", 90, ""},
		{"-", 90, ""},
		{".", 90, ""},
		{"NaN", 90, ""},
		{"Inf", 90, ""},
		{"1e1", 90, ""},
		{"0x10", 90, ""},
		{"+5", 90, ""},
		{" 5", 90, ""},
		{"5 ", 90, ""},
		{"1.2.3", 90, ""},
		{"5-", 90, ""},
		{"1_0", 90, ""},
		{strings.Repeat("1", 30), 90, ""},
	} {
		v, ok := parseCoordinate(tc.in, tc.limit)
		got := ""
		if ok {
			got = formatCoordinate(v)
		}
		if got != tc.want {
			t.Errorf("parseCoordinate(%q, %v) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

// The request the backend sees, for the paths the headers can come from.
func TestClientLocationHeaders(t *testing.T) {
	dbLoc := core.ClientLocation{City: "Zürich", Region: "Canton of Zürich", Lat: 47.376888, Lon: 8.541694, HasCoords: true}
	for _, tc := range []struct {
		name    string
		enabled bool
		dbOK    bool
		db      core.ClientLocation
		remote  string
		chain   string      // X-Forwarded-For
		inbound [][2]string // extra request headers, in order
		want    map[string]string
	}{
		{
			name: "setting off: nothing, even behind Cloudflare", enabled: false, dbOK: true, db: dbLoc,
			remote: "127.0.0.1:4", chain: "173.245.48.1",
			inbound: [][2]string{{"CF-IPCity", "Paris"}, {"CF-Region", "Ile-de-France"}, {"CF-IPLatitude", "48.85"}, {"CF-IPLongitude", "2.35"}},
			want:    map[string]string{},
		},
		{
			name: "database", enabled: true, dbOK: true, db: dbLoc,
			remote: "198.51.100.2:4", chain: "",
			want: map[string]string{ClientCityHeader: "Z%C3%BCrich", ClientRegionHeader: "Canton%20of%20Z%C3%BCrich", ClientLatitudeHeader: "47.3769", ClientLongitudeHeader: "8.5417"},
		},
		{
			name: "database knows nothing", enabled: true, dbOK: false,
			remote: "198.51.100.2:4",
			want:   map[string]string{},
		},
		{
			name: "database with a city only", enabled: true, dbOK: true, db: core.ClientLocation{City: "Lima"},
			remote: "198.51.100.2:4",
			want:   map[string]string{ClientCityHeader: "Lima"},
		},
		{
			name: "database with out-of-range coordinates", enabled: true, dbOK: true, db: core.ClientLocation{City: "Lima", Lat: 91, Lon: 10, HasCoords: true},
			remote: "198.51.100.2:4",
			want:   map[string]string{ClientCityHeader: "Lima"},
		},
		{
			name: "Cloudflare", enabled: true, dbOK: true, db: dbLoc,
			remote: "127.0.0.1:4", chain: "173.245.48.1",
			inbound: [][2]string{{"CF-IPCity", "São Paulo"}, {"CF-Region", "São Paulo"}, {"CF-IPLatitude", "-23.5505"}, {"CF-IPLongitude", "-46.6333"}},
			want:    map[string]string{ClientCityHeader: "S%C3%A3o%20Paulo", ClientRegionHeader: "S%C3%A3o%20Paulo", ClientLatitudeHeader: "-23.5505", ClientLongitudeHeader: "-46.6333"},
		},
		{
			name: "Cloudflare headers are not trusted from anyone else", enabled: true, dbOK: true, db: dbLoc,
			remote: "127.0.0.1:4", chain: "198.51.100.1",
			inbound: [][2]string{{"CF-IPCity", "Paris"}, {"CF-Region", "Paris"}, {"CF-IPLatitude", "48.85"}, {"CF-IPLongitude", "2.35"}},
			want:    map[string]string{ClientCityHeader: "Z%C3%BCrich", ClientRegionHeader: "Canton%20of%20Z%C3%BCrich", ClientLatitudeHeader: "47.3769", ClientLongitudeHeader: "8.5417"},
		},
		{
			name: "Cloudflare headers from a direct peer are not trusted", enabled: true, dbOK: false,
			remote: "198.51.100.2:4", chain: "173.245.48.1",
			inbound: [][2]string{{"CF-IPCity", "Paris"}},
			want:    map[string]string{},
		},
		{
			name: "Cloudflare without location headers falls back to the database", enabled: true, dbOK: true, db: dbLoc,
			remote: "127.0.0.1:4", chain: "173.245.48.1",
			want: map[string]string{ClientCityHeader: "Z%C3%BCrich", ClientRegionHeader: "Canton%20of%20Z%C3%BCrich", ClientLatitudeHeader: "47.3769", ClientLongitudeHeader: "8.5417"},
		},
		{
			name: "Cloudflare: a header sent twice counts as absent", enabled: true, dbOK: false,
			remote: "127.0.0.1:4", chain: "173.245.48.1",
			inbound: [][2]string{{"CF-IPCity", "Paris"}, {"CF-IPCity", "Berlin"}, {"CF-Region", "Ile-de-France"}},
			want:    map[string]string{ClientRegionHeader: "Ile-de-France"},
		},
		{
			name: "Cloudflare: invalid values are dropped", enabled: true, dbOK: false,
			remote: "127.0.0.1:4", chain: "173.245.48.1",
			inbound: [][2]string{{"CF-IPCity", "Pa\x01ris"}, {"CF-Region", "Ile-de-France"}, {"CF-IPLatitude", "91"}, {"CF-IPLongitude", "2.35"}},
			want:    map[string]string{ClientRegionHeader: "Ile-de-France"},
		},
		{
			name: "Cloudflare: a longitude without a latitude is dropped", enabled: true, dbOK: false,
			remote: "127.0.0.1:4", chain: "173.245.48.1",
			inbound: [][2]string{{"CF-IPCity", "Paris"}, {"CF-IPLongitude", "2.35"}},
			want:    map[string]string{ClientCityHeader: "Paris"},
		},
		{
			name: "Cloudflare: coordinates are rounded to 4 decimals", enabled: true, dbOK: false,
			remote: "127.0.0.1:4", chain: "173.245.48.1",
			inbound: [][2]string{{"CF-IPLatitude", "48.856613"}, {"CF-IPLongitude", "-2.0"}},
			want:    map[string]string{ClientLatitudeHeader: "48.8566", ClientLongitudeHeader: "-2"},
		},
		{
			name: "client-sent headers are stripped and never reach the backend", enabled: true, dbOK: false,
			remote:  "198.51.100.2:4",
			inbound: [][2]string{{ClientCityHeader, "Spoofed"}, {ClientRegionHeader, "Spoofed"}, {ClientLatitudeHeader, "1"}, {ClientLongitudeHeader, "2"}, {"x_berth_client_city", "Spoofed"}},
			want:    map[string]string{},
		},
		{
			name: "client-sent headers lose to the real answer", enabled: true, dbOK: true, db: core.ClientLocation{City: "Lima"},
			remote:  "198.51.100.2:4",
			inbound: [][2]string{{ClientCityHeader, "Spoofed"}, {ClientLatitudeHeader, "1"}},
			want:    map[string]string{ClientCityHeader: "Lima"},
		},
		{
			name: "client-sent headers with the setting off", enabled: false, dbOK: true, db: dbLoc,
			remote:  "198.51.100.2:4",
			inbound: [][2]string{{ClientCityHeader, "Spoofed"}, {ClientRegionHeader, "Spoofed"}},
			want:    map[string]string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got http.Header
			s := New(Config{Geo: cityGeo{enabled: tc.enabled, country: "CH", loc: tc.db, ok: tc.dbOK}, Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
				got = r.Header.Clone()
				return &http.Response{StatusCode: 200, Header: http.Header{ClientCityHeader: {"spoof"}}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
			})})
			if err := s.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example", Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}}}}}); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("GET", "http://app.example/", nil)
			r.RemoteAddr = tc.remote
			if tc.chain != "" {
				r.Header.Set("X-Forwarded-For", tc.chain)
				r.Header.Set("CF-Connecting-IP", "203.0.113.7")
			}
			for _, kv := range tc.inbound {
				if strings.Contains(kv[0], "_") {
					r.Header[kv[0]] = append(r.Header[kv[0]], kv[1])
				} else {
					r.Header.Add(kv[0], kv[1])
				}
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != 200 {
				t.Fatalf("status %d", w.Code)
			}
			for _, name := range cityHeaders {
				if got.Get(name) != tc.want[name] {
					t.Errorf("%s = %q, want %q (headers %v)", name, got.Get(name), tc.want[name], got)
				}
				if w.Header().Get(name) != "" {
					t.Errorf("%s leaked into the response: %v", name, w.Header())
				}
			}
			for k := range got {
				if strings.Contains(k, "_") && strings.HasPrefix(strings.ToLower(k), "x_berth") {
					t.Errorf("client-sent %q reached the backend", k)
				}
				for _, v := range got[k] {
					for i := 0; i < len(v); i++ {
						if strings.HasPrefix(k, "X-Berth-Client-") && (v[i] < 0x21 && v[i] != ' ' || v[i] >= 0x7f) {
							t.Errorf("%s carries a raw byte %#x: %q", k, v[i], v)
						}
					}
				}
			}
		})
	}
}

// A GeoLocator that cannot answer city lookups never sets a city header.
func TestClientLocationNeedsACityLocator(t *testing.T) {
	var got http.Header
	s := New(Config{Geo: geoFunc(func(netip.Addr) string { return "CH" }), Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
	})})
	if err := s.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example", Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}}}}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "http://app.example/", nil)
	r.RemoteAddr = "127.0.0.1:4"
	r.Header.Set("X-Forwarded-For", "173.245.48.1")
	r.Header.Set("CF-Connecting-IP", "203.0.113.7")
	r.Header.Set("CF-IPCity", "Paris")
	s.ServeHTTP(httptest.NewRecorder(), r)
	for _, name := range cityHeaders {
		if got.Get(name) != "" {
			t.Fatalf("%s = %q", name, got.Get(name))
		}
	}
	if got.Get(ClientCountryHeader) != "CH" {
		t.Fatalf("country %q", got.Get(ClientCountryHeader))
	}
}

// Responses that vary on a city header are not cached: they would be served to visitors in
// other cities.
func TestClientLocationVaryIsNotCached(t *testing.T) {
	for _, field := range append(append([]string{}, cityHeaders...), "x_berth_client_city", "x-berth-client-latitude") {
		h := http.Header{"Cache-Control": {"public, max-age=60"}, "Vary": {"Accept-Language, " + field}}
		if _, ok := responsePolicy(200, h, time.Now(), time.Now()); ok {
			t.Fatalf("cached Vary %s", field)
		}
		if !variesClientIdentity(h) {
			t.Fatalf("%s is not a client identity header", field)
		}
	}
}

func TestClientLocationVaryThroughCache(t *testing.T) {
	cities := map[string]core.ClientLocation{"203.0.113.1": {City: "Oslo"}, "203.0.113.2": {City: "Rome"}}
	geo := &cityLookup{enabled: true, cities: cities}
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Vary", ClientCityHeader)
		_, _ = w.Write([]byte(r.Header.Get(ClientCityHeader)))
	})
	f := newFixtureCfg(t, app, func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar = false, false
		h.Deployment.DeploymentId = "dep_1"
	}, func(c *Config) { c.CacheDir = filepath.Join(t.TempDir(), "edge-cache"); c.Geo = geo })
	for _, tc := range []struct{ ip, want string }{{"203.0.113.1", "Oslo"}, {"203.0.113.2", "Rome"}, {"203.0.113.1", "Oslo"}} {
		resp, body := f.get("/", map[string]string{"X-Forwarded-For": tc.ip})
		if body != tc.want {
			t.Fatalf("%s got %q, want %q", tc.ip, body, tc.want)
		}
		if !strings.Contains(resp.Header.Get("Cache-Control"), "private") || resp.Header.Get(CacheHeader) == cacheHit {
			t.Fatalf("shared cache allowed: %v", resp.Header)
		}
	}
}

// cityLookup answers by client address, for the cache test.
type cityLookup struct {
	enabled bool
	cities  map[string]core.ClientLocation
}

func (g *cityLookup) Country(netip.Addr) string { return "" }
func (g *cityLookup) CityEnabled() bool         { return g.enabled }
func (g *cityLookup) City(ip netip.Addr) (core.ClientLocation, bool) {
	l, ok := g.cities[ip.String()]
	return l, ok
}
