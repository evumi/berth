package disaster

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/core"
)

// One panel writes the control plane's data. Three things hold that when the panel moves to
// another machine or is restored from a backup, where the copies share a CA and every node
// trusts both:
//
//   - the lock: one process per data directory;
//   - the retirement marker: a data directory whose panel moved away never serves again, even
//     when its machine reboots and systemd starts the unit;
//   - the epoch: a restore starts a new one, and a panel that meets a node following a newer
//     epoch retires itself (agentsrv/epoch.go).

const (
	// EpochKey is the system setting holding the panel epoch (a JSON number); unset reads as 1.
	EpochKey = "panel_epoch"
	// HoldKey is the system setting holding the failover hold of a restored panel: the JSON
	// string "pending" from the restore until the panel first starts, then the RFC 3339 time
	// the hold ends.
	HoldKey = "panel_restore_hold"

	retiredFile = "retired.json"
	standbyFile = "standby-only"
	lockFile    = "panel.lock"
)

type settings interface {
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
	DeleteSystemSetting(ctx context.Context, key string) error
}

// Epoch is the panel epoch of the data sys reads: 1 until a restore raised it.
func Epoch(ctx context.Context, sys settings) (uint64, error) {
	b, err := sys.SystemSetting(ctx, EpochKey)
	if errors.Is(err, core.ErrNotFound) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("panel epoch: %w", err)
	}
	var e uint64
	if err := json.Unmarshal(b, &e); err != nil || e == 0 {
		return 0, errors.New("panel epoch: invalid stored value")
	}
	return e, nil
}

// ClaimRestoreHold returns until when node failovers stay held after a restore (zero: no hold).
// A restored panel cannot tell a node that is slow to find it from one that is down, and a
// failover of a node that still runs starts second copies of its services and promotes
// database replicas next to their running primaries. The hold counts from the panel's first
// start, not from the restore, and is forgotten once it has passed.
func ClaimRestoreHold(ctx context.Context, sys settings, now time.Time, grace time.Duration) (time.Time, error) {
	b, err := sys.SystemSetting(ctx, HoldKey)
	if errors.Is(err, core.ErrNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("restore hold: %w", err)
	}
	var v string
	_ = json.Unmarshal(b, &v)
	if v == "pending" {
		if grace <= 0 {
			return time.Time{}, sys.DeleteSystemSetting(ctx, HoldKey)
		}
		until := now.Add(grace).UTC()
		enc, _ := json.Marshal(until.Format(time.RFC3339))
		return until, sys.PutSystemSetting(ctx, HoldKey, enc)
	}
	until, err := time.Parse(time.RFC3339, v)
	if err != nil || !until.After(now) {
		return time.Time{}, sys.DeleteSystemSetting(ctx, HoldKey)
	}
	return until, nil
}

// startRestoredEpoch raises the epoch of a restored database and arms its failover hold: the
// restored panel replaces whichever panel last ran this data, and that one may still exist.
func startRestoredEpoch(ctx context.Context, dir string) (uint64, error) {
	db, err := openDB(filepath.Join(dir, "berth.db"))
	if err != nil {
		return 0, err
	}
	defer db.Close()
	epoch := uint64(1)
	var raw []byte
	switch err := db.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = ?`, EpochKey).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return 0, fmt.Errorf("read the restored panel epoch: %w", err)
	default:
		if err := json.Unmarshal(raw, &epoch); err != nil || epoch == 0 {
			return 0, errors.New("restored panel epoch is invalid")
		}
	}
	epoch++
	now := time.Now().UnixNano()
	for key, value := range map[string]any{EpochKey: epoch, HoldKey: "pending"} {
		enc, _ := json.Marshal(value)
		if _, err := db.ExecContext(ctx, `INSERT INTO system_settings(key, value, updated_at) VALUES (?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, enc, now); err != nil {
			return 0, fmt.Errorf("start the restored panel epoch: %w", err)
		}
	}
	// The snapshot is a single file; leave no WAL behind for the checksummed tree.
	if _, err := db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return 0, err
	}
	return epoch, nil
}

// Retirement is why a data directory's panel must not run: it moved away.
type Retirement struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
	// NewerEpoch is the epoch of the panel that replaced this one, when a node proved it.
	NewerEpoch uint64 `json:"newer_epoch,omitempty"`
}

