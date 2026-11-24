package edge

import (
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
)

// City-level location headers (docs/GEO-ROUTING.md "City headers"). They are set only while the
// platform's city setting is on. Behind Cloudflare the visitor location headers it adds (the
// "Add visitor location headers" managed transform) are trusted on exactly the terms of
// CF-IPCountry: the request came from a verified Cloudflare peer and each header appears once.
// Otherwise the answer is db-ip City Lite's, looked up once for the request from the client
// address already parsed for the country; City Lite never decides the country. A client can
// never set them: stripBerthHeaders removed every inbound X-Berth-* before this runs.
const (
	// maxLocationName caps a city or region name (bytes, before percent-encoding).
	maxLocationName = 128
	// maxCoordinateText caps a Cloudflare coordinate before it is parsed.
	maxCoordinateText = 24
)

// clientLocation is where the visitor is, from Cloudflare's headers when the request came
// through a verified Cloudflare peer, else from City Lite. It is the zero value while the city
// setting is off (or the database knows nothing), and then no city header is set at all.
func (s *Server) clientLocation(r *http.Request, client netip.Addr, cloudflare bool) core.ClientLocation {
	geo, ok := s.cfg.Geo.(CityLocator)
	if !ok || !geo.CityEnabled() {
		return core.ClientLocation{}
	}
	var loc core.ClientLocation
	if cloudflare {
		loc = cloudflareLocation(r.Header)
	}
	if !hasLocation(loc) {
		loc, _ = geo.City(client)
	}
	return loc
}

func hasLocation(l core.ClientLocation) bool { return l.City != "" || l.Region != "" || l.HasCoords }

// cloudflareLocation reads cf-ipcity, cf-region, cf-iplatitude and cf-iplongitude. A header sent
// more than once, or with an invalid value, counts as absent.
func cloudflareLocation(h http.Header) core.ClientLocation {
	// The names below are canonical, so the map is read directly (Header.Values would
	// canonicalise them again).
	one := func(name string) string {
		if v := h[name]; len(v) == 1 {
			return v[0]
		}
		return ""
	}
	var loc core.ClientLocation
	loc.City, loc.Region = one("Cf-Ipcity"), one("Cf-Region")
	if lat, ok := parseCoordinate(one("Cf-Iplatitude"), 90); ok {
		if lon, ok := parseCoordinate(one("Cf-Iplongitude"), 180); ok {
			loc.Lat, loc.Lon, loc.HasCoords = lat, lon, true
		}
	}
	return loc
}

// writeClientHeaders sets the visitor's headers: the address, a valid country (else ""), and
// whatever of loc is valid; invalid or unknown parts are left out, never replaced by a default.
// The header names are canonical, so the values go straight into the map. The address and the
// two coordinates share one string, and the header slices share one backing array, so a request
// costs a couple of allocations however many headers it sets.
func writeClientHeaders(h http.Header, client netip.Addr, country string, loc core.ClientLocation) {
	cityV, cityOK := encodeLocationName(loc.City)
	regionV, regionOK := encodeLocationName(loc.Region)
	coords := loc.HasCoords && validCoordinate(loc.Lat, 90) && validCoordinate(loc.Lon, 180)
	var buf [96]byte
	b := client.AppendTo(buf[:0])
	ipEnd := len(b)
	latEnd := ipEnd
	if coords {
		b = appendCoordinate(b, loc.Lat)
		latEnd = len(b)
		b = appendCoordinate(b, loc.Lon)
	}
	text := string(b)
	vals := new([6]string)
	vals[0], vals[1], vals[2], vals[3] = text[:ipEnd], country, cityV, regionV
	h[clientIPKey] = vals[0:1:1]
	if country != "" {
		h[ClientCountryHeader] = vals[1:2:2]
	}
	if cityOK {
		h[ClientCityHeader] = vals[2:3:3]
	}
	if regionOK {
		h[ClientRegionHeader] = vals[3:4:4]
	}
	if coords {
		vals[4], vals[5] = text[ipEnd:latEnd], text[latEnd:]
		h[ClientLatitudeHeader] = vals[4:5:5]
		h[ClientLongitudeHeader] = vals[5:6:6]
	}
}

// encodeLocationName percent-encodes a UTF-8 name, keeping only the RFC 3986 unreserved set
// (letters, digits, "-._~"), so the header never carries a raw non-ASCII or control byte. ok is
// false for an empty, over-long, non-UTF-8 or control-bearing name.
func encodeLocationName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > maxLocationName || !utf8.ValidString(name) {
		return "", false
	}
	escaped := 0
	for i := 0; i < len(name); i++ {
		if !unreserved(name[i]) {
			escaped++
		}
	}
	for _, r := range name {
		if r < utf8.RuneSelf {
			if r < ' ' || r == 0x7f {
				return "", false
			}
		} else if unicode.IsControl(r) || r == utf8.RuneError {
			return "", false
		}
	}
	if escaped == 0 {
		return name, true // plain ASCII names (the common case) need no copy
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(name) + 2*escaped)
	for i := 0; i < len(name); i++ {
		c := name[i]
		if unreserved(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String(), true
}

func unreserved(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
}

func validCoordinate(v, limit float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= -limit && v <= limit
}

// parseCoordinate reads a plain decimal ("-33.8688"), nothing else: no exponent, hex, sign
// other than a leading '-', or surrounding space.
func parseCoordinate(s string, limit float64) (float64, bool) {
	if s == "" || len(s) > maxCoordinateText {
		return 0, false
	}
	digits, dots := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			dots++
		case c == '-' && i == 0:
		default:
			return 0, false
		}
	}
	if digits == 0 || dots > 1 {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || !validCoordinate(v, limit) {
		return 0, false
	}
	return v, true
}

// appendCoordinate appends v with at most 4 decimals and no trailing zeros ("-33.8688", "12",
// "0.5"); a value that rounds to zero is "0", never "-0".
func appendCoordinate(dst []byte, v float64) []byte {
	start := len(dst)
	dst = strconv.AppendFloat(dst, v, 'f', 4, 64)
	for len(dst) > start && dst[len(dst)-1] == '0' {
		dst = dst[:len(dst)-1]
	}
	if len(dst) > start && dst[len(dst)-1] == '.' {
		dst = dst[:len(dst)-1]
	}
	if n := dst[start:]; len(n) == 0 || (len(n) == 2 && n[0] == '-' && n[1] == '0') {
		return append(dst[:start], '0')
	}
	return dst
}

func formatCoordinate(v float64) string {
	var buf [32]byte
	return string(appendCoordinate(buf[:0], v))
}
