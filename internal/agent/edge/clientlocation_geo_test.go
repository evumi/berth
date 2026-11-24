package edge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/geoplugin"
	"github.com/evumi/berth/internal/agent/geoplugin/mmdbtest"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// countingGeo counts the lookups a request makes.
type countingGeo struct {
	cityOn       bool
	country      string
	loc          core.ClientLocation
	found        bool
	countryCalls atomic.Int32
	cityCalls    atomic.Int32
}

func (g *countingGeo) Country(netip.Addr) string {
	g.countryCalls.Add(1)
	return g.country
}
func (g *countingGeo) CityEnabled() bool { return g.cityOn }
func (g *countingGeo) City(netip.Addr) (core.ClientLocation, bool) {
	g.cityCalls.Add(1)
	return g.loc, g.found
}

// serveHeaders runs one request from remote through a server using geo and returns what the
// backend received.
func serveHeaders(t testing.TB, geo GeoLocator, remote string, mutate func(*http.Request)) http.Header {
	t.Helper()
	var got http.Header
	s := New(Config{Geo: geo, Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
	})})
	if err := s.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example", Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}}}}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "http://app.example/", nil)
	r.RemoteAddr = remote
	if mutate != nil {
		mutate(r)
	}
	s.ServeHTTP(httptest.NewRecorder(), r)
	if got == nil {
		t.Fatal("the request never reached the backend")
	}
	return got
}

// fixtureManager serves a country database that says NZ and a City Lite that says AU for every
// IPv4 address (the two disagree on purpose).
func fixtureManager(t testing.TB, withCity bool) *geoplugin.Manager {
	t.Helper()
	dir := t.TempDir()
	built := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	write := func(name string, db []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, db, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	country := write("country.mmdb", mmdbtest.Country("NZ", built))
	city := ""
	if withCity {
		city = write("city.mmdb", mmdbtest.City("AU", "Zürich", "Canton of Zürich", 47.376888, 8.541694, built))
	}
	m, err := geoplugin.OpenFiles(country, city)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

// The city setting never changes the country: with City Lite loaded as well, and disagreeing, the
// country header follows the country database, and the city headers come from City Lite.
func TestCountryHeaderIgnoresCityDatabase(t *testing.T) {
	for _, withCity := range []bool{false, true} {
		got := serveHeaders(t, fixtureManager(t, withCity), "203.0.113.9:4000", nil)
		if got.Get(ClientCountryHeader) != "NZ" {
			t.Fatalf("city=%v: country %q, want NZ from the country database", withCity, got.Get(ClientCountryHeader))
		}
		wantCity := ""
		if withCity {
			wantCity = "Z%C3%BCrich"
		}
		if got.Get(ClientCityHeader) != wantCity {
			t.Fatalf("city=%v: city header %q", withCity, got.Get(ClientCityHeader))
		}
	}
	got := serveHeaders(t, fixtureManager(t, true), "203.0.113.9:4000", nil)
	if got.Get(ClientRegionHeader) != "Canton%20of%20Z%C3%BCrich" || got.Get(ClientLatitudeHeader) != "47.3769" || got.Get(ClientLongitudeHeader) != "8.5417" {
		t.Fatalf("headers %v", got)
	}
}

// Cloudflare's country keeps its precedence and trust rule, and City Lite stays out of it.
func TestCountryHeaderPrecedenceWithCityOn(t *testing.T) {
	m := fixtureManager(t, true)
	cf := func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "173.245.48.1")
		r.Header.Set("CF-Connecting-IP", "203.0.113.7")
		r.Header.Set("CF-IPCountry", "CH")
	}
	if got := serveHeaders(t, m, "127.0.0.1:4", cf); got.Get(ClientCountryHeader) != "CH" {
		t.Fatalf("trusted Cloudflare country %q", got.Get(ClientCountryHeader))
	}
	untrusted := func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "198.51.100.8")
		r.Header.Set("CF-Connecting-IP", "203.0.113.7")
		r.Header.Set("CF-IPCountry", "CH")
	}
	if got := serveHeaders(t, m, "127.0.0.1:4", untrusted); got.Get(ClientCountryHeader) != "NZ" {
		t.Fatalf("untrusted Cloudflare country %q, want the database's NZ", got.Get(ClientCountryHeader))
	}
}

