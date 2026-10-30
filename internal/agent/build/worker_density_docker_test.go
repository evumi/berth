//go:build docker

package build

import (
	"context"
	"crypto/rand"
	"encoding/hex"

	"encoding/json"
	"fmt"
	"github.com/evumi/berth/internal/workerbundle"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type workerSample struct {
	SampleTime int64  `json:"sample_time_unix_ns"`
	Memory     uint64 `json:"cgroup_memory_bytes"`
	Anonymous  uint64 `json:"anonymous_bytes"`
	FileCache  uint64 `json:"file_cache_bytes"`
	Kernel     uint64 `json:"kernel_bytes"`
	WorkingSet uint64 `json:"working_set_bytes"`
	CPU        uint64 `json:"cpu_total_ns"`
	Throttled  uint64 `json:"throttled_ns"`
}
type workerInstanceReport struct {
	Project             string       `json:"project"`
	StartMS             float64      `json:"start_ms"`
	IdleCPUMilli        float64      `json:"idle_cpu_milli"`
	Idle                workerSample `json:"idle"`
	PeakMemory          uint64       `json:"peak_cgroup_memory_bytes"`
	PeakWorkingSet      uint64       `json:"peak_working_set_bytes"`
	CPUMilli            float64      `json:"loaded_cpu_milli"`
	ThrottledNS         uint64       `json:"loaded_throttled_ns"`
	CPUWindowStartedAt  time.Time    `json:"cpu_window_started_at"`
	CPUWindowFinishedAt time.Time    `json:"cpu_window_finished_at"`
	Counter             int          `json:"counter"`
	Receipts            int          `json:"receipts"`
}
type workerLoadReport struct {
	StartedAt   time.Time              `json:"started_at"`
	FinishedAt  time.Time              `json:"finished_at"`
	Workload    string                 `json:"workload"`
	Projects    int                    `json:"projects"`
	Concurrency int                    `json:"concurrency_total"`
	Requests    int                    `json:"requests"`
	Success     int                    `json:"success"`
	Errors      map[string]int         `json:"errors"`
	Seconds     float64                `json:"seconds"`
	RPS         float64                `json:"success_per_second"`
	P50         float64                `json:"p50_ms"`
	P95         float64                `json:"p95_ms"`
	P99         float64                `json:"p99_ms"`
	Instances   []workerInstanceReport `json:"instances"`
}
type workerReplaceReport struct {
	workerLoadReport
	DurableReceipts         int     `json:"durable_receipts"`
	MissingSuccessfulWrites int     `json:"missing_successful_writes"`
	UnconfirmedWrites       int     `json:"unconfirmed_writes"`
	DrainActive             int     `json:"active_at_on_stop"`
	AfterPromotionSuccess   int     `json:"success_after_promotion"`
	StopMS                  float64 `json:"stop_ms"`
	ReplacementStartMS      float64 `json:"replacement_start_ms"`
}
type workerBenchInstance struct {
	id, url, project, volume             string
	start                                time.Duration
	createBegin, created, started, ready time.Time
}

const densityDatabase = `import {openBunDocumentStore} from '@evumi/berth/documents/bun';
export const store=await openBunDocumentStore(Bun.env.BERTH_SQLITE_PATH);
export const counters=store.collection('counters');
export const writes=store.collection('writes');
if(!await counters.findOne({_id:'main'})) await counters.insertOne({_id:'main',n:0,project:Bun.env.PROJECT_KEY});
`
const densityFunction = `import {counters,writes} from '@/lib/db';
export async function POST(ctx){
 const id=ctx.query.get('id');const project=ctx.query.get('project');
 if(project!==Bun.env.PROJECT_KEY) return new Response('project mismatch',{status:409});
 const marker=ctx.state.get('id');
 await Bun.sleep(Number(ctx.query.get('delay')||2));
 if(marker!==id||ctx.state.get('id')!==id) return new Response('context leak',{status:500});
 await counters.updateOne({_id:'main'},{$inc:{n:1}});
 await writes.insertOne({_id:id,project});
 return {ok:true,project,id};
}
export async function GET(ctx){
 const count=await counters.findOne({_id:'main'});
 const stopped=Bun.file('/data/stopped.json');
 return {counter:count.n,project:count.project,receipts:await writes.countDocuments(),active:ctx.runtime.state.get('active'),stopped:await stopped.exists()?await stopped.json():null};
}`
const densityInterceptor = `import {store} from '@/lib/db';
export const onStart=runtime=>{runtime.state.set('active',0)};
export default async(ctx,next)=>{
 ctx.state.set('id',ctx.query.get('id'));
 ctx.runtime.state.set('active',ctx.runtime.state.get('active')+1);
 try{return await next(ctx)}finally{ctx.runtime.state.set('active',ctx.runtime.state.get('active')-1)}
};
export const onStop=async runtime=>{await Bun.write('/data/stopped.json',JSON.stringify({active:runtime.state.get('active')}));store.close()};`

const workerBenchLabel = "berth-worker-bench-run"

func workerDensityFiles() map[string]string {
	return map[string]string{"lib/db.ts": densityDatabase, "functions/index.ts": densityFunction, "__interceptor__.ts": densityInterceptor,
		"functions/hello.ts":    `export const GET=ctx=>({ok:true,project:Bun.env.PROJECT_KEY,id:ctx.query.get('id'),message:'hello'});`,
		"functions/receipts.ts": `import {writes} from '@/lib/db';export const GET=async ctx=>(await writes.find().skip(Number(ctx.query.get('skip')||0)).limit(1000).toArray()).map(row=>row._id);`}
}

// Export only trusted fixture source so real nodes need no test BuildKit daemon.
func TestWorkerBenchExport(t *testing.T) {
	parent := os.Getenv("BERTH_TEST_WORKER_EXPORT")
	if parent == "" {
		t.Skip("set BERTH_TEST_WORKER_EXPORT to an existing output directory")
	}
	dir, err := workerbundle.Write(parent, workerbundle.Source{Files: workerDensityFiles(), Database: "sqlite", Revision: "worker-density-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture context: %s", dir)
}

func newWorkerDensityEnv(t *testing.T) *env {
	t.Helper()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := docker.Ping(context.Background(), client.PingOptions{}); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, docker: docker, prefix: "berth-worker-bench-", run: hex.EncodeToString(b)}
	if run := os.Getenv("BERTH_TEST_WORKER_RUN_ID"); run != "" {
		if _, err := hex.DecodeString(run); err != nil || (len(run) != 16 && len(run) != 32) {
			t.Fatal("BERTH_TEST_WORKER_RUN_ID must contain 16 or 32 hexadecimal characters")
		}
		e.run = strings.ToLower(run)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		f := client.Filters{}.Add("label", workerBenchLabel+"="+e.run)
		if list, err := docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f}); err == nil {
			for _, c := range list.Items {
				_, _ = docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
			}
		}
		if list, err := docker.VolumeList(ctx, client.VolumeListOptions{Filters: f}); err == nil {
			for _, v := range list.Items {
				_, _ = docker.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{Force: true})
			}
		}
		if list, err := docker.NetworkList(ctx, client.NetworkListOptions{Filters: f}); err == nil {
			for _, n := range list.Items {
				_, _ = docker.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{})
			}
		}
		for _, name := range e.images {
			_, _ = docker.ImageRemove(ctx, name, client.ImageRemoveOptions{PruneChildren: true})
		}
		_ = docker.Close()
	})
	return e
}

