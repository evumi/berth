package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/jsonstream"
)

func TestGitProgressPreservesDoneAndPhaseChangesAndBoundsOutput(t *testing.T) {
	var logs strings.Builder
	p := newGitProgress(newLineWriter(NewRedactor([]string{"private-token"}), func(b []byte) { logs.Write(b) }))
	p.now = func() time.Time { return time.Unix(100, 0) }
	fmt.Fprint(p, "remote: Counting objects: 1% (1/100)\rremote: Counting objects: 50% (50/100)\rremote: Counting objects: 99% (99/100), done.\rremote: Compressing objects: 1% (1/100)\rremote: Compressing objects: 99% (99/100)\rremote: Receiving objects: 1% (1/100)\n")
	fmt.Fprint(p, "\x00\x1b\tprivate-token"+strings.Repeat("界", 4000)+"\n")
	fmt.Fprint(p, "private-\x01token\n")
	p.Flush()
	got := logs.String()
	for _, want := range []string{"99% (99/100), done.", "Compressing objects: 99%", "Receiving objects: 1%"} {
		if !strings.Contains(got, want) {
			t.Fatalf("lost phase/final %q: %s", want, got)
		}
	}
	if strings.ContainsAny(got, "\x00\x1b\t\r") || strings.Contains(got, "private-token") {
		t.Fatal("unsafe progress", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if len(line) > 1030 {
			t.Fatalf("unbounded progress line: %d", len(line))
		}
	}
}

func TestDownloadProgressReportsRateAtFiveSeconds(t *testing.T) {
	var logs strings.Builder
	now := time.Unix(100, 0)
	p := &downloadProgress{out: newLineWriter(NewRedactor(nil), func(b []byte) { logs.Write(b) }), total: 10 << 20, now: func() time.Time { return now }}
	p.Write(make([]byte, 1<<20))
	now = now.Add(4 * time.Second)
	p.Write(make([]byte, 1<<20))
	if logs.Len() != 0 {
		t.Fatal("download progress flooded logs", logs.String())
	}
	now = now.Add(time.Second)
	p.Write(make([]byte, 1<<20))
	if !strings.Contains(logs.String(), "3.0 / 10.0 MiB") || !strings.Contains(logs.String(), "614.4 KiB/s") {
		t.Fatal(logs.String())
	}
}

func TestBuildSlotsAcrossOrgsCancelAndRelease(t *testing.T) {
	b := &Builder{slots: make(chan struct{}, 1)}
	out := newLineWriter(NewRedactor(nil), nil)
	first, err := b.acquireBuildSlot(context.Background(), out)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	logs := make(chan string, 10)
	waiting := newLineWriter(NewRedactor(nil), func(data []byte) { logs <- string(data) })
	done := make(chan error, 1)
	go func() {
		release, err := b.acquireBuildSlot(ctx, waiting)
		if release != nil {
			release()
		}
		done <- err
	}()
	select {
	case text := <-logs:
		if !strings.Contains(text, "waiting for another build on this node") {
			t.Fatal(text)
		}
	case <-time.After(time.Second):
		t.Fatal("no wait notice")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(b.slots) != 1 {
		t.Fatal("canceled waiter consumed or released another build's slot")
	}
	first()
	first()
	release, err := b.acquireBuildSlot(context.Background(), out)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(b.slots) != 0 {
		t.Fatal("slot leaked after completion")
	}
}

func TestBuildkitLockWaitCancellationDoesNotStealLock(t *testing.T) {
	var mu sync.Mutex
	mu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	notice := make(chan struct{}, 1)
	out := newLineWriter(NewRedactor(nil), func(b []byte) {
		select {
		case notice <- struct{}{}:
		default:
		}
	})
	done := make(chan error, 1)
	go func() { done <- waitBuildkitLock(ctx, &mu, out) }()
	<-notice
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	mu.Unlock()
	if !mu.TryLock() {
		t.Fatal("canceled waiter retained mutex")
	}
	mu.Unlock()
}

func TestBuildkitPullProgressIsBoundedAndShowsSpeed(t *testing.T) {
	var logs strings.Builder
	p := newPullProgress(newLineWriter(NewRedactor(nil), func(b []byte) { logs.Write(b) }))
	now := time.Unix(100, 0)
	p.now = func() time.Time { return now }
	p.update(jsonstream.Message{ID: "layer1", Status: "Downloading", Progress: &jsonstream.Progress{Current: 1024, Total: 10240}})
	for i := 0; i < 100; i++ {
		advanced := p.update(jsonstream.Message{ID: "layer1", Status: "Downloading", Progress: &jsonstream.Progress{Current: 2048, Total: 10240}})
		if i > 0 && advanced {
			t.Fatal("repeated messages without byte progress reset the stall timer")
		}
	}
	if strings.Count(logs.String(), "buildkitd image:") != 1 {
		t.Fatal("unthrottled layer updates")
	}
	now = now.Add(5 * time.Second)
	p.update(jsonstream.Message{ID: "layer1", Status: "Downloading", Progress: &jsonstream.Progress{Current: 6144, Total: 10240}})
	p.update(jsonstream.Message{ID: "layer1", Status: "Pull complete"})
	if !strings.Contains(logs.String(), "1.0 KiB/s") || !strings.Contains(logs.String(), "1/1 layers complete") {
		t.Fatal(logs.String())
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	stop := watchPullStall(ctx, cancel, &last, 20*time.Millisecond)
	defer stop()
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), errBuildkitPullStalled) {
			t.Fatal(context.Cause(ctx))
		}
	case <-time.After(time.Second):
		t.Fatal("pull did not stall")
	}
}

