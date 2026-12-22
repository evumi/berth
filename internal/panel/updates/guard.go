package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/evumi/berth/internal/selfupdate"
)

// Pending is <data dir>/updates/pending.json, written by the old panel right before it swaps
// its binary. The new binary reads it at start: it is on trial until it serves; if it fails
// (migrations, startup, not serving within the deadline, too many starts) it restores the
// previous binary, the database backup and the agent binaries, and exits so the supervisor
// starts the old panel again.
type Pending struct {
	From      string    `json:"from"`
	To        string    `json:"to"`
	Exe       string    `json:"exe"`        // the swapped executable (symlinks resolved)
	DBPath    string    `json:"db_path"`    // the live database
	DBBackup  string    `json:"db_backup"`  // VACUUM INTO copy taken before the swap
	AgentDir  string    `json:"agent_dir"`  // where the new agent binaries were installed ("" = none)
	AgentPrev string    `json:"agent_prev"` // copies of the agent binaries they replaced
	Agents    bool      `json:"agents"`     // roll the agents once the new panel is healthy
	StartedAt time.Time `json:"started_at"`
	Attempts  int       `json:"attempts"` // starts of the new binary so far
	State     string    `json:"state"`    // swapped | rolled_back
	Error     string    `json:"error,omitempty"`
}

// Result is <data dir>/updates/last-result.json: the outcome of the last panel swap.
type Result struct {
	From       string    `json:"from"`
	To         string    `json:"to"`
	OK         bool      `json:"ok"`
	RolledBack bool      `json:"rolled_back"`
	Error      string    `json:"error,omitempty"`
	At         time.Time `json:"at"`
}

const (
	stateSwapped    = "swapped"
	stateRolledBack = "rolled_back"
	// MaxTrialStarts: a new binary that was started this many times without becoming healthy
	// (it crashed before its own guard could act) rolls back at the next start.
	MaxTrialStarts = 3
)

// ErrRolledBack is returned when the guard restored the previous version: the caller exits
// (selfupdate.Restart) so the supervisor starts it.
var ErrRolledBack = errors.New("update failed; the previous version was restored")

func updatesDir(dataDir string) string  { return filepath.Join(dataDir, "updates") }
func pendingPath(dataDir string) string { return filepath.Join(updatesDir(dataDir), "pending.json") }
func resultPath(dataDir string) string  { return filepath.Join(updatesDir(dataDir), "last-result.json") }
func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Guard is the start-up side of a panel update.
type Guard struct {
	dataDir string
	version string
	log     *slog.Logger

	mu      sync.Mutex
	pending *Pending // non-nil while this process is on trial
	healthy bool
	done    chan struct{} // closed when the trial ends healthy
	agents  bool          // the finished update asked for an agent rollout
}

// StartGuard runs first thing in main, before the database is opened. It returns
// ErrRolledBack when this binary had too many failed starts and was replaced by the previous
// one: the caller must exit right away.
func StartGuard(dataDir, version string, log *slog.Logger) (*Guard, error) {
	g := &Guard{dataDir: dataDir, version: version, log: log, done: make(chan struct{})}
	var p Pending
	err := readJSON(pendingPath(dataDir), &p)
	if errors.Is(err, os.ErrNotExist) {
		return g, nil
	}
	if err != nil {
		log.Error("update: unreadable pending.json; ignoring it", "err", err)
		_ = removeIfExists(pendingPath(dataDir))
		return g, nil
	}
	switch {
	case p.State == stateRolledBack:
		// The new binary gave up and restored this one.
		g.finish(Result{From: p.From, To: p.To, RolledBack: true, Error: p.Error})
		log.Warn("update: the new version failed and the previous one was restored", "from", p.From, "to", p.To, "err", p.Error)
		return g, nil
	case p.To != version:
		// The old binary runs although the swap was prepared: the swap never happened (a crash
		// or restart in between) or someone put a binary back by hand.
		restoreAgents(&p, log)
		msg := "the update was interrupted before the new version started"
		// The new version did start: this is a rollback that was stopped after the binary, so the
		// database may still hold its migrations. Not after a trial that ended healthy, whose
		// database has newer data than the backup.
		if r := LastResult(dataDir); p.Attempts > 0 && version == p.From && p.DBBackup != "" && p.DBPath != "" &&
			(r == nil || !r.OK || r.To != p.To || r.At.Before(p.StartedAt)) {
			msg = "the new version failed and its rollback was interrupted; the previous version and database were restored"
			if err := restoreDB(p.DBBackup, p.DBPath); err != nil {
				msg = "the rollback was interrupted and restoring the database from " + p.DBBackup + " failed: " + err.Error()
				log.Error("update: restore database", "err", err)
			}
		}
		g.finish(Result{From: p.From, To: p.To, RolledBack: true, Error: msg})
		log.Warn("update: interrupted update discarded", "from", p.From, "to", p.To, "running", version)
		return g, nil
	}
	p.Attempts++
	if p.Attempts > MaxTrialStarts {
		g.pending = &p
		return g, g.Rollback(fmt.Errorf("the new version did not become healthy in %d starts", MaxTrialStarts))
	}
	if err := writeJSON(pendingPath(dataDir), &p); err != nil {
		log.Error("update: write pending.json", "err", err)
	}
	g.pending = &p
	log.Info("update: running the new version on trial", "from", p.From, "to", p.To, "attempt", p.Attempts)
	return g, nil
}

