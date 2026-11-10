package geoplugin

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/evumi/berth/internal/core"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func waitState(t *testing.T, m *Manager, state string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s := m.Status()
		if s.State == state {
			return
		}
		if s.State == "failed" && state != "failed" {
			t.Fatal(s)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("wanted %s, got %+v", state, m.Status())
}

// G5: a previous process that never got to run its own download()/load() cleanup defers
// (killed, crashed) must not leave download-*/country-* temp files in <agent-data>/geoip/
// forever.
func TestGeoSweepsStaleTempFilesOnStartup(t *testing.T) {
	dir := t.TempDir()
	geoDir := filepath.Join(dir, "geoip")
	if err := os.MkdirAll(geoDir, 0700); err != nil {
		t.Fatal(err)
	}
	stale := []string{"download-abc123.gz", "country-def456.mmdb"}
	for _, name := range stale {
		if err := os.WriteFile(filepath.Join(geoDir, name), []byte("leftover"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A file that merely shares a prefix with the pinned database name must survive.
	keep := core.GeoDatabaseVersion + ".mmdb"
	if err := os.WriteFile(filepath.Join(geoDir, keep), []byte("kept"), 0600); err != nil {
		t.Fatal(err)
	}
	m := New(context.Background(), dir)
	defer m.Close()
	for _, name := range stale {
		if _, err := os.Stat(filepath.Join(geoDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was not swept: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(geoDir, keep)); err != nil {
		t.Fatalf("the active database was removed: %v", err)
	}
}
func TestGeoDisabledAndFailedDownload(t *testing.T) {
	dir := t.TempDir()
	m := New(context.Background(), dir)
	defer m.Close()
	var calls atomic.Int32
	m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("corrupt"))}, nil
	})}
	if _, err := os.Stat(filepath.Join(dir, "geoip")); !os.IsNotExist(err) {
		t.Fatal("disabled plugin created data")
	}
	if m.Country(netip.MustParseAddr("1.1.1.1")) != "" || calls.Load() != 0 {
		t.Fatal("disabled lookup performed work")
	}
	if err := m.Set(true, "unexpected", "test"); err == nil {
		t.Fatal("accepted unpinned version")
	}
	if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "failed")
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	if err := m.Set(false, "", "test-off"); err != nil {
		t.Fatal(err)
	}
	if m.Status().State != "disabled" {
		t.Fatal(m.Status())
	}
}

// G1: the panel resends SetGeoIP to any non-ready node about once a minute regardless of
// this node's own state, with a new revision each time it does. A node stuck failing must
// not restart a full 4 MiB download for every resend.
func TestGeoBackoffOnRepeatedFailure(t *testing.T) {
	m := New(context.Background(), t.TempDir())
	defer m.Close()
	var calls atomic.Int32
	m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if err := m.Set(true, core.GeoDatabaseVersion, "rev-1"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "failed")
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	if err := m.Set(true, core.GeoDatabaseVersion, "rev-2"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if calls.Load() != 1 {
		t.Fatalf("retried inside the backoff window: %d calls", calls.Load())
	}
	if s := m.Status(); s.State != "failed" || s.Revision != "rev-2" {
		t.Fatalf("stale failure report: %+v", s)
	}
}

// G3/G10: distinct failure causes must not collapse into one fixed string, so an operator (and
// the panel, which now keeps this message instead of substituting its own) can tell a 404 from
// a checksum mismatch.
func TestGeoErrorClassesAreDistinct(t *testing.T) {
	httpStatus := func() string {
		m := New(context.Background(), t.TempDir())
		defer m.Close()
		m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}
		if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
			t.Fatal(err)
		}
		waitState(t, m, "failed")
		return m.Status().Error
	}()
	checksum := func() string {
		m := New(context.Background(), t.TempDir())
		defer m.Close()
		m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("not the pinned archive"))}, nil
		})}
		if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
			t.Fatal(err)
		}
		waitState(t, m, "failed")
		return m.Status().Error
	}()
	if httpStatus == "" || checksum == "" || httpStatus == checksum {
		t.Fatalf("expected distinct error classes, got %q and %q", httpStatus, checksum)
	}
}

