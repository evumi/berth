// Package geoplugin loads the optional country database into the ingress process, and, when the
// platform turns city headers on, db-ip City Lite beside it as a second, independent database.
// The country always comes from the country database; City Lite answers only city, region and
// coordinates.
package geoplugin

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	maxminddb "github.com/oschwald/maxminddb-golang/v2"
	"github.com/oschwald/maxminddb-golang/v2/mmdbdata"
)

// rawSHA256 and archiveSHA256 are vars, not consts, only so a test can point them at a tiny
// synthetic archive instead of needing the real multi-MiB pinned file (BERTH_GEO_TEST_DB_GZ).
// Production never reassigns them: they start at the real pinned values.
var rawSHA256 = "145ce5dfb812d8de28547e6289bb5c5f8b3df2f1dea21d324d5b575e0431311f"
var archiveSHA256 = core.GeoDatabaseSHA256

const maxBytes = 32 << 20

// dataset is one of db-ip's monthly free databases. The country one is pinned to a checksum for
// pinnedMonth; City Lite (about 130 MB unpacked) has none and is checked by structure. Each has
// its own download, verification, refresh, backoff and status (slot).
type dataset struct {
	prefix string
	limit  int64 // for the archive and for the expanded file
	city   bool
	// tempPrefix names the expanded file while it downloads (sweepStaleTemp removes leftovers).
	tempPrefix string
}

var (
	countryData = dataset{prefix: "dbip-country-lite-", limit: maxBytes, tempPrefix: "country-"}
	cityData    = dataset{prefix: core.GeoCityDatabasePrefix, limit: 256 << 20, city: true, tempPrefix: "city-"}
)

// The dataset is published monthly, as <datasetPrefix>YYYY-MM under datasetURL. The agent
// serves the newest month it could fetch, never one before pinnedMonth: the month of
// core.GeoDatabaseVersion, the only one whose archive and file are checked against checksums
// built into the release. Later months have no checksum to check against (the publisher
// offers none); they come from the same fixed HTTPS host, without redirects, and must be a
// valid country database built no earlier than the pinned one (plausible).
const (
	datasetPrefix = "dbip-country-lite-"
	datasetURL    = "https://download.db-ip.com/free/"
	// refreshEvery is how often a node behind the current month asks for a newer one.
	refreshEvery = 24 * time.Hour
)

var pinnedMonth = strings.TrimPrefix(core.GeoDatabaseVersion, datasetPrefix)

// now is the clock that decides the current month. A var only so tests can set it.
var now = time.Now

func monthOf(t time.Time) string { return t.UTC().Format("2006-01") }

// prevMonth is the month before month ("2027-01" -> "2026-12"); "" when month is not one.
func prevMonth(month string) string {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return ""
	}
	return t.AddDate(0, -1, 0).Format("2006-01")
}

func databaseURL(month string) string { return countryData.url(month) }

func (d dataset) url(month string) string { return datasetURL + d.prefix + month + ".mmdb.gz" }

// candidates lists the months worth downloading, newest first: the current month and the one
// before it (a month's file appears some days into it), when newer than the database the node
// has (have, "" for none) and not before the pinned month. A node with nothing ends with the
// pinned month, which is always acceptable and the only one checked by checksum.
func candidates(current, have string) []string {
	var months []string
	for _, month := range []string{current, prevMonth(current)} {
		if month >= pinnedMonth && month > have {
			months = append(months, month)
		}
	}
	if have == "" && !slices.Contains(months, pinnedMonth) {
		months = append(months, pinnedMonth)
	}
	return months
}

// Sentinels classify a failed load without putting the error's own text (which never contains
// a token, but might otherwise carry request/filesystem detail) into logs or CommandResult.
var (
	errHTTPStatus       = errors.New("unexpected HTTP response downloading GeoIP data")
	errSizeExceeded     = errors.New("GeoIP data exceeded the size limit")
	errChecksumMismatch = errors.New("GeoIP data failed its checksum check")
	errVerifyFailed     = errors.New("GeoIP database failed verification")
)

