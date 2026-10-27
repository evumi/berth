package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type jobRoundTrip func(*http.Request) (*http.Response, error)

func (f jobRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type jobDocker struct {
	mu                              sync.Mutex
	box                             *container.InspectResponse
	creates, starts, stops, removes int
}

func (f *jobDocker) roundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	code := http.StatusOK
	var body any
	switch {
	case strings.Contains(req.URL.Path, "/images/") && strings.HasSuffix(req.URL.Path, "/json"):
		body = map[string]any{"Id": "local-image", "Config": map[string]any{"Labels": map[string]string{LabelOrg: "org_a"}}}
	case strings.HasSuffix(req.URL.Path, "/containers/json"):
		items := []container.Summary{}
		if f.box != nil {
			items = append(items, container.Summary{ID: f.box.ID, Labels: f.box.Config.Labels, State: f.box.State.Status})
		}
		body = items
	case strings.HasSuffix(req.URL.Path, "/containers/create"):
		var cfg container.Config
		if err := json.NewDecoder(req.Body).Decode(&cfg); err != nil {
			return nil, err
		}
		f.creates++
		f.box = &container.InspectResponse{ID: "job-container", Config: &cfg, State: &container.State{Status: container.StateCreated}}
		body = map[string]any{"Id": "job-container", "Warnings": []string{}}
	case strings.HasSuffix(req.URL.Path, "/start"):
		f.starts++
		f.box.State.Running = true
		f.box.State.Status = container.StateRunning
		f.box.State.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	case strings.HasSuffix(req.URL.Path, "/stop"):
		f.stops++
		f.box.State.Running = false
		f.box.State.Status = container.StateExited
		f.box.State.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
		f.box.State.ExitCode = 137
	case strings.HasSuffix(req.URL.Path, "/logs"):
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	case req.Method == http.MethodDelete:
		f.removes++
		f.box = nil
	case strings.HasSuffix(req.URL.Path, "/job-container/json"):
		if f.box == nil {
			code = 404
			body = map[string]string{"message": "not found"}
		} else {
			body = f.box
		}
	default:
		return nil, fmt.Errorf("unexpected docker request %s %s", req.Method, req.URL.Path)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
}

func recoveryRuntime(t *testing.T, dir string, f *jobDocker) *Runtime {
	t.Helper()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	j, err := openJobJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithHTTPClient(&http.Client{Transport: jobRoundTrip(f.roundTrip)}), client.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return &Runtime{cli: cli, jobState: j, log: slog.New(slog.NewTextHandler(io.Discard, nil)), pulls: NewPullLedger("", nil)}
}

func recoverableRequest() *agentpb.RunJob {
	j := validJob()
	j.Recoverable = true
	j.Container.UseRunsc = false
	j.Container.Image = "berth/service:deploy"
	j.StopGraceSeconds = 1
	return j
}

func startRecoveryJob(t *testing.T, r *Runtime) *agentpb.RunJob {
	t.Helper()
	req := recoverableRequest()
	if _, started, err := r.startRecoverableJob(t.Context(), req, "org_a"); err != nil || !started {
		t.Fatalf("start=%v err=%v", started, err)
	}
	return req
}

func (f *jobDocker) finish(exit int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.box.State.Running = false
	f.box.State.Status = container.StateExited
	f.box.State.ExitCode = exit
	f.box.State.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
}

func TestRecoverableJobRestartAndDuplicate(t *testing.T) {
	f := &jobDocker{}
	dir := t.TempDir()
	r := recoveryRuntime(t, dir, f)
	req := startRecoveryJob(t, r)
	before, _ := r.jobState.get(req.RunId)
	r2 := recoveryRuntime(t, dir, f)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, started, err := r2.startRecoverableJob(t.Context(), req, "org_a"); err != nil || started {
				t.Errorf("duplicate start=%v err=%v", started, err)
			}
		}()
	}
	wg.Wait()
	st, err := r2.InspectJob(t.Context(), req.RunId, "org_a")
	if err != nil || st.State != "running" {
		t.Fatalf("status=%v err=%v", st, err)
	}
	after, _ := r2.jobState.get(req.RunId)
	if !after.Deadline.Equal(before.Deadline) {
		t.Fatal("restart reset deadline")
	}
	f.finish(7)
	st, err = r2.InspectJob(t.Context(), req.RunId, "org_a")
	if err != nil || st.State != "completed" || st.Result.ExitCode != 7 {
		t.Fatalf("result=%v err=%v", st, err)
	}
	r3 := recoveryRuntime(t, dir, f)
	st, err = r3.InspectJob(t.Context(), req.RunId, "org_a")
	if err != nil || st.Result.ExitCode != 7 {
		t.Fatalf("restored=%v err=%v", st, err)
	}
	if f.creates != 1 || f.starts != 1 || f.removes != 0 {
		t.Fatalf("creates=%d starts=%d removes=%d", f.creates, f.starts, f.removes)
	}
	b, err := os.ReadFile(filepath.Join(dir, req.RunId+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "s3cr3t-value") || strings.Contains(string(b), "env") || strings.Contains(string(b), "command") {
		t.Fatalf("sensitive receipt %s", b)
	}
	info, _ := os.Stat(filepath.Join(dir, req.RunId+".json"))
	if info.Mode().Perm() != 0600 {
		t.Fatalf("receipt mode=%v", info.Mode())
	}
}

