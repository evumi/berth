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
	mu              sync.RWMutex
	ctx             context.Context
	dir             string
	client          *http.Client
	log             *slog.Logger
	reader          *maxminddb.Reader
	loadedAt        time.Time // when reader was loaded (LoadedAt)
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
	m := &Manager{ctx: ctx, dir: filepath.Join(dir, "geoip"), client: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, log: slog.Default(), status: core.GeoStatus{State: "disabled"}}
	sweepStaleTemp(m.dir)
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
			m.reader = nil
		}
		m.status = core.GeoStatus{State: "disabled", Revision: revision}
		return nil
	}
	if m.reader != nil {
		m.status = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Revision: revision, Bytes: m.status.Bytes}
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
	m.closed = true
	if m.cancel != nil {
		m.cancel()
	}
	if m.reader != nil {
		_ = m.reader.Close()
		m.reader = nil
	}
	m.mu.Unlock()
	m.wg.Wait()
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
func (m *Manager) load(ctx context.Context, gen uint64) {
	path := filepath.Join(m.dir, core.GeoDatabaseVersion+".mmdb")
	sum, size, err := fileHash(path)
	var temp string
	if err != nil || sum != rawSHA256 {
		temp, err = m.download(ctx)
		if err == nil {
			defer os.Remove(temp)
			sum, size, err = fileHash(temp)
			if err == nil && sum != rawSHA256 {
				err = errChecksumMismatch
			}
		}
		if err == nil {
			path = temp
		}
	}
	m.mu.Lock()
	if gen != m.generation || m.closed || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	m.status.State = "verifying"
	m.mu.Unlock()
	var reader *maxminddb.Reader
	if err == nil {
		if reader, err = maxminddb.Open(path); err != nil {
			err = errVerifyFailed
		}
	}
	if err == nil {
		if verr := reader.Verify(); verr != nil {
			err = errVerifyFailed
		}
	}
	if err != nil && reader != nil {
		_ = reader.Close()
		reader = nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != m.generation || m.closed || ctx.Err() != nil {
		if reader != nil {
			_ = reader.Close()
		}
		return
	}
	if err == nil && temp != "" {
		err = os.Rename(temp, filepath.Join(m.dir, core.GeoDatabaseVersion+".mmdb"))
	}
	if err != nil {
		if reader != nil {
			_ = reader.Close()
		}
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
		return
	}
	m.failStreak = 0
	m.retryAfter = time.Time{}
	old := m.reader
	m.reader = reader
	m.loadedAt = time.Now()
	m.status = core.GeoStatus{State: "ready", Version: core.GeoDatabaseVersion, Bytes: size, Revision: m.status.Revision}
	if old != nil {
		_ = old.Close()
	}
}
func (m *Manager) download(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, core.GeoDatabaseURL, nil)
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
	if hex.EncodeToString(h.Sum(nil)) != archiveSHA256 {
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
