// Package dockerconf adds or removes a container runtime (e.g. gVisor's "runsc") in Docker's
// daemon.json, and checks whether a running Docker daemon reports one.
//
// daemon.json is decoded into map[string]json.RawMessage at both the top level and inside
// "runtimes", so every key berth does not touch — other daemon.json settings, other runtimes,
// and any field berth does not know about — round-trips unchanged. The one exception is
// whitespace: the file is always re-emitted with two-space indentation, so an input formatted
// differently comes out reformatted, never byte-identical, even when nothing else changed.
package dockerconf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/moby/moby/client"
)

// ErrInvalidJSON is returned (wrapped) when daemon.json's existing content cannot be parsed.
// The caller should leave the file untouched and exit non-zero.
var ErrInvalidJSON = errors.New("invalid JSON in daemon.json")

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// ValidateName checks a runtime name against the shape Docker and berth's install scripts
// expect: lowercase, starting with an alphanumeric, at most 32 characters.
func ValidateName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid runtime name %q: must match %s", name, nameRE.String())
	}
	return nil
}

// ValidatePath checks a runtime binary path. It must be absolute (daemon.json's "path" is
// looked up as given, not resolved against PATH) and free of newlines, which could otherwise
// smuggle extra JSON content into the file.
func ValidatePath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("invalid runtime path %q: must be an absolute path", path)
	}
	if strings.ContainsAny(path, "\n\r") {
		return fmt.Errorf("invalid runtime path %q: must not contain newlines", path)
	}
	return nil
}

// Result is the outcome of a merge: the resulting daemon.json content (two-space indented) and
// whether it differs from the input.
type Result struct {
	JSON    []byte
	Changed bool
}

// Merge computes daemon.json's new content after adding/updating (or, if remove, deleting) the
// named runtime. existing is the file's current content, or nil if the file does not exist yet.
// Merge does no I/O and never mutates existing; it returns ErrInvalidJSON (wrapped) if existing
// is not a JSON object, or its "runtimes" key is present but is not a JSON object.
func Merge(existing []byte, name, runtimePath string, remove bool) (Result, error) {
	root := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &root); err != nil {
			return Result{}, fmt.Errorf("%w: %v", ErrInvalidJSON, err)
		}
		if root == nil {
			return Result{}, fmt.Errorf("%w: root is not an object", ErrInvalidJSON)
		}
	}
	runtimes := map[string]json.RawMessage{}
	if raw, ok := root["runtimes"]; ok {
		if err := json.Unmarshal(raw, &runtimes); err != nil {
			return Result{}, fmt.Errorf("%w: \"runtimes\" is not an object: %v", ErrInvalidJSON, err)
		}
		if runtimes == nil {
			return Result{}, fmt.Errorf("%w: \"runtimes\" is not an object", ErrInvalidJSON)
		}
	}

	var changed bool
	if remove {
		if _, ok := runtimes[name]; ok {
			delete(runtimes, name)
			changed = true
		}
	} else {
		entry := map[string]json.RawMessage{}
		if cur, ok := runtimes[name]; ok {
			if err := json.Unmarshal(cur, &entry); err != nil || entry == nil {
				return Result{}, fmt.Errorf("%w: runtime %q is not an object", ErrInvalidJSON, name)
			}
		}
		// Docker's shim-v2 runtimeType/options and legacy path/runtimeArgs forms are
		// mutually exclusive. Preserve a custom shim configuration for its operator
		// rather than producing an invalid daemon config or silently replacing it.
		var runtimeType string
		if raw, ok := entry["runtimeType"]; ok {
			if err := json.Unmarshal(raw, &runtimeType); err != nil {
				return Result{}, fmt.Errorf("%w: runtime %q runtimeType: %v", ErrInvalidJSON, name, err)
			}
		}
		if runtimeType != "" || (len(entry["options"]) > 0 && !bytes.Equal(bytes.TrimSpace(entry["options"]), []byte("null"))) {
			return Result{}, fmt.Errorf("runtime %q uses a custom shim configuration (runtimeType/options); refusing to add incompatible path/runtimeArgs", name)
		}
		var oldPath string
		_ = json.Unmarshal(entry["path"], &oldPath)
		if oldPath != runtimePath {
			entry["path"], _ = json.Marshal(runtimePath)
			changed = true
		}
		if name == "runsc" {
			var args []string
			if raw, ok := entry["runtimeArgs"]; ok {
				if err := json.Unmarshal(raw, &args); err != nil {
					return Result{}, fmt.Errorf("%w: runsc runtimeArgs: %v", ErrInvalidJSON, err)
				}
			}
			next, _, err := runscNetworkArgs(args)
			if err != nil {
				return Result{}, fmt.Errorf("%w: runsc runtimeArgs: %v", ErrInvalidJSON, err)
			}
			if !slices.Equal(args, next) {
				entry["runtimeArgs"], _ = json.Marshal(next)
				changed = true
			}
		}
		if changed {
			runtimes[name], _ = json.Marshal(entry)
		}
	}

	if changed {
		if len(runtimes) == 0 {
			delete(root, "runtimes")
		} else {
			b, err := json.Marshal(runtimes)
			if err != nil {
				return Result{}, err
			}
			root["runtimes"] = b
		}
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return Result{}, err
	}
	return Result{JSON: out, Changed: changed}, nil
}