func TestRecoverableJobElapsedDeadlineAfterRestart(t *testing.T) {
	f := &jobDocker{}
	dir := t.TempDir()
	r := recoveryRuntime(t, dir, f)
	req := startRecoveryJob(t, r)
	rec, _ := r.jobState.get(req.RunId)
	rec.Deadline = time.Now().Add(-time.Second)
	if err := r.jobState.put(rec); err != nil {
		t.Fatal(err)
	}
	r2 := recoveryRuntime(t, dir, f)
	if _, err := r2.InspectJob(t.Context(), req.RunId, "org_a"); err != nil {
		t.Fatal(err)
	}
	st, err := r2.InspectJob(t.Context(), req.RunId, "org_a")
	if err != nil || st.State != "completed" || !st.Result.TimedOut || st.Result.ExitCode != -1 || f.stops != 1 {
		t.Fatalf("status=%v stops=%d err=%v", st, f.stops, err)
	}
}

func TestRecoverableJobMissingAndOrgIsolation(t *testing.T) {
	f := &jobDocker{}
	r := recoveryRuntime(t, t.TempDir(), f)
	req := startRecoveryJob(t, r)
	st, err := r.InspectJob(t.Context(), req.RunId, "org_b")
	if err != nil || st.State != "unknown" {
		t.Fatalf("foreign status=%v %v", st, err)
	}
	if r.CancelJob(t.Context(), req.RunId, "org_b") == nil || r.RemoveJobScoped(t.Context(), req.RunId, "org_b") == nil {
		t.Fatal("foreign mutation accepted")
	}
	f.box.Config.Labels[LabelManaged] = "0"
	st, err = r.InspectJob(t.Context(), req.RunId, "org_a")
	if err != nil || st.State != "unknown" {
		t.Fatalf("unmanaged=%v %v", st, err)
	}
	if r.RemoveJobScoped(t.Context(), req.RunId, "org_a") == nil {
		t.Fatal("unmanaged removal accepted")
	}
	f.box = nil
	st, err = r.InspectJob(t.Context(), req.RunId, "org_a")
	if err != nil || st.State != "unknown" {
		t.Fatalf("missing=%v %v", st, err)
	}
	if _, err = r.RunJob(t.Context(), req, nil, func(LogLine) {}); err == nil {
		t.Fatal("missing run was not unknown")
	}
	if f.creates != 1 || f.starts != 1 || f.stops != 0 || f.removes != 0 {
		t.Fatalf("unexpected mutation: %+v", f)
	}
}

func TestRecoverableJobRemovalTombstone(t *testing.T) {
	f := &jobDocker{}
	dir := t.TempDir()
	r := recoveryRuntime(t, dir, f)
	req := startRecoveryJob(t, r)
	if err := r.RemoveJobScoped(t.Context(), req.RunId, "org_a"); err != nil {
		t.Fatal(err)
	}
	r2 := recoveryRuntime(t, dir, f)
	if _, _, err := r2.startRecoverableJob(t.Context(), req, "org_a"); err == nil {
		t.Fatal("removed run restarted")
	}
	if _, err := r2.RunJob(t.Context(), &agentpb.RunJob{RunId: req.RunId, TimeoutSeconds: 60, Container: req.Container}, nil, func(LogLine) {}); err == nil {
		t.Fatal("removed run restarted as legacy")
	}
	if f.creates != 1 || f.starts != 1 || f.removes != 1 {
		t.Fatalf("unexpected counts: %+v", f)
	}
	if pending := r2.jobState.pending(); len(pending) != 0 {
		t.Fatalf("completed tombstones should not poll Docker: %v", pending)
	}
}

func TestRecoverableJobPersistenceFailureDoesNotAcknowledge(t *testing.T) {
	f := &jobDocker{}
	r := recoveryRuntime(t, t.TempDir(), f)
	req := startRecoveryJob(t, r)
	f.finish(0)
	r.jobState.dir = filepath.Join(r.jobState.dir, "missing")
	if st, err := r.InspectJob(t.Context(), req.RunId, "org_a"); err == nil || st != nil {
		t.Fatalf("unpersisted result acknowledged: %v %v", st, err)
	}
	rec, _ := r.jobState.get(req.RunId)
	if rec.Result != nil {
		t.Fatal("failed receipt was published in memory")
	}
	req.RunId = "run_other"
	f.box = nil
	if _, _, err := r.startRecoverableJob(t.Context(), req, "org_a"); err == nil {
		t.Fatal("accepted a run without durable receipt")
	}
	if f.creates != 1 {
		t.Fatal("created before durable acceptance")
	}
}