func TestBuildkitPullMetadataIsNotAnImageLayer(t *testing.T) {
	var logs strings.Builder
	p := newPullProgress(newLineWriter(NewRedactor([]string{"private-token"}), func(b []byte) { logs.Write(b) }))
	p.now = func() time.Time { return time.Unix(100, 0) }
	message := jsonstream.Message{ID: "docker.io/moby/buildkit@sha256:abc", Status: "Pulling from moby/buildkit private-token"}
	if !p.update(message) || p.update(message) {
		t.Fatal("unchanged image metadata must not extend the progress deadline")
	}
	got := logs.String()
	if !strings.Contains(got, "waiting for image layer information") || strings.Contains(got, "layers complete") || strings.Contains(got, "MiB") || strings.Contains(got, "private-token") {
		t.Fatalf("metadata reported a layer, bytes, or secret: %s", got)
	}
	logs.Reset()
	p.update(jsonstream.Message{ID: "layer1", Status: "Pulling fs layer"})
	got = logs.String()
	if !strings.Contains(got, "0/1 layers complete") || !strings.Contains(got, "download size not reported") || strings.Contains(got, "0.0/0.0") {
		t.Fatalf("first real layer included image metadata or invented download size: %s", got)
	}
}

func TestBuildkitPullContainerdExtractionUsesSeconds(t *testing.T) {
	var logs strings.Builder
	p := newPullProgress(newLineWriter(NewRedactor(nil), func(b []byte) { logs.Write(b) }))
	now := time.Unix(100, 0)
	p.now = func() time.Time { return now }
	// Docker 29's containerd image store emits elapsed seconds for extraction,
	// while older graphdriver stores and downloads use bytes by default.
	for _, raw := range []string{
		`{"id":"layer1","status":"Downloading","progressDetail":{"current":1048576,"total":2097152}}`,
		`{"id":"layer1","status":"Download complete","progressDetail":{"hidecounts":true}}`,
		`{"id":"layer1","status":"Extracting","progressDetail":{"current":14,"units":"s"}}`,
	} {
		var message jsonstream.Message
		if err := json.Unmarshal([]byte(raw), &message); err != nil {
			t.Fatal(err)
		}
		p.update(message)
	}
	got := logs.String()
	if !strings.Contains(got, "2.0/2.0 MiB") || !strings.Contains(got, "layer1 Extracting 14s elapsed") || strings.Contains(got, "Extracting 0.0/") {
		t.Fatalf("extraction seconds corrupted download accounting or presentation: %s", got)
	}
	logs.Reset()
	now = now.Add(5 * time.Second)
	p.update(jsonstream.Message{ID: "layer1", Status: "Extracting", Progress: &jsonstream.Progress{Current: 19, Units: "s"}})
	if !strings.Contains(logs.String(), "0.0 KiB/s") || !strings.Contains(logs.String(), "Extracting 19s elapsed") {
		t.Fatalf("extraction time was counted as download speed: %s", logs.String())
	}
	logs.Reset()
	p.update(jsonstream.Message{ID: "layer1", Status: "Pull complete"})
	if !strings.Contains(logs.String(), "1/1 layers complete; layer1 Pull complete") || strings.Contains(logs.String(), "elapsed") {
		t.Fatalf("completion inherited stale extraction counters: %s", logs.String())
	}
}

