package updates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/selfupdate"
)

type mgrFixture struct {
	m        *Manager
	gh       *fakeGitHub
	store    *memStore
	nodes    *fakeNodes
	data     string
	exe      string
	key      testKey
	panelBin []byte
	restarts chan struct{}
	audits   []string
	mu       sync.Mutex
}

func newMgr(t *testing.T, current string, nodes ...core.Node) *mgrFixture {
	t.Helper()
	f := &mgrFixture{key: newTestKey(t), panelBin: []byte("panel v0.0.2"), restarts: make(chan struct{}, 1), store: &memStore{}}
	f.gh = newFakeGitHub(t, goodToken)
	root := t.TempDir()
	f.data = filepath.Join(root, "data")
	f.exe = filepath.Join(root, "bin", "berth-panel")
	os.MkdirAll(filepath.Dir(f.exe), 0o755)
	os.MkdirAll(f.data, 0o700)
	os.WriteFile(f.exe, []byte("panel "+current), 0o755)
	f.nodes = newFakeNodes(nodes...)
	f.m = New(Config{
		Version: current, DataDir: f.data, DBPath: filepath.Join(f.data, "berth.db"),
		NPMURL: f.gh.npm.URL, GitHubAPI: f.gh.api.URL, PublicKey: f.key.pub, Arch: "amd64",
		AgentBinDir: filepath.Join(f.data, "agent-binaries"), PanelURL: func() string { return "https://berth.example.com" },
		ReconnectTimeout: 5 * time.Second,
		Executable:       func() (string, error) { return f.exe, nil },
		BinaryVersion: func(_ context.Context, bin string) (string, error) {
			b, err := os.ReadFile(bin)
			return strings.TrimPrefix(string(b), "panel "), err
		},
	}, Deps{
		Store: f.store, Sealer: xorSealer{}, DB: fileDB{content: "db " + current}, Nodes: f.nodes, Agents: f.nodes, Routes: f.nodes,
		Audit: func(_ context.Context, actor, action, _ string, _ map[string]any) {
			f.mu.Lock()
			f.audits = append(f.audits, actor+":"+action)
			f.mu.Unlock()
		},
		Restart: func() { f.restarts <- struct{}{} },
	})
	return f
}

func (f *mgrFixture) publish(t *testing.T, tag string, signed bool) {
	var k *testKey
	if signed {
		k = &f.key
	}
	rel := buildRelease(t, tag, k, f.panelBin)
	f.gh.set(func(g *fakeGitHub) {
		g.latest = strings.TrimPrefix(tag, "v")
		g.releases[tag] = rel
	})
}

