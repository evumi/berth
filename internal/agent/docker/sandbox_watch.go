package docker

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/sandboxdata"
)

const sandboxMaxWatchersPerBox = 4

// Fixed constant in-container POSIX watcher script: uses inotifywait when available, falling back
// cleanly to bounded stat/find polling so minimal Alpine/Debian images work out of the box.
// Excludes its own /tmp/.berth-watch-* state files so watching /tmp never self-triggers (B15).
const sandboxWatchScript = `
dir="$1"; poll_sec="$2"
[ -d "$dir" ] || exit 2
if command -v inotifywait >/dev/null 2>&1; then
  exec inotifywait -m -r -q --exclude '(^|/)\.berth-watch-' -e create,modify,delete,moved_to,moved_from --format '%e	%w%f' "$dir"
fi
snap() {
  find "$dir" -maxdepth 4 -mindepth 1 ! -name '.berth-watch-*' 2>/dev/null | while IFS= read -r p; do
    t="f"; [ -d "$p" ] && t="d"
    m="$(stat -c '%Y:%s' "$p" 2>/dev/null || echo '0:0')"
    printf '%s\t%s\t%s\n' "$p" "$t" "$m"
  done | sort
}
prev="/tmp/.berth-watch-prev-$$"
curr="/tmp/.berth-watch-curr-$$"
trap 'rm -f "$prev" "$curr"' EXIT INT TERM
snap > "$prev"
while true; do
  sleep "$poll_sec"
  snap > "$curr"
  awk -F '\t' '
    FILENAME==ARGV[1] { old[$1]=$2 "\t" $3; oldt[$1]=$2; next }
    { cur[$1]=$2 "\t" $3; curt[$1]=$2; if (!($1 in old)) print "CREATE" (curt[$1]=="d"?",ISDIR":"") "\t" $1; else if (old[$1] != cur[$1]) print "MODIFY" (curt[$1]=="d"?",ISDIR":"") "\t" $1 }
    END { for (p in old) if (!(p in cur)) print "DELETE" (oldt[p]=="d"?",ISDIR":"") "\t" p }
  ' "$prev" "$curr"
  mv "$curr" "$prev"
done
`

// Fixed constant in-container script to gracefully SIGTERM then SIGKILL a tagged watcher process so
// its EXIT/TERM trap cleans up /tmp/.berth-watch-* files before exit (B15).
const sandboxStopWatchScript = `
tag="$1"
[ -n "$tag" ] || exit 0
me="$$"
send_sig() {
  sig="$1"
  for p in /proc/[0-9]*; do
    pid="${p#/proc/}"
    [ "$pid" = "1" ] || [ "$pid" = "$me" ] && continue
    if tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -Fxq "_BERTH_EXEC_ID=$tag"; then
      kill "-$sig" "$pid" 2>/dev/null || true
    fi
  done
}
send_sig TERM
sleep 0.1
send_sig KILL
`