// classifyLoadError buckets a failed load into one of a fixed set of classes, so an operator
// (and a slog warning) can tell "upstream is down" from "our pin is stale" from "disk is full"
// without the log carrying the error's own free-form text.
func classifyLoadError(err error) string {
	if err == nil {
		return ""
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "dns"
	}
	var certVerify *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var certInvalid x509.CertificateInvalidError
	var recordErr tls.RecordHeaderError
	if errors.As(err, &certVerify) || errors.As(err, &hostErr) || errors.As(err, &authErr) || errors.As(err, &certInvalid) || errors.As(err, &recordErr) {
		return "tls"
	}
	switch {
	case errors.Is(err, errHTTPStatus):
		return "http_status"
	case errors.Is(err, errSizeExceeded):
		return "size"
	case errors.Is(err, errChecksumMismatch):
		return "checksum"
	case errors.Is(err, errVerifyFailed):
		return "verify"
	}
	return "io"
}

var classMessages = map[string]string{
	"dns":         "GeoIP download failed (DNS lookup); retry installation",
	"tls":         "GeoIP download failed (TLS); retry installation",
	"http_status": "GeoIP download failed (unexpected HTTP response); retry installation",
	"size":        "GeoIP data exceeded the size limit; retry installation",
	"checksum":    "GeoIP data failed its checksum check; retry installation",
	"verify":      "GeoIP database failed verification; retry installation",
	"io":          "GeoIP download failed (I/O error); retry installation",
}

// slot is one dataset's state: its reader, download, refresh and retry backoff. The country and
// the city slot never touch each other, so City Lite coming and going leaves the country
// database serving exactly as before.
type slot struct {
	ds       dataset
	want     bool // the platform wants this dataset
	reader   *maxminddb.Reader
	month    string    // of reader ("2026-11"), "" without one
	size     int64     // of reader's file
	loadedAt time.Time // when reader was loaded
	// state is what a slot without a reader is doing: downloading, verifying or failed.
	state string
	// class is why state is failed. behind is the note of a slot that serves an older month
	// than the current one because an update failed.
	class, behind string
	// updating: a download of a newer month is running (the generation whose it is; 0: none).
	// refreshAfter: when the next one may start (refreshEvery after the last).
	updating     uint64
	refreshAfter time.Time
	cancel       context.CancelFunc
	generation   uint64
	// Backoff for repeated failed loads of the same version: 1 minute doubling to a 1 hour
	// cap, so a broken download (404, checksum drift, blocked egress) does not retry a full
	// fetch every time the panel resends SetGeoIP (georouting.Manager.sync, 1/min).
	backoffVersion string
	failStreak     int
	retryAfter     time.Time
}

// phase is the slot's state as the node status names it.
func (s *slot) phase() string {
	if s.reader != nil {
		return "ready"
	}
	return s.state
}

// name is the monthly release the slot serves ("dbip-country-lite-2026-12"), "" without one.
func (s *slot) name() string {
	if s.reader == nil {
		return ""
	}
	return s.ds.prefix + s.month
}

// close drops the reader and everything that described it. Callers hold m.mu for writing, so
// no lookup is using the reader.
func (s *slot) close() {
	if s.reader != nil {
		_ = s.reader.Close()
	}
	s.reader, s.month, s.size, s.loadedAt = nil, "", 0, time.Time{}
	s.state, s.class, s.behind = "", "", ""
}

type Manager struct {
	mu      sync.RWMutex
	ctx     context.Context
	dir     string
	client  *http.Client
	log     *slog.Logger
	country slot
	city    slot
	// revision is the activation the panel last asked for; cityOn mirrors city.want so the
	// edge asks whether city headers are on without taking the lock.
	revision string
	cityOn   atomic.Bool
	stop     chan struct{}
	loopDone chan struct{} // closed when the refresh loop has ended
	closed   bool
	wg       sync.WaitGroup
}

