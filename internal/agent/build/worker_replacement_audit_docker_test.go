//go:build docker

package build

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

type replacementAuditAttempt struct {
	ID          string  `json:"id"`
	ScheduledMS float64 `json:"scheduled_ms"`
	StartMS     float64 `json:"start_ms"`
	EndMS       float64 `json:"end_ms"`
	Status      int     `json:"status"`
	Source      string  `json:"source"`
	Generation  string  `json:"generation"`
	Detail      string  `json:"detail,omitempty"`
}

type replacementAuditCase struct {
	Name                       string                    `json:"name"`
	Offered                    int                       `json:"offered"`
	Success                    int                       `json:"success"`
	Errors                     map[string]int            `json:"errors"`
	SuccessP95MS               float64                   `json:"success_p95_ms"`
	ErrorP95MS                 float64                   `json:"error_p95_ms"`
	MaxScheduleLagMS           float64                   `json:"max_schedule_lag_ms"`
	Timeline                   map[string]float64        `json:"timeline_ms"`
	FirstFailedArrivalMS       *float64                  `json:"first_failed_arrival_ms,omitempty"`
	LastFailedArrivalMS        *float64                  `json:"last_failed_arrival_ms,omitempty"`
	SustainedRecoveryArrivalMS *float64                  `json:"sustained_recovery_arrival_ms,omitempty"`
	MissingSuccessfulWrites    int                       `json:"missing_successful_writes"`
	UnconfirmedWrites          int                       `json:"unconfirmed_writes"`
	DurableReceipts            int                       `json:"durable_receipts"`
	ActiveAtStop               *int                      `json:"active_at_on_stop,omitempty"`
	Attempts                   []replacementAuditAttempt `json:"attempts"`
}

// Opt-in diagnostic, not a capacity test. Keep offered arrivals independent of responses,
// preserve every sample, and identify proxy failures separately from upstream responses.
func TestWorkerReplacementAudit(t *testing.T) {
	image := os.Getenv("BERTH_TEST_WORKER_IMAGE")
	if os.Getenv("BERTH_TEST_WORKER_REPLACEMENT_AUDIT") != "1" || image == "" {
		t.Skip("set BERTH_TEST_WORKER_REPLACEMENT_AUDIT=1 and BERTH_TEST_WORKER_IMAGE to the exported density fixture")
	}
	e := newWorkerDensityEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	info, err := e.docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		t.Fatal(err)
	}
	inspected, err := e.docker.ImageInspect(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	cases := make([]replacementAuditCase, 0, 4)
	for _, name := range []string{"control", "replace-1", "replace-2", "replace-3"} {
		if !t.Run(name, func(t *testing.T) {
			cases = append(cases, runWorkerReplacementAudit(t, ctx, e, image, name, name != "control"))
		}) {
			break
		}
	}
	writeWorkerBenchReport(t, map[string]any{
		"recorded_at": time.Now().UTC(), "environment": os.Getenv("BERTH_TEST_WORKER_ENVIRONMENT"),
		"docker_version": info.Info.ServerVersion, "container_runtime": workerBenchRuntime(info.Info.DefaultRuntime),
		"image_id": inspected.ID, "host_cpus": info.Info.NCPU, "host_memory_bytes": info.Info.MemTotal,
		"container_cpu_milli": 250, "container_memory_bytes": 128 << 20, "run_id": e.run,
		"offered_rps": 50, "arrival_interval_ms": 20, "duration_seconds": 8, "request_timeout_seconds": 2,
		"max_inflight": 32, "handler_delay_ms": 20, "artificial_stop_start_gap_ms": 0,
		"scope": "Docker loopback -> test proxy -> Bun -> local SQLite WAL/FULL. One counter update and one receipt insert per POST. No libSQL HTTP, panel deploy, ingress, TLS or mesh. Fixed arrivals with no retries; late or concurrency-limited arrivals are recorded as generator drops. Recovery is inferred from request start samples (20 ms nominal spacing), not exact continuous availability.",
		"cases": cases,
	})
}

