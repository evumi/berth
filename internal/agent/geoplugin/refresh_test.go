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
	"time"

	"github.com/evumi/berth/internal/core"
)

// The tests run in the pinned month unless they set the clock themselves, so that they do not
// start asking for other months when the calendar moves on.
func TestMain(m *testing.M) {
	pinned, _ := time.Parse("2006-01", pinnedMonth)
	now = func() time.Time { return pinned.AddDate(0, 0, 14) }
	os.Exit(m.Run())
}

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *testClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = at
}

func setClock(t *testing.T, at string) *testClock {
	t.Helper()
	c := &testClock{at: day(at)}
	old := now
	now = c.now
	t.Cleanup(func() { now = old })
	return c
}

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

// publisher stands in for the download host: the months it has, by name, and what it was asked.
type publisher struct {
	t      *testing.T
	mu     sync.Mutex
	months map[string][]byte // month -> expanded database
	status int               // answer everything with this status when set
	asked  []string
}

func (p *publisher) client() *http.Client {
	return &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		month := strings.TrimSuffix(strings.TrimPrefix(r.URL.String(), datasetURL+datasetPrefix), ".mmdb.gz")
		if r.URL.String() != databaseURL(month) {
			p.t.Errorf("unexpected download URL %s", r.URL)
		}
		p.asked = append(p.asked, month)
		if p.status != 0 {
			return &http.Response{StatusCode: p.status, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		db, ok := p.months[month]
		if !ok {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(gzipBytes(p.t, db)))}, nil
	})}
}
func (p *publisher) set(status int, months map[string][]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status, p.months, p.asked = status, months, nil
}
func (p *publisher) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}

func enabled(t *testing.T, dir string, p *publisher) *Manager {
	t.Helper()
	m := newManager(context.Background(), dir, p.client())
	t.Cleanup(m.Close)
	if err := m.Set(true, core.GeoDatabaseVersion, "rev"); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	return m
}

func wantServing(t *testing.T, m *Manager, month, country string) {
	t.Helper()
	if s := m.Status(); s.State != "ready" || s.Version != core.GeoDatabaseVersion || s.Revision != "rev" {
		t.Fatalf("status %+v", s)
	}
	if got := m.Database(); got != datasetPrefix+month {
		t.Fatalf("serving %q, want %s", got, datasetPrefix+month)
	}
	if got := m.Country(netip.MustParseAddr("8.8.8.8")); got != country {
		t.Fatalf("lookup answered %q, want %q", got, country)
	}
}

// The download address named one month, 2026-11, for good: a node enabled in a later month
// asked for that file for ever, got nothing once the publisher dropped it, and one that had it
// never saw newer data. The month is the current one.
func TestGeoServesTheCurrentMonth(t *testing.T) {
	setClock(t, "2027-02-10")
	p := &publisher{t: t, months: map[string][]byte{"2027-02": testDatabase("NZ", day("2027-02-01"))}}
	dir := t.TempDir()
	m := enabled(t, dir, p)
	wantServing(t, m, "2027-02", "NZ")
	if got := p.requests(); !slices.Equal(got, []string{"2027-02"}) {
		t.Fatalf("asked for %v", got)
	}
	if databaseURL("2027-02") != "https://download.db-ip.com/free/dbip-country-lite-2027-02.mmdb.gz" || databaseURL(pinnedMonth) != core.GeoDatabaseURL {
		t.Fatalf("download addresses: %s, %s", databaseURL("2027-02"), databaseURL(pinnedMonth))
	}
	if _, err := os.Stat(filepath.Join(dir, "geoip", "dbip-country-lite-2027-02.mmdb")); err != nil {
		t.Fatal(err)
	}
}