// SandboxWatchFiles watches dirPath (confined to /home/user or /tmp) inside a running sandbox and
// emits debounced filesystem change events until ctx is cancelled or emit returns false.
func (r *Runtime) SandboxWatchFiles(ctx context.Context, sandboxID, orgID, dirPath string, debounce time.Duration, emit func(sandboxdata.WatchEvent) bool) error {
	if !sandboxIDRE.MatchString(sandboxID) || !sandboxIDRE.MatchString(orgID) {
		return invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	if dirPath == "" {
		dirPath = SandboxHomeDir
	}
	dirPath = path.Clean(dirPath)
	if !path.IsAbs(dirPath) || !isConfinedSandboxPath(dirPath) || strings.ContainsRune(dirPath, 0) {
		return invalid("watch path must be inside /home/user or /tmp")
	}
	if debounce <= 0 {
		debounce = 100 * time.Millisecond
	}
	if debounce > 5*time.Second {
		debounce = 5 * time.Second
	}
	ins, err := r.runningSandboxContainer(ctx, sandboxID, orgID)
	if err != nil {
		return err
	}
	// Resolve symlinks and verify canonical watch target stays inside /home/user or /tmp (B4).
	canon, ftype, exists, err := resolveSandboxCanonicalPath(ctx, r.cli, ins.ID, dirPath)
	if err != nil {
		return err
	}
	if !isConfinedSandboxPath(canon) {
		return invalid("watch path escapes sandbox workspace")
	}
	if !exists || ftype != "directory" {
		return invalid("watch path must be an existing directory")
	}

	r.sbxWatchMu.Lock()
	if r.sbxWatchers == nil {
		r.sbxWatchers = map[string]int{}
	}
	if r.sbxWatchers[sandboxID] >= sandboxMaxWatchersPerBox {
		r.sbxWatchMu.Unlock()
		return invalid("too many concurrent file watchers on this sandbox (%d max)", sandboxMaxWatchersPerBox)
	}
	r.sbxWatchers[sandboxID]++
	r.sbxWatchMu.Unlock()
	defer func() {
		r.sbxWatchMu.Lock()
		if r.sbxWatchers[sandboxID]--; r.sbxWatchers[sandboxID] <= 0 {
			delete(r.sbxWatchers, sandboxID)
		}
		r.sbxWatchMu.Unlock()
	}()

	var tagBytes [8]byte
	_, _ = rand.Read(tagBytes[:])
	execTag := "sbxwatch_" + hex.EncodeToString(tagBytes[:])
	pollSec := max(1, int((debounce+999*time.Millisecond)/time.Second))

	ex, err := r.cli.ExecCreate(ctx, ins.ID, client.ExecCreateOptions{
		User:         SandboxUser,
		WorkingDir:   SandboxHomeDir,
		Env:          []string{systemExecPath, sandboxExecIDEnv + "=" + execTag},
		Cmd:          []string{"/bin/sh", "-c", sandboxWatchScript, "--", canon, strconv.Itoa(pollSec)},
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return fmt.Errorf("create file watch exec: %w", err)
	}
	hj, err := r.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return fmt.Errorf("attach file watch exec: %w", err)
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})
	defer func() {
		close(done)
		_ = pr.Close()
		hj.Close()
		kctx, kcancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _, _ = execIO(kctx, r.cli, ins.ID, SandboxUser, []string{"/bin/sh", "-c", sandboxStopWatchScript, "--", execTag}, nil, 4<<10)
		killSandboxExecInContainer(kctx, r.cli, ins.ID, execTag)
		kcancel()
	}()

	go func() {
		_, _ = stdcopy.StdCopy(pw, io.Discard, hj.Reader)
		_ = pw.Close()
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = pr.Close()
			hj.Close()
		case <-done:
		}
	}()

	lastSent := map[string]time.Time{}
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 4096), 64<<10)
	for sc.Scan() {
		ev, ok := parseWatchLine(sc.Text(), r.nowTime())
		if !ok {
			continue
		}
		key := ev.Type + "\x00" + ev.Path
		if prev, seen := lastSent[key]; seen && ev.At.Sub(prev) < debounce {
			continue
		}
		lastSent[key] = ev.At
		if len(lastSent) > 2048 {
			clear(lastSent)
		}
		if !emit(ev) {
			return nil
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return sc.Err()
}

func parseWatchLine(line string, now time.Time) (sandboxdata.WatchEvent, bool) {
	flagsRaw, p, ok := strings.Cut(strings.TrimSpace(line), "\t")
	if !ok || p == "" {
		return sandboxdata.WatchEvent{}, false
	}
	p = path.Clean(p)
	if !isConfinedSandboxPath(p) {
		return sandboxdata.WatchEvent{}, false
	}
	if strings.HasPrefix(path.Base(p), ".berth-watch-") {
		return sandboxdata.WatchEvent{}, false
	}
	flags := strings.ToUpper(flagsRaw)
	isDir := strings.Contains(flags, "ISDIR")
	var typ string
	switch {
	case strings.Contains(flags, "MOVED_TO") || strings.Contains(flags, "MOVED_FROM"):
		typ = "rename"
	case strings.Contains(flags, "DELETE"):
		typ = "delete"
	case strings.Contains(flags, "CREATE"):
		typ = "create"
	case strings.Contains(flags, "MODIFY"):
		typ = "modify"
	default:
		return sandboxdata.WatchEvent{}, false
	}
	return sandboxdata.WatchEvent{
		Type:  typ,
		Path:  p,
		IsDir: isDir,
		At:    now,
	}, true
}