func New(ctx context.Context, dir string) *Manager {
	return newManager(ctx, dir, &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
}

// newManager is New with the HTTP client given: a restored node starts loading at once, so a
// test's client has to be there from the start.
func newManager(ctx context.Context, dir string, client *http.Client) *Manager {
	m := &Manager{ctx: ctx, dir: filepath.Join(dir, "geoip"), client: client, log: slog.Default(), country: slot{ds: countryData}, city: slot{ds: cityData}, stop: make(chan struct{}), loopDone: make(chan struct{})}
	sweepStaleTemp(m.dir)
	go m.refreshLoop()
	if b, err := os.ReadFile(filepath.Join(m.dir, "enabled")); err == nil {
		var saved struct {
			Enabled  bool
			Revision string
			City     bool
		}
		if json.Unmarshal(b, &saved) == nil && (saved.Enabled || saved.City) {
			_ = m.Configure(saved.Enabled, saved.City, core.GeoDatabaseVersion, saved.Revision)
		}
	}
	return m
}

// sweepStaleTemp removes download-*.gz/country-*.mmdb/city-*.mmdb leftovers from a load that never got to
// run its own cleanup defers (a killed process, a crash). A completed load always removes its
// own temp files; without this, a restart loop or a long-lived agent that keeps retrying a
// broken download accumulates them in <agent-data>/geoip/ forever (G5).
func sweepStaleTemp(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "download-") || strings.HasPrefix(name, countryData.tempPrefix) || strings.HasPrefix(name, cityData.tempPrefix) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// Set is Configure without city headers.
func (m *Manager) Set(enabled bool, version, revision string) error {
	return m.Configure(enabled, false, version, revision)
}

// Configure sets which databases the node loads. enabled is the country database (geographic
// routing, and the X-Berth-Client-Country header); city is City Lite in addition, for the city
// headers only. The two are independent: city does not need enabled, and never changes the
// country database or what it answers.
func (m *Manager) Configure(enabled, city bool, version, revision string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("GeoIP is stopped")
	}
	if (enabled || city) && version != core.GeoDatabaseVersion {
		return errors.New("upgrade agent for the requested GeoIP database")
	}
	if len(revision) > 128 {
		return errors.New("invalid GeoIP revision")
	}
	newRevision := revision != m.revision
	// A slot that wants what it has, under the same revision, and is loading or serving is left
	// alone: a resend must not cancel its download (or the other slot's).
	settled := func(s *slot, want bool) bool {
		if !want || !s.want || newRevision {
			return false
		}
		p := s.phase()
		return p == "ready" || p == "downloading" || p == "verifying"
	}
	if (enabled || city) && (settled(&m.country, enabled) || !enabled && !m.country.want) && (settled(&m.city, city) || !city && !m.city.want) {
		return nil
	}
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		return errors.New("cannot create GeoIP data directory")
	}
	state, _ := json.Marshal(struct {
		Enabled  bool
		Revision string
		City     bool
	}{enabled, revision, city})
	if err := os.WriteFile(filepath.Join(m.dir, "enabled.tmp"), state, 0600); err != nil {
		return errors.New("cannot persist GeoIP state")
	}
	if err := os.Rename(filepath.Join(m.dir, "enabled.tmp"), filepath.Join(m.dir, "enabled")); err != nil {
		return errors.New("cannot persist GeoIP state")
	}
	m.revision = revision
	m.cityOn.Store(city)
	if !settled(&m.country, enabled) {
		m.applyLocked(&m.country, enabled, version)
	}
	if !settled(&m.city, city) {
		m.applyLocked(&m.city, city, version)
	}
	return nil
}