// swapChecksums points rawSHA256/archiveSHA256 (normally the real pinned values) at a test's
// own synthetic data for the duration of the test, then restores them.
func swapChecksums(t *testing.T, raw, archive string) {
	t.Helper()
	oldRaw, oldArchive := rawSHA256, archiveSHA256
	rawSHA256, archiveSHA256 = raw, archive
	t.Cleanup(func() { rawSHA256, archiveSHA256 = oldRaw, oldArchive })
}
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// G10: a redirect from the fixed official download URL must be refused, not followed - the
// archive comes from exactly one place, with no caller-supplied URL (GEO-ROUTING.md).
func TestGeoRefusesRedirects(t *testing.T) {
	m := New(context.Background(), t.TempDir())
	defer m.Close()
	var calls atomic.Int32
	m.client = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"http://attacker.example/evil.gz"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}
	if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "failed")
	if calls.Load() != 1 {
		t.Fatalf("the redirect was followed: %d requests", calls.Load())
	}
	if m.Status().Error != classMessages["http_status"] {
		t.Fatalf("a refused redirect was not classified as an unexpected HTTP response: %+v", m.Status())
	}
}

// G10: an oversized response (compressed archive over the 32 MiB cap) must be rejected
// without buffering it all into memory first.
func TestGeoDownloadSizeCap(t *testing.T) {
	m := New(context.Background(), t.TempDir())
	defer m.Close()
	m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(make([]byte, maxBytes+1)))}, nil
	})}
	if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "failed")
	if m.Status().Error != classMessages["size"] {
		t.Fatalf("an oversized download was not classified as size: %+v", m.Status())
	}
}

// G10: a correctly checksummed archive whose *expanded* content does not match the pinned
// expanded checksum (a corrupt decompression, a tampered or truncated write) must be
// rejected as a distinct "checksum" failure, built here from a tiny synthetic database -
// no need for the real multi-MiB pinned archive.
func TestGeoExpandedChecksumMismatch(t *testing.T) {
	valid := tinyValidMMDB()
	archive := gzipBytes(t, valid)
	// The archive itself checksums correctly; only the pin for its *expanded* content is wrong.
	swapChecksums(t, "0000000000000000000000000000000000000000000000000000000000000", sha256Hex(archive))
	m := New(context.Background(), t.TempDir())
	defer m.Close()
	m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archive))}, nil
	})}
	if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "failed")
	if m.Status().Error != classMessages["checksum"] {
		t.Fatalf("an expanded checksum mismatch was not classified as checksum: %+v", m.Status())
	}
}