func workerBenchRuntime(fallback string) string {
	if value := os.Getenv("BERTH_TEST_WORKER_RUNTIME"); value != "" {
		return value
	}
	return fallback
}
func workerBenchNumbers(t *testing.T, name string, defaults []int) []int {
	if raw := os.Getenv(name); raw != "" {
		var nums []int
		for _, v := range strings.Split(raw, ",") {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 128 {
				t.Fatalf("invalid %s", name)
			}
			nums = append(nums, n)
		}
		return nums
	}
	return defaults
}
func workerBenchSizes(t *testing.T) []int {
	return workerBenchNumbers(t, "BERTH_TEST_WORKER_COUNTS", []int{1, 4, 8})
}
func workerBenchDuration(t *testing.T) time.Duration {
	if raw := os.Getenv("BERTH_TEST_WORKER_DURATION"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 || d > time.Minute {
			t.Fatal("invalid BERTH_TEST_WORKER_DURATION")
		}
		return d
	}
	return 0
}
func workerBenchWorkloads(t *testing.T) []string {
	values := []string{"hello", "documents"}
	if raw := os.Getenv("BERTH_TEST_WORKER_WORKLOADS"); raw != "" {
		values = strings.Split(raw, ",")
	}
	for _, v := range values {
		if v != "hello" && v != "documents" {
			t.Fatal("invalid BERTH_TEST_WORKER_WORKLOADS")
		}
	}
	return values
}