// applyLocked puts one slot in line with the platform's wish: it loads the newest database on
// disk and looks for a newer month (load), or, when the dataset is no longer wanted, drops it.
// Turning City Lite off deletes its files (130 MB); the country files stay for a later start.
func (m *Manager) applyLocked(s *slot, want bool, version string) {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.generation++
	gen := s.generation
	s.want = want
	if !want {
		s.close()
		if s.ds.city {
			removeDataset(m.dir, s.ds)
		}
		return
	}
	if s.reader != nil {
		// A newer month, if one is due, is fetched by the refresh loop.
		return
	}
	if version != s.backoffVersion {
		// A new version (future data update) starts its own backoff from zero.
		s.backoffVersion = version
		s.failStreak = 0
		s.retryAfter = time.Time{}
	}
	if s.failStreak > 0 && s.state == "failed" && time.Now().Before(s.retryAfter) {
		// Still inside the backoff window for this version: report the last failure instead
		// of starting another download (the panel resends SetGeoIP about once a minute to
		// every non-ready node, with no awareness of this node's own retry schedule).
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	s.cancel = cancel
	s.state, s.class = "downloading", ""
	m.wg.Go(func() { m.load(ctx, s, gen) })
}

// removeDataset deletes the cached files of a dataset (and its temp files).
func removeDataset(dir string, d dataset) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, d.prefix) || strings.HasPrefix(name, d.tempPrefix) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// Status is the node's GeoStatus. State, Version, Revision, Bytes and Error describe the country
// database while it is wanted (geographic routing and the country header depend on it), the
// city one when only that is. City says City Lite is loaded; CityDatabase and CityBytes describe
// it beside the country database.
func (m *Manager) Status() core.GeoStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.statusLocked()
}

func (m *Manager) statusLocked() core.GeoStatus {
	if !m.country.want && !m.city.want {
		return core.GeoStatus{State: "disabled", Revision: m.revision}
	}
	primary := &m.country
	if !primary.want {
		primary = &m.city
	}
	st := core.GeoStatus{State: primary.phase(), Version: core.GeoDatabaseVersion, Revision: m.revision, City: m.city.reader != nil}
	if m.city.reader != nil {
		st.CityDatabase, st.CityBytes = m.city.name(), m.city.size
	}
	switch {
	case primary.reader != nil:
		st.Bytes, st.Database = primary.size, primary.name()
		switch {
		case primary.behind != "":
			st.Error = primary.behind
		case m.city.want && m.city.reader == nil && m.city.state == "failed":
			// The country database keeps answering; only the city headers are missing.
			st.Error = "GeoIP city database download failed (" + m.city.class + ")"
		case m.city.behind != "":
			st.Error = m.city.behind
		}
	case primary.state == "failed":
		st.Error = classMessages[primary.class]
		st.Database = m.databaseLocked()
	default:
		st.Database = m.databaseLocked()
	}
	return st
}

// LoadedAt is when the database now serving lookups was loaded into this process (zero: none
// loaded). The edge overview shows it as the database age.
func (m *Manager) LoadedAt() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.country.want {
		return m.country.loadedAt
	}
	return m.city.loadedAt
}

// Database names the monthly release serving lookups ("dbip-country-lite-2026-12"), "" when
// none is loaded. Status().Version stays core.GeoDatabaseVersion, the dataset the panel and
// the agent agree on; this is which month of it the node has. With both loaded it is the
// country one; CityDatabase names the other.
func (m *Manager) Database() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.databaseLocked()
}

func (m *Manager) databaseLocked() string {
	if m.country.reader != nil {
		return m.country.name()
	}
	if !m.country.want {
		return m.city.name()
	}
	return ""
}

// CityDatabase names the loaded City Lite release, "" when there is none.
func (m *Manager) CityDatabase() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.city.name()
}

// CityEnabled says the platform wants city headers: the edge then also trusts the visitor
// location headers Cloudflare sends, whether or not the database has finished loading. It is
// off, and City never looks anything up, until the setting is on.
func (m *Manager) CityEnabled() bool { return m.cityOn.Load() }

// publicLookup reports whether ip may be looked up: a valid public unicast address.
func publicLookup(ip netip.Addr) bool {
	return ip.IsValid() && !ip.IsPrivate() && !ip.IsLoopback() && ip.IsGlobalUnicast()
}

// cityRecord is the part of a City Lite record the edge uses. It decodes itself in one pass
// over the record with the cursor API: no reflection, no iterator closures, and values it does
// not want are skipped unread. Fields a record lacks stay zero; a latitude or longitude the
// record lacks leaves its flag false.
type cityRecord struct {
	city, region   string
	lat, lon       float64
	hasLat, hasLon bool
}