// G10: an incomplete or corrupt re-download must never replace the previously verified,
// still-cached file on disk - only a fully verified success is ever renamed into place.
func TestGeoIncompleteDownloadNeverReplacesActiveFile(t *testing.T) {
	valid := tinyValidMMDB()
	dir := t.TempDir()
	geoDir := filepath.Join(dir, "geoip")
	if err := os.MkdirAll(geoDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(geoDir, core.GeoDatabaseVersion+".mmdb")
	if err := os.WriteFile(path, valid, 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Make the cached file look stale (checksum pin mismatch) so load() actually attempts a
	// fresh download instead of just reusing it; that attempt then fails outright (404).
	swapChecksums(t, "1111111111111111111111111111111111111111111111111111111111111", sha256Hex([]byte("irrelevant")))
	m := New(context.Background(), dir)
	defer m.Close()
	m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "failed")
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("a failed re-download replaced the previously cached, verified file")
	}
}
func TestGeoDisableCancelsDownload(t *testing.T) {
	m := New(context.Background(), t.TempDir())
	defer m.Close()
	started := make(chan struct{})
	cancelled := make(chan struct{})
	m.client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
		return nil, r.Context().Err()
	})}
	if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := m.Set(false, "", "test-off"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("download was not cancelled")
	}
	m.wg.Wait()
	if m.Status().State != "disabled" {
		t.Fatal("stale completion reenabled plugin")
	}
}
func realArchive(t testing.TB) string {
	t.Helper()
	p := os.Getenv("BERTH_GEO_TEST_DB_GZ")
	if p == "" {
		t.Skip("set BERTH_GEO_TEST_DB_GZ to the pinned DB-IP archive for real-data verification")
	}
	return p
}
func realManager(t testing.TB) *Manager {
	p := realArchive(t)
	m := New(context.Background(), t.TempDir())
	t.Cleanup(m.Close)
	m.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		f, e := os.Open(p)
		return &http.Response{StatusCode: 200, Body: f}, e
	})}
	if err := m.Set(true, core.GeoDatabaseVersion, "test"); err != nil {
		t.Fatal(err)
	}
	m.wg.Wait()
	if m.Status().State != "ready" {
		t.Fatal(m.Status())
	}
	return m
}
func TestGeoRealDatabaseRestoreAndUnload(t *testing.T) {
	m := realManager(t)
	ip := netip.MustParseAddr("8.8.8.8")
	if country := m.Country(ip); country != "US" {
		t.Fatal(country)
	}
	for _, a := range []string{"127.0.0.1", "10.0.0.1", "::1"} {
		if m.Country(netip.MustParseAddr(a)) != "" {
			t.Fatal(a)
		}
	}
	restored := New(context.Background(), filepath.Dir(m.dir))
	defer restored.Close()
	waitState(t, restored, "ready")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				restored.Country(ip)
			}
		}()
	}
	if err := restored.Set(false, "", "test-off"); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if restored.Country(ip) != "" {
		t.Fatal("reader still active")
	}
	disabled := New(context.Background(), filepath.Dir(m.dir))
	defer disabled.Close()
	if disabled.Status().State != "disabled" {
		t.Fatal("disabled state not restored")
	}
}
func BenchmarkGeoCountry(b *testing.B) {
	m := realManager(b)
	ips := []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("2606:4700:4700::1111")}
	i := 0
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		m.Country(ips[i%len(ips)])
		i++
	}
}

// Run this test alone under /usr/bin/time (or a Linux RSS sampler), against the
// same test binary with -test.run '^$' for a process baseline.
func TestGeoResidentFootprint(t *testing.T) {
	m := realManager(t)
	for i := uint32(0); i < 100000; i++ {
		x := i * 2654435761
		m.Country(netip.AddrFrom4([4]byte{byte(x >> 24), byte(x >> 16), byte(x >> 8), byte(x)}))
	}
	t.Logf("mapped database: %d bytes", m.Status().Bytes)
}

// A geo switch turned off and on again while the first download runs.
func TestGeoToggleDuringADownloadStartsANewOne(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 8)
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			started <- struct{}{}
			<-r.Context().Done()
			time.Sleep(300 * time.Millisecond) // work that does not stop at once (verify, disk)
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	m := newManager(context.Background(), t.TempDir(), client)
	defer m.Close()
	if err := m.Set(true, core.GeoDatabaseVersion, "r1"); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := m.Set(false, core.GeoDatabaseVersion, "r2"); err != nil {
		t.Fatal(err)
	}
	if err := m.Set(true, core.GeoDatabaseVersion, "r3"); err != nil {
		t.Fatal(err)
	}
	// The cancelled download of r1 has not returned yet. r3 must run its own: without one the
	// node stayed "downloading" for good, and the panel's resends were taken for "already at it".
	deadline := time.Now().Add(5 * time.Second)
	for m.Status().State == "downloading" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if st := m.Status(); st.State == "downloading" || calls.Load() < 2 {
		t.Fatalf("stuck: %+v after %d download request(s)", st, calls.Load())
	}
}
