package headscale

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/moby/moby/api/types/container"
)

// Operation kinds, states and steps are those of meshadmin.Operation.
const (
	KindInstall     = "install"
	KindUpgrade     = "upgrade"
	KindRollback    = "rollback"
	KindRestart     = "restart"
	KindCertificate = "certificate"

	StateRunning    = "running"
	StateDone       = "done"
	StateFailed     = "failed"
	StateRolledBack = "rolled_back"
)

// Phases say what an interrupted operation left behind. Each is written before the first
// change it stands for.
const (
	phasePrepared  = "prepared"  // nothing of the running Headscale was touched
	phaseStopped   = "stopped"   // the old container is, or is about to be, stopped and renamed
	phaseVerifying = "verifying" // the new one runs and is not trusted yet
	phaseCommitted = "committed" // the new one stays; only tidying is left
)

// MeshNode is a node as Headscale lists it.
type MeshNode struct {
	ID   uint64   `json:"id"`
	Name string   `json:"name"`
	IPs  []string `json:"ips"`
}

// Journal is the running or last operation. It holds no secrets.
type Journal struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	State     string `json:"state"`
	Step      string `json:"step"`
	Phase     string `json:"phase"`
	Container string `json:"container"`
	From      string `json:"from"`
	To        string `json:"to"`
	Error     string `json:"error"`
	// ErrorCode is set for failures the panel reacts to ("cert_overwritten").
	ErrorCode  string     `json:"error_code,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`

	OldID string `json:"old_id,omitempty"`
	NewID string `json:"new_id,omitempty"`
	// Creates: the new container is created by this operation (a rollback starts the kept one).
	Creates  bool                    `json:"creates,omitempty"`
	Policy   container.RestartPolicy `json:"policy"`
	Endpoint Endpoint                `json:"endpoint"`
	CertFile string                  `json:"cert_file,omitempty"` // on the host
	// Files are the database's and the keys' host paths, what a restore puts back.
	Database  string   `json:"database,omitempty"`
	Keys      []string `json:"keys,omitempty"`
	Backup    string   `json:"backup,omitempty"`
	PublicKey string   `json:"public_key,omitempty"`
	// Before and After are the container's fingerprints around a finished operation: the
	// panel's record follows from one to the other.
	Before   string     `json:"before,omitempty"`
	After    string     `json:"after,omitempty"`
	Baseline []MeshNode `json:"baseline,omitempty"`
	Missing  []MeshNode `json:"missing,omitempty"`
	// Restored: the old version did not start on the current database, and the copy made at
	// the stop was put back.
	Restored bool `json:"restored,omitempty"`
	// Restoring: that copy is being put back, so the files may be half replaced: nothing may
	// start on them before the restore is complete.
	Restoring bool `json:"restoring,omitempty"`

	// Cause is why the operation failed, while going back is not finished: State stays
	// "running" then, and each recover tries once more until giveUp.
	Cause     string     `json:"cause,omitempty"`
	Attempts  int        `json:"attempts,omitempty"`
	OpenSince *time.Time `json:"open_since,omitempty"`

	// Interrupted: it says running, but no process works on it (computed, not stored).
	Interrupted bool `json:"interrupted,omitempty"`
}

func (h *Helper) journalPath() string { return filepath.Join(h.Dir, "op.json") }

// ReadJournal is the last operation in dir (nil: none).
func ReadJournal(dir string) *Journal {
	b, err := readRegular(filepath.Join(dir, "op.json"))
	if err != nil {
		return nil
	}
	var j Journal
	if json.Unmarshal(b, &j) != nil || j.ID == "" {
		return nil
	}
	return &j
}

func (h *Helper) save(j *Journal) error {
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(h.journalPath(), b, 0o600, -1, -1)
}

// status is the journal for the panel, with whether its process is gone.
func (h *Helper) status() *Journal {
	j := ReadJournal(h.Dir)
	if j == nil || j.State != StateRunning {
		return j
	}
	unlock, err := h.tryLock()
	if err == nil {
		unlock()
		// Read again: it may have finished between the read and the lock.
		if j = ReadJournal(h.Dir); j != nil && j.State == StateRunning {
			j.Interrupted = true
		}
	}
	return j
}

// Status is the running or last operation (nil: none yet).
func (h *Helper) Status() (*Journal, error) {
	if err := h.defaults(); err != nil {
		return nil, err
	}
	return h.status(), nil
}

// ErrBusy: another operation holds the lock.
var ErrBusy = errors.New("another operation on Headscale is running")

// lock waits a moment for a holder that only looks (status).
func (h *Helper) lock(ctx context.Context) (func(), error) {
	for try := 0; ; try++ {
		unlock, err := h.tryLock()
		if !errors.Is(err, ErrBusy) || try == 10 {
			return unlock, err
		}
		if err := h.Sleep(ctx, 50*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

func (h *Helper) tryLock() (func(), error) {
	f, err := os.OpenFile(filepath.Join(h.Dir, "lock"), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// writeFile replaces path atomically and durably. uid -1 keeps this user as the owner.
func writeFile(path string, data []byte, mode os.FileMode, uid, gid int) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil && uid >= 0 {
		err = f.Chown(uid, gid)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
