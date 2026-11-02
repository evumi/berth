// Package geoplugin loads the optional country database into the ingress process.
package geoplugin

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	maxminddb "github.com/oschwald/maxminddb-golang/v2"
)

const rawSHA256 = "145ce5dfb812d8de28547e6289bb5c5f8b3df2f1dea21d324d5b575e0431311f"
const maxBytes = 32 << 20

type Manager struct {
	mu              sync.RWMutex
	ctx             context.Context
	dir             string
	client          *http.Client
	reader          *maxminddb.Reader
	status          core.GeoStatus
	cancel          context.CancelFunc
	generation      uint64
	enabled, closed bool
	wg              sync.WaitGroup
}

func New(ctx context.Context, dir string) *Manager {
	m := &Manager{ctx: ctx, dir: filepath.Join(dir, "geoip"), client: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, status: core.GeoStatus{State: "disabled"}}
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
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel
	m.status = core.GeoStatus{State: "downloading", Version: version, Revision: revision}
	m.wg.Add(1)
	go func() { defer m.wg.Done(); m.load(ctx, gen) }()
	return nil
}
func (m *Manager) Status() core.GeoStatus { m.mu.RLock(); defer m.mu.RUnlock(); return m.status }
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
		return "", 0, errors.New("GeoIP file exceeds limit")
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
			if sum != rawSHA256 {
				err = errors.New("GeoIP data checksum mismatch")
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
		reader, err = maxminddb.Open(path)
	}
	if err == nil {
		err = reader.Verify()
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
		m.status.State = "failed"
		m.status.Error = "GeoIP download, checksum or database verification failed; retry installation"
		return
	}
	old := m.reader
	m.reader = reader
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
		return "", errors.New("GeoIP download failed")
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
	if n > maxBytes || hex.EncodeToString(h.Sum(nil)) != core.GeoDatabaseSHA256 {
		return "", errors.New("GeoIP download checksum mismatch")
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
		return "", errors.New("GeoIP expanded size exceeds limit")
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