// runscNetworkArgs selects hostinet so Docker's embedded DNS at 127.0.0.11 is reachable.
// runsc still joins the OCI network namespace supplied by Docker: this does not select
// Docker's host network. Network syscalls use the host kernel, unlike gVisor's netstack.
// Only the network flag is replaced; keep the operator's other runtime options intact.
// The second result is the existing effective mode, used to check the running daemon.
func runscNetworkArgs(args []string) ([]string, string, error) {
	next := make([]string, 0, len(args)+1)
	mode := "sandbox"
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return nil, "", errors.New("unexpected end of runtime options")
		case arg == "--network" || arg == "-network":
			if i+1 == len(args) || strings.HasPrefix(args[i+1], "-") {
				return nil, "", fmt.Errorf("%s requires a value", arg)
			}
			i++
			mode = args[i]
		case strings.HasPrefix(arg, "--network=") || strings.HasPrefix(arg, "-network="):
			_, mode, _ = strings.Cut(arg, "=")
		default:
			next = append(next, arg)
		}
	}
	return append(next, "--network=host"), mode, nil
}

// Apply reads daemonJSONPath (if it exists), merges/removes the runtime, and — unless dryRun —
// writes the result: a backup at "<path>.bak" holding the previous content (only when the file
// existed), then the new content written atomically (temp file in the same directory, fsync,
// rename, fsync the directory). The original file's mode and owner are kept; a new file is
// created with mode 0644 and the missing parent directory, if any, with mode 0755.
//
// Apply writes nothing when the merge is a no-op (same path and compatible args; or removing an entry
// that is not there) or when dryRun is set; Result.JSON always holds the content the write
// would have produced.
func Apply(daemonJSONPath, name, runtimePath string, remove, dryRun bool) (Result, error) {
	var existing []byte
	var existed bool
	mode := fs.FileMode(0o644)
	var uid, gid int
	haveOwner := false

	if st, err := os.Stat(daemonJSONPath); err == nil {
		existed = true
		mode = st.Mode().Perm()
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			uid, gid, haveOwner = int(sys.Uid), int(sys.Gid), true
		}
		b, err := os.ReadFile(daemonJSONPath)
		if err != nil {
			return Result{}, fmt.Errorf("read %s: %w", daemonJSONPath, err)
		}
		existing = b
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Result{}, fmt.Errorf("stat %s: %w", daemonJSONPath, err)
	}

	res, err := Merge(existing, name, runtimePath, remove)
	if err != nil {
		return Result{}, err
	}
	if dryRun || !res.Changed {
		return res, nil
	}

	dir := filepath.Dir(daemonJSONPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Result{}, fmt.Errorf("create %s: %w", dir, err)
	}
	if existed {
		if err := os.WriteFile(daemonJSONPath+".bak", existing, mode); err != nil {
			return Result{}, fmt.Errorf("write backup: %w", err)
		}
	}
	if err := writeFileAtomic(daemonJSONPath, res.JSON, mode, uid, gid, haveOwner); err != nil {
		return Result{}, err
	}
	return res, nil
}

// writeFileAtomic writes data to path via a temp file in the same directory, so a reader (or a
// crash) never sees a partial daemon.json.
func writeFileAtomic(path string, data []byte, mode fs.FileMode, uid, gid int, haveOwner bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if haveOwner {
		if err := f.Chown(uid, gid); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync() // not every filesystem supports it; the rename is already durable either way
		d.Close()
	}
	return nil
}

// CheckRuntime reports whether Docker loaded the named runtime. For runsc it also checks
// hostinet, required for Docker's embedded DNS on Berth bridges. Install scripts call this
// after reloading Docker so an already registered but incompatible runsc is repaired too.
func CheckRuntime(ctx context.Context, name string) (bool, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return false, fmt.Errorf("docker client: %w", err)
	}
	defer cli.Close()
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return false, fmt.Errorf("docker info: %w", err)
	}
	runtime, ok := info.Info.Runtimes[name]
	if ok && name == "runsc" {
		_, mode, err := runscNetworkArgs(runtime.Args)
		return err == nil && mode == "host", nil
	}
	return ok, nil
}
