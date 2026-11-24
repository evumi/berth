package geoplugin

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/geoplugin/mmdbtest"
	maxminddb "github.com/oschwald/maxminddb-golang/v2"
)

func testDatabase(country string, built time.Time) []byte { return mmdbtest.Country(country, built) }

func testCityDatabase(country, city, region string, lat, lon float64, built time.Time) []byte {
	return mmdbtest.City(country, city, region, lat, lon, built)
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