func TestWorkerConcurrentDensity(t *testing.T) {
	if os.Getenv("BERTH_TEST_WORKER_BENCH") == "" {
		t.Skip("set BERTH_TEST_WORKER_BENCH=1 for container density acceptance")
	}
	e := newWorkerDensityEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	req := workerRequest()
	req.OrgId = e.org("density")
	req.Image = e.image("worker-density")
	req.WorkerFiles = workerDensityFiles()
	if supplied := os.Getenv("BERTH_TEST_WORKER_IMAGE"); supplied != "" {
		req.Image = supplied
	} else {
		b, err := New(Config{Docker: e.docker, Mode: ModeStandard, NamePrefix: e.prefix + e.run + "-", Labels: map[string]string{workerBenchLabel: e.run}, BuildkitImage: os.Getenv("BERTH_TEST_BUILDKIT_IMAGE")})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		var log logBuf
		if _, err := b.Build(ctx, req, log.write); err != nil {
			t.Fatalf("density build: %v\n%s", err, log.String())
		}
	}
	info, err := e.docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		t.Fatal(err)
	}
	image, err := e.docker.ImageInspect(ctx, req.Image)
	if err != nil {
		t.Fatal(err)
	}
	report := map[string]any{"runtime": "Bun " + workerbundle.BunVersion, "container_runtime": workerBenchRuntime(info.Info.DefaultRuntime), "environment": os.Getenv("BERTH_TEST_WORKER_ENVIRONMENT"), "docker_version": info.Info.ServerVersion, "host_cpus": info.Info.NCPU, "host_memory_bytes": info.Info.MemTotal, "container_memory_limit_bytes": 128 << 20, "container_cpu_milli": 250, "image_size_bytes": image.Size, "scope": "Whole Worker cgroups including Bun, current SDK and SQLite WAL/FULL; excludes shared panel, agent, Docker daemon and buildkitd. Each POST performs one document $inc and one receipt insert, with an asynchronous interleaving delay. Latency percentiles include all HTTP attempts, including failures during replacement. CPU averages use actual per-container sample windows, which include a small sampling tail outside the HTTP workload window.", "recorded_at": time.Now().UTC()}
	var cases []workerLoadReport
	for _, n := range workerBenchSizes(t) {
		for _, concurrency := range workerBenchNumbers(t, "BERTH_TEST_WORKER_CONCURRENCY", []int{32}) {
			for _, workload := range workerBenchWorkloads(t) {
				t.Logf("density phase: %s, %d projects, %d requests in flight, minimum 1000 requests per project", workload, n, concurrency)
				instances := make([]workerBenchInstance, n)
				for i := range instances {
					instances[i] = startWorkerBench(t, ctx, e, req.Image, fmt.Sprintf("p%d-%d", n, i), "")
				}
				idleBefore := make([]workerSample, n)
				for i, ins := range instances {
					idleBefore[i] = sampleWorker(t, ctx, e, ins.id)
				}
				time.Sleep(time.Second)
				initial := make([]workerSample, n)
				peak := make([]workerSample, n)
				for i, ins := range instances {
					initial[i] = sampleWorker(t, ctx, e, ins.id)
					peak[i] = initial[i]
				}
				stopSample := make(chan struct{})
				sampleDone := make(chan struct{})
				go func() {
					defer close(sampleDone)
					ticker := time.NewTicker(100 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-stopSample:
							return
						case <-ticker.C:
							for i, ins := range instances {
								s := sampleWorker(t, ctx, e, ins.id)
								peak[i].Memory = max(peak[i].Memory, s.Memory)
								peak[i].WorkingSet = max(peak[i].WorkingSet, s.WorkingSet)
							}
						}
					}
				}()
				urls := make([]string, n)
				projects := make([]string, n)
				for i, ins := range instances {
					urls[i] = ins.url
					projects[i] = ins.project
				}
				load, successIDs := loadWorkerRequests(t, ctx, urls, projects, 1000, concurrency, 2, nil, nil, workload, workerBenchDuration(t))
				close(stopSample)
				<-sampleDone
				for i, ins := range instances {
					end := sampleWorker(t, ctx, e, ins.id)
					peak[i].Memory = max(peak[i].Memory, end.Memory)
					peak[i].WorkingSet = max(peak[i].WorkingSet, end.WorkingSet)
					state := workerState(t, ctx, ins.url)
					item := workerInstanceReport{Project: ins.project, IdleCPUMilli: workerCPUMilli(idleBefore[i], initial[i]), StartMS: float64(ins.start.Microseconds()) / 1000, Idle: initial[i], PeakMemory: peak[i].Memory, PeakWorkingSet: peak[i].WorkingSet, CPUMilli: workerCPUMilli(initial[i], end), CPUWindowStartedAt: time.Unix(0, initial[i].SampleTime).UTC(), CPUWindowFinishedAt: time.Unix(0, end.SampleTime).UTC(), ThrottledNS: end.Throttled - initial[i].Throttled, Counter: int(state["counter"].(float64)), Receipts: int(state["receipts"].(float64))}
					load.Instances = append(load.Instances, item)
					expected := 0
					if workload == "documents" {
						for id := range successIDs {
							if strings.HasPrefix(id, ins.project+"-") {
								expected++
							}
						}
					}
					if item.Counter != expected || item.Receipts != expected || state["project"] != ins.project {
						t.Errorf("project %s lost/foreign writes: %+v", ins.project, state)
					}
					removeWorkerBench(t, ctx, e, ins, true)
				}
				cases = append(cases, load)
				if load.Success != load.Requests || len(load.Errors) != 0 {
					t.Errorf("load errors for %d projects: %+v", n, load.Errors)
				}
				t.Logf("%s/%d projects/%d concurrency: %.1f req/s p50 %.2f ms p95 %.2f ms success=%d errors=%v", workload, n, concurrency, load.RPS, load.P50, load.P95, load.Success, load.Errors)
			}
		}
	}
	report["density"] = cases
	report["run_id"] = e.run
	if os.Getenv("BERTH_TEST_WORKER_SKIP_REPLACEMENT") == "1" {
		writeWorkerBenchReport(t, report)
		return
	}
	t.Log("replacement phase: continuous writes through a stable local proxy, SIGTERM drain and same-volume replacement")
	before := startWorkerBench(t, ctx, e, req.Image, "replacement", "")
	var backend atomic.Value
	backend.Store(before.url)
	proxy := httptest.NewServer(&httputil.ReverseProxy{Director: func(r *http.Request) {
		u, _ := url.Parse(backend.Load().(string))
		r.URL.Scheme = u.Scheme
		r.URL.Host = u.Host
	}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(503) }})
	defer proxy.Close()
	var replaced workerBenchInstance
	var stopMS float64
	var promoted atomic.Bool
	var afterPromotion atomic.Int64
	started := make(chan struct{})
	replaceDone := make(chan struct{})
	go func() {
		defer close(replaceDone)
		<-started
		time.Sleep(100 * time.Millisecond)
		start := time.Now()
		removeWorkerBench(t, ctx, e, before, false)
		stopMS = float64(time.Since(start).Microseconds()) / 1000
		time.Sleep(100 * time.Millisecond)
		replaced = startWorkerBench(t, ctx, e, req.Image, "replacement", before.volume)
		backend.Store(replaced.url)
		promoted.Store(true)
	}()
	load, successIDs := loadWorkerRequests(t, ctx, []string{proxy.URL}, []string{"replacement"}, 6000, 32, 20, started, func() {
		if promoted.Load() {
			afterPromotion.Add(1)
		}
	}, "documents", 0)
	<-replaceDone
	if replaced.url == "" {
		t.Fatal("replacement failed to start")
	}
	// Check a request after promotion even if the finite workload completed during downtime.
	state := workerState(t, ctx, replaced.url)
	ids := map[string]bool{}
	for skip := 0; ; skip += 1000 {
		r, err := http.Get(fmt.Sprintf("%s/receipts?skip=%d", replaced.url, skip))
		if err != nil {
			t.Fatal(err)
		}
		var page []string
		err = json.NewDecoder(r.Body).Decode(&page)
		_ = r.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range page {
			ids[id] = true
		}
		if len(page) < 1000 {
			break
		}
	}
	missing := 0
	for id := range successIDs {
		if !ids[id] {
			missing++
		}
	}
	stopped, ok := state["stopped"].(map[string]any)
	if !ok {
		t.Fatalf("onStop did not complete: %+v", state)
	}
	replacement := workerReplaceReport{workerLoadReport: load, DurableReceipts: len(ids), MissingSuccessfulWrites: missing, UnconfirmedWrites: len(ids) - load.Success, DrainActive: int(stopped["active"].(float64)), AfterPromotionSuccess: int(afterPromotion.Load()), StopMS: stopMS, ReplacementStartMS: float64(replaced.start.Microseconds()) / 1000}
	if missing != 0 || replacement.DrainActive != 0 || int(state["counter"].(float64)) != len(ids) || load.Success == 0 || replacement.AfterPromotionSuccess == 0 {
		t.Errorf("replacement persistence/drain failed: %+v state %+v", replacement, state)
	}
	report["replacement"] = replacement
	removeWorkerBench(t, ctx, e, replaced, true)
	writeWorkerBenchReport(t, report)
	t.Logf("replacement: success=%d errors=%v, all successful writes durable=%v, active at onStop=%d", load.Success, load.Errors, missing == 0, replacement.DrainActive)
}

