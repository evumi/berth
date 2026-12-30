package headscale

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/core"
)

var bg = context.Background()

func (w *world) upgrade() error {
	return w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: w.fingerprint()})
}

func (w *world) journal() *Journal {
	w.t.Helper()
	j, err := w.h.Status()
	must(w.t, err)
	if j == nil || j.State == StateRunning || j.FinishedAt == nil {
		w.t.Fatalf("the operation did not end: %+v", j)
	}
	return j
}

func TestUpgradeThenRollbackThenUpgrade(t *testing.T) {
	w := newWorld(t)
	before := w.fingerprint()
	must(t, w.upgrade())
	w.expect(core.HeadscaleVersion)
	j := w.journal()
	if j.State != StateDone || j.From != "0.29.6" || j.To != core.HeadscaleVersion || j.Before != before || j.After != w.fingerprint() || j.After == before {
		t.Fatalf("journal: %+v", j)
	}
	d, err := w.h.Describe(bg)
	must(t, err)
	if d.Previous == nil || d.Previous.Version != "0.29.6" || !d.Previous.Until.After(w.now.Add(6*24*time.Hour)) || !d.Labelled {
		t.Fatalf("describe after the upgrade: %+v", d)
	}
	if c := w.find("berth-headscale"); slices.Contains(c.Config.Env, "TZ=UTC") == false || c.HostConfig.ReadonlyRootfs == false {
		t.Fatalf("the admin's settings were lost: %+v", c.Config)
	}

	must(t, w.h.Rollback(bg, Input{ID: "op_2", Fingerprint: w.fingerprint()}))
	w.expect("0.29.6")
	if j := w.journal(); j.State != StateDone || j.After != before {
		t.Fatalf("journal after the rollback: %+v, first fingerprint %s", j, before)
	}
	if len(w.list) != 1 {
		t.Fatalf("containers after the rollback: %d", len(w.list))
	}
	if d, _ := w.h.Describe(bg); d.Previous != nil {
		t.Fatalf("a rollback leaves nothing to go back to: %+v", d.Previous)
	}
	// The image is there now.
	must(t, w.upgrade())
	w.expect(core.HeadscaleVersion)
	if w.pulls != 1 {
		t.Fatalf("pulled %d times", w.pulls)
	}
	if err := w.upgrade(); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("a second upgrade: %v", err)
	}
	w.expect(core.HeadscaleVersion)
}

func TestUpgradeGoesBackOnItsOwn(t *testing.T) {
	for name, tc := range map[string]struct {
		fault     func(*world)
		state     string
		says      string
		untouched bool
		restored  bool
	}{
		"changed outside":         {fault: func(w *world) { w.find("berth-headscale").Config.Env = []string{"TZ=JST"} }, state: StateFailed, says: "changed outside", untouched: true},
		"the trial refuses":       {fault: func(w *world) { w.trialExit = 1 }, state: StateFailed, says: "configtest", untouched: true},
		"no disk space":           {fault: func(w *world) { w.h.FreeBytes = func(string) (int64, error) { return 1 << 20, nil } }, state: StateFailed, says: "disk", untouched: true},
		"the download fails":      {fault: func(w *world) { w.failOn = func(c string) error { return failIf(c == "pull") } }, state: StateFailed, says: "download", untouched: true},
		"an expired certificate":  {fault: func(w *world) { w.now = w.now.Add(61 * 24 * time.Hour) }, state: StateFailed, says: "certificate", untouched: true},
		"the new one exits":       {fault: func(w *world) { w.broken[core.HeadscaleVersion] = true }, state: StateRolledBack, says: "exited"},
		"this machine stays away": {fault: func(w *world) { w.offline[core.HeadscaleVersion] = []uint64{1} }, state: StateRolledBack, says: "this machine"},
		"most nodes stay away":    {fault: func(w *world) { w.offline[core.HeadscaleVersion] = []uint64{2, 3, 4} }, state: StateRolledBack, says: "only 1 of 4"},
		"the old one no longer runs on the data": {fault: func(w *world) {
			w.refusesDB["0.29.6"] = true
			w.offline[core.HeadscaleVersion] = []uint64{1}
		}, state: StateRolledBack, says: "this machine", restored: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			fp := w.fingerprint()
			tc.fault(w)
			w.calls = nil
			err := w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: fp})
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("error: %v", err)
			}
			w.expect("0.29.6")
			if j := w.journal(); j.State != tc.state || j.Restored != tc.restored || j.Error == "" {
				t.Fatalf("journal: %+v", j)
			}
			if tc.untouched && slices.ContainsFunc(w.calls, func(c string) bool { return strings.HasPrefix(c, "stop") }) {
				t.Fatalf("Headscale was stopped: %q", w.calls)
			}
			if name != "changed outside" && w.fingerprint() != fp {
				t.Fatal("the fingerprint changed")
			}
			if tc.restored {
				if _, err := os.Stat(filepath.Join(w.journal().Backup, "failed", "db.sqlite")); err != nil {
					t.Fatalf("the replaced database was not kept: %v", err)
				}
			}
		})
	}
}

