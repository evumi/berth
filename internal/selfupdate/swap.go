package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// PrevSuffix names the binary kept next to the executable after a swap (the rollback copy).
const PrevSuffix = ".prev"

// RestartExitCode is the exit status of a process that replaced its binary and wants its
// supervisor (systemd Restart=always) to start the new one.
const RestartExitCode = 75

// Executable is the running binary's path with symlinks resolved, so the swap replaces the
// real file and not a link to it.
func Executable() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// ErrNotWritable means the directory of the executable does not accept new files from this
// user, so the binary cannot be replaced in place.
var ErrNotWritable = errors.New("the executable's directory is not writable")

// CheckWritable fails with ErrNotWritable when a file cannot be created next to exe.
func CheckWritable(exe string) error {
	f, err := os.CreateTemp(filepath.Dir(exe), ".berth-write-check-*")
	if err != nil {
		return fmt.Errorf("%w: %s (uid %d): %v", ErrNotWritable, filepath.Dir(exe), os.Getuid(), err)
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// FileSHA256 is the hex SHA-256 of a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// WriteFileSync writes r to a temp file in dir (mode), fsyncs it and returns its path. The
// caller renames it into place or removes it. With wantSHA set, a different digest removes the
// file and fails.
func WriteFileSync(dir, pattern string, r io.Reader, mode os.FileMode, maxBytes int64, wantSHA string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(name)
		}
	}()
	h := sha256.New()
	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes+1)
	}
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if err != nil {
		return "", err
	}
	if maxBytes > 0 && n > maxBytes {
		return "", fmt.Errorf("file is larger than %d bytes", maxBytes)
	}
	if wantSHA != "" {
		if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, wantSHA) {
			return "", fmt.Errorf("checksum mismatch: got %s, want %s", got, wantSHA)
		}
	}
	if err := f.Chmod(mode); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return name, nil
}

// CopyFileAtomic copies src over dst through a synced temp file and a rename, so dst is
// always either the old or the new content.
func CopyFileAtomic(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := WriteFileSync(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*", in, mode, 0, "")
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(filepath.Dir(dst))
}

// Swap installs the file at newPath (in exe's directory) as exe and keeps the old binary as
// exe+PrevSuffix. The rename is atomic: a crash leaves either the old or the new binary.
func Swap(exe, newPath string) error {
	if filepath.Dir(newPath) != filepath.Dir(exe) {
		return errors.New("selfupdate: the new binary must be in the executable's directory")
	}
	prev := exe + PrevSuffix
	tmpPrev := prev + ".tmp"
	_ = os.Remove(tmpPrev)
	// A hard link keeps the running inode as .prev without copying; copy where links fail.
	if err := os.Link(exe, tmpPrev); err != nil {
		if err := copyPlain(exe, tmpPrev); err != nil {
			return fmt.Errorf("keep the previous binary: %w", err)
		}
	}
	if err := os.Rename(tmpPrev, prev); err != nil {
		os.Remove(tmpPrev)
		return fmt.Errorf("keep the previous binary: %w", err)
	}
	if err := os.Rename(newPath, exe); err != nil {
		return fmt.Errorf("replace the binary: %w", err)
	}
	return syncDir(filepath.Dir(exe))
}

// Restore puts exe+PrevSuffix back as exe (the .prev copy stays).
func Restore(exe string) error {
	prev := exe + PrevSuffix
	if _, err := os.Stat(prev); err != nil {
		return fmt.Errorf("no previous binary to restore: %w", err)
	}
	return CopyFileAtomic(prev, exe, 0o755)
}

func copyPlain(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	_ = d.Sync() // not every filesystem supports it; the renames are done either way
	return nil
}

// BinaryVersion runs `bin args...` (argv, no shell) and returns its trimmed output, for the
// sanity check that a downloaded binary starts and reports the expected version.
func BinaryVersion(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("run %s: %w", filepath.Base(bin), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Supervised reports whether a supervisor restarts this process when it exits: systemd sets
// INVOCATION_ID for every service (NOTIFY_SOCKET for Type=notify); BERTH_SUPERVISED=1 marks
// other supervisors.
func Supervised() bool {
	return os.Getenv("INVOCATION_ID") != "" || os.Getenv("NOTIFY_SOCKET") != "" || os.Getenv("BERTH_SUPERVISED") == "1"
}

// Restart ends this process so the binary now at exe runs: under a supervisor it exits with
// RestartExitCode; otherwise it replaces itself with exec(2), keeping its arguments and
// environment. It returns only when exec fails.
func Restart(exe string) error {
	if Supervised() {
		os.Exit(RestartExitCode)
	}
	return syscall.Exec(exe, os.Args, os.Environ())
}
