// Package geoplugin loads the optional country database into the ingress process.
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
	"time"

	"github.com/evumi/berth/internal/core"
	maxminddb "github.com/oschwald/maxminddb-golang/v2"
)

// rawSHA256 and archiveSHA256 are vars, not consts, only so a test can point them at a tiny
// synthetic archive instead of needing the real multi-MiB pinned file (BERTH_GEO_TEST_DB_GZ).
// Production never reassigns them: they start at the real pinned values.
var rawSHA256 = "145ce5dfb812d8de28547e6289bb5c5f8b3df2f1dea21d324d5b575e0431311f"
var archiveSHA256 = core.GeoDatabaseSHA256

const maxBytes = 32 << 20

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

func databaseURL(month string) string { return datasetURL + datasetPrefix + month + ".mmdb.gz" }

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
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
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

type Manager struct {
	mu       sync.RWMutex
	ctx      context.Context
	dir      string
	client   *http.Client
	log      *slog.Logger
	reader   *maxminddb.Reader
	month    string    // of reader ("2026-11"), "" without one
	loadedAt time.Time // when reader was loaded (LoadedAt)
	// updating: a download of a newer month is running. refreshAfter: when the next one may
	// start (refreshEvery after the last). stop ends the refresh loop.
	updating        uint64 // the generation whose download is running; 0: none
	refreshAfter    time.Time
	stop            chan struct{}
	loopDone        chan struct{} // closed when the refresh loop has ended
	status          core.GeoStatus
	cancel          context.CancelFunc
	generation      uint64
	enabled, closed bool
	wg              sync.WaitGroup
	// Backoff for repeated failed loads of the same version: 1 minute doubling to a 1 hour
	// cap, so a broken download (404, checksum drift, blocked egress) does not retry a full
	// 4 MiB fetch every time the panel resends SetGeoIP (georouting.Manager.sync, 1/min).
	backoffVersion string
	failStreak     int
	retryAfter     time.Time
}

func New(ctx context.Context, dir string) *Manager {
	return newManager(ctx, dir, &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
}

// newManager is New with the HTTP client given: a restored node starts loading at once, so a
// test's client has to be there from the start.
func newManager(ctx context.Context, dir string, client *http.Client) *Manager {
	m := &Manager{ctx: ctx, dir: filepath.Join(dir, "geoip"), client: client, log: slog.Default(), status: core.GeoStatus{State: "disabled"}, stop: make(chan struct{}), loopDone: make(chan struct{})}
	sweepStaleTemp(m.dir)
	go m.refreshLoop()
	if b, err := os.ReadFile(filepath.Join(m.dir, "enabled")); err == nil {
		var saved struct {
			Enabled  bool
			Revision string
		}
		if json.Unmarshal(b, &saved) == nil && saved.Enabled {
			_ = m.Set(true, core.GeoDatabaseVersion, saved.Revision)
		}
	}
	return m
}

// sweepStaleTemp removes download-*.gz/country-*.mmdb leftovers from a load that never got to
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
		if strings.HasPrefix(name, "download-") || strings.HasPrefix(name, "country-") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}
func (m *Manager) Set(enabled bool, version, revision string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("GeoIP is stopped")
	}
	if enabled && version != core.GeoDatabaseVersion {
		return errors.New("upgrade agent for the requested GeoIP database")
	}
	if len(revision) > 128 {
		return errors.New("invalid GeoIP revision")
	}
	if enabled && m.enabled && m.status.Revision == revision && (m.status.State == "ready" || m.status.State == "downloading" || m.status.State == "verifying") {
		return nil
	}
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		return errors.New("cannot create GeoIP data directory")
	}
	state, _ := json.Marshal(struct {
		Enabled  bool
		Revision string
	}{enabled, revision})
	if err := os.WriteFile(filepath.Join(m.dir, "enabled.tmp"), state, 0600); err != nil {
		return errors.New("cannot persist GeoIP state")
	}
	if err := os.Rename(filepath.Join(m.dir, "enabled.tmp"), filepath.Join(m.dir, "enabled")); err != nil {
		return errors.New("cannot persist GeoIP state")
	}
	if m.cancel != nil {
		m.cancel()
	}
	m.generation++
	gen := m.generation
	m.enabled = enabled
	if !enabled {
		if m.reader != nil {
			_ = m.reader.Close()
			m.reader, m.month = nil, ""
		}
		m.status = core.GeoStatus{State: "disabled", Revision: revision}
		return nil
	}
	if m.reader != nil {
		// A newer month, if one is due, is fetched by the refresh loop.
		m.status = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: revision, Bytes: m.status.Bytes, Error: m.status.Error}
		return nil
	}
	if version != m.backoffVersion {
		// A new version (future data update) starts its own backoff from zero.
		m.backoffVersion = version
		m.failStreak = 0
		m.retryAfter = time.Time{}
	}
	if m.failStreak > 0 && m.status.State == "failed" && time.Now().Before(m.retryAfter) {
		// Still inside the backoff window for this version: report the last failure instead
		// of starting another 4 MiB download (the panel resends SetGeoIP about once a minute
		// to every non-ready node, with no awareness of this node's own retry schedule).
		m.status = core.GeoStatus{State: "failed", Version: version, Revision: revision, Error: m.status.Error}
		return nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel
	m.status = core.GeoStatus{State: "downloading", Version: version, Revision: revision}
	m.wg.Add(1)
	go func() { defer m.wg.Done(); m.load(ctx, gen) }()
	return nil
}
func (m *Manager) Status() core.GeoStatus { m.mu.RLock(); defer m.mu.RUnlock(); return m.status }

