// Package mmdbtest builds tiny MaxMind DB files for tests and benchmarks: an IPv4 tree of one
// node whose two records point at one data record, so every IPv4 address gets the same answer.
// The real monthly archives are not in the repository, and nothing that uses these needs more.
package mmdbtest

import (
	"encoding/binary"
	"math"
	"time"
)

// Country is the smallest valid MaxMind DB, with the data record {"country": {"iso_code": country}}.
func Country(country string, built time.Time) []byte {
	str := func(s string) []byte { return append([]byte{0x40 | byte(len(s))}, s...) }
	var rec []byte
	rec = append(rec, 0xe1) // map, 1 entry
	rec = append(rec, str("country")...)
	rec = append(rec, 0xe1)
	rec = append(rec, str("iso_code")...)
	rec = append(rec, str(country)...)
	return Build(rec, "Test-Country", built)
}

// City is Country shaped like db-ip City Lite: one record for every address
// with a country, a city and a subdivision name, and coordinates. Empty names are left out.
func City(country, city, region string, lat, lon float64, built time.Time) []byte {
	str := func(s string) []byte {
		if len(s) > 28 {
			panic("test string too long for the one-byte length")
		}
		return append([]byte{0x40 | byte(len(s))}, s...)
	}
	entry := func(key string, value []byte) []byte { return append(str(key), value...) }
	mapOf := func(entries ...[]byte) []byte {
		out := []byte{0xe0 | byte(len(entries))}
		for _, e := range entries {
			out = append(out, e...)
		}
		return out
	}
	names := func(en string) []byte { return mapOf(entry("names", mapOf(entry("en", str(en))))) }
	double := func(v float64) []byte { return binary.BigEndian.AppendUint64([]byte{0x68}, math.Float64bits(v)) }
	entries := [][]byte{entry("country", mapOf(entry("iso_code", str(country))))}
	if city != "" {
		entries = append(entries, entry("city", names(city)))
	}
	if region != "" {
		entries = append(entries, entry("subdivisions", append([]byte{0x01, 0x04}, names(region)...))) // array of one
	}
	entries = append(entries, entry("location", mapOf(entry("latitude", double(lat)), entry("longitude", double(lon)))))
	return Build(mapOf(entries...), "DBIP-City-Lite", built)
}

// Build wraps one data record, the answer for every IPv4 address, in a complete database.
func Build(record []byte, databaseType string, built time.Time) []byte {
	str := func(s string) []byte { return append([]byte{0x40 | byte(len(s))}, s...) } // type 2, len < 29
	u16 := func(v byte) []byte { return []byte{0xa1, v} }                             // type 5, one byte
	var b []byte
	// Search tree: node_count 1, record_size 24. A record above node_count is a data pointer:
	// node_count + 16 + offset in the data section.
	b = append(b, 0, 0, 17, 0, 0, 17)
	b = append(b, make([]byte, 16)...) // separator
	b = append(b, record...)
	b = append(b, "\xab\xcd\xefMaxMind.com"...)
	b = append(b, 0xe9) // map, 9 entries
	b = append(b, str("binary_format_major_version")...)
	b = append(b, u16(2)...)
	b = append(b, str("binary_format_minor_version")...)
	b = append(b, 0xa0) // uint16 0
	b = append(b, str("build_epoch")...)
	b = append(b, 0x08, 0x02) // uint64 (extended type 9), 8 bytes
	b = binary.BigEndian.AppendUint64(b, uint64(built.Unix()))
	b = append(b, str("database_type")...)
	b = append(b, str(databaseType)...)
	b = append(b, str("description")...)
	b = append(b, 0xe1)
	b = append(b, str("en")...)
	b = append(b, str("test")...)
	b = append(b, str("ip_version")...)
	b = append(b, u16(4)...)
	b = append(b, str("languages")...)
	b = append(b, 0x01, 0x04) // array (extended type 11), 1 entry
	b = append(b, str("en")...)
	b = append(b, str("node_count")...)
	b = append(b, 0xc1, 1) // uint32
	b = append(b, str("record_size")...)
	b = append(b, u16(24)...)
	return b
}