func failIf(b bool) error {
	if b {
		return errors.New("injected")
	}
	return nil
}

func TestUpgradeReportsAFewMissingNodes(t *testing.T) {
	w := newWorld(t)
	w.offline[core.HeadscaleVersion] = []uint64{3}
	must(t, w.upgrade())
	w.expect(core.HeadscaleVersion)
	if j := w.journal(); len(j.Missing) != 1 || j.Missing[0].Name != "node-3" {
		t.Fatalf("missing: %+v", j.Missing)
	}
}

// Whatever call to Docker fails, and wherever the machine loses power, exactly one Headscale
// runs afterwards, with the same keys and nodes.
func TestEveryFailureAndPowerLossIsSettled(t *testing.T) {
	t.Parallel()
	kinds := map[string]struct {
		prepare func(*world)
		run     func(*world, string) error
		from    string
		to      string
	}{
		"upgrade": {func(*world) {}, func(w *world, fp string) error { return w.h.Upgrade(bg, Input{ID: "op_x", Fingerprint: fp}) }, "0.29.6", core.HeadscaleVersion},
		"rollback": {func(w *world) { must(w.t, w.upgrade()) }, func(w *world, fp string) error {
			return w.h.Rollback(bg, Input{ID: "op_x", Fingerprint: fp})
		}, core.HeadscaleVersion, "0.29.6"},
		"restart": {func(*world) {}, func(w *world, fp string) error { return w.h.Restart(bg, Input{ID: "op_x", Fingerprint: fp}) }, "0.29.6", "0.29.6"},
	}
	for kind, k := range kinds {
		clean := newWorld(t)
		k.prepare(clean)
		fp := clean.fingerprint()
		clean.calls = nil
		must(t, k.run(clean, fp))
		total := len(clean.calls)
		if total < 2 {
			t.Fatalf("%s: %q", kind, clean.calls)
		}
		for i := range total {
			w := newWorld(t)
			k.prepare(w)
			fp, n := w.fingerprint(), 0
			w.calls = nil
			w.failOn = func(string) error { n++; return failIf(n == i+1) }
			err := k.run(w, fp)
			j := w.journal()
			t.Logf("%s, call %d (%s) fails: %s: %v", kind, i+1, w.calls[i], j.State, err)
			want := k.from
			if err == nil || j.Phase == phaseCommitted {
				want = k.to
			}
			w.failOn = nil
			if strings.HasPrefix(w.calls[i], "remove berth-headscale-swap") {
				must(t, w.Remove(bg, "berth-headscale-swap")) // stopped and without a policy; the next rollback removes it
			}
			w.expect(want)

			w = newWorld(t)
			k.prepare(w)
			fp = w.fingerprint()
			w.calls = nil
			w.dieAt = i + 1
			_ = k.run(w, fp)
			if !w.dead { // it went after the last call, before the end was recorded
				j := ReadJournal(w.h.Dir)
				j.State, j.FinishedAt = StateRunning, nil
				must(t, w.h.save(j))
				_ = w.die()
			}
			w.reboot()
			if s, _ := w.h.Status(); !s.Interrupted {
				t.Fatalf("%s: not told as interrupted: %+v", kind, s)
			}
			_ = w.h.Recover(bg)
			j = w.journal()
			t.Logf("%s, power loss after call %d: phase %s: %s", kind, i+1, j.Phase, j.State)
			want = k.from
			if j.Phase == phaseCommitted {
				want = k.to
			}
			w.expect(want)
			must(t, w.h.Recover(bg)) // again: nothing to do
			w.expect(want)
		}
	}
}

