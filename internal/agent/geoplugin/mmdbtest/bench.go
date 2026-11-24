package mmdbtest

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Environment variables that point the benchmarks at real db-ip files (Country Lite, City Lite)
// instead of the one-record fixtures.
const (
	EnvCountry = "BERTH_BENCH_COUNTRY_MMDB"
	EnvCity    = "BERTH_BENCH_CITY_MMDB"
)

// publicAddrs is a spread of well-known public addresses (public DNS resolvers, root servers,
// and addresses in big cloud and CDN ranges), IPv4 and IPv6, to look up in a real database.
// Nothing here is private data.
var publicAddrs = []string{
	// IPv4: public resolvers
	"8.8.8.8", "8.8.4.4", "1.1.1.1", "1.0.0.1", "9.9.9.9", "149.112.112.112", "208.67.222.222",
	"208.67.220.220", "94.140.14.14", "76.76.2.0", "185.228.168.9", "77.88.8.8", "114.114.114.114",
	"223.5.5.5", "119.29.29.29", "180.76.76.76", "4.2.2.1", "64.6.64.6", "156.154.70.1",
	"91.239.100.100", "84.200.69.80", "195.46.39.39", "209.244.0.3",
	// IPv4: clouds, CDNs, root servers
	"3.5.140.2", "52.95.110.1", "54.239.28.85", "13.107.42.14", "20.190.151.1", "40.126.0.1",
	"104.16.0.1", "172.217.14.206", "142.250.80.46", "151.101.1.69", "157.240.22.35",
	"17.253.144.10", "23.32.0.1", "140.82.112.3", "185.199.108.153", "198.41.0.4", "192.5.5.241",
	"202.12.27.33", "199.7.83.42",
	// IPv6
	"2001:4860:4860::8888", "2001:4860:4860::8844", "2606:4700:4700::1111", "2606:4700:4700::1001",
	"2620:fe::fe", "2620:119:35::35", "2a00:1450:4009:81f::200e", "2600:1f18:243e:3a00::1",
	"2a03:2880:f12f:83:face:b00c:0:25de", "2a04:4e42::81", "2001:500:2::c", "2001:503:ba3e::2:30",
	"2400:3200::1", "2606:4700::6810:84e5", "2620:0:ccc::2",
}

// BenchFiles returns the database files a benchmark opens and the addresses it looks up. A path
// from the environment is used as given; otherwise a one-record fixture is written under
// tb.TempDir(). With fixtures only (they hold IPv4 data), the addresses are the IPv4 ones.
func BenchFiles(tb testing.TB) (country, city string, addrs []netip.Addr) {
	tb.Helper()
	country, city = os.Getenv(EnvCountry), os.Getenv(EnvCity)
	real := country != "" || city != ""
	built := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	write := func(name string, db []byte) string {
		p := filepath.Join(tb.TempDir(), name)
		if err := os.WriteFile(p, db, 0o600); err != nil {
			tb.Fatal(err)
		}
		return p
	}
	if country == "" {
		country = write("country.mmdb", Country("NZ", built))
	}
	if city == "" {
		city = write("city.mmdb", City("AU", "Zürich", "Canton of Zürich", 47.3769, 8.5417, built))
	}
	for _, s := range publicAddrs {
		a := netip.MustParseAddr(s)
		if real || a.Is4() {
			addrs = append(addrs, a)
		}
	}
	return country, city, addrs
}

// PublicAddrs is the full address spread, IPv4 and IPv6.
func PublicAddrs() []netip.Addr {
	out := make([]netip.Addr, len(publicAddrs))
	for i, s := range publicAddrs {
		out[i] = netip.MustParseAddr(s)
	}
	return out
}
