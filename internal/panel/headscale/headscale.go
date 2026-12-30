// Package headscale is the root side of a Headscale that Berth manages: "berth-panel headscale"
// on the panel's own machine, started by the node's agent (PanelHeadscale). The panel decides
// and shows progress; this program does the work and judges the result by itself, so a panel
// or agent that restarts meanwhile never leaves an upgrade halfway
// (docs/proposals/managed-headscale.md, sections 3 and 5).
//
// It also holds how a Headscale container is described and created, shared with the panel
// move ("move-headscale", "move-in").
package headscale

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

const (
	// StateDir is the program's directory: the journal of the running or last operation, its
	// lock and scratch files. Fixed, so the agent finds an interrupted operation without the
	// panel. Its parent is root's.
	StateDir = "/var/lib/berth/headscale-ops"
	// BackupDir keeps the copies made before each change of version. They hold the mesh's
	// private keys: root only, never uploaded.
	BackupDir = "/var/lib/berth/headscale-backups"
	// Unit is the transient systemd unit long operations run in.
	Unit = "berth-headscale-op"

	// ConfigHostDir and DataHostDir are where a new Headscale's files go, as in the
	// deployment guide.
	ConfigHostDir = "/etc/berth/headscale"
	DataHostDir   = "/var/lib/berth/headscale"

	keepBackups = 3
	// KeepPrevious is how long the container of the version before an upgrade is kept.
	KeepPrevious = 7 * 24 * time.Hour
)

// PreviousName is the stopped container an upgrade leaves behind for a rollback.
func PreviousName(container string) string { return container + "-prev" }

func trialName(container string) string { return container + "-trial" }

// Reason is a machine-readable code with an English message (meshadmin documents the codes).
type Reason struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Params  map[string]string `json:"params,omitempty"`
}

func reason(code, message string, params ...string) Reason {
	r := Reason{Code: code, Message: message}
	for i := 0; i+1 < len(params); i += 2 {
		if r.Params == nil {
			r.Params = map[string]string{}
		}
		r.Params[params[i]] = params[i+1]
	}
	return r
}

// Helper does the operations. The zero values of the function fields are the real machine.
type Helper struct {
	Docker    Docker
	Container string // the container's name
	Dir       string // StateDir
	Backups   string // BackupDir
	ConfigDir string // ConfigHostDir
	DataDir   string // DataHostDir

	Probe      func(ctx context.Context, ep Endpoint) (Answer, error)
	LocalAddrs func() ([]netip.Addr, error)
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration) error
	FreeBytes  func(path string) (int64, error)
	// Log gets the progress in words, for the unit's journal. Never a key.
	Log func(format string, args ...any)

	HealthWait time.Duration // default 60 s
	NodesWait  time.Duration // default 3 min

	fault func(fileOp string) error // tests: called before each file operation of a restore
}

func (h *Helper) defaults() error {
	if h.Container == "" || h.Docker == nil {
		return fmt.Errorf("headscale: no container named")
	}
	if h.Dir == "" {
		h.Dir = StateDir
	}
	if h.Backups == "" {
		h.Backups = BackupDir
	}
	if h.ConfigDir == "" {
		h.ConfigDir = ConfigHostDir
	}
	if h.DataDir == "" {
		h.DataDir = DataHostDir
	}
	if h.Probe == nil {
		h.Probe = probeHTTP
	}
	if h.LocalAddrs == nil {
		h.LocalAddrs = localAddrs
	}
	if h.Now == nil {
		h.Now = time.Now
	}
	if h.Sleep == nil {
		h.Sleep = sleep
	}
	if h.FreeBytes == nil {
		h.FreeBytes = freeBytes
	}
	if h.Log == nil {
		h.Log = func(string, ...any) {}
	}
	if h.HealthWait <= 0 {
		h.HealthWait = time.Minute
	}
	if h.NodesWait <= 0 {
		h.NodesWait = 3 * time.Minute
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// privateDir makes a directory only root reads. One that exists must be a real directory of
// this user, never a link someone else put there.
func privateDir(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() || !ownedBySelf(st) {
		return fmt.Errorf("%s is not a directory of this user", path)
	}
	return os.Chmod(path, 0o700)
}