func TestBuildkitPullUnknownTotalPreservesDownloadedBytes(t *testing.T) {
	var logs strings.Builder
	p := newPullProgress(newLineWriter(NewRedactor(nil), func(b []byte) { logs.Write(b) }))
	p.now = func() time.Time { return time.Unix(100, 0) }
	p.update(jsonstream.Message{ID: "layer1", Status: "Downloading", Progress: &jsonstream.Progress{Current: 1 << 20, Units: "bytes"}})
	p.update(jsonstream.Message{ID: "layer1", Status: "Download complete", Progress: &jsonstream.Progress{HideCounts: true}})
	if got := logs.String(); strings.Count(got, "1.0 MiB downloaded (total size unknown)") != 2 || strings.Contains(got, "/0.0 MiB") {
		t.Fatalf("unknown total became zero or lost downloaded bytes: %s", got)
	}
	logs.Reset()
	p.update(jsonstream.Message{ID: "layer2", Status: "Extracting", Progress: &jsonstream.Progress{Current: 1 << 20, Total: 2 << 20}})
	p.report()
	if !strings.Contains(logs.String(), "layer2 Extracting 1.0/2.0 MiB") || !strings.Contains(logs.String(), "1.0 MiB downloaded (total size unknown)") {
		t.Fatalf("legacy byte extraction was misread or added to download bytes: %s", logs.String())
	}
}

func TestBuildkitPullWithoutByteEventsKeepsOverallDeadline(t *testing.T) {
	ctx, timeoutCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer timeoutCancel()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p := newPullProgress(newLineWriter(NewRedactor(nil), nil))
	stop := watchPullStall(ctx, cancel, &p.lastActivity, 10*time.Millisecond)
	defer stop()
	// Docker 29 can download layers without publishing byte counts at all.
	for _, message := range []jsonstream.Message{
		{ID: "docker.io/moby/buildkit", Status: "Pulling from moby/buildkit"},
		{ID: "layer1", Status: "Pulling fs layer"},
		{ID: "layer1", Status: "Downloading", Progress: &jsonstream.Progress{Total: 1 << 20}},
		{ID: "layer1", Status: "Download complete"},
		{ID: "layer1", Status: "Extracting", Progress: &jsonstream.Progress{Current: 1, Units: "s"}},
	} {
		p.update(message)
	}
	<-ctx.Done()
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("lack of Docker byte events was treated as a stalled download: %v", context.Cause(ctx))
	}
}

func TestBuildkitPullRepeatedObservedBytesStillStall(t *testing.T) {
	ctx, timeoutCancel := context.WithTimeout(context.Background(), time.Second)
	defer timeoutCancel()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p := newPullProgress(newLineWriter(NewRedactor(nil), nil))
	message := jsonstream.Message{ID: "layer1", Status: "Downloading", Progress: &jsonstream.Progress{Current: 1 << 20, Total: 2 << 20}}
	p.update(message)
	stop := watchPullStall(ctx, cancel, &p.lastActivity, 30*time.Millisecond)
	defer stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			p.update(message)
		case <-ctx.Done():
			if !errors.Is(context.Cause(ctx), errBuildkitPullStalled) {
				t.Fatalf("repeated byte counts disabled the stall deadline: %v", context.Cause(ctx))
			}
			return
		}
	}
}

func TestBuildkitPullExtractionSecondsAdvanceActivity(t *testing.T) {
	p := newPullProgress(newLineWriter(NewRedactor(nil), nil))
	now := time.Unix(100, 0)
	p.now = func() time.Time { return now }
	p.update(jsonstream.Message{ID: "layer1", Status: "Downloading", Progress: &jsonstream.Progress{Current: 1 << 20}})
	for seconds := int64(1); seconds <= 3; seconds++ {
		now = now.Add(time.Second)
		p.update(jsonstream.Message{ID: "layer1", Status: "Extracting", Progress: &jsonstream.Progress{Current: seconds, Units: "s"}})
		if p.lastActivity.Load() != now.UnixNano() {
			t.Fatal("elapsed extraction progress did not keep the pull active")
		}
	}
}