func TestCheckFlow(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	f.gh.set(func(g *fakeGitHub) { g.latest = "0.0.1" })
	st := f.m.Check(ctx)
	if st.Latest != "v0.0.1" || st.Available || st.Error != "" {
		t.Fatalf("up to date: %+v", st)
	}
	if f.gh.count("github") != 0 {
		t.Fatal("GitHub must not be asked while up to date")
	}
	// npm has v0.0.2, no token yet.
	f.gh.set(func(g *fakeGitHub) { g.latest = "0.0.2" })
	f.m.recheckSoon()
	st = f.m.Check(ctx)
	if st.Latest != "v0.0.2" || st.ErrorCode != CodeTokenMissing || st.Available {
		t.Fatalf("no token: %+v", st)
	}
	// Token set, release not there yet: publishing.
	if _, err := f.m.SetToken(ctx, goodToken, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	st = f.m.Check(ctx)
	if !st.Publishing || st.Available || st.Error != "" {
		t.Fatalf("publishing: %+v", st)
	}
	// Release with every asset: available, notes, signed.
	f.publish(t, "v0.0.2", true)
	f.m.recheckSoon()
	st = f.m.Check(ctx)
	if !st.Available || !st.Signed || !strings.Contains(st.Notes, "faster") || st.Latest != "v0.0.2" {
		t.Fatalf("available: %+v", st)
	}
	// The manual check is rate limited: a second call does not hit npm again.
	n := f.gh.count("npm")
	f.m.Check(ctx)
	if f.gh.count("npm") != n {
		t.Fatal("check within 30 s must use the cached result")
	}
	// The token never appears in the status.
	b, _ := json.Marshal(f.m.Status(ctx))
	if bytes.Contains(b, []byte(goodToken)) || !strings.Contains(string(b), `"token_last4":"CDEF"`) || !strings.Contains(string(b), `"token_source":"settings"`) {
		t.Fatalf("status leaks or misses token info: %s", b)
	}
	// Stored sealed.
	if s, _ := f.store.UpdateSettings(ctx); bytes.Contains(s.TokenCipher, []byte(goodToken)) {
		t.Fatal("token stored in clear")
	}
}

func TestCheckFailureKeepsDiscoveredVersionWithoutOfferingInstall(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.3")
	f.publish(t, "v0.0.4", true)
	if _, err := f.m.SetToken(ctx, goodToken, "u"); err != nil {
		t.Fatal(err)
	}
	if st := f.m.Check(ctx); !st.Available || !st.Signed {
		t.Fatalf("first release: %+v", st)
	}
	f.publish(t, "v0.0.5", true)
	if _, err := f.m.ClearToken(ctx, "u"); err != nil {
		t.Fatal(err)
	}
	// Clearing the token bypasses the 30 s cache and must not leave the old
	// release installable or hide the version discovered through public npm.
	st := f.m.Check(ctx)
	if st.Latest != "v0.0.5" || st.Available || st.Signed || st.Publishing || st.Notes != "" || st.ErrorCode != CodeTokenMissing {
		t.Fatalf("after token removal: %+v", st)
	}
	if err := f.m.StartUpgrade(ctx, "v0.0.5", false, "u"); err == nil {
		t.Fatal("an unreadable release was offered for install")
	}
	if _, err := f.m.SetToken(ctx, goodToken, "u"); err != nil {
		t.Fatal(err)
	}
	st = f.m.Check(ctx)
	if !st.Available || !st.Signed || st.Latest != "v0.0.5" || st.Error != "" {
		t.Fatalf("token restored: %+v", st)
	}
}

type checkTransport func(*http.Request) (*http.Response, error)

func (f checkTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckRefreshesTokenChangedDuringBackgroundCheck(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f := newMgr(t, "v0.0.3")
	f.publish(t, "v0.0.5", true)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.m.client.HTTP = &http.Client{Transport: checkTransport(func(r *http.Request) (*http.Response, error) {
		once.Do(func() {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		return http.DefaultTransport.RoundTrip(r)
	})}
	backgroundDone := make(chan struct{})
	go func() {
		defer close(backgroundDone)
		f.m.runCheck(ctx)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("background check did not start")
	}
	if _, err := f.m.SetToken(ctx, goodToken, "u"); err != nil {
		t.Fatal(err)
	}
	close(release)
	st := f.m.Check(ctx)
	<-backgroundDone
	if st.Latest != "v0.0.5" || !st.Available || st.Error != "" || f.gh.count("npm") != 2 {
		t.Fatalf("token change did not refresh the in-flight check: %+v (npm calls=%d)", st, f.gh.count("npm"))
	}
}

func TestCheckWaitsForBackgroundResult(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f := newMgr(t, "v0.0.3")
	f.publish(t, "v0.0.5", true)
	f.m.cfg.EnvToken = goodToken
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.m.client.HTTP = &http.Client{Transport: checkTransport(func(r *http.Request) (*http.Response, error) {
		once.Do(func() {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		return http.DefaultTransport.RoundTrip(r)
	})}
	go f.m.runCheck(ctx)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("background check did not start")
	}
	result := make(chan Status, 1)
	go func() { result <- f.m.Check(ctx) }()
	select {
	case st := <-result:
		close(release)
		t.Fatalf("manual check returned before the background result: %+v", st)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case st := <-result:
		if st.Latest != "v0.0.5" || !st.Available || st.Error != "" || f.gh.count("npm") != 1 {
			t.Fatalf("manual check did not reuse background result: %+v", st)
		}
	case <-ctx.Done():
		t.Fatal("manual check did not finish")
	}
}

func TestCheckWaitsForReplacementAlreadyStarted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f := newMgr(t, "v0.0.3")
	old, replacement := make(chan struct{}), make(chan struct{})
	f.m.mu.Lock()
	f.m.checking = old
	f.m.mu.Unlock()
	done := make(chan Status, 1)
	go func() { done <- f.m.Check(ctx) }()
	select {
	case <-done:
		t.Fatal("returned before old check")
	case <-time.After(20 * time.Millisecond):
	}
	f.m.mu.Lock()
	f.m.checking = replacement
	f.m.check.lastAttempt = f.m.now()
	close(old)
	f.m.mu.Unlock()
	select {
	case <-done:
		t.Fatal("returned while replacement was in flight")
	case <-time.After(20 * time.Millisecond):
	}
	f.m.mu.Lock()
	f.m.check.latest, f.m.check.available, f.m.check.checkedAt = "v0.0.5", true, f.m.now()
	f.m.checking = nil
	close(replacement)
	f.m.mu.Unlock()
	select {
	case s := <-done:
		if !s.Available || s.Latest != "v0.0.5" {
			t.Fatalf("stale result: %+v", s)
		}
	case <-ctx.Done():
		t.Fatal("replacement did not wake manual check")
	}
}

func TestSlowCheckUsesCompletionTimeForCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f := newMgr(t, "v0.0.3")
	f.gh.set(func(g *fakeGitHub) { g.latest = "0.0.3" })
	start := time.Now()
	var elapsed atomic.Int64
	f.m.cfg.Now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	f.m.client.HTTP = &http.Client{Transport: checkTransport(func(r *http.Request) (*http.Response, error) {
		elapsed.Add(int64(31 * time.Second))
		return http.DefaultTransport.RoundTrip(r)
	})}
	s := f.m.Check(ctx)
	if s.Latest != "v0.0.3" || s.Error != "" || f.gh.count("npm") != 1 {
		t.Fatalf("slow check retried instead of completing: %+v", s)
	}
	f.m.Check(ctx)
	if f.gh.count("npm") != 1 {
		t.Fatal("slow result was not cached from completion")
	}
}

func TestCheckBadTokenAndBackoff(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	f.publish(t, "v0.0.2", true)
	f.m.cfg.EnvToken = "github_pat_expiredexpiredexpired"
	st := f.m.Check(ctx)
	if st.ErrorCode != CodeTokenInvalid || st.Settings.TokenSource != "env" || st.Settings.TokenLast4 != "" {
		t.Fatalf("%+v", st)
	}
	if strings.Contains(st.Error, "expiredexpired") {
		t.Fatal("token in the error")
	}
	if d := st.NextCheckAt.Sub(st.CheckedAt); d != 15*time.Minute {
		t.Fatalf("first backoff %s", d)
	}
	f.m.mu.Lock()
	f.m.check.lastAttempt = time.Time{}
	f.m.mu.Unlock()
	st = f.m.Check(ctx)
	if d := st.NextCheckAt.Sub(st.CheckedAt); d != 30*time.Minute {
		t.Fatalf("second backoff %s", d)
	}
}

func TestDevBuildNeverOffered(t *testing.T) {
	f := newMgr(t, "dev")
	f.publish(t, "v0.0.2", true)
	f.m.cfg.EnvToken = goodToken
	st := f.m.Check(context.Background())
	if !st.Dev || st.Available {
		t.Fatalf("%+v", st)
	}
	if err := f.m.StartUpgrade(context.Background(), "v0.0.2", false, "u"); err == nil {
		t.Fatal("dev build upgraded")
	}
}

func TestPrereleaseChannel(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.2")
	f.m.cfg.EnvToken = goodToken
	f.publish(t, "v0.1.0-rc.1", true)
	f.gh.set(func(g *fakeGitHub) { g.latest, g.next = "0.0.2", "0.1.0-rc.1" })
	if st := f.m.Check(ctx); st.Available {
		t.Fatalf("prerelease offered on the stable channel: %+v", st)
	}
	on := true
	if _, err := f.m.UpdateSettings(ctx, SettingsPatch{Prerelease: &on}, "u"); err != nil {
		t.Fatal(err)
	}
	if st := f.m.Check(ctx); !st.Available || st.Latest != "v0.1.0-rc.1" {
		t.Fatalf("prerelease channel: %+v", st)
	}
}

func TestSettingsValidation(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	bad := "25:00"
	_, err := f.m.UpdateSettings(ctx, SettingsPatch{WindowStart: &bad}, "u")
	var ue *Error
	if !errors.As(err, &ue) || ue.Field != "window_start" || !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("%v", err)
	}
	for _, tok := range []string{"", "short", "has space in it 12345678901234567890", "x$y12345678901234567890"} {
		if _, err := f.m.SetToken(ctx, tok, "u"); !errors.As(err, &ue) || ue.Field != "token" {
			t.Errorf("token %q: %v", tok, err)
		}
	}
	on, s, e := true, "22:30", "01:00"
	st, err := f.m.UpdateSettings(ctx, SettingsPatch{AutoUpgrade: &on, WindowStart: &s, WindowEnd: &e}, "u")
	if err != nil || !st.Settings.AutoUpgrade || st.Settings.WindowStart != "22:30" {
		t.Fatalf("%+v %v", st.Settings, err)
	}
	st, _ = f.m.ClearToken(ctx, "u")
	if st.Settings.TokenSet {
		t.Fatal("cleared")
	}
}

func TestInWindow(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 10, 26, h, m, 0, 0, time.UTC) }
	for _, tc := range []struct {
		t          time.Time
		start, end string
		want       bool
	}{
		{at(3, 0), "03:00", "05:00", true},
		{at(4, 59), "03:00", "05:00", true},
		{at(5, 0), "03:00", "05:00", false},
		{at(2, 59), "03:00", "05:00", false},
		{at(23, 0), "22:00", "02:00", true},
		{at(1, 0), "22:00", "02:00", true},
		{at(12, 0), "22:00", "02:00", false},
		{at(12, 0), "00:00", "00:00", true},
		{at(12, 0), "bad", "02:00", false},
	} {
		if got := InWindow(tc.t, tc.start, tc.end); got != tc.want {
			t.Errorf("%s in %s-%s = %v", tc.t.Format("15:04"), tc.start, tc.end, got)
		}
	}
}