// UnmarshalMaxMindDBCursor reads city.names.en, subdivisions[0].names.en, location.latitude
// and location.longitude. A value of the wrong type is an error, as it was under the
// reflection decoder, so a damaged record answers nothing.
func (c *cityRecord) UnmarshalMaxMindDBCursor(cur mmdbdata.Cursor) (mmdbdata.Cursor, error) {
	m, err := cur.Map()
	if err != nil {
		return mmdbdata.Cursor{}, err
	}
	var next mmdbdata.Cursor
	for {
		key, val, ok := m.Next(next)
		if !ok {
			break
		}
		switch string(key) {
		case "city":
			c.city, next, err = englishName(val)
		case "subdivisions":
			c.region, next, err = firstEnglishName(val)
		case "location":
			next, err = c.location(val)
		default:
			next, err = val.Skip()
		}
		if err != nil {
			return mmdbdata.Cursor{}, err
		}
	}
	if err := m.Err(); err != nil {
		return mmdbdata.Cursor{}, err
	}
	return m.End()
}

func (c *cityRecord) location(cur mmdbdata.Cursor) (mmdbdata.Cursor, error) {
	m, err := cur.Map()
	if err != nil {
		return mmdbdata.Cursor{}, err
	}
	var next mmdbdata.Cursor
	for {
		key, val, ok := m.Next(next)
		if !ok {
			break
		}
		switch string(key) {
		case "latitude":
			c.lat, next, err = val.ReadFloat()
			c.hasLat = c.hasLat || err == nil
		case "longitude":
			c.lon, next, err = val.ReadFloat()
			c.hasLon = c.hasLon || err == nil
		default:
			next, err = val.Skip()
		}
		if err != nil {
			return mmdbdata.Cursor{}, err
		}
	}
	if err := m.Err(); err != nil {
		return mmdbdata.Cursor{}, err
	}
	return m.End()
}

// firstEnglishName reads the English name of the first element of a subdivisions list.
func firstEnglishName(cur mmdbdata.Cursor) (en string, end mmdbdata.Cursor, err error) {
	list, err := cur.Slice()
	if err != nil {
		return "", mmdbdata.Cursor{}, err
	}
	var next mmdbdata.Cursor
	for {
		i, val, ok := list.Next(next)
		if !ok {
			break
		}
		if i == 0 {
			en, next, err = englishName(val)
		} else {
			next, err = val.Skip()
		}
		if err != nil {
			return "", mmdbdata.Cursor{}, err
		}
	}
	if err := list.Err(); err != nil {
		return "", mmdbdata.Cursor{}, err
	}
	end, err = list.End()
	return en, end, err
}

// englishName reads {"names": {"en": ...}}, a city or subdivision map.
func englishName(cur mmdbdata.Cursor) (en string, end mmdbdata.Cursor, err error) {
	m, err := cur.Map()
	if err != nil {
		return "", mmdbdata.Cursor{}, err
	}
	var next mmdbdata.Cursor
	for {
		key, val, ok := m.Next(next)
		if !ok {
			break
		}
		if string(key) == "names" {
			en, next, err = englishOnly(val)
		} else {
			next, err = val.Skip()
		}
		if err != nil {
			return "", mmdbdata.Cursor{}, err
		}
	}
	if err := m.Err(); err != nil {
		return "", mmdbdata.Cursor{}, err
	}
	end, err = m.End()
	return en, end, err
}

// englishOnly reads the "en" entry of a names map.
func englishOnly(cur mmdbdata.Cursor) (en string, end mmdbdata.Cursor, err error) {
	m, err := cur.Map()
	if err != nil {
		return "", mmdbdata.Cursor{}, err
	}
	var next mmdbdata.Cursor
	for {
		key, val, ok := m.Next(next)
		if !ok {
			break
		}
		if string(key) == "en" {
			en, next, err = val.ReadString()
		} else {
			next, err = val.Skip()
		}
		if err != nil {
			return "", mmdbdata.Cursor{}, err
		}
	}
	if err := m.Err(); err != nil {
		return "", mmdbdata.Cursor{}, err
	}
	end, err = m.End()
	return en, end, err
}