func TestOneOperationAtATime(t *testing.T) {
	w := newWorld(t)
	fp := w.fingerprint()
	must(t, w.h.defaults())
	must(t, privateDir(w.h.Dir))
	unlock, err := w.h.tryLock()
	must(t, err)
	if err := w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: fp}); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second operation: %v", err)
	}
	unlock()
	w.expect("0.29.6")
}

func TestCleanupRemovesThePreviousVersionAfterAWeek(t *testing.T) {
	w := newWorld(t)
	must(t, w.upgrade())
	must(t, w.h.Cleanup(bg, Input{}))
	if w.find("berth-headscale-prev") == nil {
		t.Fatal("removed too early")
	}
	w.now = w.now.Add(KeepPrevious + time.Minute)
	must(t, w.h.Cleanup(bg, Input{}))
	if w.find("berth-headscale-prev") != nil {
		t.Fatal("kept too long")
	}
	w.expect(core.HeadscaleVersion)
}

func TestBackupsArePruned(t *testing.T) {
	w := newWorld(t)
	for range 3 {
		must(t, w.upgrade())
		must(t, w.h.Rollback(bg, Input{ID: "op_2", Fingerprint: w.fingerprint()}))
	}
	es, err := os.ReadDir(w.h.Backups)
	must(t, err)
	if len(es) != keepBackups {
		t.Fatalf("%d backups", len(es))
	}
	for _, e := range es {
		if _, err := os.Stat(filepath.Join(w.h.Backups, e.Name(), "hot.sqlite")); err == nil {
			t.Fatal("the hot copy was kept")
		}
	}
}

func TestDescribeNamesWhatKeepsBerthFromManaging(t *testing.T) {
	cfg := func(w *world, from, to string) {
		p := filepath.Join(w.h.ConfigDir, "config.yaml")
		b, err := os.ReadFile(p)
		must(w.t, err)
		if !strings.Contains(string(b), from) {
			w.t.Fatalf("no %q in the configuration", from)
		}
		must(w.t, os.WriteFile(p, []byte(strings.Replace(string(b), from, to, 1)), 0o600))
	}
	for name, tc := range map[string]struct {
		change func(*world)
		code   string
	}{
		"unknown image": {func(w *world) { w.find("berth-headscale").Image = "sha256:other" }, "unknown_image"},
		"a postgres":    {func(w *world) { cfg(w, "type: sqlite", "type: postgres") }, "not_sqlite"},
		"a file policy": {func(w *world) { cfg(w, "mode: database", "mode: file") }, "policy_not_database"},
		"an env override": {func(w *world) {
			c := w.find("berth-headscale")
			c.Config.Env = append(c.Config.Env, "HEADSCALE_POLICY_MODE=file")
		}, "policy_not_database"},
		"the key is gone":  {func(w *world) { must(w.t, os.Remove(filepath.Join(w.h.DataDir, "noise_private.key"))) }, "key_missing"},
		"a key elsewhere":  {func(w *world) { cfg(w, "/var/lib/headscale/noise", "/opt/noise") }, "paths_outside_mounts"},
		"a docker network": {func(w *world) { w.find("berth-headscale").HostConfig.NetworkMode = "mynet" }, "unsupported_container"},
		"run with --rm":    {func(w *world) { w.find("berth-headscale").HostConfig.AutoRemove = true }, "unsupported_container"},
		"no configuration": {func(w *world) { must(w.t, os.Remove(filepath.Join(w.h.ConfigDir, "config.yaml"))) }, "check_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc.change(w)
			d, err := w.h.Describe(bg)
			must(t, err)
			if !slices.ContainsFunc(d.Problems, func(r Reason) bool { return r.Code == tc.code && r.Message != "" }) {
				t.Fatalf("problems: %+v", d.Problems)
			}
		})
	}
	w := bareWorld(t)
	d, err := w.h.Describe(bg)
	must(t, err)
	if d.Found || d.Problems == nil {
		t.Fatalf("no container: %+v", d)
	}
	if !filepath.IsAbs(w.h.Dir) || func() bool { _, err := os.Stat(w.h.Dir); return err == nil }() {
		t.Fatal("a description wrote to the machine")
	}
}

