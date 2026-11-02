package geoplugin

import (
	"context"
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