// LoadedAt is when the database now serving lookups was loaded into this process (zero: none
// loaded). The edge overview shows it as the database age.
func (m *Manager) LoadedAt() time.Time { m.mu.RLock(); defer m.mu.RUnlock(); return m.loadedAt }

// Database names the monthly release serving lookups ("dbip-country-lite-2026-12"), "" when
// none is loaded. Status().Version stays core.GeoDatabaseVersion, the dataset the panel and
// the agent agree on; this is which month of it the node has.
func (m *Manager) Database() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.reader == nil {
		return ""
	}
	return datasetPrefix + m.month
}
func (m *Manager) Country(ip netip.Addr) string {
	if !ip.IsValid() || ip.IsPrivate() || ip.IsLoopback() || !ip.IsGlobalUnicast() {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.reader == nil {
		return ""
	}
	var country string
	if err := m.reader.Lookup(ip.Unmap()).DecodePath(&country, "country", "iso_code"); err != nil {
		return ""
	}
	if len(country) != 2 || country == "ZZ" || country == "XX" {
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
	if m.cancel != nil {
		m.cancel()
	}
	if m.reader != nil {
		_ = m.reader.Close()
		m.reader, m.month = nil, ""
	}
	m.mu.Unlock()
	m.wg.Wait()
	<-m.loopDone
}
func fileHash(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if n > maxBytes {
		return "", 0, errSizeExceeded
	}
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// database is an opened, verified database file.
type database struct {
	reader *maxminddb.Reader
	month  string
	size   int64
	temp   string // a download not yet in place: install renames it to path(month)
}

func (d *database) discard() {
	_ = d.reader.Close()
	if d.temp != "" {
		_ = os.Remove(d.temp)
	}
}

func (m *Manager) path(month string) string {
	return filepath.Join(m.dir, datasetPrefix+month+".mmdb")
}

// cachedMonths lists the months with a database file in the data directory, newest first.
func (m *Manager) cachedMonths() []string {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return nil
	}
	var months []string
	for _, e := range entries {
		month, isDataset := strings.CutPrefix(e.Name(), datasetPrefix)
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
// month's and not in the future, and answering a country for a well-known public address.
func plausible(reader *maxminddb.Reader, at time.Time) error {
	floor, _ := time.Parse("2006-01", pinnedMonth)
	built := time.Unix(int64(reader.Metadata.BuildEpoch), 0)
	if built.Before(floor.AddDate(0, 0, -15)) || built.After(at.Add(48*time.Hour)) {
		return errVerifyFailed
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "9.9.9.9"} {
		var country string
		if err := reader.Lookup(netip.MustParseAddr(ip)).DecodePath(&country, "country", "iso_code"); err == nil && len(country) == 2 {
			return nil
		}
	}
	return errVerifyFailed
}

// open verifies the database file at path and opens it. The pinned month must match its
// checksum; any other must be plausible.
func open(path, month string, at time.Time) (*database, error) {
	sum, size, err := fileHash(path)
	if err != nil {
		return nil, err
	}
	if month == pinnedMonth && sum != rawSHA256 {
		return nil, errChecksumMismatch
	}
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, errVerifyFailed
	}
	if reader.Verify() != nil || month != pinnedMonth && plausible(reader, at) != nil {
		_ = reader.Close()
		return nil, errVerifyFailed
	}
	return &database{reader: reader, month: month, size: size}, nil
}

// install makes db the database serving lookups, unless the work that produced it was
// cancelled or superseded. A downloaded file moves into place only here, so an incomplete or
// cancelled download never replaces a file.
func (m *Manager) install(ctx context.Context, gen uint64, db *database) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != m.generation || m.closed || ctx.Err() != nil {
		db.discard()
		return false
	}
	if db.temp != "" {
		if err := os.Rename(db.temp, m.path(db.month)); err != nil {
			db.discard()
			if m.reader == nil {
				m.failLocked(err)
			}
			return false
		}
	}
	old := m.reader
	m.reader, m.month, m.loadedAt = db.reader, db.month, time.Now()
	m.failStreak = 0
	m.retryAfter = time.Time{}
	m.status = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Bytes: db.size, Revision: m.status.Revision}
	if old != nil {
		_ = old.Close()
	}
	return true
}

// failLocked records a load that left the node without a database, with the retry backoff.
func (m *Manager) failLocked(err error) {
	class := classifyLoadError(err)
	m.log.Warn("geoplugin: load failed", "class", class)
	m.failStreak++
	backoff := time.Minute
	for i := 1; i < m.failStreak && backoff < time.Hour; i++ {
		backoff *= 2
	}
	if backoff > time.Hour {
		backoff = time.Hour
	}
	m.retryAfter = time.Now().Add(backoff)
	m.status.State = "failed"
	m.status.Error = classMessages[class]
}

// load serves the newest database already on disk, then looks for a newer month. A node that
// restarts therefore answers lookups without waiting for the publisher.
func (m *Manager) load(ctx context.Context, gen uint64) {
	for _, month := range m.cachedMonths() {
		if db, err := open(m.path(month), month, now()); err == nil {
			if !m.install(ctx, gen, db) {
				return
			}
			break
		}
	}
	m.update(ctx, gen)
}

// update downloads the newest month the node does not have (candidates). When none can be
// had, a node with a database keeps serving it and says so; a node without one has failed.
func (m *Manager) update(ctx context.Context, gen uint64) {
	m.mu.Lock()
	if gen != m.generation || m.closed || !m.enabled || m.updating == gen || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	at := now()
	have := m.month
	months := candidates(monthOf(at), have)
	if len(months) == 0 {
		m.mu.Unlock()
		return
	}
	// Busy is per generation: a download of an earlier generation that was cancelled and has
	// not returned yet must not keep this one from starting (the node would stay "downloading").
	m.updating = gen
	m.refreshAfter = at.Add(refreshEvery)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if m.updating == gen {
			m.updating = 0
		}
		m.mu.Unlock()
	}()
	var first, last error
	for _, month := range months {
		temp, err := m.download(ctx, month)
		if err == nil {
			m.mu.Lock()
			if gen == m.generation && !m.closed && m.reader == nil && ctx.Err() == nil {
				m.status.State = "verifying"
			}
			m.mu.Unlock()
			var db *database
			if db, err = open(temp, month, at); err == nil {
				db.temp = temp
				if m.install(ctx, gen, db) {
					m.prune(month)
				}
				return
			}
			_ = os.Remove(temp)
		}
		if ctx.Err() != nil {
			return
		}
		if first == nil {
			first = err // of the newest month: the one that says why the node is behind
		}
		last = err // of the oldest: the last resort, which says why the node has nothing
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != m.generation || m.closed || ctx.Err() != nil {
		return
	}
	if m.reader == nil {
		m.failLocked(last)
		return
	}
	// The loaded database stays. One month behind while the publisher has not released the
	// current month yet is the normal start of a month; anything else is worth a warning,
	// and two months behind is reported to the panel with the node's status.
	class := classifyLoadError(first)
	behind := m.month < prevMonth(monthOf(at))
	if behind || class != "http_status" {
		m.log.Warn("geoplugin: database update failed; still serving the loaded one", "class", class, "serving", datasetPrefix+m.month)
	} else {
		m.log.Info("geoplugin: this month's database is not available yet", "serving", datasetPrefix+m.month)
	}
	if behind {
		m.status.Error = "GeoIP database update failed (" + class + "); still serving " + datasetPrefix + m.month
	}
}

// prune removes the database files of months before keep, once keep is serving.
func (m *Manager) prune(keep string) {
	for _, month := range m.cachedMonths() {
		if month < keep {
			_ = os.Remove(m.path(month))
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

// refresh starts an update when one is due: enabled, serving a month before the current one,
// and refreshEvery since the last attempt.
func (m *Manager) refresh() {
	m.mu.Lock()
	at := now()
	if m.closed || !m.enabled || m.reader == nil || m.updating == m.generation || m.month >= monthOf(at) || at.Before(m.refreshAfter) {
		m.mu.Unlock()
		return
	}
	// Under the node's current generation: disabling, or a new load, cancels it like a load.
	ctx, cancel := context.WithCancel(m.ctx)
	if m.cancel != nil {
		m.cancel()
	}
	m.cancel = cancel
	gen := m.generation
	m.wg.Add(1)
	m.mu.Unlock()
	go func() { defer m.wg.Done(); m.update(ctx, gen) }()
}

// download fetches and expands month's archive into a temporary file in the data directory.
// The pinned month's archive must match its checksum.
func (m *Manager) download(ctx context.Context, month string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, databaseURL(month), nil)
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
	n, err := io.Copy(io.MultiWriter(compressed, h), io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxBytes {
		return "", errSizeExceeded
	}
	if month == pinnedMonth && hex.EncodeToString(h.Sum(nil)) != archiveSHA256 {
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
	raw, err := os.CreateTemp(m.dir, "country-*.mmdb")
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
	n, err = io.Copy(raw, io.LimitReader(gz, maxBytes+1))
	if err != nil {
		return "", err
	}
	if n > maxBytes {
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