// Docker is updated in the middle: it comes back, and so does Headscale, at once or with the
// next recover.
func TestDockerRestartsMeanwhile(t *testing.T) {
	for name, tc := range map[string]struct {
		at      string
		away    time.Duration
		open    bool // not settled by the operation itself
		version string
		state   string
	}{
		"while the new one starts":     {"start berth-headscale(" + core.HeadscaleVersion, 5 * time.Minute, false, "0.29.6", StateRolledBack},
		"for long":                     {"start berth-headscale(" + core.HeadscaleVersion, 2 * time.Hour, true, "0.29.6", StateRolledBack},
		"while the old one is renamed": {"rename berth-headscale(0.29.6)", 2 * time.Hour, true, "0.29.6", StateRolledBack},
		"after the new one passed":     {"restart-policy berth-headscale(" + core.HeadscaleVersion, 5 * time.Minute, true, core.HeadscaleVersion, StateDone},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.awayAt, w.awayFor = tc.at, tc.away
			err := w.upgrade()
			if err == nil {
				t.Fatal("no error")
			}
			if tc.open {
				j, _ := w.h.Status()
				if !j.Interrupted || j.Error == "" || j.Attempts != 1 || j.FinishedAt != nil {
					t.Fatalf("not left open: %+v", j)
				}
				w.now = w.now.Add(tc.away)
				_ = w.h.Recover(bg)
			}
			w.expect(tc.version)
			j := w.journal()
			if j.State != tc.state || j.Restored || (j.State == StateDone) != (j.Error == "") || strings.Contains(j.Error, "Going back") {
				t.Fatalf("journal: %+v", j)
			}
		})
	}
}

// Going back is not tried for ever, and what is left starts after a reboot.
func TestGoingBackEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		fault   func(*world)
		tries   int // recovers until it is given up
		version string
		runs    bool
	}{
		"Docker keeps refusing": {func(w *world) {
			w.broken[core.HeadscaleVersion] = true
			w.failOn = func(c string) error { return failIf(strings.HasPrefix(c, "start berth-headscale(0.29.6)")) }
		}, int(openFor / time.Minute), "0.29.6", false},
		"neither version works": {func(w *world) { w.broken[core.HeadscaleVersion], w.broken["0.29.6"] = true, true }, unwellAttempts - 1, "0.29.6", false},
		"the old one was deleted": {func(w *world) {
			w.offline[core.HeadscaleVersion] = []uint64{1}
			w.failOn = func(c string) error {
				if strings.HasPrefix(c, "start berth-headscale("+core.HeadscaleVersion) {
					w.list = slices.DeleteFunc(w.list, func(c *container.InspectResponse) bool { return c.Name == "/berth-headscale-prev" })
				}
				return nil
			}
		}, 0, core.HeadscaleVersion, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			fp := w.fingerprint()
			tc.fault(w)
			_ = w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: fp})
			tries := 0
			for ; tries < 1000; tries++ {
				if s, _ := w.h.Status(); s.State != StateRunning {
					break
				}
				w.now = w.now.Add(time.Minute)
				_ = w.h.Recover(bg)
			}
			if tries > tc.tries || (tc.tries < 10 && tries != tc.tries) || (tc.tries >= 10 && tries < openAttempts-1) {
				t.Fatalf("%d recovers, want %d", tries, tc.tries)
			}
			if j := w.journal(); j.State != StateFailed || !strings.Contains(j.Error, "Going back failed too") || strings.Count(j.Error, "Going back") != 1 {
				t.Fatalf("journal: %+v", j)
			}
			c := w.find("berth-headscale")
			if c == nil || w.version(c) != tc.version || c.State.Running != tc.runs || c.HostConfig.RestartPolicy.Name != "unless-stopped" {
				t.Fatalf("left behind: %+v", c)
			}
			n := len(w.calls)
			must(t, w.h.Recover(bg))
			if len(w.calls) != n {
				t.Fatal("tried again after giving up")
			}
		})
	}
}