// Retired reads the data directory's retirement (nil: not retired). An unreadable marker
// counts as retired: starting a panel that may have been replaced is the worse mistake.
func Retired(dataDir string) (*Retirement, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, retiredFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return &Retirement{Reason: "the retirement marker cannot be read"}, err
	}
	var r Retirement
	if err := json.Unmarshal(b, &r); err != nil {
		return &Retirement{Reason: "the retirement marker is damaged"}, nil
	}
	return &r, nil
}

// Retire marks the data directory retired; the first retirement is kept. The marker is not
// part of a backup: a restore of this data elsewhere is the panel that replaces it.
func Retire(dataDir string, r Retirement) error {
	path := filepath.Join(dataDir, retiredFile)
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, ".retired-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(b); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(dataDir)
}

// Unretire removes the marker: for a move that was given up before the new panel was promoted.
func Unretire(dataDir string) error {
	if err := os.Remove(filepath.Join(dataDir, retiredFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(dataDir)
}

// ErrLocked: another process holds the data directory.
var ErrLocked = errors.New("the panel data directory is in use by another berth-panel process")

// Lock takes the data directory for one writing process (an advisory lock the kernel drops
// when the process ends, however it ends). A standby does not take it: it never writes.
func Lock(dataDir string) (release func(), err error) {
	f, err := os.OpenFile(filepath.Join(dataDir, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// WaitLock is Lock, waiting up to timeout for the running panel to stop.
func WaitLock(ctx context.Context, dataDir string, timeout time.Duration) (func(), error) {
	deadline := time.Now().Add(timeout)
	for {
		release, err := Lock(dataDir)
		if err == nil || !errors.Is(err, ErrLocked) {
			return release, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: it did not stop within %s", ErrLocked, timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// NotInBackup lists what a .bdr archive does not carry by default, for the operator who moves a panel.
func NotInBackup() string {
	return strings.Join([]string{
		"Headscale's database, keys and TLS files (/var/lib/berth/headscale, /etc/berth/headscale)",
		"the panel's environment and key files under /etc/berth",
		"the image registry's data (Docker volume berth-registry-data)",
		"hot telemetry working DBs (hot.db, otel metrics.db/traces.db, unless --include-hot-telemetry or --final is passed)",
		"cold telemetry raw archives (<DataDir>/archive/, synced to S3/R2 unless --include-cold-archive is passed)",
	}, "; ")
}

// MarkStandbyOnly marks a data directory restored from a move's preparatory snapshot: it may
// run a standby and nothing else. Its data is as old as the preparation, and it has the epoch
// the final snapshot's restore gets, so a panel started on it by mistake would take the nodes
// and silently drop what the old panel wrote since. The marker is not part of a backup.
func MarkStandbyOnly(dataDir string) error {
	if err := os.WriteFile(filepath.Join(dataDir, standbyFile), []byte("restored from a panel move's preparatory snapshot: run it with --standby only\n"), 0o600); err != nil {
		return err
	}
	return syncDir(dataDir)
}

// StandbyOnly reports whether the data directory may only run a standby.
func StandbyOnly(dataDir string) bool {
	_, err := os.Lstat(filepath.Join(dataDir, standbyFile))
	return err == nil
}

// RaiseEpoch makes the data directory's panel epoch at least min. A backup older than the
// last restore gives a restored panel an epoch the nodes have already passed: they refuse it
// and it retires itself. The operator who restores such a backup on purpose names the epoch.
func RaiseEpoch(ctx context.Context, dataDir string, min uint64) (uint64, error) {
	db, err := openDB(filepath.Join(dataDir, "berth.db"))
	if err != nil {
		return 0, err
	}
	defer db.Close()
	cur := uint64(1)
	var raw []byte
	switch err := db.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = ?`, EpochKey).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return 0, err
	default:
		if err := json.Unmarshal(raw, &cur); err != nil || cur == 0 {
			return 0, errors.New("stored panel epoch is invalid")
		}
	}
	if cur >= min {
		return cur, nil
	}
	enc, _ := json.Marshal(min)
	if _, err := db.ExecContext(ctx, `INSERT INTO system_settings(key, value, updated_at) VALUES (?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, EpochKey, enc, time.Now().UnixNano()); err != nil {
		return 0, err
	}
	_, err = db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return min, err
}
