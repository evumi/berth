package geoplugin

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// namedPublisher serves files by full name ("dbip-city-lite-2027-02") and records what was asked
// for, so a test sees which dataset a node downloads.
type namedPublisher struct {
	t     *testing.T
	mu    sync.Mutex
	files map[string][]byte
	asked []string
}

func (p *namedPublisher) client() *http.Client {
	return &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		name, ok := strings.CutPrefix(r.URL.String(), datasetURL)
		name, ok2 := strings.CutSuffix(name, ".mmdb.gz")
		if !ok || !ok2 {
			p.t.Errorf("unexpected download URL %s", r.URL)
		}
		p.asked = append(p.asked, name)
		db, found := p.files[name]
		if !found {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(gzipBytes(p.t, db)))}, nil
	})}
}

func (p *namedPublisher) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}

func configured(t *testing.T, dir string, p *namedPublisher, enabled, city bool, revision string) *Manager {
	t.Helper()
	m := newManager(context.Background(), dir, p.client())
	t.Cleanup(m.Close)
	if err := m.Configure(enabled, city, core.GeoDatabaseVersion, revision); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	return m
}

var (
	google = netip.MustParseAddr("8.8.8.8")
	// zurich is City Lite's record for every address, and says AU on purpose: the country
	// database (NZ in these tests) must be the one that decides the country.
	zurich = testCityDatabase("AU", "Zürich", "Canton of Zürich", 47.3769, 8.5417, day("2027-02-01"))
)

func countryDB() []byte { return testDatabase("NZ", day("2027-02-01")) }

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "geoip"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, "download-") || strings.HasPrefix(n, "country-") || strings.HasPrefix(n, "city-") {
			out = append(out, n)
		}
	}
	return out
}

// City Lite is loaded in addition to the country database and answers only the location. Where
// the two disagree, the country comes from the country database.
func TestCityIsASecondDatabaseAndNeverDecidesTheCountry(t *testing.T) {
	setClock(t, "2027-02-10")
	p := &namedPublisher{t: t, files: map[string][]byte{"dbip-city-lite-2027-02": zurich, "dbip-country-lite-2027-02": countryDB()}}
	dir := t.TempDir()
	m := configured(t, dir, p, true, true, "rev")
	if got := p.requests(); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"dbip-city-lite-2027-02", "dbip-country-lite-2027-02"}) {
		t.Fatalf("asked for %v", got)
	}
	s := m.Status()
	want := core.GeoStatus{
		State: "ready", Version: core.GeoDatabaseVersion, Revision: "rev",
		Bytes: int64(len(countryDB())), Database: "dbip-country-lite-2027-02",
		City: true, CityDatabase: "dbip-city-lite-2027-02", CityBytes: int64(len(zurich)),
	}
	if s != want {
		t.Fatalf("status %+v, want %+v", s, want)
	}
	if !m.CityEnabled() || m.Database() != "dbip-country-lite-2027-02" || m.CityDatabase() != "dbip-city-lite-2027-02" {
		t.Fatalf("enabled %v database %q city database %q", m.CityEnabled(), m.Database(), m.CityDatabase())
	}
	for _, tc := range []struct {
		name string
		ip   netip.Addr
		ok   bool
	}{
		{"public", google, true},
		{"mapped IPv4", netip.MustParseAddr("::ffff:8.8.8.8"), true},
		{"private", netip.MustParseAddr("10.1.2.3"), false},
		{"loopback", netip.MustParseAddr("127.0.0.1"), false},
		{"invalid", netip.Addr{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, ok := m.City(tc.ip)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.ok, loc)
			}
			if ok && (loc.City != "Zürich" || loc.Region != "Canton of Zürich" || !loc.HasCoords || loc.Lat != 47.3769 || loc.Lon != 8.5417) {
				t.Fatalf("location %+v", loc)
			}
		})
	}
	if got := m.Country(google); got != "NZ" {
		t.Fatalf("country %q: City Lite says AU and must not decide it", got)
	}
	if got := leftovers(t, dir); len(got) != 0 {
		t.Fatalf("temp files left: %v", got)
	}
}

func TestCityPartialRecords(t *testing.T) {
	setClock(t, "2027-02-10")
	p := &namedPublisher{t: t, files: map[string][]byte{"dbip-city-lite-2027-02": testCityDatabase("DE", "", "Bavaria", 48.1, 11.6, day("2027-02-01"))}}
	m := configured(t, t.TempDir(), p, false, true, "rev")
	loc, ok := m.City(google)
	if !ok || loc.City != "" || loc.Region != "Bavaria" || !loc.HasCoords {
		t.Fatalf("%+v %v", loc, ok)
	}
}