// The city setting must not make the country header appear or disappear: without a country
// database (routing off) there is none, however the city setting stands.
func TestCountryHeaderAbsentWithoutCountryDatabase(t *testing.T) {
	dir := t.TempDir()
	city := filepath.Join(dir, "city.mmdb")
	if err := os.WriteFile(city, mmdbtest.City("AU", "Zürich", "", 47.3, 8.5, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := geoplugin.OpenFiles("", city)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	got := serveHeaders(t, m, "203.0.113.9:4000", nil)
	if v := got.Get(ClientCountryHeader); v != "" {
		t.Fatalf("country %q set from City Lite", v)
	}
	if got.Get(ClientCityHeader) == "" {
		t.Fatalf("city headers missing: %v", got)
	}
}

// With the setting off, no city lookup happens at all; with it on, a request does one country
// lookup and one city lookup for the one parsed client address.
func TestLocationLookupCounts(t *testing.T) {
	off := &countingGeo{cityOn: false, country: "CH", loc: core.ClientLocation{City: "Bern"}, found: true}
	got := serveHeaders(t, off, "203.0.113.9:4000", nil)
	if off.cityCalls.Load() != 0 || got.Get(ClientCityHeader) != "" {
		t.Fatalf("city looked up %d times with the setting off (%q)", off.cityCalls.Load(), got.Get(ClientCityHeader))
	}
	if off.countryCalls.Load() != 1 || got.Get(ClientCountryHeader) != "CH" {
		t.Fatalf("country lookups %d, header %q", off.countryCalls.Load(), got.Get(ClientCountryHeader))
	}

	on := &countingGeo{cityOn: true, country: "CH", loc: core.ClientLocation{City: "Bern"}, found: true}
	got = serveHeaders(t, on, "203.0.113.9:4000", nil)
	if on.countryCalls.Load() != 1 || on.cityCalls.Load() != 1 {
		t.Fatalf("country lookups %d, city lookups %d; want one of each", on.countryCalls.Load(), on.cityCalls.Load())
	}
	if got.Get(ClientCityHeader) != "Bern" || got.Get(ClientCountryHeader) != "CH" {
		t.Fatalf("headers %v", got)
	}

	// Behind Cloudflare with its location headers, the database is not asked for the city.
	cf := &countingGeo{cityOn: true, country: "CH", found: true, loc: core.ClientLocation{City: "Bern"}}
	got = serveHeaders(t, cf, "127.0.0.1:4", func(r *http.Request) {
		r.Header.Set("X-Forwarded-For", "173.245.48.1")
		r.Header.Set("CF-Connecting-IP", "203.0.113.7")
		r.Header.Set("CF-IPCity", "Paris")
	})
	if cf.cityCalls.Load() != 0 || got.Get(ClientCityHeader) != "Paris" {
		t.Fatalf("city lookups %d, header %q", cf.cityCalls.Load(), got.Get(ClientCityHeader))
	}
}

// An address that is not found, or a record with nothing usable, sets no header: no defaults and
// no placeholders.
func TestLocationNotFoundSetsNothing(t *testing.T) {
	g := &countingGeo{cityOn: true, found: false}
	got := serveHeaders(t, g, "203.0.113.9:4000", nil)
	for _, name := range append([]string{ClientCountryHeader}, cityHeaders...) {
		if _, set := got[name]; set {
			t.Fatalf("%s set to %q", name, got[name])
		}
	}
	if g.cityCalls.Load() != 1 {
		t.Fatalf("city lookups %d", g.cityCalls.Load())
	}
	// Not in the database: an IPv6 address in an IPv4-only fixture.
	got = serveHeaders(t, fixtureManager(t, true), "[2001:db8::7]:4000", nil)
	for _, name := range append([]string{ClientCountryHeader}, cityHeaders...) {
		if _, set := got[name]; set {
			t.Fatalf("%s set to %q for an address not in the database", name, got[name])
		}
	}
	// A record whose parts are empty or invalid contributes only what is valid.
	g = &countingGeo{cityOn: true, found: true, loc: core.ClientLocation{City: "  ", Region: "Vaud", Lat: 91, Lon: 8, HasCoords: true}}
	got = serveHeaders(t, g, "203.0.113.9:4000", nil)
	if _, set := got[ClientCityHeader]; set {
		t.Fatalf("blank city set to %q", got[ClientCityHeader])
	}
	if got.Get(ClientRegionHeader) != "Vaud" || got.Get(ClientLatitudeHeader) != "" || got.Get(ClientLongitudeHeader) != "" {
		t.Fatalf("headers %v", got)
	}
}

// The four city headers are assigned straight into the map: their names must be canonical.
func TestCityHeaderNamesAreCanonical(t *testing.T) {
	for _, name := range cityHeaders {
		if c := http.CanonicalHeaderKey(name); c != name {
			t.Fatalf("%s is not canonical (%s)", name, c)
		}
	}
}

// BenchmarkEdgeLocationHeaders is the whole header building for one request: the client address
// from Traefik's forwarded chain, one country lookup, one city lookup, and the headers.
//
// Target: under 5 µs per request for the country and the city lookup together on a 2 vCPU host
// (BenchmarkCountryLookup + BenchmarkCityLookup in geoplugin; the lookups are a few hundred ns).
//
// It uses the one-record fixtures. Point BERTH_BENCH_COUNTRY_MMDB and BERTH_BENCH_CITY_MMDB at the
// real db-ip files to look up a spread of real public IPv4 and IPv6 addresses instead:
//
//	go test -c -o edge.test ./internal/agent/edge
//	BERTH_BENCH_COUNTRY_MMDB=/path/dbip-country-lite.mmdb BERTH_BENCH_CITY_MMDB=/path/dbip-city-lite.mmdb \
//	  ./edge.test -test.run '^$' -test.bench EdgeLocationHeaders -test.benchmem -test.cpu 2
func BenchmarkEdgeLocationHeaders(b *testing.B) {
	countryPath, cityPath, addrs := mmdbtest.BenchFiles(b)
	m, err := geoplugin.OpenFiles(countryPath, cityPath)
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close()
	s := New(Config{Geo: m})
	e := &hostEntry{}
	reqs := make([]*http.Request, len(addrs))
	for i, a := range addrs {
		r := httptest.NewRequest("GET", "http://app.example/", nil)
		r.RemoteAddr = "127.0.0.1:50000" // Traefik on the node
		r.Header.Set("X-Forwarded-For", a.String())
		reqs[i] = r
	}
	h := http.Header{}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		clear(h)
		s.setClientHeaders(reqs[i%len(reqs)], h, e)
		i++
	}
}