func runWorkerReplacementAudit(t *testing.T, ctx context.Context, e *env, image, name string, replace bool) replacementAuditCase {
	t.Helper()
	before := startWorkerBench(t, ctx, e, image, name, "")
	type target struct{ address, generation string }
	var backend atomic.Value
	backend.Store(target{before.url, "old"})
	upstream := &http.Transport{MaxIdleConns: 64, MaxIdleConnsPerHost: 32}
	defer upstream.CloseIdleConnections()
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Transport: upstream,
		Director: func(r *http.Request) {
			b := backend.Load().(target)
			u, _ := url.Parse(b.address)
			r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
			r.Header.Set("X-Bench-Generation", b.generation)
		},
		ModifyResponse: func(r *http.Response) error {
			r.Header.Set("X-Bench-Source", "upstream")
			r.Header.Set("X-Bench-Generation", r.Request.Header.Get("X-Bench-Generation"))
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("X-Bench-Source", "proxy_transport")
			w.Header().Set("X-Bench-Generation", r.Header.Get("X-Bench-Generation"))
			http.Error(w, err.Error(), 503)
		},
	})
	defer proxy.Close()
	transport := &http.Transport{MaxIdleConns: 64, MaxIdleConnsPerHost: 32}
	defer transport.CloseIdleConnections()
	hc := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	report := replacementAuditCase{Name: name, Offered: 400, Errors: map[string]int{}, Timeline: map[string]float64{}, Attempts: make([]replacementAuditAttempt, 400)}
	begin := time.Now()
	ms := func(at time.Time) float64 { return float64(at.Sub(begin)) / float64(time.Millisecond) }
	// The test goroutine owns Docker lifecycle and reports; the generator owns distinct
	// sample slots. It never retries writes or increases the offered rate after errors.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		defer wg.Wait()
		slots := make(chan struct{}, 32)
		for i := range report.Attempts {
			scheduled := begin.Add(time.Duration(i) * 20 * time.Millisecond)
			timer := time.NewTimer(max(0, time.Until(scheduled)))
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
			a := &report.Attempts[i]
			a.ID = name + "-" + strconv.Itoa(i)
			a.ScheduledMS = ms(scheduled)
			a.StartMS = ms(time.Now())
			if a.StartMS-a.ScheduledMS >= 20 {
				a.EndMS = a.StartMS
				a.Source = "generator_late"
				continue
			}
			select {
			case slots <- struct{}{}:
			default:
				a.EndMS = a.StartMS
				a.Source = "generator_full"
				continue
			}
			wg.Add(1)
			go func(a *replacementAuditAttempt) {
				defer wg.Done()
				defer func() { <-slots }()
				req, err := http.NewRequestWithContext(ctx, "POST", proxy.URL+"/?project="+name+"&id="+a.ID+"&delay=20", nil)
				if err != nil {
					a.Source = "generator_error"
					a.Detail = err.Error()
					a.EndMS = ms(time.Now())
					return
				}
				res, err := hc.Do(req)
				if err != nil {
					a.Source = "client_transport"
					a.Detail = err.Error()
					a.EndMS = ms(time.Now())
					return
				}
				a.Status = res.StatusCode
				a.Source = res.Header.Get("X-Bench-Source")
				a.Generation = res.Header.Get("X-Bench-Generation")
				body, readErr := io.ReadAll(io.LimitReader(res.Body, 4096))
				_ = res.Body.Close()
				a.EndMS = ms(time.Now())
				if readErr != nil {
					a.Source = "client_read"
					a.Detail = readErr.Error()
					return
				}
				if a.Status == 200 {
					var payload struct {
						OK      bool   `json:"ok"`
						Project string `json:"project"`
						ID      string `json:"id"`
					}
					if json.Unmarshal(body, &payload) != nil || !payload.OK || payload.Project != name || payload.ID != a.ID {
						a.Source = "invalid_response"
						a.Detail = string(body)
					}
				} else {
					a.Detail = string(body)
				}
			}(a)
		}
	}()
	// Ensure all request goroutines finish before an early Fatal runs test cleanup.
	defer func() { <-done }()
	current := before
	if replace {
		timer := time.NewTimer(max(0, time.Until(begin.Add(2*time.Second))))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			t.Fatal(ctx.Err())
		}
		report.Timeline["stop_begin"] = ms(time.Now())
		removeWorkerBench(t, ctx, e, before, false)
		report.Timeline["stop_remove_complete"] = ms(time.Now())
		current = startWorkerBench(t, ctx, e, image, name, before.volume)
		report.Timeline["create_begin"] = ms(current.createBegin)
		report.Timeline["create_complete"] = ms(current.created)
		report.Timeline["start_complete"] = ms(current.started)
		report.Timeline["healthy"] = ms(current.ready)
		backend.Store(target{current.url, "new"})
		report.Timeline["proxy_switch_complete"] = ms(time.Now())
	}
	<-done
	report.Timeline["requests_complete"] = ms(time.Now())
	successIDs := map[string]bool{}
	var successLatency, errorLatency []float64
	lastFailure := -1
	for i, a := range report.Attempts {
		report.MaxScheduleLagMS = max(report.MaxScheduleLagMS, a.StartMS-a.ScheduledMS)
		if a.Status == 200 && a.Source == "upstream" {
			report.Success++
			successIDs[a.ID] = true
			successLatency = append(successLatency, a.EndMS-a.StartMS)
		} else {
			report.Errors[fmt.Sprintf("%s/%d", a.Source, a.Status)]++
			errorLatency = append(errorLatency, a.EndMS-a.StartMS)
			if report.FirstFailedArrivalMS == nil {
				v := a.StartMS
				report.FirstFailedArrivalMS = &v
			}
			v := a.StartMS
			report.LastFailedArrivalMS = &v
			lastFailure = i
		}
	}
	p95 := func(values []float64) float64 {
		if len(values) == 0 {
			return 0
		}
		sort.Float64s(values)
		return values[(95*len(values)+99)/100-1]
	}
	report.SuccessP95MS = p95(successLatency)
	report.ErrorP95MS = p95(errorLatency)
	if lastFailure >= 0 && lastFailure+1 < len(report.Attempts) {
		next := report.Attempts[lastFailure+1]
		report.SustainedRecoveryArrivalMS = &next.StartMS
		if next.Generation != "new" || report.Attempts[len(report.Attempts)-1].StartMS-next.StartMS < 1000 {
			t.Error("insufficient healthy observation after replacement")
		}
	}
	state := workerState(t, ctx, current.url)
	receipts := map[string]bool{}
	for skip := 0; ; skip += 1000 {
		res, err := hc.Get(fmt.Sprintf("%s/receipts?skip=%d", current.url, skip))
		if err != nil {
			t.Fatal(err)
		}
		var page []string
		decodeErr := json.NewDecoder(res.Body).Decode(&page)
		_ = res.Body.Close()
		if res.StatusCode != 200 || decodeErr != nil {
			t.Fatalf("receipts: HTTP %d, %v", res.StatusCode, decodeErr)
		}
		for _, id := range page {
			receipts[id] = true
		}
		if len(page) < 1000 {
			break
		}
	}
	report.DurableReceipts = len(receipts)
	for id := range successIDs {
		if !receipts[id] {
			report.MissingSuccessfulWrites++
		}
	}
	for id := range receipts {
		if !successIDs[id] {
			report.UnconfirmedWrites++
		}
	}
	if replace {
		stopped, ok := state["stopped"].(map[string]any)
		if !ok {
			t.Fatal("onStop receipt missing")
		}
		active := int(stopped["active"].(float64))
		report.ActiveAtStop = &active
		if active != 0 {
			t.Errorf("onStop ran with %d active handlers", active)
		}
	}
	if report.MissingSuccessfulWrites != 0 || report.UnconfirmedWrites != 0 || int(state["counter"].(float64)) != len(receipts) {
		t.Errorf("write receipt mismatch: success=%d receipts=%d missing=%d unconfirmed=%d", report.Success, len(receipts), report.MissingSuccessfulWrites, report.UnconfirmedWrites)
	}
	for kind, count := range report.Errors {
		if kind != "proxy_transport/503" && kind != "upstream/503" {
			t.Errorf("unexpected result %s: %d", kind, count)
		}
	}
	if !replace && report.Success != report.Offered {
		t.Error("control must complete without errors")
	}
	removeWorkerBench(t, ctx, e, current, true)
	t.Logf("%s: %d/%d success, errors=%v, success p95=%.2f ms, missing=%d", name, report.Success, report.Offered, report.Errors, report.SuccessP95MS, report.MissingSuccessfulWrites)
	return report
}
