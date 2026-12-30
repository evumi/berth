package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

func TestCgroupV2ParsersAndSlimStats(t *testing.T) {
	if rel, ok := parseCgroupV2RelPath([]byte("0::/system.slice/docker-abc123.scope\n")); !ok || rel != "/system.slice/docker-abc123.scope" {
		t.Fatalf("parseCgroupV2RelPath = (%q, %v)", rel, ok)
	}
	if _, ok := parseCgroupV2RelPath([]byte("0::/foo/../bar\n")); ok {
		t.Fatal("traversal path accepted")
	}
	if ns, ok := parseCPUStatUsageNS([]byte("usage_usec 1234567\nuser_usec 1000\n")); !ok || ns != 1234567000 {
		t.Fatalf("parseCPUStatUsageNS = (%d, %v)", ns, ok)
	}
	if inact, ok := parseMemoryStatInactiveFile([]byte("anon 100\ninactive_file 4096\nfile 8192\n")); !ok || inact != 4096 {
		t.Fatalf("parseMemoryStatInactiveFile = (%d, %v)", inact, ok)
	}
	netDev := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  100000     100    0    0    0     0          0         0   100000     100    0    0    0     0       0          0
  eth0:   12345      10    0    0    0     0          0         0    67890      20    0    0    0     0       0          0
  eth1:    1000       2    0    0    0     0          0         0     2000       3    0    0    0     0       0          0
`
	rx, tx, ok := parseProcNetDev([]byte(netDev))
	if !ok || rx != 13345 || tx != 69890 {
		t.Fatalf("parseProcNetDev = (%d, %d, %v), want (13345, 69890, true)", rx, tx, ok)
	}

	rawJSON := `{"read":"2026-04-01T12:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":500000000}},"memory_stats":{"usage":104857600,"stats":{"inactive_file":4194304,"ignored_key":999}},"networks":{"eth0":{"rx_bytes":100,"tx_bytes":200}}}`
	s, err := decodeSlimStats(strings.NewReader(rawJSON))
	if err != nil {
		t.Fatal(err)
	}
	if s.CPUStats.CPUUsage.TotalUsage != 500000000 {
		t.Fatalf("cpu = %d", s.CPUStats.CPUUsage.TotalUsage)
	}
	gotMem := slimUsedMemory(s.MemoryStats.Usage, s.MemoryStats.Stats.InactiveFile, s.MemoryStats.Stats.TotalInactiveFile)
	if gotMem != 104857600-4194304 {
		t.Fatalf("mem = %d", gotMem)
	}
	gotMem2, err := decodeSlimMemStats(strings.NewReader(rawJSON))
	if err != nil || gotMem2 != gotMem {
		t.Fatalf("decodeSlimMemStats = (%d, %v)", gotMem2, err)
	}
}

func TestParseRFC3339NanoBytesMatchesStdlibAndZeroAllocs(t *testing.T) {
	cases := []string{
		"2026-11-12T02:47:37Z",
		"2026-11-12T02:47:37.8Z",
		"2026-11-12T02:47:37.808Z",
		"2026-11-12T02:47:37.808563613Z",
		"2024-02-29T23:59:59.999999999Z",
	}
	for _, tc := range cases {
		want, err := time.Parse(time.RFC3339Nano, tc)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := parseRFC3339NanoBytes([]byte(tc))
		if !ok || !got.Equal(want) {
			t.Fatalf("%q: got (%v, %v), want %v", tc, got, ok, want)
		}
	}
	for _, bad := range []string{"", "2026-02-29T00:00:00Z", "2026-11-12T02:47:37+02:00", "2026-11-12T02:47:37.Z", "not-a-timestamp"} {
		if _, ok := parseRFC3339NanoBytes([]byte(bad)); ok {
			t.Fatalf("expected false for %q", bad)
		}
	}
	raw := []byte("2026-11-12T02:47:37.808563613Z")
	allocs := testing.AllocsPerRun(100, func() {
		if _, ok := parseRFC3339NanoBytes(raw); !ok {
			t.Fatal("parse failed")
		}
	})
	if allocs != 0 {
		t.Fatalf("parseRFC3339NanoBytes allocated %.1f times/op, want 0", allocs)
	}
}

func TestLogRedactorCacheAndInvalidation(t *testing.T) {
	r := &Runtime{redact: map[string][]string{"inst_1": {"supersecret1"}}}
	ins := container.InspectResponse{
		ID: "ctr_1",
		Config: &container.Config{
			Labels: map[string]string{LabelInstance: "inst_1", LabelRedactEnv: "API_KEY"},
			Env:    []string{"API_KEY=envsecret2"},
		},
	}
	red1, err := r.logRedactor(context.Background(), ins, "inst_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	red2, err := r.logRedactor(context.Background(), ins, "inst_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if red1 != red2 {
		t.Fatal("expected cached *redact.Redactor pointer reuse")
	}
	// AddRedact invalidates cache via redactGen bump.
	r.AddRedact("inst_1", []string{"rotated_key_3"})
	red3, err := r.logRedactor(context.Background(), ins, "inst_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if red3 == red1 {
		t.Fatal("expected cache invalidation after AddRedact")
	}
	if got := red3.String("x rotated_key_3 y"); got != "x *** y" {
		t.Fatalf("rotated secret not redacted: %q", got)
	}
}

func TestPullImageWithPullOrgRecordsLedger(t *testing.T) {
	var pulls atomic.Int32
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/images/json"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			pulls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"Pull complete"}` + "\n"))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(image.InspectResponse{ID: "sha256:pulled123"})
		default:
			http.NotFound(w, r)
		}
	}))
	ledger := NewPullLedger("", slog.New(slog.DiscardHandler))
	rt := &Runtime{
		cli:    cli,
		engine: engine.Config{Kind: engine.Docker},
		log:    slog.New(slog.DiscardHandler),
		pulls:  ledger,
	}
	a := &agentpb.RegistryAuth{Server: "reg.example", Username: "u", Password: "p"}
	ctx := WithPullOrg(context.Background(), "orgA", "prjA")
	if err := rt.PullImage(ctx, "reg.example/team/app:1", a); err != nil {
		t.Fatal(err)
	}
	if !ledger.allowed("sha256:pulled123", imageOwner{org: "orgA", project: "prjA"}) {
		t.Fatal("PullImage with WithPullOrg did not record project principal in PullLedger")
	}
	if ledger.allowed("sha256:pulled123", imageOwner{org: "orgB", project: "prjB"}) {
		t.Fatal("private PullImage leaked ledger access to another org")
	}
	// admitImage must now skip a redundant 2nd pull for orgA/prjA!
	if _, err := admitImage(context.Background(), cliImages{rt}, ledger, "reg.example/team/app:1", imageOwner{org: "orgA", project: "prjA"}, a); err != nil {
		t.Fatal(err)
	}
	if n := pulls.Load(); n != 1 {
		t.Fatalf("expected 1 total ImagePull (no redundant 2nd pull), got %d", n)
	}
}