// City answers from City Lite: city, region and coordinates only, never the country. ok is
// false when the setting is off, no database is loaded, the address is not in it, or the record
// holds none of the four values.
func (m *Manager) City(ip netip.Addr) (loc core.ClientLocation, ok bool) {
	if !m.cityOn.Load() || !publicLookup(ip) {
		return core.ClientLocation{}, false
	}
	var rec cityRecord
	// The reader is unmapped by Close, so the lookup and its decode stay inside the lock; the
	// result is plain data.
	m.mu.RLock()
	r := m.city.reader
	if r == nil {
		m.mu.RUnlock()
		return core.ClientLocation{}, false
	}
	res := r.Lookup(ip.Unmap())
	found := res.Found() && res.Decode(&rec) == nil
	m.mu.RUnlock()
	if !found {
		return core.ClientLocation{}, false
	}
	loc.City, loc.Region = rec.city, rec.region
	if rec.hasLat && rec.hasLon {
		loc.Lat, loc.Lon, loc.HasCoords = rec.lat, rec.lon, true
	}
	return loc, loc.City != "" || loc.Region != "" || loc.HasCoords
}

// Country answers from the country database, whatever the city setting is.
func (m *Manager) Country(ip netip.Addr) string {
	if !publicLookup(ip) {
		return ""
	}
	var country string
	m.mu.RLock()
	r := m.country.reader
	if r == nil {
		m.mu.RUnlock()
		return ""
	}
	err := r.Lookup(ip.Unmap()).DecodePath(&country, "country", "iso_code")
	m.mu.RUnlock()
	if err != nil || len(country) != 2 || country == "ZZ" || country == "XX" {
		return ""
	}
	return country
}

func (m *Manager) Close() {
	m.mu.Lock()
	if !m.closed {
		close(m.stop)
	}
	m.closed = true
	for _, s := range []*slot{&m.country, &m.city} {
		if s.cancel != nil {
			s.cancel()
		}
		s.close()
	}
	m.mu.Unlock()
	m.wg.Wait()
	<-m.loopDone
}
func fileHash(path string, limit int64) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	if n > limit {
		return "", 0, errSizeExceeded
	}
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// database is an opened, verified database file.
type database struct {
	reader *maxminddb.Reader
	month  string
	size   int64
	ds     dataset
	temp   string // a download not yet in place: install renames it to path(month)
}

func (d *database) discard() {
	_ = d.reader.Close()
	if d.temp != "" {
		_ = os.Remove(d.temp)
	}
}

func (m *Manager) path(d dataset, month string) string {
	return filepath.Join(m.dir, d.prefix+month+".mmdb")
}

// cachedMonths lists the months with a database file in the data directory, newest first.
func (m *Manager) cachedMonths(d dataset) []string {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return nil
	}
	var months []string
	for _, e := range entries {
		month, isDataset := strings.CutPrefix(e.Name(), d.prefix)
		month, isDatabase := strings.CutSuffix(month, ".mmdb")
		if isDataset && isDatabase && prevMonth(month) != "" && month >= pinnedMonth {
			months = append(months, month)
		}
	}
	slices.Sort(months)
	slices.Reverse(months)
	return months
}

// plausible checks a database that has no pinned checksum: built no earlier than the pinned
// month's and not in the future, and answering a country for a well-known public address. City
// Lite must also answer coordinates there: a country database must not pass for it.
func plausible(reader *maxminddb.Reader, at time.Time, city bool) error {
	floor, _ := time.Parse("2006-01", pinnedMonth)
	built := time.Unix(int64(reader.Metadata.BuildEpoch), 0)
	if built.Before(floor.AddDate(0, 0, -15)) || built.After(at.Add(48*time.Hour)) {
		return errVerifyFailed
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "9.9.9.9"} {
		var country string
		res := reader.Lookup(netip.MustParseAddr(ip))
		if err := res.DecodePath(&country, "country", "iso_code"); err == nil && len(country) == 2 {
			if !city {
				return nil
			}
			var lat *float64
			if res.DecodePath(&lat, "location", "latitude") == nil && lat != nil {
				return nil
			}
		}
	}
	return errVerifyFailed
}

