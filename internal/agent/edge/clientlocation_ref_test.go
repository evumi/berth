package edge

import (
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// refFormatCoordinate is formatCoordinate before it formatted into the caller's buffer.
func refFormatCoordinate(v float64) string {
	var buf [32]byte
	out := strconv.AppendFloat(buf[:0], v, 'f', 4, 64)
	for len(out) > 0 && out[len(out)-1] == '0' {
		out = out[:len(out)-1]
	}
	if len(out) > 0 && out[len(out)-1] == '.' {
		out = out[:len(out)-1]
	}
	if s := string(out); s != "-0" && s != "" {
		return s
	}
	return "0"
}

// refSetClientHeaders is setClientHeaders as it was: Header.Set and Header.Get throughout and
// a policy re-read from raw configuration on every call.
func refSetClientHeaders(s *Server, r *http.Request, h http.Header, platform, waf, geo *core.WAFClientIP) {
	client, cloudflare, ok := refClientIP(r, platform, waf, geo)
	if !ok {
		return
	}
	h.Set(ClientIPHeader, client.String())
	country := ""
	if cloudflare && len(r.Header.Values("CF-IPCountry")) == 1 {
		country = r.Header.Get("CF-IPCountry")
	}
	if !validCountry(country) && s.cfg.Geo != nil {
		country = s.cfg.Geo.Country(client)
	}
	if validCountry(country) {
		h.Set(ClientCountryHeader, country)
	}
	cg, ok := s.cfg.Geo.(CityLocator)
	if !ok || !cg.CityEnabled() {
		return
	}
	var loc core.ClientLocation
	if cloudflare {
		one := func(name string) string {
			if v := r.Header.Values(name); len(v) == 1 {
				return v[0]
			}
			return ""
		}
		loc.City, loc.Region = one("Cf-Ipcity"), one("Cf-Region")
		if lat, ok := parseCoordinate(one("Cf-Iplatitude"), 90); ok {
			if lon, ok := parseCoordinate(one("Cf-Iplongitude"), 180); ok {
				loc.Lat, loc.Lon, loc.HasCoords = lat, lon, true
			}
		}
	}
	if !hasLocation(loc) {
		loc, _ = cg.City(client)
	}
	if v, ok := encodeLocationName(loc.City); ok {
		h.Set(ClientCityHeader, v)
	}
	if v, ok := encodeLocationName(loc.Region); ok {
		h.Set(ClientRegionHeader, v)
	}
	if loc.HasCoords && validCoordinate(loc.Lat, 90) && validCoordinate(loc.Lon, 180) {
		h.Set(ClientLatitudeHeader, refFormatCoordinate(loc.Lat))
		h.Set(ClientLongitudeHeader, refFormatCoordinate(loc.Lon))
	}
}

func TestFormatCoordinateMatchesReference(t *testing.T) {
	vals := []float64{0, math.Copysign(0, -1), 1, -1, 12, 0.5, -0.5, 0.00004, -0.00004, 0.00005, -0.00005, 0.00006, 33.8688, -33.8688,
		47.376888, 8.541694, 90, -90, 180, -180, 89.99995, 0.1, 0.10000001, 99.99995, 1e-9, -1e-9, 123456.789}
	for i := range 2000 {
		vals = append(vals, float64(i-1000)/7.3, float64(i)/1e4, -float64(i)/1e5)
	}
	for _, v := range vals {
		if got, want := formatCoordinate(v), refFormatCoordinate(v); got != want {
			t.Fatalf("formatCoordinate(%v) = %q, want %q", v, got, want)
		}
		if got := string(appendCoordinate([]byte("pre"), v)); got != "pre"+refFormatCoordinate(v) {
			t.Fatalf("appendCoordinate(%v) = %q", v, got)
		}
	}
}

func TestClientHeadersMatchReference(t *testing.T) {
	locs := []core.ClientLocation{
		{},
		{City: "Zürich", Region: "Canton of Zürich", Lat: 47.376888, Lon: 8.541694, HasCoords: true},
		{City: "Sydney"},
		{Region: "Vaud"},
		{City: "Lon\ndon", Region: "Vaud", Lat: 1, Lon: 2, HasCoords: true},
		{City: "Lima", Lat: 91, Lon: 2, HasCoords: true},
		{City: "Lima", Lat: 12, Lon: -181, HasCoords: true},
		{City: "Lima", Lat: math.NaN(), Lon: 2, HasCoords: true},
		{City: "東京都", Region: "  ", Lat: -0.00001, Lon: 0.00001, HasCoords: true},
		{Lat: 3, Lon: 4, HasCoords: true},
		{City: "Lima", Lat: 3, Lon: 4}, // coordinates without the flag
	}
	geos := []cityGeo{{}}
	for _, enabled := range []bool{false, true} {
		for _, country := range []string{"", "NZ", "XX", "zz"} {
			for _, ok := range []bool{false, true} {
				for _, l := range locs {
					geos = append(geos, cityGeo{enabled: enabled, country: country, loc: l, ok: ok})
				}
			}
		}
	}
	cfs := [][]string{nil, {"Paris"}, {"Zürich"}, {"Paris", "Lyon"}}
	nums := [][]string{nil, {"48.85"}, {"2.35"}, {"91"}, {"bad"}}
	countries := [][]string{nil, {"FR"}, {"xx"}, {"FR", "DE"}}
	var reqs []*http.Request
	for _, remote := range []string{"127.0.0.1:1", "198.51.100.1:5", "173.245.48.1:5", "[::1]:5", "[2606:4700::1]:5", "garbage"} {
		for _, xff := range []string{"", "173.245.48.1", "203.0.113.4", "192.0.2.1, 203.0.113.4", "::ffff:173.245.48.1", "2001:db8::1", "127.0.0.1", "bad"} {
			for _, city := range cfs {
				for _, num := range nums {
					for _, c := range countries {
						r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
						r.RemoteAddr = remote
						if xff != "" {
							r.Header.Set("X-Forwarded-For", xff)
						}
						for _, v := range city {
							r.Header.Add("CF-IPCity", v)
						}
						for _, v := range num {
							r.Header.Add("CF-IPLatitude", v)
							r.Header.Add("CF-Region", v)
						}
						r.Header.Add("CF-IPLongitude", "2.35")
						for _, v := range c {
							r.Header.Add("CF-IPCountry", v)
						}
						reqs = append(reqs, r)
					}
				}
			}
		}
	}
	policies := []*core.WAFClientIP{nil, &refPolicies[2], &refPolicies[4], &refPolicies[9], &refPolicies[12]}
	n := 0
	for gi, g := range geos {
		if gi%5 != 0 && gi > 8 {
			continue
		}
		s := New(Config{Geo: g})
		for _, p := range policies {
			e := &hostEntry{}
			if p != nil {
				v := newClientPolicy(*p)
				e.clientIP = &v
			}
			for _, r := range reqs {
				want, got := http.Header{}, http.Header{}
				refSetClientHeaders(s, r, want, p, nil, nil)
				s.setClientHeaders(r, got, e)
				if !reflect.DeepEqual(want, got) {
					t.Fatalf("geo %+v policy %+v remote %q headers %v:\n got %v\nwant %v", g, p, r.RemoteAddr, r.Header, got, want)
				}
				n++
			}
		}
	}
	t.Logf("%d requests compared", n)
}

func TestClientHeaderKeysAreCanonical(t *testing.T) {
	for _, name := range []string{ClientIPHeader, ClientCountryHeader} {
		if http.CanonicalHeaderKey(name) == "" {
			t.Fatal(name)
		}
	}
	if http.CanonicalHeaderKey(ClientIPHeader) != clientIPKey || http.CanonicalHeaderKey(ClientCountryHeader) != ClientCountryHeader {
		t.Fatalf("%q %q", http.CanonicalHeaderKey(ClientIPHeader), http.CanonicalHeaderKey(ClientCountryHeader))
	}
	for k, want := range map[string]string{"CF-IPCountry": "Cf-Ipcountry", "CF-Connecting-IP": "Cf-Connecting-Ip", "CF-IPCity": "Cf-Ipcity", "CF-Region": "Cf-Region", "CF-IPLatitude": "Cf-Iplatitude", "CF-IPLongitude": "Cf-Iplongitude"} {
		if http.CanonicalHeaderKey(k) != want {
			t.Fatalf("%s -> %s", k, http.CanonicalHeaderKey(k))
		}
	}
}