// A month's file appears some days into the month, so the month before is next; a node with
// nothing ends with the pinned month, which is still checked against its checksums.
func TestGeoFallsBackToEarlierMonths(t *testing.T) {
	setClock(t, "2027-02-01")
	t.Run("previous month", func(t *testing.T) {
		p := &publisher{t: t, months: map[string][]byte{"2027-01": testDatabase("FR", day("2027-01-01"))}}
		m := enabled(t, t.TempDir(), p)
		wantServing(t, m, "2027-01", "FR")
		if got := p.requests(); !slices.Equal(got, []string{"2027-02", "2027-01"}) {
			t.Fatalf("asked for %v", got)
		}
	})
	t.Run("pinned month", func(t *testing.T) {
		db := testDatabase("DE", day("2026-11-01"))
		swapChecksums(t, sha256Hex(db), sha256Hex(gzipBytes(t, db)))
		p := &publisher{t: t, months: map[string][]byte{pinnedMonth: db}}
		m := enabled(t, t.TempDir(), p)
		wantServing(t, m, pinnedMonth, "DE")
		if got := p.requests(); !slices.Equal(got, []string{"2027-02", "2027-01", pinnedMonth}) {
			t.Fatalf("asked for %v", got)
		}
	})
	t.Run("pinned month without its checksum", func(t *testing.T) {
		// A valid database is not enough for the pinned month.
		p := &publisher{t: t, months: map[string][]byte{pinnedMonth: testDatabase("DE", day("2026-11-01"))}}
		m := enabled(t, t.TempDir(), p)
		// The report is the last resort's failure, not the 404 of a month not yet published.
		if s := m.Status(); s.State != "failed" || s.Error != classMessages["checksum"] || m.Database() != "" {
			t.Fatalf("status %+v serving %q", s, m.Database())
		}
	})
	t.Run("nothing", func(t *testing.T) {
		p := &publisher{t: t}
		m := enabled(t, t.TempDir(), p)
		if s := m.Status(); s.State != "failed" || s.Error != classMessages["http_status"] {
			t.Fatalf("status %+v", s)
		}
	})
}

// A month without a pinned checksum must at least be a country database built no earlier than
// the pinned one and not in the future.
func TestGeoRefusesImplausibleDatabases(t *testing.T) {
	setClock(t, "2027-02-10")
	for name, db := range map[string][]byte{
		"older than the pinned month": testDatabase("NZ", day("2020-01-01")),
		"built in the future":         testDatabase("NZ", day("2027-03-01")),
		"no country":                  testDatabase("", day("2027-02-01")),
		"not a database":              []byte("not a database"),
	} {
		t.Run(name, func(t *testing.T) {
			p := &publisher{t: t, months: map[string][]byte{"2027-02": db, "2027-01": testDatabase("FR", day("2027-01-01"))}}
			m := enabled(t, t.TempDir(), p)
			wantServing(t, m, "2027-01", "FR") // the refused month is passed over
		})
	}
}

// A failed update keeps the loaded database and reports it; the next attempt is a day later.
func TestGeoFailedUpdateKeepsTheLoadedDatabase(t *testing.T) {
	clock := setClock(t, "2027-01-20")
	p := &publisher{t: t, months: map[string][]byte{"2027-01": testDatabase("FR", day("2027-01-01"))}}
	dir := t.TempDir()
	m := enabled(t, dir, p)
	wantServing(t, m, "2027-01", "FR")
	old := filepath.Join(dir, "geoip", "dbip-country-lite-2027-01.mmdb")

	// Nothing to do while the node has the current month.
	p.set(500, nil)
	m.refresh()
	m.wg.Wait()
	if got := p.requests(); len(got) != 0 {
		t.Fatalf("asked for %v while serving the current month", got)
	}

	// Two months on, the publisher is down.
	clock.set(day("2027-03-05"))
	m.refresh()
	m.wg.Wait()
	wantServing(t, m, "2027-01", "FR")
	if got := p.requests(); !slices.Equal(got, []string{"2027-03", "2027-02"}) {
		t.Fatalf("asked for %v", got)
	}
	if s := m.Status(); s.Error != "GeoIP database update failed (http_status); still serving dbip-country-lite-2027-01" {
		t.Fatalf("the failed update is not reported: %+v", s)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("the loaded database's file: %v", err)
	}
	// Not again within the day, however often the loop looks.
	p.set(500, nil)
	m.refresh()
	m.wg.Wait()
	if got := p.requests(); len(got) != 0 {
		t.Fatalf("asked again for %v inside a day", got)
	}
	// A new revision from the panel keeps the report (and the database).
	for _, revision := range []string{"rev-2", "rev"} {
		if err := m.Set(true, core.GeoDatabaseVersion, revision); err != nil {
			t.Fatal(err)
		}
		if s := m.Status(); s.State != "ready" || s.Revision != revision || s.Error == "" {
			t.Fatalf("%+v", s)
		}
	}

	// The next day the publisher is back with the current month.
	clock.set(day("2027-03-06").Add(time.Hour))
	p.set(0, map[string][]byte{"2027-03": testDatabase("NZ", day("2027-03-01"))})
	m.refresh()
	m.wg.Wait()
	wantServing(t, m, "2027-03", "NZ")
	if s := m.Status(); s.Error != "" {
		t.Fatalf("the report outlived the update: %+v", s)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the replaced month's file was kept: %v", err)
	}
}