// Trial reports whether this process is a new version that has not proven itself yet.
func (g *Guard) Trial() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pending != nil && !g.healthy
}

// Healthy ends the trial: the update is recorded as done and pending.json goes away. It
// reports whether the update asked for an agent rollout.
func (g *Guard) Healthy() bool {
	g.mu.Lock()
	p := g.pending
	if p == nil || g.healthy {
		g.mu.Unlock()
		return false
	}
	g.healthy = true
	g.agents = p.Agents
	close(g.done)
	g.mu.Unlock()
	g.finish(Result{From: p.From, To: p.To, OK: true})
	if p.AgentPrev != "" {
		_ = os.RemoveAll(p.AgentPrev)
	}
	g.log.Info("update: the new version is healthy", "from", p.From, "to", p.To)
	return p.Agents
}

// Rollback restores the previous binary, the database backup and the agent binaries. Call it
// only with the database closed. It always returns ErrRolledBack (wrapping cause) unless there
// was nothing to roll back (nil).
func (g *Guard) Rollback(cause error) error {
	g.mu.Lock()
	p := g.pending
	healthy := g.healthy
	g.mu.Unlock()
	if p == nil || healthy {
		return nil
	}
	g.log.Error("update: rolling back", "from", p.From, "to", p.To, "cause", cause)
	var errs []error
	if err := selfupdate.Restore(p.Exe); err != nil {
		errs = append(errs, fmt.Errorf("restore binary: %w", err))
	}
	if p.DBBackup != "" && p.DBPath != "" {
		if err := restoreDB(p.DBBackup, p.DBPath); err != nil {
			errs = append(errs, fmt.Errorf("restore database: %w", err))
		}
	}
	restoreAgents(p, g.log)
	p.State = stateRolledBack
	p.Error = cause.Error()
	if len(errs) > 0 {
		p.Error += "; rollback problems: " + errors.Join(errs...).Error()
	}
	if err := writeJSON(pendingPath(g.dataDir), p); err != nil {
		g.log.Error("update: write pending.json", "err", err)
	}
	return fmt.Errorf("%w: %v", ErrRolledBack, cause)
}

// AgentsRequested reports whether the update that just became healthy asked for the agents.
func (g *Guard) AgentsRequested() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.agents
}

// WaitHealthy waits for the trial to end healthy and reports whether the update asked for an
// agent rollout. It returns false at once when this process is not on trial.
func (g *Guard) WaitHealthy(ctx context.Context) bool {
	g.mu.Lock()
	trial := g.pending != nil
	g.mu.Unlock()
	if !trial {
		return false
	}
	select {
	case <-g.done:
		return g.AgentsRequested()
	case <-ctx.Done():
		return false
	}
}

func (g *Guard) finish(r Result) {
	r.At = time.Now().UTC()
	if err := writeJSON(resultPath(g.dataDir), &r); err != nil {
		g.log.Error("update: write last-result.json", "err", err)
	}
	if err := removeIfExists(pendingPath(g.dataDir)); err != nil {
		g.log.Error("update: remove pending.json", "err", err)
	}
}

// LastResult reads last-result.json (nil when there is none).
func LastResult(dataDir string) *Result {
	var r Result
	if err := readJSON(resultPath(dataDir), &r); err != nil {
		return nil
	}
	return &r
}

// restoreDB puts the backup back as the live database. The WAL and shared-memory files of
// the failed run belong to the replaced file and are removed.
func restoreDB(backup, db string) error {
	if _, err := os.Stat(backup); err != nil {
		return err
	}
	if err := selfupdate.CopyFileAtomic(backup, db, 0o600); err != nil {
		return err
	}
	for _, sfx := range []string{"-wal", "-shm"} {
		if err := removeIfExists(db + sfx); err != nil {
			return err
		}
	}
	return nil
}

func restoreAgents(p *Pending, log *slog.Logger) {
	if p.AgentDir == "" || p.AgentPrev == "" {
		return
	}
	ents, err := os.ReadDir(p.AgentPrev)
	if err != nil {
		return
	}
	restored := map[string]bool{}
	for _, e := range ents {
		if !e.Type().IsRegular() {
			continue
		}
		restored[e.Name()] = true
		if err := selfupdate.CopyFileAtomic(filepath.Join(p.AgentPrev, e.Name()), filepath.Join(p.AgentDir, e.Name()), 0o755); err != nil {
			log.Error("update: restore agent binary", "file", e.Name(), "err", err)
		}
	}
	// Remove builder binaries added by the failed upgrade if the previous release had none.
	for _, a := range Archs {
		name := BuilderBinary(a)
		if !restored[name] {
			_ = removeIfExists(filepath.Join(p.AgentDir, name))
		}
	}
	_ = os.RemoveAll(p.AgentPrev)
}