func TestRecoverableJobDetachDoesNotStop(t *testing.T) {
	f := &jobDocker{}
	r := recoveryRuntime(t, t.TempDir(), f)
	req := startRecoveryJob(t, r)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.RunJob(ctx, req, nil, func(LogLine) {}); err == nil {
		t.Fatal("expected detached caller")
	}
	if f.stops != 0 || f.removes != 0 || !f.box.State.Running {
		t.Fatal("agent shutdown stopped recoverable container")
	}
}

func TestRecoverableJobCancelBeforeStartSurvivesRestart(t *testing.T) {
	f := &jobDocker{}
	dir := t.TempDir()
	r := recoveryRuntime(t, dir, f)
	req := recoverableRequest()
	if err := r.CancelJob(t.Context(), req.RunId, "org_a"); err != nil {
		t.Fatal(err)
	}
	r2 := recoveryRuntime(t, dir, f)
	if _, _, err := r2.startRecoverableJob(t.Context(), req, "org_a"); err == nil {
		t.Fatal("cancel-before-start was lost")
	}
	if f.creates != 0 {
		t.Fatal("cancelled run created a container")
	}
}

func TestRecoverableJobWatchdogWithoutPanel(t *testing.T) {
	f := &jobDocker{}
	dir := t.TempDir()
	r := recoveryRuntime(t, dir, f)
	req := startRecoveryJob(t, r)
	rec, _ := r.jobState.get(req.RunId)
	rec.Deadline = time.Now().Add(-time.Second)
	if err := r.jobState.put(rec); err != nil {
		t.Fatal(err)
	}
	r2 := recoveryRuntime(t, dir, f)
	r2.jobDone = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go r2.watchRecoverableJobs(ctx)
	t.Cleanup(func() { cancel(); <-r2.jobDone })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		stops := f.stops
		f.mu.Unlock()
		if stops == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("watchdog did not enforce persisted deadline without an InspectJob request")
}

func TestRecoverableJobInterruptedStartStaysUnknown(t *testing.T) {
	f := &jobDocker{}
	dir := t.TempDir()
	r := recoveryRuntime(t, dir, f)
	req := startRecoveryJob(t, r)
	f.box.State = &container.State{Status: container.StateCreated}
	r2 := recoveryRuntime(t, dir, f)
	st, err := r2.InspectJob(t.Context(), req.RunId, "org_a")
	if err != nil || st.State != "unknown" {
		t.Fatalf("interrupted=%v err=%v", st, err)
	}
	if _, err := r2.RunJob(t.Context(), req, nil, func(LogLine) {}); err == nil {
		t.Fatal("interrupted start was retried")
	}
	if f.creates != 1 || f.starts != 1 {
		t.Fatal("interrupted run was started a second time")
	}
}

func TestLegacyJobWaitsForRecoverableAcceptance(t *testing.T) {
	f := &jobDocker{}
	r := recoveryRuntime(t, t.TempDir(), f)
	req := recoverableRequest()
	req.Recoverable = false
	key := "job:" + req.RunId
	unlock := r.locks.lock(key)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := r.RunJob(ctx, req, nil, func(LogLine) {}); done <- err }()
	deadline := time.Now().Add(time.Second)
	waiting := false
	for time.Now().Before(deadline) {
		r.locks.mu.Lock()
		waiting = r.locks.m[key].refs == 2
		r.locks.mu.Unlock()
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !waiting {
		unlock()
		t.Fatal("legacy call did not wait for creation lock")
	}
	err := r.jobState.put(jobReceipt{RunID: req.RunId, OrgID: "org_a", Deadline: time.Now().Add(time.Minute)})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "accepted as recoverable") {
		t.Fatalf("legacy replay refusal: %v", err)
	}
	if f.creates != 0 || f.starts != 0 {
		t.Fatalf("legacy call raced past accepted receipt: creates=%d starts=%d", f.creates, f.starts)
	}
}

func TestJobJournalDirectoryRequiresDurableParent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "jobs")
	called := ""
	_, err := openJobJournalSync(dir, func(path string) error { called = path; return errors.New("fsync failed") })
	if err == nil || called != parent {
		t.Fatalf("accepted journal before parent fsync: path=%s err=%v", called, err)
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("directory mode: %v %v", info, err)
	}
}