func writeWorkerBenchReport(t *testing.T, report map[string]any) {
	t.Helper()
	if path := os.Getenv("BERTH_TEST_WORKER_REPORT"); path != "" {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func startWorkerBench(t *testing.T, ctx context.Context, e *env, image, project, volumeName string) workerBenchInstance {
	t.Helper()
	if volumeName == "" {
		volumeName = e.prefix + e.run + "-" + project
		if _, err := e.docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: volumeName, Labels: map[string]string{workerBenchLabel: e.run}}); err != nil {
			t.Fatal(err)
		}
	}
	port := network.MustParsePort("3000/tcp")
	pids := int64(128)
	createBegin := time.Now()
	created, err := e.docker.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{Image: image, Env: []string{"PROJECT_KEY=" + project}, Labels: map[string]string{workerBenchLabel: e.run}, ExposedPorts: network.PortSet{port: {}}}, HostConfig: &container.HostConfig{Runtime: os.Getenv("BERTH_TEST_WORKER_RUNTIME"), Resources: container.Resources{Memory: 128 << 20, MemorySwap: 128 << 20, NanoCPUs: 250_000_000, PidsLimit: &pids}, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges"}, Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: volumeName, Target: "/data"}}, PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1")}}}}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := e.docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	address := "http://127.0.0.1:" + hostPort(t, e.docker, created.ID, "3000/tcp")
	hc := &http.Client{Timeout: time.Second}
	for {
		r, err := hc.Get(address + "/__berth/health")
		if err == nil {
			_ = r.Body.Close()
			if r.StatusCode == 200 {
				break
			}
		}
		if time.Since(start) > 20*time.Second {
			t.Fatalf("project %s failed readiness: %s", project, containerLogs(e.docker, created.ID))
		}
		time.Sleep(20 * time.Millisecond)
	}
	ready := time.Now()
	return workerBenchInstance{id: created.ID, url: address, volume: volumeName, project: project, start: ready.Sub(start), createBegin: createBegin, created: start, started: started, ready: ready}
}