// City headers without geographic routing load City Lite alone: no country database is
// downloaded, so the country header stays as absent as it was before city support.
func TestCityWithoutRoutingLoadsNoCountryDatabase(t *testing.T) {
	setClock(t, "2027-02-10")
	p := &namedPublisher{t: t, files: map[string][]byte{"dbip-city-lite-2027-02": zurich, "dbip-country-lite-2027-02": countryDB()}}
	m := configured(t, t.TempDir(), p, false, true, "rev")
	if got := p.requests(); !slices.Equal(got, []string{"dbip-city-lite-2027-02"}) {
		t.Fatalf("asked for %v", got)
	}
	if s := m.Status(); s.State != "ready" || !s.City || s.Database != "dbip-city-lite-2027-02" || s.CityDatabase != "dbip-city-lite-2027-02" || s.Bytes != int64(len(zurich)) {
		t.Fatalf("status %+v", s)
	}
	if got := m.Country(google); got != "" {
		t.Fatalf("country %q without the country database", got)
	}
	if loc, ok := m.City(google); !ok || loc.City != "Zürich" {
		t.Fatalf("%+v %v", loc, ok)
	}
}

// The setting is off by default: no city download, no city answers, no 130 MB file.
func TestCityOffByDefault(t *testing.T) {
	setClock(t, "2027-02-10")
	p := &namedPublisher{t: t, files: map[string][]byte{"dbip-city-lite-2027-02": zurich, "dbip-country-lite-2027-02": countryDB()}}
	dir := t.TempDir()
	m := configured(t, dir, p, true, false, "rev")
	if got := p.requests(); !slices.Equal(got, []string{"dbip-country-lite-2027-02"}) {
		t.Fatalf("asked for %v", got)
	}
	if s := m.Status(); s.State != "ready" || s.City || s.CityDatabase != "" || s.Database != "dbip-country-lite-2027-02" {
		t.Fatalf("status %+v", s)
	}
	if loc, ok := m.City(google); ok || m.CityEnabled() {
		t.Fatalf("answered %+v without the setting", loc)
	}
	if m.Country(google) != "NZ" {
		t.Fatal("country lookup")
	}
	off := newManager(context.Background(), t.TempDir(), p.client())
	t.Cleanup(off.Close)
	if err := off.Configure(false, false, "", "rev"); err != nil {
		t.Fatal(err)
	}
	if off.CityEnabled() || off.Status().State != "disabled" {
		t.Fatalf("%+v", off.Status())
	}
}

// A country database passed off as City Lite, or any file that fails verification, is refused
// and leaves nothing behind.
func TestCityRefusesWrongDatabases(t *testing.T) {
	setClock(t, "2027-02-10")
	for name, db := range map[string][]byte{
		"country database":            countryDB(),
		"older than the pinned month": testCityDatabase("NZ", "Auckland", "", -36.85, 174.76, day("2020-01-01")),
		"built in the future":         testCityDatabase("NZ", "Auckland", "", -36.85, 174.76, day("2027-03-01")),
		"not a database":              []byte("not a database"),
	} {
		t.Run(name, func(t *testing.T) {
			p := &namedPublisher{t: t, files: map[string][]byte{"dbip-city-lite-2027-02": db}}
			dir := t.TempDir()
			m := configured(t, dir, p, false, true, "rev")
			if s := m.Status(); s.State != "failed" || m.Database() != "" || s.City {
				t.Fatalf("status %+v serving %q", s, m.Database())
			}
			if got := leftovers(t, dir); len(got) != 0 {
				t.Fatalf("temp files left: %v", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "geoip", "dbip-city-lite-2027-02.mmdb")); !os.IsNotExist(err) {
				t.Fatalf("a refused database was kept: %v", err)
			}
		})
	}
}

