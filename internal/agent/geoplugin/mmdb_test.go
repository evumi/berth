package geoplugin

import (
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	maxminddb "github.com/oschwald/maxminddb-golang/v2"
)

// testDatabase builds the smallest valid MaxMind DB: an IPv4 tree of one node whose two
// records both point at one data record, {"country": {"iso_code": country}}. The real
// monthly archives are not in the repository, and nothing here needs more than one answer.
func testDatabase(country string, built time.Time) []byte {
	str := func(s string) []byte { return append([]byte{0x40 | byte(len(s))}, s...) } // type 2, len < 29
	u16 := func(v byte) []byte { return []byte{0xa1, v} }                             // type 5, one byte
	var b []byte
	// Search tree: node_count 1, record_size 24. A record above node_count is a data pointer:
	// node_count + 16 + offset in the data section.
	b = append(b, 0, 0, 17, 0, 0, 17)
	b = append(b, make([]byte, 16)...) // separator
	b = append(b, 0xe1)                // map, 1 entry
	b = append(b, str("country")...)
	b = append(b, 0xe1)
	b = append(b, str("iso_code")...)
	b = append(b, str(country)...)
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
	b = append(b, str("Test-Country")...)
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

func TestTestDatabaseIsValid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.mmdb")
	if err := os.WriteFile(path, testDatabase("NZ", time.Unix(1_800_000_000, 0)), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := maxminddb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.Verify(); err != nil {
		t.Fatal(err)
	}
	var country string
	if err := r.Lookup(netip.MustParseAddr("8.8.8.8")).DecodePath(&country, "country", "iso_code"); err != nil || country != "NZ" {
		t.Fatalf("lookup: %q %v", country, err)
	}
	if r.Metadata.BuildEpoch != 1_800_000_000 {
		t.Fatal(r.Metadata.BuildEpoch)
	}
}
