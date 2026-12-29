package edge

import (
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func entry(primary, hostname, deploy string, size int) *cacheEntry {
	return &cacheEntry{primary: primary, host: hostname, deploy: deploy, path: "/" + primary, status: 200,
		header: http.Header{"Content-Type": {"text/plain"}}, body: []byte(strings.Repeat("x", size)),
		storedAt: time.Now().Add(-time.Minute), ttl: time.Hour, sie: -1}
}

// An agent restart (every upgrade is one) used to start with an empty memory tier, which is
// where every body up to 512 KiB lives. The edge now saves it when it stops and the next
// process puts it back, in the memory tier, with nothing left behind on disk.
func TestMemoryTierSurvivesARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "edge-cache")
	s := newCacheStore(dir, quietLog())
	small, older, big := entry("small", "a.example", "dep_1", 2000), entry("older", "a.example", "dep_1", 100), entry("big", "a.example", "dep_1", cacheMemoryThreshold+1)
	older.storedAt = older.storedAt.Add(-time.Hour)
	for _, e := range []*cacheEntry{older, small, big} {
		if !s.put(e) {
			t.Fatalf("put %s", e.primary)
		}
	}
	if st := s.stats(); st.memEntries != 2 || st.diskEntries != 1 {
		t.Fatalf("before: %+v", st)
	}
	if n := s.persistMemory(); n != 2 {
		t.Fatalf("saved %d memory entries, want 2", n)
	}

	next := newCacheStore(dir, quietLog())
	next.load()
	st := next.stats()
	if st.memEntries != 2 || st.diskEntries != 1 || st.memBytes != 2100 || st.diskBytes != int64(cacheMemoryThreshold+1) {
		t.Fatalf("after restart: %+v", st)
	}
	got := next.getEntry(small.key)
	if got == nil || got.disk || string(got.body) != string(small.body) || got.file != "" || got.host != "a.example" || got.deploy != "dep_1" || got.ttl != time.Hour {
		t.Fatalf("restored entry %+v", got)
	}
	// The newest stored is the most recently used, as the disk tier's order after a restart.
	if next.newestMemEntry().primary != "small" {
		t.Fatal("memory LRU order was not rebuilt by stored time")
	}
	// An entry is in one tier: the memory entries' files are gone, the disk entry's stay.
	names, _ := os.ReadDir(dir)
	if len(names) != 2 {
		t.Fatalf("%d files left, want the disk entry's two", len(names))
	}
	// So a second restart without a save (a crash) starts those entries empty, never stale.
	crashed := newCacheStore(dir, quietLog())
	crashed.load()
	if st := crashed.stats(); st.memEntries != 0 || st.diskEntries != 1 {
		t.Fatalf("after a crash: %+v", st)
	}
	// The memory limit still holds for what comes back.
	if n := next.persistMemory(); n != 2 {
		t.Fatal(n)
	}
	tight := newCacheStore(dir, quietLog())
	tight.configure(small.cost(), cacheDiskDefault, cacheMaxObjectDefault) // room for one of the two
	tight.load()
	if st := tight.stats(); st.memBytes > 2000 || st.memEntries != 1 {
		t.Fatalf("over the memory limit after a restart: %+v", st)
	}
	// Without a cache directory nothing is saved and nothing fails.
	if n := newCacheStore("", quietLog()).persistMemory(); n != 0 {
		t.Fatal(n)
	}
}

