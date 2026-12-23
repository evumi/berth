package otelstore

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

func testSourceMap(source string) []byte {
	return []byte(`{"version":3,"sources":["` + source + `"],"names":[],"mappings":"AAAA"}`)
}

func TestSourceMapCacheSharedAndNeverStale(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	put := func(source string) string {
		t.Helper()
		m, err := st.PutSourceMap(ctx, "org_c", "cache-org", "svc_1", "v1", "", "/app.js", "u", testSourceMap(source), now)
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	lookup := func() *SourceMap {
		t.Helper()
		sm, err := st.LookupSourceMap(ctx, "org_c", "cache-org", "svc_1", []string{"v1"}, "cdn/app.js")
		if err != nil {
			t.Fatal(err)
		}
		return sm
	}

	put("a.ts")
	got := make([]*SourceMap, 16)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			got[i], _ = st.LookupSourceMap(ctx, "org_c", "cache-org", "svc_1", []string{"v1"}, "/app.js")
		})
	}
	wg.Wait()
	for _, sm := range got {
		if sm == nil || sm != got[0] {
			t.Fatal("concurrent lookups did not share one decoded map")
		}
	}
	if lookup() != got[0] {
		t.Fatal("a later lookup decoded the map again")
	}

	// Same clock reading: the replacement must still be told apart.
	id := put("b.ts")
	if sm := lookup(); sm == nil || sm.Sources[0] != "b.ts" {
		t.Fatalf("after re-upload: %+v", sm)
	}
	if err := st.DeleteSourceMap(ctx, "org_c", "cache-org", "svc_1", id); err != nil {
		t.Fatal(err)
	}
	if sm := lookup(); sm != nil {
		t.Fatalf("after delete: %+v", sm)
	}
}

func TestSourceMapCacheByteBudget(t *testing.T) {
	blob := func(names int) []byte {
		return gzipTestBytes(t, []byte(`{"version":3,"sources":["`+strings.Repeat("s", names)+`"],"names":[],"mappings":"AAAA"}`))
	}
	c := newSourceMapCache(10_000)
	fetches := 0
	load := func(row string, size int) {
		t.Helper()
		if _, err := c.load(context.Background(), sourceMapKey{orgID: "o", rowID: row}, func() ([]byte, error) { fetches++; return blob(size), nil }); err != nil {
			t.Fatal(err)
		}
		if c.used > c.max {
			t.Fatalf("cache holds %d of %d bytes", c.used, c.max)
		}
	}
	load("a", 3000)
	load("b", 3000)
	load("a", 3000) // a is now the most recent
	load("c", 3000)
	load("d", 3000) // evicts b
	load("a", 3000)
	if fetches != 4 {
		t.Fatalf("fetches = %d, want 4", fetches)
	}
	load("b", 3000)
	load("huge", 6000)
	load("huge", 6000)
	if fetches != 7 {
		t.Fatalf("fetches = %d, want 7: a map over half the budget is not kept", fetches)
	}
}

func gzipTestBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestSourceMapDecodeSlotAndSingleflightRespectContextCancellation(t *testing.T) {
	// 1. Blocked global sourceMapDecodeSlots must respect ctx cancellation immediately.
	for range maxSourceMapDecodes {
		sourceMapDecodeSlots <- struct{}{}
	}
	slotsHeld := maxSourceMapDecodes
	releaseSlots := func() {
		for slotsHeld > 0 {
			<-sourceMapDecodeSlots
			slotsHeld--
		}
	}
	t.Cleanup(releaseSlots)

	cancelCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := ParseSourceMapContext(cancelCtx, testSourceMap("slot.ts")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ParseSourceMapContext err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("ParseSourceMapContext waited %v after ctx deadline", d)
	}

	gz := gzipTestBytes(t, testSourceMap("slot-gz.ts"))
	cancelCtx2, cancel2 := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel2()
	if _, err := gunzipAndParseSourceMap(cancelCtx2, gz); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("gunzipAndParseSourceMap err = %v, want context.DeadlineExceeded", err)
	}

	// 2. Leader cancelled while waiting on sourceMapDecodeSlots must NOT poison a live waiter.
	c := newSourceMapCache(1 << 20)
	key := sourceMapKey{orgID: "org_cancel", rowID: "row_1", createdMS: 1}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.load(leaderCtx, key, func() ([]byte, error) { return gz, nil })
		leaderDone <- err
	}()
	// Wait until leader registers its flight.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		_, inFlight := c.flights[key]
		c.mu.Unlock()
		if inFlight {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for leader flight registration")
		}
		time.Sleep(time.Millisecond)
	}

	waiterDone := make(chan struct {
		sm  *SourceMap
		err error
	}, 1)
	go func() {
		sm, err := c.load(context.Background(), key, func() ([]byte, error) { return gz, nil })
		waiterDone <- struct {
			sm  *SourceMap
			err error
		}{sm, err}
	}()
	time.Sleep(10 * time.Millisecond)

	cancelLeader()
	select {
	case err := <-leaderDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leader err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("leader did not exit promptly after cancellation")
	}

	// Release slots so the live waiter can retry and succeed.
	releaseSlots()
	select {
	case res := <-waiterDone:
		if res.err != nil || res.sm == nil || len(res.sm.Sources) != 1 || res.sm.Sources[0] != "slot-gz.ts" {
			t.Fatalf("live waiter failed after leader cancellation: sm=%+v err=%v", res.sm, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live waiter did not complete after leader cancellation and slot release")
	}

	// 3. Singleflight waiter waiting on <-fl.done must exit immediately on ctx cancellation
	// without leaking goroutines or disturbing the in-flight leader.
	c2 := newSourceMapCache(1 << 20)
	started := make(chan struct{})
	unblock := make(chan struct{})
	c2.decodeFn = func(ctx context.Context, raw []byte) (*SourceMap, error) {
		close(started)
		<-unblock
		return gunzipAndParseSourceMap(ctx, raw)
	}
	key2 := sourceMapKey{orgID: "org_sf", rowID: "row_2", createdMS: 2}
	leader2Done := make(chan error, 1)
	go func() {
		_, err := c2.load(context.Background(), key2, func() ([]byte, error) { return gz, nil })
		leader2Done <- err
	}()
	<-started

	sfCtx, sfCancel := context.WithCancel(context.Background())
	sfDone := make(chan error, 1)
	go func() {
		_, err := c2.load(sfCtx, key2, func() ([]byte, error) { return gz, nil })
		sfDone <- err
	}()
	time.Sleep(10 * time.Millisecond)
	sfCancel()
	select {
	case err := <-sfDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("singleflight waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("singleflight waiter ignored ctx cancellation")
	}

	close(unblock)
	select {
	case err := <-leader2Done:
		if err != nil {
			t.Fatalf("singleflight leader err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("singleflight leader did not finish")
	}
}

func TestOTLPIngestOrgBNotBlockedBySlowOrgASourceMapDecode(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Upload distinct source maps for Org A and Org B.
	orgAMap := bytes.ReplaceAll(sampleSourceMapJSON(), []byte("src/checkout.ts"), []byte("src/slow-org-a.ts"))
	orgAMap2 := bytes.ReplaceAll(sampleSourceMapJSON(), []byte("src/checkout.ts"), []byte("src/slow-org-a-2.ts"))
	orgBMap := sampleSourceMapJSON()

	if _, err := st.PutSourceMap(ctx, "org_a", "orga", "svc_a", "sha_a", "dep_a", "/assets/slow1.js", "u", orgAMap, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutSourceMap(ctx, "org_a", "orga", "svc_a", "sha_a", "dep_a", "/assets/slow2.js", "u", orgAMap2, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutSourceMap(ctx, "org_b", "orgb", "svc_b", "sha_b", "dep_b", "/assets/app.a1b2c3.js", "u", orgBMap, now); err != nil {
		t.Fatal(err)
	}

	orgAStarted := make(chan struct{})
	var orgAOnce sync.Once
	releaseOrgA := make(chan struct{})

	sourceMaps.mu.Lock()
	prevDecode := sourceMaps.decodeFn
	sourceMaps.decodeFn = func(dctx context.Context, gzBytes []byte) (*SourceMap, error) {
		sm, err := gunzipAndParseSourceMap(dctx, gzBytes)
		if err != nil {
			return nil, err
		}
		if sm != nil && len(sm.Sources) > 0 && strings.Contains(sm.Sources[0], "slow-org-a") {
			// Hold a global decode slot while Org A's decode is stalled to simulate slow VLQ work.
			if err := acquireSourceMapDecodeSlot(dctx); err != nil {
				return nil, err
			}
			defer func() { <-sourceMapDecodeSlots }()
			orgAOnce.Do(func() { close(orgAStarted) })
			select {
			case <-releaseOrgA:
			case <-dctx.Done():
				return nil, dctx.Err()
			}
		}
		return sm, nil
	}
	sourceMaps.mu.Unlock()
	t.Cleanup(func() {
		sourceMaps.mu.Lock()
		sourceMaps.decodeFn = prevDecode
		sourceMaps.mu.Unlock()
	})

	prevTimeout := ingestSourceMapDecodeTimeout
	ingestSourceMapDecodeTimeout = 5 * time.Second
	t.Cleanup(func() { ingestSourceMapDecodeTimeout = prevTimeout })

	makeErrorTrace := func(orgID, slug, svcID, depID, sha, traceID, stack string) otelwire.TraceBundle {
		return otelwire.TraceBundle{
			OrgID: orgID, OrgSlug: slug, ProjectID: "prj_1",
			ServiceID: svcID, EnvironmentID: "env_prod",
			DeploymentID: depID, CommitSHA: sha,
			TraceID: traceID, RootSpanName: "POST /checkout",
			Status: "error", StartedAtNS: now.UnixNano(), DurationUS: 5000, SpanCount: 1, ErrorSpanCount: 1,
			Spans: []otelwire.SpanWire{{
				SpanID: "1111111111111111", ProjectID: "prj_1",
				ServiceID: svcID, EnvironmentID: "env_prod",
				DeploymentID: depID, CommitSHA: sha,
				Name: "POST /checkout", Kind: "server",
				StartUnixNS: now.UnixNano(), DurationUS: 5000, Status: "error",
				Events: []core.OTelSpanEvent{{
					Name:       "exception",
					TimeUnixNS: now.UnixNano(),
					Attributes: map[string]string{
						"exception.type":       "TypeError",
						"exception.message":    "boom",
						"exception.stacktrace": stack,
					},
				}},
			}},
		}
	}

	// Start TWO concurrent slow Org A source map decodes (one via IngestBatch, one via LookupSourceMap).
	orgAIngestDone := make(chan error, 1)
	go func() {
		tb := makeErrorTrace("org_a", "orga", "svc_a", "dep_a", "sha_a",
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			"TypeError: boom\n    at t (https://a.example.com/assets/slow1.js:1:45)")
		_, err := st.IngestBatch(ctx, "org_a", "orga", "batch_a_slow", nil, []otelwire.TraceBundle{tb}, now)
		orgAIngestDone <- err
	}()
	orgALookupDone := make(chan error, 1)
	go func() {
		_, err := st.LookupSourceMap(ctx, "org_a", "orga", "svc_a", []string{"sha_a"}, "/assets/slow2.js")
		orgALookupDone <- err
	}()

	select {
	case <-orgAStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Org A slow decode never started")
	}

	// 1. Org B OTLP trace ingest WITH an uncached source map must complete immediately
	// without being blocked by Org A's two slow source map decodes, AND must symbolicate.
	orgBStart := time.Now()
	tbB := makeErrorTrace("org_b", "orgb", "svc_b", "dep_b", "sha_b",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		"TypeError: boom\n    at t (https://b.example.com/assets/app.a1b2c3.js:1:45)")
	if _, err := st.IngestBatch(ctx, "org_b", "orgb", "batch_b_1", nil, []otelwire.TraceBundle{tbB}, now); err != nil {
		t.Fatalf("Org B IngestBatch failed: %v", err)
	}
	if d := time.Since(orgBStart); d > time.Second {
		t.Fatalf("Org B OTLP ingest was blocked by Org A slow decode (%v)", d)
	}
	issuesB, err := st.QueryErrors(ctx, "org_b", "orgb", ErrorFilter{ServiceID: "svc_b"})
	if err != nil || len(issuesB.Items) != 1 || issuesB.Items[0].Culprit != "src/checkout.ts:chargeCard" {
		t.Fatalf("Org B error issue not symbolicated: %+v err=%v", issuesB, err)
	}

	// 2. Org A's own traces.db write lock must NOT be held while Org A's first IngestBatch
	// is decoding its slow source map: another non-sourcemap Org A trace ingest and QueryTraces
	// must complete immediately.
	orgA2Start := time.Now()
	tbAFast := otelwire.TraceBundle{
		OrgID: "org_a", OrgSlug: "orga", ServiceID: "svc_a", EnvironmentID: "env_prod",
		TraceID: "cccccccccccccccccccccccccccccccc", RootSpanName: "GET /health",
		Status: "ok", StartedAtNS: now.UnixNano(), DurationUS: 1000, SpanCount: 1,
		Spans: []otelwire.SpanWire{{
			SpanID: "2222222222222222", ServiceID: "svc_a", EnvironmentID: "env_prod",
			Name: "GET /health", Kind: "server", StartUnixNS: now.UnixNano(), DurationUS: 1000, Status: "ok",
		}},
	}
	if _, err := st.IngestBatch(ctx, "org_a", "orga", "batch_a_fast", nil, []otelwire.TraceBundle{tbAFast}, now); err != nil {
		t.Fatalf("Org A fast IngestBatch failed while slow decode active: %v", err)
	}
	if got, err := st.QueryTraces(ctx, "org_a", "orga", TraceFilter{ServiceID: "svc_a"}); err != nil || len(got) != 1 {
		t.Fatalf("Org A QueryTraces while slow decode active: len=%d err=%v", len(got), err)
	}
	if d := time.Since(orgA2Start); d > time.Second {
		t.Fatalf("Org A traces.db was blocked by slow SourceMap decode (%v)", d)
	}

	// Unblock Org A and verify both operations finish cleanly and symbolicate Org A's error.
	close(releaseOrgA)
	if err := <-orgAIngestDone; err != nil {
		t.Fatalf("Org A IngestBatch failed: %v", err)
	}
	if err := <-orgALookupDone; err != nil {
		t.Fatalf("Org A LookupSourceMap failed: %v", err)
	}
	issuesA, err := st.QueryErrors(ctx, "org_a", "orga", ErrorFilter{ServiceID: "svc_a"})
	if err != nil || len(issuesA.Items) != 1 || issuesA.Items[0].Culprit != "src/slow-org-a.ts:chargeCard" {
		t.Fatalf("Org A error issue not symbolicated after release: %+v err=%v", issuesA, err)
	}

	// 3. Even if ALL global sourceMapDecodeSlots are saturated by other orgs, Org B's OTLP
	// trace ingest must bound its symbolication wait and persist traces instead of hanging.
	ingestSourceMapDecodeTimeout = 40 * time.Millisecond
	if _, err := st.PutSourceMap(ctx, "org_b", "orgb", "svc_b", "sha_b2", "dep_b2", "/assets/saturated.js", "u", orgBMap, now); err != nil {
		t.Fatal(err)
	}
	for range maxSourceMapDecodes {
		sourceMapDecodeSlots <- struct{}{}
	}
	t.Cleanup(func() {
		for len(sourceMapDecodeSlots) > 0 {
			<-sourceMapDecodeSlots
		}
	})
	satStart := time.Now()
	tbBSat := makeErrorTrace("org_b", "orgb", "svc_b", "dep_b2", "sha_b2",
		"dddddddddddddddddddddddddddddddd",
		"TypeError: boom\n    at t (https://b.example.com/assets/saturated.js:1:45)")
	if _, err := st.IngestBatch(ctx, "org_b", "orgb", "batch_b_sat", nil, []otelwire.TraceBundle{tbBSat}, now); err != nil {
		t.Fatalf("Org B IngestBatch failed under saturated slots: %v", err)
	}
	if d := time.Since(satStart); d > time.Second {
		t.Fatalf("Org B IngestBatch hung under saturated decode slots (%v)", d)
	}
	if got, err := st.GetTrace(ctx, "org_b", "orgb", "dddddddddddddddddddddddddddddddd"); err != nil || got == nil {
		t.Fatalf("Org B trace not persisted under saturated slots: %v", err)
	}
}

func TestLookupSourceMapConcurrentWithWritesHoldsReadLockThroughScan(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	st, err := Open(t.TempDir(), Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.PutSourceMap(ctx, "org_rw", "rw-org", "svc_1", "v1", "", "/app.js", "u", testSourceMap("v0.ts"), now); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = st.LookupSourceMap(ctx, "org_rw", "rw-org", "svc_1", []string{"v1"}, "/app.js")
				}
			}
		})
	}
	for i := range 20 {
		if _, err := st.PutSourceMap(ctx, "org_rw", "rw-org", "svc_1", "v1", "", "/app.js", "u", testSourceMap("v"+strings.Repeat("x", i)+".ts"), now); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}