func waitState(t *testing.T, m *Manager, want ...string) UpgradeStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		u := m.up
		m.mu.Unlock()
		for _, w := range want {
			if u.State == w {
				return u
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("state never became %v", want)
	return UpgradeStatus{}
}

func TestUpgradeSwapsAndRestarts(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	writeAgentBins(t, filepath.Join(f.data, "agent-binaries"))
	os.WriteFile(filepath.Join(f.data, "agent-binaries", AgentBinary("amd64")), []byte("agent v0.0.1 amd64"), 0o755)
	f.publish(t, "v0.0.2", true)
	f.m.cfg.EnvToken = goodToken
	f.m.Check(ctx)

	// Old backups beyond the newest 3 are pruned.
	bdir := filepath.Join(f.data, "backups")
	os.MkdirAll(bdir, 0o700)
	for i, n := range []string{"pre-v0.0.0-a.db", "pre-v0.0.0-b.db", "pre-v0.0.0-c.db"} {
		p := filepath.Join(bdir, n)
		os.WriteFile(p, []byte("old"), 0o600)
		ts := time.Now().Add(-time.Duration(10-i) * time.Hour)
		os.Chtimes(p, ts, ts)
	}

	if err := f.m.StartUpgrade(ctx, "v0.0.3", false, "u"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("wrong version: %v", err)
	}
	if err := f.m.StartUpgrade(ctx, "v0.0.2", false, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.StartUpgrade(ctx, "v0.0.2", false, "usr_admin"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second upgrade while running: %v", err)
	}
	select {
	case <-f.restarts:
	case <-time.After(10 * time.Second):
		f.m.mu.Lock()
		t.Fatalf("no restart: %+v", f.m.up)
	}
	if got := read(t, f.exe); got != "panel v0.0.2" {
		t.Fatalf("exe = %q", got)
	}
	if got := read(t, f.exe+selfupdate.PrevSuffix); got != "panel v0.0.1" {
		t.Fatalf("prev = %q", got)
	}
	if got := read(t, filepath.Join(f.data, "agent-binaries", AgentBinary("amd64"))); got != "agent v0.0.2 amd64" {
		t.Fatalf("agent = %q", got)
	}
	var p Pending
	if err := readJSON(pendingPath(f.data), &p); err != nil || p.To != "v0.0.2" || p.From != "v0.0.1" || !p.Agents || p.State != stateSwapped {
		t.Fatalf("pending %+v %v", p, err)
	}
	if read(t, p.DBBackup) != "db v0.0.1" || !strings.HasPrefix(filepath.Base(p.DBBackup), "pre-v0.0.2-") {
		t.Fatalf("backup %s", p.DBBackup)
	}
	ents, _ := os.ReadDir(bdir)
	if len(ents) != 3 {
		t.Fatalf("backups kept: %d", len(ents))
	}
	if got := read(t, filepath.Join(p.AgentPrev, AgentBinary("amd64"))); got != "agent v0.0.1 amd64" {
		t.Fatalf("agent kept for rollback = %q", got)
	}
	if u := waitState(t, f.m, StepRestart); u.Target != "v0.0.2" {
		t.Fatalf("%+v", u)
	}
	progress := f.m.Status(ctx).Upgrade.Download
	if progress == nil || progress.Asset != TarballName("v0.0.2", "amd64") || progress.ReceivedBytes != progress.TotalBytes || progress.ReceivedBytes == 0 {
		t.Fatalf("download progress missing from status: %+v", progress)
	}
	// Publishing a new snapshot must not mutate a response already being encoded.
	f.m.downloadProgress(DownloadProgress{Asset: "next", ReceivedBytes: 1})
	if progress.Asset != TarballName("v0.0.2", "amd64") {
		t.Fatal("published download snapshot mutated")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.audits) == 0 || f.audits[len(f.audits)-1] != "usr_admin:update.started" {
		t.Fatalf("audits %v", f.audits)
	}

	// The new binary starts: the guard puts it on trial, a failure restores everything.
	g, err := StartGuard(f.data, "v0.0.2", quiet)
	if err != nil || !g.Trial() {
		t.Fatal(err)
	}
	os.WriteFile(f.data+"/berth.db", []byte("db migrated by v0.0.2"), 0o600)
	if err := g.Rollback(errors.New("boom")); !errors.Is(err, ErrRolledBack) {
		t.Fatal(err)
	}
	if read(t, f.exe) != "panel v0.0.1" || read(t, f.data+"/berth.db") != "db v0.0.1" ||
		read(t, filepath.Join(f.data, "agent-binaries", AgentBinary("amd64"))) != "agent v0.0.1 amd64" {
		t.Fatal("rollback incomplete")
	}
}

func TestUpgradeUnsignedNeedsConsent(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	f.publish(t, "v0.0.2", false)
	f.m.cfg.EnvToken = goodToken
	if st := f.m.Check(ctx); !st.Available || st.Signed {
		t.Fatalf("%+v", st)
	}
	var ue *Error
	if err := f.m.StartUpgrade(ctx, "v0.0.2", false, "u"); !errors.As(err, &ue) || ue.Field != "allow_unsigned" {
		t.Fatalf("%v", err)
	}
	// Automatic upgrades never install an unsigned release, even in the window.
	on, all := true, "00:00"
	f.m.UpdateSettings(ctx, SettingsPatch{AutoUpgrade: &on, WindowStart: &all, WindowEnd: &all}, "u")
	f.m.maybeAuto(ctx)
	if f.m.up.State != StepIdle {
		t.Fatalf("auto upgraded an unsigned release: %+v", f.m.up)
	}
	if err := f.m.StartUpgrade(ctx, "v0.0.2", true, "u"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.restarts:
	case <-time.After(10 * time.Second):
		t.Fatalf("no restart: %+v", f.m.up)
	}
}

func TestAutoUpgradeInWindow(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	f.publish(t, "v0.0.2", true)
	f.m.cfg.EnvToken = goodToken
	f.m.Check(ctx)
	on, s, e := true, "03:00", "05:00"
	f.m.UpdateSettings(ctx, SettingsPatch{AutoUpgrade: &on, WindowStart: &s, WindowEnd: &e}, "u")
	f.m.cfg.Now = func() time.Time { return time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC) }
	f.m.maybeAuto(ctx)
	if f.m.up.State != StepIdle {
		t.Fatal("upgraded outside the window")
	}
	// A version that already rolled back is not retried automatically.
	writeJSON(resultPath(f.data), &Result{From: "v0.0.1", To: "v0.0.2", RolledBack: true})
	f.m.cfg.Now = func() time.Time { return time.Date(2026, 10, 26, 3, 30, 0, 0, time.UTC) }
	f.m.maybeAuto(ctx)
	if f.m.up.State != StepIdle {
		t.Fatal("retried a version that rolled back")
	}
	os.Remove(resultPath(f.data))
	f.m.maybeAuto(ctx)
	select {
	case <-f.restarts:
	case <-time.After(10 * time.Second):
		t.Fatalf("auto upgrade did not run: %+v", f.m.up)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.audits[len(f.audits)-1] != ":update.started" {
		t.Fatalf("automatic upgrades are audited with the panel as actor: %v", f.audits)
	}
}

func TestUpgradeRefusesUnwritableBinary(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	f.publish(t, "v0.0.2", true)
	f.m.cfg.EnvToken = goodToken
	f.m.Check(ctx)
	os.Chmod(filepath.Dir(f.exe), 0o555)
	defer os.Chmod(filepath.Dir(f.exe), 0o755)
	err := f.m.StartUpgrade(ctx, "v0.0.2", false, "u")
	if err == nil || !strings.Contains(err.Error(), "Run the panel as the user that owns it") {
		t.Fatalf("%v", err)
	}
}

func TestUpgradeFailureKeepsOldVersion(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.1")
	f.panelBin = []byte("panel v0.0.9") // reports the wrong version
	f.publish(t, "v0.0.2", true)
	f.m.cfg.EnvToken = goodToken
	f.m.Check(ctx)
	if err := f.m.StartUpgrade(ctx, "v0.0.2", false, "u"); err != nil {
		t.Fatal(err)
	}
	u := waitState(t, f.m, StepFailed)
	if !strings.Contains(u.Error, "reports version") {
		t.Fatalf("%+v", u)
	}
	if read(t, f.exe) != "panel v0.0.1" {
		t.Fatal("binary replaced by a failed upgrade")
	}
	if _, err := os.Stat(pendingPath(f.data)); !os.IsNotExist(err) {
		t.Fatal("no pending.json for a failed upgrade")
	}
}

func TestStatusNodes(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.2",
		core.Node{ID: "n1", Name: "a", Status: core.NodeOnline, Version: "v0.0.2"},
		core.Node{ID: "n2", Name: "b", Status: core.NodeOnline, Version: "v0.0.1"},
		core.Node{ID: "n3", Name: "c", Status: core.NodeOnline, Version: "v0.0.1"},
		core.Node{ID: "n4", Name: "d", Status: core.NodeOffline, Version: "v0.0.1"},
	)
	f.m.OnHello(core.Node{ID: "n2"}, &agentpb.Hello{Version: "v0.0.1", SelfUpdate: true, Arch: "arm64"})
	f.m.OnHello(core.Node{ID: "n3"}, &agentpb.Hello{Version: "v0.0.1"}) // too old to self-update
	st := f.m.Status(ctx)
	got := map[string]NodeStatus{}
	for _, n := range st.Nodes {
		got[n.ID] = n
	}
	if got["n1"].Update != NodeCurrent || got["n2"].Update != NodePending || got["n3"].Update != NodeManual || got["n4"].Update != NodeOffline {
		t.Fatalf("%+v", st.Nodes)
	}
	if !strings.Contains(got["n3"].ManualCommand, "https://berth.example.com/downloads/berth-agent-linux-$(uname -m") {
		t.Fatalf("manual command %q", got["n3"].ManualCommand)
	}
}