// A start that fails for another reason says nothing about the database.
func TestATransientFailureKeepsTheNewerDatabase(t *testing.T) {
	w := newWorld(t)
	fp := w.fingerprint()
	w.offline[core.HeadscaleVersion] = []uint64{1}
	failed := false
	w.failOn = func(c string) error {
		if strings.HasPrefix(c, "remove berth-headscale("+core.HeadscaleVersion) {
			db, err := sql.Open("sqlite", filepath.Join(w.root, "lib/db.sqlite"))
			must(t, err)
			_, err = db.Exec("CREATE TABLE joined_since (id INTEGER)")
			must(t, err)
			must(t, db.Close())
		}
		if strings.HasPrefix(c, "start berth-headscale(0.29.6)") && !failed {
			failed = true
			return errors.New("port is already allocated")
		}
		return nil
	}
	if err := w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: fp}); err == nil {
		t.Fatal("no error")
	}
	w.expect("0.29.6")
	b, err := os.ReadFile(filepath.Join(w.root, "lib/db.sqlite"))
	must(t, err)
	if w.journal().Restored || !failed || !strings.Contains(string(b), "joined_since") {
		t.Fatalf("an older database was put back: %+v", w.journal())
	}
}

// Neither does a Headscale that was killed, or one that runs and answers wrongly.
func TestOnlyAnExitWithAnErrorRestores(t *testing.T) {
	for name, tc := range map[string]struct {
		exit     int
		restored bool
	}{"exits with an error": {1, true}, "is killed": {137, false}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			fp := w.fingerprint()
			w.exit, w.broken["0.29.6"], w.offline[core.HeadscaleVersion] = tc.exit, true, []uint64{1}
			_ = w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: fp})
			if s, _ := w.h.Status(); !s.Interrupted || s.Restored != tc.restored {
				t.Fatalf("journal: %+v", s)
			}
		})
	}
}

// At every file operation of a restore: a full disk, or a power loss.
func TestRestoreIsRepeatable(t *testing.T) {
	start := func() (*world, func()) {
		w := newWorld(t)
		fp := w.fingerprint()
		w.litter, w.refusesDB["0.29.6"], w.offline[core.HeadscaleVersion] = true, true, []uint64{1}
		return w, func() {
			w.failOn = func(c string) error { // a key that was damaged meanwhile comes back too
				if strings.HasPrefix(c, "remove berth-headscale("+core.HeadscaleVersion) {
					must(t, os.WriteFile(filepath.Join(w.root, "lib/derp_server_private.key"), []byte("damaged"), 0o600))
				}
				return nil
			}
			_ = w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: fp})
		}
	}
	check := func(w *world, what string) {
		t.Helper()
		w.expect("0.29.6")
		j := w.journal()
		if j.State != StateRolledBack || !j.Restored || j.Restoring {
			t.Fatalf("%s: journal %+v", what, j)
		}
		live, err := os.ReadFile(filepath.Join(w.root, "lib/db.sqlite"))
		must(t, err)
		kept, err := os.ReadFile(filepath.Join(j.Backup, "failed", "db.sqlite"))
		must(t, err)
		if strings.Contains(string(live), "newer one") || !strings.Contains(string(kept), "newer one") {
			t.Fatalf("%s: the wrong database is in place or kept", what)
		}
		es, err := os.ReadDir(filepath.Join(w.root, "lib"))
		must(t, err)
		if len(es) != 3 {
			t.Fatalf("%s: left in the data directory: %v", what, es)
		}
		if b, _ := os.ReadFile(filepath.Join(w.root, "lib/derp_server_private.key")); string(b) != testKey {
			t.Fatalf("%s: the DERP key was not restored", what)
		}
	}
	w, run := start()
	run()
	check(w, "no fault")
	ops := w.fileOps
	if len(ops) != 9 {
		t.Fatalf("file operations: %q", ops)
	}
	for i, op := range ops {
		w, run := start()
		w.onFileOp = func(n int) error { return failIf(n == i+1) }
		run()
		if s, _ := w.h.Status(); !s.Interrupted || !s.Restoring || !strings.Contains(s.Error, "injected") {
			t.Fatalf("%q fails: %+v", op, s)
		}
		_ = w.h.Recover(bg)
		check(w, op+" fails")

		w, run = start()
		w.onFileOp = func(n int) error {
			if n == i+1 {
				return w.die()
			}
			return nil
		}
		run()
		w.reboot()
		if _, err := os.Stat(filepath.Join(w.root, "lib/db.sqlite")); err != nil {
			t.Fatalf("%q, power loss: there is no database", op)
		}
		_ = w.h.Recover(bg)
		check(w, "power loss at "+op)
	}
}