// open verifies the database file at path and opens it. The pinned month must match its
// checksum; any other must be plausible.
func open(path string, d dataset, month string, at time.Time) (*database, error) {
	sum, size, err := fileHash(path, d.limit)
	if err != nil {
		return nil, err
	}
	pinned := !d.city && month == pinnedMonth
	if pinned && sum != rawSHA256 {
		return nil, errChecksumMismatch
	}
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, errVerifyFailed
	}
	if reader.Verify() != nil || !pinned && plausible(reader, at, d.city) != nil {
		_ = reader.Close()
		return nil, errVerifyFailed
	}
	return &database{reader: reader, month: month, size: size, ds: d}, nil
}

// install makes db the database its slot serves, unless the work that produced it was
// cancelled or superseded. A downloaded file moves into place only here, so an incomplete or
// cancelled download never replaces a file.
func (m *Manager) install(ctx context.Context, s *slot, gen uint64, db *database) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != s.generation || m.closed || ctx.Err() != nil || !s.want {
		db.discard()
		return false
	}
	if db.temp != "" {
		if err := os.Rename(db.temp, m.path(s.ds, db.month)); err != nil {
			db.discard()
			if s.reader == nil {
				m.failLocked(s, err)
			}
			return false
		}
	}
	old := s.reader
	s.reader, s.month, s.size, s.loadedAt = db.reader, db.month, db.size, time.Now()
	s.state, s.class, s.behind = "", "", ""
	s.failStreak = 0
	s.retryAfter = time.Time{}
	if old != nil {
		_ = old.Close()
	}
	return true
}

// failLocked records a load that left the slot without a database, with the retry backoff.
func (m *Manager) failLocked(s *slot, err error) {
	class := classifyLoadError(err)
	m.log.Warn("geoplugin: load failed", "class", class, "dataset", s.ds.prefix)
	s.failStreak++
	backoff := time.Minute
	for i := 1; i < s.failStreak && backoff < time.Hour; i++ {
		backoff *= 2
	}
	if backoff > time.Hour {
		backoff = time.Hour
	}
	s.retryAfter = time.Now().Add(backoff)
	s.state, s.class = "failed", class
}

// load serves the newest database already on disk, then looks for a newer month. A node that
// restarts therefore answers lookups without waiting for the publisher.
func (m *Manager) load(ctx context.Context, s *slot, gen uint64) {
	for _, month := range m.cachedMonths(s.ds) {
		if db, err := open(m.path(s.ds, month), s.ds, month, now()); err == nil {
			if !m.install(ctx, s, gen, db) {
				return
			}
			break
		}
	}
	m.update(ctx, s, gen)
}

// update downloads the newest month the slot does not have (candidates). When none can be
// had, a slot with a database keeps serving it and says so; one without has failed.
func (m *Manager) update(ctx context.Context, s *slot, gen uint64) {
	m.mu.Lock()
	if gen != s.generation || m.closed || !s.want || s.updating == gen || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	at := now()
	have := ""
	if s.reader != nil {
		have = s.month
	}
	months := candidates(monthOf(at), have)
	if len(months) == 0 {
		m.mu.Unlock()
		return
	}
	// Busy is per generation: a download of an earlier generation that was cancelled and has
	// not returned yet must not keep this one from starting (the node would stay "downloading").
	s.updating = gen
	s.refreshAfter = at.Add(refreshEvery)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if s.updating == gen {
			s.updating = 0
		}
		m.mu.Unlock()
	}()
	var first, last error
	for _, month := range months {
		temp, err := m.download(ctx, s.ds, month)
		if err == nil {
			m.mu.Lock()
			if gen == s.generation && !m.closed && s.reader == nil && ctx.Err() == nil {
				s.state = "verifying"
			}
			m.mu.Unlock()
			var db *database
			if db, err = open(temp, s.ds, month, at); err == nil {
				db.temp = temp
				if m.install(ctx, s, gen, db) {
					m.prune(s.ds, month)
				}
				return
			}
			_ = os.Remove(temp)
		}
		if ctx.Err() != nil {
			return
		}
		if first == nil {
			first = err // of the newest month: the one that says why the slot is behind
		}
		last = err // of the oldest: the last resort, which says why the slot has nothing
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != s.generation || m.closed || ctx.Err() != nil {
		return
	}
	if s.reader == nil {
		m.failLocked(s, last)
		return
	}
	// The loaded database stays. One month behind while the publisher has not released the
	// current month yet is the normal start of a month; anything else is worth a warning,
	// and two months behind is reported to the panel with the node's status.
	class := classifyLoadError(first)
	serving := s.name()
	behind := s.month < prevMonth(monthOf(at))
	if behind || class != "http_status" {
		m.log.Warn("geoplugin: database update failed; still serving the loaded one", "class", class, "serving", serving)
	} else {
		m.log.Info("geoplugin: this month's database is not available yet", "serving", serving)
	}
	if behind {
		s.behind = "GeoIP database update failed (" + class + "); still serving " + serving
	}
}

