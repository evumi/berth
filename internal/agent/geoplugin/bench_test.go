package geoplugin

import (
	"testing"

	"github.com/evumi/berth/internal/agent/geoplugin/mmdbtest"
)

// The per-request lookups. By default they run on the one-record fixtures; point
// BERTH_BENCH_COUNTRY_MMDB and/or BERTH_BENCH_CITY_MMDB at real db-ip files to measure those with
// a spread of real public IPv4 and IPv6 addresses (see mmdbtest.BenchFiles). The target for a
// request's country plus city lookups is under 5 µs on a 2 vCPU host (the edge benchmark,
// BenchmarkEdgeLocationHeaders, measures the whole header building).

func BenchmarkCountryLookup(b *testing.B) {
	country, city, addrs := mmdbtest.BenchFiles(b)
	m, err := OpenFiles(country, city)
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close()
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		m.Country(addrs[i%len(addrs)])
		i++
	}
}

func BenchmarkCityLookup(b *testing.B) {
	country, city, addrs := mmdbtest.BenchFiles(b)
	m, err := OpenFiles(country, city)
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close()
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		m.City(addrs[i%len(addrs)])
		i++
	}
}
