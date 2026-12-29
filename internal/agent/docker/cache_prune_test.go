package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/agentpb"
)

func TestCachesForgetContainersThatAreGone(t *testing.T) {
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_ = json.NewEncoder(w).Encode([]container.Summary{{ID: "live", Labels: map[string]string{LabelInstance: "i1"}}})
			return
		}
		http.NotFound(w, r)
	}))
	rt := &Runtime{
		cli:              cli,
		log:              slog.New(slog.DiscardHandler),
		prev:             map[string]cpuSample{},
		logRedactorCache: map[string]cachedLogRedactor{"live": {}, "gone": {}},
		cgroupCache:      map[string]cgroupMeta{"live": {disabled: true}, "gone": {disabled: true}},
	}
	if _, err := rt.Stats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := rt.logRedactorCache["live"]; !ok || len(rt.logRedactorCache) != 1 {
		t.Errorf("log redactors kept: %d, want only the live container's", len(rt.logRedactorCache))
	}
	if _, err := rt.SystemMemory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := rt.cgroupCache["live"]; !ok || len(rt.cgroupCache) != 1 {
		t.Errorf("cgroup entries kept: %d, want only the live container's", len(rt.cgroupCache))
	}
}

// A replenish run that waits for a panel sync must not bring the older spec back.
func TestWarmReplenishUsesTheLatestSpec(t *testing.T) {
	orig := warmReplenishDebounce
	warmReplenishDebounce = time.Millisecond
	defer func() { warmReplenishDebounce = orig }()

	var mu sync.Mutex
	var asked strings.Builder
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _ := url.QueryUnescape(r.URL.String())
		mu.Lock()
		asked.WriteString(u + "\n")
		mu.Unlock()
		http.NotFound(w, r)
	}))
	saw := func(s string) bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(asked.String(), s)
	}
	rt := &Runtime{
		cli: cli, log: slog.New(slog.DiscardHandler),
		pulls:        NewPullLedger("", slog.New(slog.DiscardHandler)),
		warmClaims:   map[string]warmClaim{},
		lastWarmSync: &agentpb.SandboxPoolSync{PrepullImages: []string{"registry.example/old:1"}},
	}
	defer rt.Close()

	rt.warmSyncMu.Lock() // a panel sync is running
	rt.scheduleWarmReplenish()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rt.warmReplenishMu.Lock()
		if rt.warmReplenishTimer == nil { // the run started
			rt.lastWarmSync = &agentpb.SandboxPoolSync{PrepullImages: []string{"registry.example/new:1"}}
			rt.warmReplenishMu.Unlock()
			break
		}
		rt.warmReplenishMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("the replenish run never started")
		}
		time.Sleep(time.Millisecond)
	}
	rt.warmSyncMu.Unlock()
	for !saw("registry.example/new") && !saw("registry.example/old") {
		if time.Now().After(deadline) {
			t.Fatalf("no image was asked for:\n%s", asked.String())
		}
		time.Sleep(time.Millisecond)
	}
	rt.warmSyncMu.Lock() // wait for the run to end
	rt.warmSyncMu.Unlock()
	if saw("registry.example/old") {
		t.Fatalf("the replaced spec was applied:\n%s", asked.String())
	}
}
