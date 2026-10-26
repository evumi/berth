package deploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

// The journal records deployments in progress so a restarted panel can fail them cleanly and
// restore the routes they were changing. The store has no unscoped "deployments in progress"
// query, and the journal also keeps the pre-switch weights, which the store does not.
type journalEntry struct {
	OrgID         string       `json:"org_id"`
	DeploymentID  string       `json:"deployment_id"`
	ServiceID     string       `json:"service_id"`
	EnvID         string       `json:"environment_id"`
	New           []string     `json:"new_instances,omitempty"`
	Old           []oldRouting `json:"old_instances,omitempty"`
	RoutesTouched bool         `json:"routes_touched,omitempty"`
	// Serving are new instances of finished batches (rolling) or of the final switch after the
	// old version was stopped (recreate): they took over traffic, and a restart keeps those
	// that are still healthy routed instead of leaving nothing to serve.
	Serving []string `json:"serving_instances,omitempty"`
	// Stopped are old instances this deployment already stopped (never restored).
	Stopped []string `json:"stopped_instances,omitempty"`
}

type oldRouting struct {
	ID     string             `json:"id"`
	Weight int                `json:"weight"`
	State  core.InstanceState `json:"state"`
}

type journal struct {
	path string // empty: memory only
	mu   sync.Mutex
	m    map[string]*journalEntry
}

// openJournal loads the journal. A file that cannot be parsed (truncated by a crash or a full
// disk) must not keep the panel from starting: it is moved aside as
// deploy-journal.json.corrupt-<unix ms> and the journal starts empty; recovery then falls back
// to the store's active deployments (without the pre-switch weights).
func openJournal(dir string, log *slog.Logger) (*journal, error) {
	j := &journal{m: map[string]*journalEntry{}}
	if dir == "" {
		return j, nil
	}
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	j.path = filepath.Join(dir, "deploy-journal.json")
	b, err := os.ReadFile(j.path)
	if errors.Is(err, os.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []*journalEntry
	if err := json.Unmarshal(b, &entries); err != nil {
		aside := j.path + ".corrupt-" + strconv.FormatInt(time.Now().UnixMilli(), 10)
		if rerr := os.Rename(j.path, aside); rerr != nil {
			return nil, fmt.Errorf("parse %s: %w (and it could not be moved aside: %v)", j.path, err, rerr)
		}
		log.Error("the deploy journal is corrupt; moved it aside and recovering from the store's active deployments",
			"file", j.path, "moved_to", aside, "err", err)
		return j, nil
	}
	for _, e := range entries {
		if e != nil && e.DeploymentID != "" {
			j.m[e.DeploymentID] = e
		}
	}
	return j, nil
}

func (j *journal) entries() []journalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]journalEntry, 0, len(j.m))
	for _, e := range j.m {
		out = append(out, *e)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].DeploymentID < out[b].DeploymentID })
	return out
}

func (j *journal) update(id string, f func(*journalEntry)) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	e := j.m[id]
	if e == nil {
		e = &journalEntry{DeploymentID: id}
		j.m[id] = e
	}
	f(e)
	return j.saveLocked()
}

func (j *journal) remove(id string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, ok := j.m[id]; !ok {
		return nil
	}
	delete(j.m, id)
	return j.saveLocked()
}

func (j *journal) saveLocked() error {
	if j.path == "" {
		return nil
	}
	entries := make([]*journalEntry, 0, len(j.m))
	for _, e := range j.m {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].DeploymentID < entries[b].DeploymentID })
	b, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	return writeFileSync(j.path, b)
}

// writeFileSync replaces path atomically and durably: the data is synced before the rename and
// the directory after it, so a crash leaves either the old or the new file, never a truncated
// one.
func writeFileSync(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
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
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
