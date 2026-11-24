package geoplugin

import (
	"encoding/binary"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	maxminddb "github.com/oschwald/maxminddb-golang/v2"

	"github.com/evumi/berth/internal/agent/geoplugin/mmdbtest"
)

// refCityRecord is the struct the reflection decoder filled before cityRecord decoded itself.
type refCityRecord struct {
	City struct {
		Names struct {
			En string `maxminddb:"en"`
		} `maxminddb:"names"`
	} `maxminddb:"city"`
	Subdivisions []struct {
		Names struct {
			En string `maxminddb:"en"`
		} `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
	Location struct {
		Latitude  *float64 `maxminddb:"latitude"`
		Longitude *float64 `maxminddb:"longitude"`
	} `maxminddb:"location"`
}

// Hand-built records: the edge only needs four values, and the decoder must find them among
// whatever else a record holds, in any key order, and agree with reflection on what is damaged.
type enc struct{}

func (enc) str(s string) []byte { return append([]byte{0x40 | byte(len(s))}, s...) }
func (e enc) m(kv ...[]byte) []byte {
	out := []byte{0xe0 | byte(len(kv)/2)}
	for _, x := range kv {
		out = append(out, x...)
	}
	return out
}
func (enc) arr(items ...[]byte) []byte {
	out := []byte{byte(len(items)), 0x04}
	for _, x := range items {
		out = append(out, x...)
	}
	return out
}
func (enc) f64(v float64) []byte {
	return binary.BigEndian.AppendUint64([]byte{0x68}, math.Float64bits(v))
}
func (enc) f32(v float32) []byte {
	return binary.BigEndian.AppendUint32([]byte{0x04, 0x08}, math.Float32bits(v))
}
func (enc) u16(v byte) []byte { return []byte{0xa1, v} }

func TestCityRecordMatchesReflectionDecoder(t *testing.T) {
	var e enc
	names := func(pairs ...string) []byte {
		var kv [][]byte
		for i := 0; i < len(pairs); i += 2 {
			kv = append(kv, e.str(pairs[i]), e.str(pairs[i+1]))
		}
		return e.m(e.str("names"), e.m(kv...))
	}
	loc := func(kv ...[]byte) []byte { return e.m(kv...) }
	lat, lon := e.str("latitude"), e.str("longitude")
	for _, tc := range []struct {
		name   string
		record []byte
	}{
		{"all four", e.m(e.str("city"), names("en", "Zurich"), e.str("subdivisions"), e.arr(names("en", "Zurich")), e.str("location"), loc(lat, e.f64(47.37), lon, e.f64(8.54)))},
		{"other languages first", e.m(e.str("city"), names("de", "Zürich", "fr", "Zurich", "en", "Zurich"), e.str("subdivisions"), e.arr(names("de", "x", "en", "Canton")))},
		{"no en", e.m(e.str("city"), names("de", "Zürich"), e.str("location"), loc(lat, e.f64(1), lon, e.f64(2)))},
		{"two subdivisions: the first counts", e.m(e.str("subdivisions"), e.arr(names("en", "First"), names("en", "Second")))},
		{"empty subdivisions", e.m(e.str("city"), names("en", "Oslo"), e.str("subdivisions"), e.arr())},
		{"latitude only", e.m(e.str("city"), names("en", "Oslo"), e.str("location"), loc(lat, e.f64(59.9)))},
		{"longitude only", e.m(e.str("location"), loc(lon, e.f64(10.7)))},
		{"zero coordinates", e.m(e.str("location"), loc(lat, e.f64(0), lon, e.f64(0)))},
		{"extra keys around", e.m(e.str("continent"), e.m(e.str("code"), e.str("EU")), e.str("country"), e.m(e.str("iso_code"), e.str("NO")), e.str("city"), e.m(e.str("geoname_id"), e.u16(7), e.str("names"), e.m(e.str("en"), e.str("Oslo"))), e.str("location"), loc(e.str("accuracy_radius"), e.u16(5), lat, e.f64(59.9), lon, e.f64(10.7)), e.str("postal"), e.m(e.str("code"), e.str("0150")))},
		{"empty record", e.m()},
		{"city without names", e.m(e.str("city"), e.m(e.str("geoname_id"), e.u16(1)))},
		{"latitude as a string", e.m(e.str("location"), loc(lat, e.str("47.3"), lon, e.f64(8)))},
		{"city as a string", e.m(e.str("city"), e.str("Zurich"))},
		{"subdivisions as a map", e.m(e.str("subdivisions"), e.m())},
		{"names.en as a number", e.m(e.str("city"), e.m(e.str("names"), e.m(e.str("en"), e.u16(1))))},
		{"float32 latitude", e.m(e.str("location"), loc(lat, e.f32(1.5), lon, e.f64(8)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "city.mmdb")
			if err := os.WriteFile(path, mmdbtest.Build(tc.record, "DBIP-City-Lite", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)), 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := maxminddb.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ip := netip.MustParseAddr("8.8.8.8")
			var ref refCityRecord
			refErr := r.Lookup(ip).Decode(&ref)
			var got cityRecord
			gotErr := r.Lookup(ip).Decode(&got)
			if (refErr == nil) != (gotErr == nil) {
				t.Fatalf("reflection err %v, cursor err %v", refErr, gotErr)
			}
			if refErr != nil {
				return
			}
			wantRegion := ""
			if len(ref.Subdivisions) > 0 {
				wantRegion = ref.Subdivisions[0].Names.En
			}
			if got.city != ref.City.Names.En || got.region != wantRegion {
				t.Fatalf("city %q region %q, want %q %q", got.city, got.region, ref.City.Names.En, wantRegion)
			}
			if got.hasLat != (ref.Location.Latitude != nil) || got.hasLon != (ref.Location.Longitude != nil) {
				t.Fatalf("presence %v %v, want %v %v", got.hasLat, got.hasLon, ref.Location.Latitude != nil, ref.Location.Longitude != nil)
			}
			if ref.Location.Latitude != nil && got.lat != *ref.Location.Latitude || ref.Location.Longitude != nil && got.lon != *ref.Location.Longitude {
				t.Fatalf("coordinates %v %v", got.lat, got.lon)
			}
		})
	}
}