// Turning city on never touches the country database: it keeps answering while City Lite
// downloads, and when City Lite cannot be had. A failed download is reported and retried on its
// own backoff. Turning city off removes only the large file.
func TestCitySwitchingKeepsTheCountryDatabaseServing(t *testing.T) {
	setClock(t, "2027-02-10")
	p := &namedPublisher{t: t, files: map[string][]byte{"dbip-country-lite-2027-02": countryDB()}}
	dir := t.TempDir()
	m := configured(t, dir, p, true, false, "rev")
	if m.Country(google) != "NZ" {
		t.Fatal("country lookup")
	}
	countryFile := filepath.Join(dir, "geoip", "dbip-country-lite-2027-02.mmdb")

	// City Lite is not published: the country database keeps answering, the failure is reported.
	if err := m.Configure(true, true, core.GeoDatabaseVersion, "rev"); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	if s := m.Status(); s.State != "ready" || s.City || s.Database != "dbip-country-lite-2027-02" || !strings.Contains(s.Error, "city database download failed (http_status)") {
		t.Fatalf("failed switch: %+v", s)
	}
	if m.Country(google) != "NZ" {
		t.Fatal("the country database stopped answering")
	}
	if _, ok := m.City(google); ok {
		t.Fatal("city answered without City Lite")
	}
	before := len(p.requests())
	// A resend inside the backoff window downloads nothing, and leaves the country database be.
	if err := m.Configure(true, true, core.GeoDatabaseVersion, "rev"); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	if got := len(p.requests()); got != before {
		t.Fatalf("%d requests inside the backoff window", got-before)
	}

	// Once the backoff is over, the next resend loads City Lite beside the country database.
	p.mu.Lock()
	p.files["dbip-city-lite-2027-02"] = zurich
	p.mu.Unlock()
	m.mu.Lock()
	m.city.retryAfter = day("2000-01-01")
	m.mu.Unlock()
	if err := m.Configure(true, true, core.GeoDatabaseVersion, "rev"); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	if s := m.Status(); s.State != "ready" || !s.City || s.Database != "dbip-country-lite-2027-02" || s.CityDatabase != "dbip-city-lite-2027-02" || s.Error != "" {
		t.Fatalf("city loaded: %+v", s)
	}
	if loc, ok := m.City(google); !ok || loc.City != "Zürich" {
		t.Fatalf("%+v %v", loc, ok)
	}
	if m.Country(google) != "NZ" {
		t.Fatal("city changed the country")
	}
	cityFile := filepath.Join(dir, "geoip", "dbip-city-lite-2027-02.mmdb")
	if _, err := os.Stat(cityFile); err != nil {
		t.Fatal(err)
	}

	// A restart brings both back from the saved setting and the cached files.
	m.Close()
	p.mu.Lock()
	p.files = nil
	p.mu.Unlock()
	restored := newManager(context.Background(), dir, p.client())
	defer restored.Close()
	restored.wg.Wait()
	if s := restored.Status(); s.State != "ready" || !s.City || !restored.CityEnabled() || s.Database != "dbip-country-lite-2027-02" {
		t.Fatalf("restored: %+v", s)
	}

	// City off: only the city file goes; the country database keeps serving without a gap.
	if err := restored.Configure(true, false, core.GeoDatabaseVersion, "rev"); err != nil {
		t.Fatal(err)
	}
	restored.wg.Wait()
	if _, err := os.Stat(cityFile); !os.IsNotExist(err) {
		t.Fatalf("the city file was kept: %v", err)
	}
	if _, err := os.Stat(countryFile); err != nil {
		t.Fatalf("the country file went with the city one: %v", err)
	}
	if s := restored.Status(); s.State != "ready" || s.City || s.CityDatabase != "" || s.CityBytes != 0 || s.Database != "dbip-country-lite-2027-02" || s.Error != "" {
		t.Fatalf("back to country only: %+v", s)
	}
	if _, ok := restored.City(google); ok || restored.CityEnabled() {
		t.Fatal("city answered after it was turned off")
	}
	if restored.Country(google) != "NZ" {
		t.Fatal("country lookup after turning city off")
	}
}

// Routing off while city stays on drops the country database and keeps City Lite.
func TestCountryOffKeepsCityServing(t *testing.T) {
	setClock(t, "2027-02-10")
	p := &namedPublisher{t: t, files: map[string][]byte{"dbip-city-lite-2027-02": zurich, "dbip-country-lite-2027-02": countryDB()}}
	m := configured(t, t.TempDir(), p, true, true, "rev")
	if err := m.Configure(false, true, core.GeoDatabaseVersion, "rev2"); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	if s := m.Status(); s.State != "ready" || !s.City || s.Revision != "rev2" || s.Database != "dbip-city-lite-2027-02" {
		t.Fatalf("%+v", s)
	}
	if m.Country(google) != "" {
		t.Fatal("country answered with routing off")
	}
	if _, ok := m.City(google); !ok {
		t.Fatal("city stopped answering")
	}
}

// Stale temp files of a killed city download are swept at start, like the country ones.
func TestCitySweepsStaleTempFiles(t *testing.T) {
	dir := t.TempDir()
	geoDir := filepath.Join(dir, "geoip")
	if err := os.MkdirAll(geoDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"city-abc.mmdb", "download-xyz.gz"} {
		if err := os.WriteFile(filepath.Join(geoDir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m := New(context.Background(), dir)
	defer m.Close()
	if got := leftovers(t, dir); len(got) != 0 {
		t.Fatalf("not swept: %v", got)
	}
}