// The request counters are the cache's history on the node page: they continue after a restart.
func TestCacheCountersSurviveARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "edge-cache")
	c := newEdgeCache(dir, quietLog(), time.Now)
	c.hits.Store(40)
	c.misses.Store(10)
	c.stale.Store(3)
	c.revalidated.Store(2)
	c.bypass.Store(7)
	hc := c.host("a.example")
	hc.hits.Store(30)
	hc.misses.Store(5)
	if !c.st.put(entry("p", "a.example", "dep_1", 10)) {
		t.Fatal("put")
	}
	c.close()

	next := newEdgeCache(dir, quietLog(), time.Now)
	st := next.status()
	if st.Hits != 40 || st.Misses != 10 || st.Stale != 3 || st.Revalidated != 2 || st.Bypass != 7 || st.Entries != 1 {
		t.Fatalf("%+v", st)
	}
	if len(st.Hosts) != 1 || st.Hosts[0].Host != "a.example" || st.Hosts[0].Hits != 30 || st.Hosts[0].Misses != 5 {
		t.Fatalf("hosts %+v", st.Hosts)
	}
	// The counters file is not a cache entry: loading leaves it alone.
	if _, err := os.Stat(filepath.Join(dir, cacheCountersFile)); err != nil {
		t.Fatal(err)
	}
	// A damaged file starts from zero instead of failing the edge.
	if err := os.WriteFile(filepath.Join(dir, cacheCountersFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := newEdgeCache(dir, quietLog(), time.Now).status(); st.Hits != 0 {
		t.Fatalf("%+v", st)
	}
	// A disabled cache saves its counters and no entries.
	off := newEdgeCache(filepath.Join(t.TempDir(), "off"), quietLog(), time.Now)
	off.configure(&agentpb.EdgeCacheConfig{Enabled: false})
	off.hits.Store(1)
	off.close()
}

// A purge travels in the edge table until newer ones push it out. The table is saved for the
// next start, and applying the saved table ran every purge in it again: a host purged once
// lost its cache at every agent restart from then on.
func TestSavedPurgesDoNotRunAgainAfterARestart(t *testing.T) {
	base := t.TempDir()
	cfg := Config{Log: quietLog(), StateFile: filepath.Join(base, "edge-table.json"), CacheDir: filepath.Join(base, "edge-cache")}
	table := func(version string, purges ...*agentpb.EdgePurge) *agentpb.ApplyEdge {
		return &agentpb.ApplyEdge{Version: version, Purge: purges, Hosts: []*agentpb.EdgeHost{{Host: host,
			Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:80"}}, Deployment: &agentpb.EdgeDeployment{DeploymentId: "dep_1"}}}}
	}
	purge := &agentpb.EdgePurge{Id: "p1", Host: host}
	e := New(cfg)
	if err := e.Apply(table("1")); err != nil {
		t.Fatal(err)
	}
	if !e.cache.st.put(entry("before", host, "dep_1", 10)) {
		t.Fatal("put")
	}
	// The purge runs once, when it arrives.
	if err := e.Apply(table("2", purge)); err != nil {
		t.Fatal(err)
	}
	if st := e.cache.st.stats(); st.memEntries != 0 {
		t.Fatalf("the purge did not run: %+v", st)
	}
	// Cached after the purge: this is what a restart must keep.
	if !e.cache.st.put(entry("after", host, "dep_1", 10)) {
		t.Fatal("put")
	}
	e.cache.close()

	restarted := New(cfg)
	if st := restarted.cache.st.stats(); st.memEntries != 1 {
		t.Fatalf("the saved purge ran again at start: %+v", st)
	}
	// The same purge pushed again by the panel is still not new; a new one runs.
	if err := restarted.Apply(table("3", purge)); err != nil {
		t.Fatal(err)
	}
	if st := restarted.cache.st.stats(); st.memEntries != 1 {
		t.Fatalf("a purge that already ran ran again: %+v", st)
	}
	if err := restarted.Apply(table("4", purge, &agentpb.EdgePurge{Id: "p2", Host: host})); err != nil {
		t.Fatal(err)
	}
	if st := restarted.cache.st.stats(); st.memEntries != 0 {
		t.Fatalf("a new purge did not run: %+v", st)
	}
}

// The analytics injection counters are what the panel shows per host. They continue across an
// agent restart, and a host that left the table is not carried along for ever.
func TestAnalyticsCountersSurviveARestart(t *testing.T) {
	base := t.TempDir()
	cfg := Config{Log: quietLog(), StateFile: filepath.Join(base, "edge-table.json")}
	table := func(version string, hosts ...string) *agentpb.ApplyEdge {
		ae := &agentpb.ApplyEdge{Version: version}
		for _, h := range hosts {
			ae.Hosts = append(ae.Hosts, &agentpb.EdgeHost{Host: h, Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:80"}}})
		}
		return ae
	}
	e := New(cfg)
	if err := e.Apply(table("1", "a.example", "b.example")); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		e.analytics.add("a.example", OutcomeInjected)
	}
	e.analytics.add("a.example", SkipCSP)
	e.analytics.add("b.example", OutcomeInjected)
	e.saveAnalytics()

	next := New(cfg)
	got := next.AnalyticsCounts()
	if got["a.example"][OutcomeInjected] != 5 || got["a.example"][SkipCSP] != 1 || got["b.example"][OutcomeInjected] != 1 {
		t.Fatalf("after the restart: %v", got)
	}
	// Nothing changed: nothing is written again.
	st, _ := os.Stat(next.analyticsPath())
	next.saveAnalytics()
	if again, _ := os.Stat(next.analyticsPath()); !again.ModTime().Equal(st.ModTime()) {
		t.Fatal("unchanged counters were written again")
	}
	// b.example leaves the table: its counters are not kept.
	if err := next.Apply(table("2", "a.example")); err != nil {
		t.Fatal(err)
	}
	next.analytics.add("a.example", OutcomeInjected)
	next.saveAnalytics()
	third := New(cfg)
	got = third.AnalyticsCounts()
	if got["a.example"][OutcomeInjected] != 6 || got["b.example"] != nil {
		t.Fatalf("after a host left: %v", got)
	}
	// A damaged file starts from zero; an edge without a state file keeps nothing and fails nothing.
	if err := os.WriteFile(third.analyticsPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := New(cfg).AnalyticsCounts(); len(got) != 0 {
		t.Fatalf("%v", got)
	}
	plain := New(Config{Log: quietLog()})
	plain.analytics.add("a.example", OutcomeInjected)
	plain.saveAnalytics()
}

func TestCacheStoreLoadCleansOrphanTmpMeta(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "edge-cache")
	s := newCacheStore(dir, quietLog())
	big := entry("big", "a.example", "dep_1", cacheMemoryThreshold+1)
	if !s.put(big) {
		t.Fatal("put disk entry failed")
	}
	orphan := filepath.Join(dir, ".tmp-meta-orphan-12345")
	if err := os.WriteFile(orphan, []byte(`{"partial":`), 0o600); err != nil {
		t.Fatal(err)
	}
	counters := filepath.Join(dir, cacheCountersFile)
	if err := os.WriteFile(counters, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	next := newCacheStore(dir, quietLog())
	next.load()

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("expected orphan .tmp-meta-* file to be deleted on load, stat err=%v", err)
	}
	if _, err := os.Stat(counters); err != nil {
		t.Fatalf("counters.json should not be removed: %v", err)
	}
	if st := next.stats(); st.diskEntries != 1 {
		t.Fatalf("expected valid disk entry preserved, got %+v", st)
	}
}