func TestContainersOfOthersAreNotRemoved(t *testing.T) {
	for name, foreign := range map[string]func(*container.InspectResponse){
		"another image": func(c *container.InspectResponse) { c.Image, c.Config.Labels = "sha256:other", nil },
		"it runs":       func(c *container.InspectResponse) { c.State.Running = true },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			fp := w.fingerprint()
			c := *w.find("berth-headscale")
			st, cfg, host := *c.State, *c.Config, *c.HostConfig
			c.ID, c.Name, c.State, c.Config, c.HostConfig = strings.Repeat("f", 64), "/berth-headscale-prev", &st, &cfg, &host
			st.Running, host.RestartPolicy.Name = false, "no"
			foreign(&c)
			w.list = append(w.list, &c)
			if err := w.h.Upgrade(bg, Input{ID: "op_1", Fingerprint: fp}); err == nil || !strings.Contains(err.Error(), "berth-headscale-prev") {
				t.Fatalf("error: %v", err)
			}
			if w.find("berth-headscale-prev") == nil || !w.find("berth-headscale").State.Running || w.journal().State != StateFailed {
				t.Fatalf("touched: %q", w.calls)
			}
		})
	}
}

func TestCopyFileFollowsNoLink(t *testing.T) {
	dir := t.TempDir()
	secret, link := filepath.Join(dir, "secret"), filepath.Join(dir, "link")
	must(t, os.WriteFile(secret, []byte("x"), 0o600))
	must(t, os.Symlink(secret, link))
	if err := copyFile(link, filepath.Join(dir, "copy")); err == nil {
		t.Fatal("followed a link")
	}
	must(t, copyFile(secret, filepath.Join(dir, "copy")))
}

// status takes the lock for an instant; an operation that starts then must not give up.
func TestLockOutlastsALook(t *testing.T) {
	w := newWorld(t)
	must(t, w.h.defaults())
	must(t, privateDir(w.h.Dir))
	unlock, err := w.h.tryLock()
	must(t, err)
	w.h.Sleep = func(context.Context, time.Duration) error { unlock(); return nil }
	got, err := w.h.lock(bg)
	must(t, err)
	got()
}

// A daemon that takes connections and never answers ends a call.
func TestDockerCallsEnd(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	m := Moby{Limit: 50 * time.Millisecond}
	for name, call := range map[string]func() error{
		"inspect": func() error { _, err := m.Inspect(bg, "x"); return err },
		"start":   func() error { return m.Start(bg, "x") },
		"rename":  func() error { return m.Rename(bg, "x", "y") },
		"remove":  func() error { return m.Remove(bg, "x") },
		"exec":    func() error { _, _, _, err := m.Exec(bg, "x", []string{"true"}); return err },
	} {
		begin := time.Now()
		if err := call(); err == nil || errors.Is(err, ErrNoContainer) || time.Since(begin) > 5*time.Second {
			t.Errorf("%s: %v after %s", name, err, time.Since(begin))
		}
	}
}