// One month behind because the publisher has not released the current month yet is the normal
// start of a month: the node keeps serving, with nothing to report.
func TestGeoOneMonthBehindIsNotAnError(t *testing.T) {
	clock := setClock(t, "2027-01-20")
	p := &publisher{t: t, months: map[string][]byte{"2027-01": testDatabase("FR", day("2027-01-01"))}}
	m := enabled(t, t.TempDir(), p)
	clock.set(day("2027-02-01"))
	m.refresh()
	m.wg.Wait()
	wantServing(t, m, "2027-01", "FR")
	if got := p.requests(); !slices.Equal(got, []string{"2027-01", "2027-02"}) {
		t.Fatalf("asked for %v", got)
	}
	if s := m.Status(); s.Error != "" {
		t.Fatalf("%+v", s)
	}
}

// A restarted node serves the database it has on disk without waiting for the publisher, and
// only then looks for a newer month.
func TestGeoRestartServesTheCachedDatabase(t *testing.T) {
	clock := setClock(t, "2027-01-20")
	p := &publisher{t: t, months: map[string][]byte{"2027-01": testDatabase("FR", day("2027-01-01"))}}
	dir := t.TempDir()
	first := newManager(context.Background(), dir, p.client())
	if err := first.Set(true, core.GeoDatabaseVersion, "rev"); err != nil {
		t.Fatal(err)
	}
	first.wg.Wait()
	first.Close()

	clock.set(day("2027-02-02"))
	p.set(503, nil)
	m := newManager(context.Background(), dir, p.client())
	defer m.Close()
	m.wg.Wait()
	wantServing(t, m, "2027-01", "FR")
	if got := p.requests(); !slices.Equal(got, []string{"2027-02"}) {
		t.Fatalf("asked for %v", got)
	}
}

func TestGeoCandidateMonths(t *testing.T) {
	for _, tt := range []struct {
		current, have string
		want          []string
	}{
		{pinnedMonth, "", []string{pinnedMonth}},
		{pinnedMonth, pinnedMonth, nil},
		{"2026-12", "", []string{"2026-12", pinnedMonth}},
		{"2026-12", pinnedMonth, []string{"2026-12"}},
		{"2027-01", "", []string{"2027-01", "2026-12", pinnedMonth}},
		{"2027-01", "2026-12", []string{"2027-01"}},
		{"2027-03", "2027-01", []string{"2027-03", "2027-02"}},
		{"2027-03", "2027-03", nil},
		{"2026-01", "", []string{pinnedMonth}}, // a clock behind the pinned month
		{"2026-01", pinnedMonth, nil},
		{"2027-01", "2027-02", nil}, // a clock that went back
	} {
		if got := candidates(tt.current, tt.have); !slices.Equal(got, tt.want) {
			t.Errorf("candidates(%s, %q) = %v, want %v", tt.current, tt.have, got, tt.want)
		}
	}
}