func TestWarmTargetsAndAsyncReplenishAndSandboxCache(t *testing.T) {
	origDebounce := warmReplenishDebounce
	warmReplenishDebounce = 15 * time.Millisecond
	defer func() { warmReplenishDebounce = origDebounce }()

	type fakeCtr struct {
		id     string
		name   string
		labels map[string]string
		cpu    int64
		mem    int64
	}
	var mu sync.Mutex
	ctrs := map[string]*fakeCtr{}
	var nextID atomic.Int32
	var listCalls atomic.Int32
	var createdCount atomic.Int32

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(image.InspectResponse{ID: "sha256:alpine321"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct {
				Labels     map[string]string   `json:"Labels"`
				HostConfig container.HostConfig `json:"HostConfig"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			id := "ctr_warm_" + string(rune('a'+nextID.Add(1)))
			name := r.URL.Query().Get("name")
			mu.Lock()
			ctrs[id] = &fakeCtr{id: id, name: "/" + name, labels: body.Labels, cpu: body.HostConfig.NanoCPUs, mem: body.HostConfig.Memory}
			mu.Unlock()
			createdCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rename"):
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
			cid := parts[len(parts)-2]
			newName := r.URL.Query().Get("name")
			mu.Lock()
			if c, ok := ctrs[cid]; ok {
				c.name = "/" + newName
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			// Only lookups of this sandbox: the background replenisher lists the pool whenever it likes.
			if strings.Contains(r.URL.Query().Get("filters"), LabelSandbox+"=sbx_custom") {
				listCalls.Add(1)
			}
			mu.Lock()
			var items []container.Summary
			for _, c := range ctrs {
				items = append(items, container.Summary{
					ID:     c.id,
					Names:  []string{c.name},
					State:  container.StateRunning,
					Labels: c.labels,
				})
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(items)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
			cid := parts[len(parts)-2]
			mu.Lock()
			c := ctrs[cid]
			mu.Unlock()
			if c == nil {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:   c.id,
				Name: c.name,
				Config: &container.Config{
					Labels: c.labels,
				},
				HostConfig: &container.HostConfig{},
				State:      &container.State{Running: true},
			})
		default:
			http.NotFound(w, r)
		}
	}))

	ledger := NewPullLedger("", slog.New(slog.DiscardHandler))
	ledger.record("sha256:alpine321", principalAnyone)
	rt := &Runtime{
		cli:        cli,
		engine:     engine.Config{Kind: engine.Docker},
		log:        slog.New(slog.DiscardHandler),
		pulls:      ledger,
		warmClaims: map[string]warmClaim{},
	}
	defer rt.Close()

	// Sync a custom-spec WarmTarget (2000 mCPU, 1024 MiB RAM, 512 MiB disk, 256 pids).
	if err := rt.SyncSandboxPool(context.Background(), &agentpb.SandboxPoolSync{
		WarmTargets: []*agentpb.SandboxPoolTarget{{
			Image:     "alpine:3.21",
			Count:     1,
			CpuMilli:  2000,
			MemoryMb:  1024,
			DiskMb:    512,
			PidsLimit: 256,
		}},
	}); err != nil {
		t.Fatalf("SyncSandboxPool: %v", err)
	}
	if createdCount.Load() != 1 {
		t.Fatalf("expected 1 warm container created, got %d", createdCount.Load())
	}

	// Claiming with matching custom resource spec succeeds and triggers debounced async replenish!
	req := &agentpb.CreateSandbox{
		SandboxId:        "sbx_custom",
		OrgId:            "org_a",
		Image:            "alpine:3.21",
		CpuMilli:         2000,
		MemoryMb:         1024,
		DiskMb:           512,
		PidsLimit:        256,
		ReadonlyRootfs:   true,
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}
	claimedID, ok := rt.claimWarmContainer(context.Background(), req, "")
	if !ok || claimedID == "" {
		t.Fatal("failed to claim warm container with matching custom WarmTarget spec")
	}

	// Wait for debounced async warm replenishment to create a replacement warm container.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if createdCount.Load() >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if createdCount.Load() < 2 {
		t.Fatalf("expected async warm replenishment to create replacement container, created=%d", createdCount.Load())
	}

	// Test sbxCache in findSandboxContainer: second lookup must NOT call ContainerList!
	rt.cacheSandboxInfo("sbx_custom", claimedID, "org_a", false)
	beforeList := listCalls.Load()
	ins, found, err := rt.findSandboxContainer(context.Background(), "sbx_custom", "org_a")
	if err != nil || !found || ins.ID != claimedID {
		t.Fatalf("cached findSandboxContainer = (%q, %v, %v)", ins.ID, found, err)
	}
	if listCalls.Load() != beforeList {
		t.Fatalf("cached findSandboxContainer called ContainerList (%d -> %d)", beforeList, listCalls.Load())
	}
}