func removeWorkerBench(t *testing.T, ctx context.Context, e *env, ins workerBenchInstance, volume bool) {
	t.Helper()
	seconds := 10
	if _, err := e.docker.ContainerStop(ctx, ins.id, client.ContainerStopOptions{Timeout: &seconds}); err != nil {
		t.Error(err)
	}
	if _, err := e.docker.ContainerRemove(ctx, ins.id, client.ContainerRemoveOptions{Force: true}); err != nil {
		t.Error(err)
	}
	if volume {
		if _, err := e.docker.VolumeRemove(ctx, ins.volume, client.VolumeRemoveOptions{}); err != nil {
			t.Error(err)
		}
	}
}

func sampleWorker(t *testing.T, ctx context.Context, e *env, id string) workerSample {
	t.Helper()
	res, err := e.docker.ContainerStats(ctx, id, client.ContainerStatsOptions{})
	if err != nil {
		t.Error(err)
		return workerSample{}
	}
	defer res.Body.Close()
	var raw container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&raw); err != nil {
		t.Error(err)
		return workerSample{}
	}
	working := raw.MemoryStats.Usage
	if inactive := raw.MemoryStats.Stats["inactive_file"]; inactive < working {
		working -= inactive
	}
	return workerSample{SampleTime: time.Now().UnixNano(), Memory: raw.MemoryStats.Usage, Anonymous: raw.MemoryStats.Stats["anon"], FileCache: raw.MemoryStats.Stats["file"], Kernel: raw.MemoryStats.Stats["kernel"], WorkingSet: working, CPU: raw.CPUStats.CPUUsage.TotalUsage, Throttled: raw.CPUStats.ThrottlingData.ThrottledTime}
}

