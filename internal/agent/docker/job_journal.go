package docker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"google.golang.org/protobuf/proto"
)

// A receipt contains no command, environment, credentials, redact values or raw logs. Removed
// receipts are permanent tombstones: an old delivery must not start the same run after restart.
type jobReceipt struct {
	RunID       string                `json:"run_id"`
	OrgID       string                `json:"org_id"`
	ContainerID string                `json:"container_id,omitempty"`
	Deadline    time.Time             `json:"deadline"`
	Grace       int                   `json:"grace"`
	Cancelled   bool                  `json:"cancelled,omitempty"`
	TimedOut    bool                  `json:"timed_out,omitempty"`
	Removed     bool                  `json:"removed,omitempty"`
	Result      *agentpb.RunJobResult `json:"result,omitempty"`
}

type jobJournal struct {
	dir      string
	mu       sync.Mutex
	receipts map[string]jobReceipt
}

func openJobJournal(dir string) (*jobJournal, error) {
	return openJobJournalSync(dir, syncJobDirectory)
}

func syncJobDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	err = d.Sync()
	closeErr := d.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func openJobJournalSync(dir string, syncDir func(string) error) (*jobJournal, error) {
	// DataDir already exists when the runtime starts. Persist the new directory's entry in
	// its parent before any run can depend on a receipt inside it surviving a power loss.
	err := os.Mkdir(dir, 0700)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("job receipt directory must be a private directory (0700)")
	}
	if err := syncDir(filepath.Dir(dir)); err != nil {
		return nil, fmt.Errorf("persist job receipt directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	j := &jobJournal{dir: dir, receipts: map[string]jobReceipt{}}
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
			return nil, fmt.Errorf("invalid job receipt %s", ent.Name())
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		var rec jobReceipt
		dec := json.NewDecoder(io.LimitReader(f, 16385))
		err = dec.Decode(&rec)
		f.Close()
		if err != nil || !runIDRE.MatchString(rec.RunID) || rec.OrgID == "" || ent.Name() != rec.RunID+".json" || rec.Deadline.IsZero() {
			return nil, fmt.Errorf("invalid job receipt %s", ent.Name())
		}
		j.receipts[rec.RunID] = rec
	}
	return j, nil
}

func cloneReceipt(rec jobReceipt) jobReceipt {
	if rec.Result != nil {
		rec.Result = proto.Clone(rec.Result).(*agentpb.RunJobResult)
	}
	return rec
}

func (j *jobJournal) get(runID string) (jobReceipt, bool) {
	if j == nil {
		return jobReceipt{}, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r, ok := j.receipts[runID]
	return cloneReceipt(r), ok
}

func (j *jobJournal) pending() []jobReceipt {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []jobReceipt
	for _, rec := range j.receipts {
		if !rec.Removed && rec.Result == nil || rec.Removed && rec.ContainerID != "" {
			out = append(out, cloneReceipt(rec))
		}
	}
	return out
}

// put fsyncs both the receipt and its rename before publishing it in memory or acknowledging
// a recoverable result. A disk error keeps the previous receipt authoritative.
func (j *jobJournal) put(rec jobReceipt) error {
	if j == nil {
		return errors.New("recoverable jobs require a persistent job receipt directory")
	}
	if !runIDRE.MatchString(rec.RunID) || rec.OrgID == "" || rec.Deadline.IsZero() {
		return errors.New("invalid job receipt")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(j.dir, ".job-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(name, filepath.Join(j.dir, rec.RunID+".json")); err != nil {
		return err
	}
	d, err := os.Open(j.dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	d.Close()
	if err != nil {
		return err
	}
	j.receipts[rec.RunID] = cloneReceipt(rec)
	return nil
}