// prune removes the database files of months before keep, once keep is serving.
func (m *Manager) prune(d dataset, keep string) {
	for _, month := range m.cachedMonths(d) {
		if month < keep {
			_ = os.Remove(m.path(d, month))
		}
	}
}

// refreshLoop looks for a newer month while the node serves an older one than the current.
func (m *Manager) refreshLoop() {
	defer close(m.loopDone)
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-m.ctx.Done():
			return
		case <-tick.C:
			m.refresh()
		}
	}
}

// refresh starts an update of each slot that is due: wanted, serving a month before the
// current one, and refreshEvery since the last attempt.
func (m *Manager) refresh() {
	type job struct {
		s   *slot
		ctx context.Context
		gen uint64
	}
	var jobs []job
	m.mu.Lock()
	at := now()
	if m.closed {
		m.mu.Unlock()
		return
	}
	for _, s := range []*slot{&m.country, &m.city} {
		if !s.want || s.reader == nil || s.updating == s.generation || s.month >= monthOf(at) || at.Before(s.refreshAfter) {
			continue
		}
		// Under the slot's current generation: disabling, or a new load, cancels it like a load.
		ctx, cancel := context.WithCancel(m.ctx)
		if s.cancel != nil {
			s.cancel()
		}
		s.cancel = cancel
		m.wg.Add(1)
		jobs = append(jobs, job{s, ctx, s.generation})
	}
	m.mu.Unlock()
	for _, j := range jobs {
		go func() { defer m.wg.Done(); m.update(j.ctx, j.s, j.gen) }()
	}
}

// download fetches and expands month's archive into a temporary file in the data directory.
// The pinned month's archive must match its checksum.
func (m *Manager) download(ctx context.Context, d dataset, month string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url(month), nil)
	if err != nil {
		return "", err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", errHTTPStatus
	}
	compressed, err := os.CreateTemp(m.dir, "download-*.gz")
	if err != nil {
		return "", err
	}
	defer os.Remove(compressed.Name())
	defer compressed.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(compressed, h), io.LimitReader(resp.Body, d.limit+1))
	if err != nil {
		return "", err
	}
	if n > d.limit {
		return "", errSizeExceeded
	}
	if !d.city && month == pinnedMonth && hex.EncodeToString(h.Sum(nil)) != archiveSHA256 {
		return "", errChecksumMismatch
	}
	if _, err = compressed.Seek(0, 0); err != nil {
		return "", err
	}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return "", err
	}
	defer gz.Close()
	raw, err := os.CreateTemp(m.dir, d.tempPrefix+"*.mmdb")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		raw.Close()
		if !ok {
			os.Remove(raw.Name())
		}
	}()
	n, err = io.Copy(raw, io.LimitReader(gz, d.limit+1))
	if err != nil {
		return "", err
	}
	if n > d.limit {
		return "", errSizeExceeded
	}
	if err = raw.Sync(); err != nil {
		return "", err
	}
	if err = raw.Close(); err != nil {
		return "", err
	}
	ok = true
	return raw.Name(), nil
}