func workerCPUMilli(start, end workerSample) float64 {
	if end.SampleTime <= start.SampleTime || end.CPU < start.CPU {
		return 0
	}
	return float64(end.CPU-start.CPU) / float64(end.SampleTime-start.SampleTime) * 1000
}

func workerState(t *testing.T, ctx context.Context, address string) map[string]any {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", address, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var state map[string]any
	if res.StatusCode != 200 {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("state: %d %s", res.StatusCode, body)
	}
	if err := json.NewDecoder(res.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func loadWorkerRequests(t *testing.T, ctx context.Context, addresses, projects []string, perProject, concurrency, delay int, started chan struct{}, successHook func(), workload string, minDuration time.Duration) (workerLoadReport, map[string]bool) {
	t.Helper()
	total := len(projects) * perProject
	var next atomic.Int64
	var once sync.Once
	var wg sync.WaitGroup
	var mu sync.Mutex
	latencies := make([]float64, 0, total)
	successIDs := map[string]bool{}
	failures := map[string]int{}
	tr := &http.Transport{MaxIdleConns: concurrency * 2, MaxIdleConnsPerHost: concurrency, Proxy: nil}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr, Timeout: 20 * time.Second}
	begin := time.Now()
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				number := int(next.Add(1)) - 1
				if number >= total && time.Since(begin) >= minDuration {
					return
				}
				projectIndex := number % len(projects)
				id := projects[projectIndex] + "-" + strconv.Itoa(number/len(projects))
				target := fmt.Sprintf("%s/?project=%s&id=%s&delay=%d", addresses[projectIndex], url.QueryEscape(projects[projectIndex]), url.QueryEscape(id), delay)
				method := "POST"
				if workload == "hello" {
					method = "GET"
					target = strings.Replace(target, "/?", "/hello?", 1)
				}
				req, _ := http.NewRequestWithContext(ctx, method, target, nil)
				at := time.Now()
				res, err := hc.Do(req)
				failure := ""
				var answer struct {
					OK      bool   `json:"ok"`
					Project string `json:"project"`
					ID      string `json:"id"`
				}
				if err != nil {
					failure = "transport"
				} else {
					if res.StatusCode != 200 {
						failure = fmt.Sprint(res.StatusCode)
						_, _ = io.Copy(io.Discard, res.Body)
					} else if err := json.NewDecoder(res.Body).Decode(&answer); err != nil {
						failure = "decode"
					} else if !answer.OK || answer.Project != projects[projectIndex] || answer.ID != id {
						failure = "context_or_project_mismatch"
					}
					_ = res.Body.Close()
				}
				elapsed := float64(time.Since(at).Microseconds()) / 1000
				mu.Lock()
				latencies = append(latencies, elapsed)
				if failure == "" {
					successIDs[id] = true
					if successHook != nil {
						successHook()
					}
				} else {
					failures[failure]++
				}
				count := len(successIDs)
				mu.Unlock()
				if started != nil && count >= 64 {
					once.Do(func() { close(started) })
				}
				if failure != "" {
					time.Sleep(10 * time.Millisecond)
				}
			}
		}()
	}
	wg.Wait()
	if started != nil {
		once.Do(func() { close(started) })
	}
	finished := time.Now()
	seconds := finished.Sub(begin).Seconds()
	sort.Float64s(latencies)
	return workerLoadReport{StartedAt: begin.UTC(), FinishedAt: finished.UTC(), Workload: workload, Projects: len(projects), Concurrency: concurrency, Requests: len(latencies), Success: len(successIDs), Errors: failures, Seconds: seconds, RPS: float64(len(successIDs)) / seconds, P50: latencies[(len(latencies)-1)*50/100], P95: latencies[(len(latencies)-1)*95/100], P99: latencies[(len(latencies)-1)*99/100]}, successIDs
}
