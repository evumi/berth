package docker

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/core"
)

const (
	sandboxStreamTarRedactMemCap = 4 << 20 // files <= 4 MiB redact in memory; larger stream through a temp file
	sandboxStreamMaxTarEntries   = 65536
)

// Fixed constant in-container POSIX script (zero interpolation; temp path passed strictly as $1 after --).
const sandboxStreamWriteTempScript = `set -e
cat > "$1"`

// Fixed constant in-container POSIX script that extracts a sanitized tar stream into a brand-new
// staging directory inside $1, rejects any pre-existing symlink along any destination prefix in $1
// (preventing symlink tar-slip), and atomically moves directories/files into $1.
const sandboxStreamSafeTarExtractScript = `set -e
base="$1"
stage="$2"
mkdir -p -- "$stage"
cleanup() { rm -rf -- "$stage"; }
trap cleanup EXIT INT TERM
tar -x -f - -C "$stage"
# Pass 1: verify no pre-existing symlink exists along any destination component in $base.
(cd "$stage" && find . -mindepth 1) | while IFS= read -r rel; do
  rel="${rel#./}"
  if [ -z "$rel" ]; then
    continue
  fi
  cur="$base"
  rem="$rel"
  while [ -n "$rem" ]; do
    part="${rem%%/*}"
    cur="$cur/$part"
    if [ -L "$cur" ]; then
      exit 42
    fi
    if [ "$rem" = "$part" ]; then
      break
    fi
    rem="${rem#*/}"
  done
done
# Pass 2: create directories first in batches, then move regular files into place per directory.
(cd "$stage" && find . -mindepth 1 -type d) | {
  set --
  while IFS= read -r rel; do
    rel="${rel#./}"
    if [ -z "$rel" ]; then
      continue
    fi
    set -- "$@" "$base/$rel"
    if [ "$#" -ge 200 ]; then
      mkdir -p -- "$@"
      set --
    fi
  done
  if [ "$#" -gt 0 ]; then
    mkdir -p -- "$@"
  fi
}
(cd "$stage" && find . -mindepth 1 -type f) | {
  curdir=""
  set --
  flush_mv() {
    if [ "$#" -eq 0 ]; then
      return 0
    fi
    if [ -n "$curdir" ]; then
      mv -f -- "$@" "$base/$curdir/"
    else
      mv -f -- "$@" "$base/"
    fi
  }
  while IFS= read -r rel; do
    rel="${rel#./}"
    if [ -z "$rel" ]; then
      continue
    fi
    if [ -L "$base/$rel" ] || [ -d "$base/$rel" ]; then
      exit 42
    fi
    case "$rel" in
      */*) d="${rel%/*}" ;;
      *) d="" ;;
    esac
    if [ "$#" -gt 0 ] && [ "$d" != "$curdir" ]; then
      flush_mv "$@"
      set --
    fi
    curdir="$d"
    set -- "$@" "$stage/$rel"
    if [ "$#" -ge 200 ]; then
      flush_mv "$@"
      set --
    fi
  done
  flush_mv "$@"
}`

func sandboxPathUnderHome(p string) bool {
	return p == SandboxHomeDir || strings.HasPrefix(p, SandboxHomeDir+"/")
}

// SandboxStreamReadFile streams a file or a tar.gz directory archive directly from a running
// sandbox container to dst without buffering the full payload in memory. Every regular file's
// contents are redacted via Hard Rule 5 before leaving the agent.
func (r *Runtime) SandboxStreamReadFile(ctx context.Context, sandboxID, orgID, filePath string, archiveTarGz bool, maxBytes int64, dst io.Writer) (int64, error) {
	if !sandboxIDRE.MatchString(sandboxID) || !sandboxIDRE.MatchString(orgID) {
		return 0, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	op := "read"
	if archiveTarGz {
		op = "list"
	}
	clean, err := validateSandboxFilePath(op, filePath)
	if err != nil {
		return 0, err
	}
	if maxBytes <= 0 || maxBytes > core.MaxSandboxStreamFileBytes {
		maxBytes = core.DefaultSandboxStreamFileBytes
	}
	ins, err := r.runningSandboxContainer(ctx, sandboxID, orgID)
	if err != nil {
		return 0, err
	}
	canon, ftype, exists, err := resolveSandboxCanonicalPath(ctx, r.cli, ins.ID, clean)
	if err != nil {
		return 0, err
	}
	if !isConfinedSandboxPath(canon) {
		return 0, invalid("path escapes sandbox workspace")
	}
	if !exists {
		return 0, fmt.Errorf("file not found: %w", ErrSandboxNotFound)
	}

	red := r.sandboxRedactor(sandboxID, ins, nil)
	if archiveTarGz {
		if !strings.Contains(strings.ToLower(ftype), "directory") {
			return 0, invalid("format=tar.gz requires a directory path")
		}
		// Stream uncompressed tar from container so the host redacts every regular file's bytes
		// and recomputes tar headers before gzipping into dst (Hard Rule 5).
		return execTarGzStreamOutLimited(ctx, r.cli, ins.ID, SandboxUser, []string{"tar", "-cf", "-", "-C", canon, "."}, dst, maxBytes, red)
	}

	if !isRegularFileType(strings.ToLower(ftype)) {
		return 0, invalid("path is not a regular file")
	}
	// Prefer dd with O_NOFOLLOW|O_NONBLOCK (GNU coreutils) to eliminate cat TOCTOU; fall back to
	// cat only if 0 bytes were emitted and re-lstat confirms regular file (BusyBox dd lacks iflag=).
	n, err := execStreamOutLimited(ctx, r.cli, ins.ID, SandboxUser, []string{"dd", "if=" + canon, "iflag=nofollow,nonblock", "status=none"}, dst, maxBytes, red)
	if err == nil || n > 0 {
		return n, err
	}
	ftype2, exists2, serr := statSandboxFileType(ctx, r.cli, ins.ID, canon)
	if serr != nil {
		return 0, serr
	}
	if !exists2 {
		return 0, fmt.Errorf("file not found: %w", ErrSandboxNotFound)
	}
	if !isRegularFileType(ftype2) {
		return 0, invalid("path is not a regular file")
	}
	return execStreamOutLimited(ctx, r.cli, ins.ID, SandboxUser, []string{"cat", "--", canon}, dst, maxBytes, red)
}

// SandboxStreamWriteFile streams a binary file or tar.gz directory archive directly into a
// running sandbox container as UID 1000:1000 without buffering the full payload in memory.
func (r *Runtime) SandboxStreamWriteFile(ctx context.Context, sandboxID, orgID, filePath string, mode int, archiveTarGz bool, maxBytes int64, src io.Reader) (int64, error) {
	if !sandboxIDRE.MatchString(sandboxID) || !sandboxIDRE.MatchString(orgID) {
		return 0, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	op := "write"
	if archiveTarGz {
		op = "list" // allows /home/user and /tmp root dirs as extraction targets
	}
	clean, err := validateSandboxFilePath(op, filePath)
	if err != nil {
		return 0, err
	}
	if mode < 0 || mode > 0o777 {
		return 0, invalid("mode must be between 0 and 0777")
	}
	if maxBytes <= 0 || maxBytes > core.MaxSandboxStreamFileBytes {
		maxBytes = core.DefaultSandboxStreamFileBytes
	}
	ins, err := r.runningSandboxContainer(ctx, sandboxID, orgID)
	if err != nil {
		return 0, err
	}
	wsRO := ins.Config != nil && ins.Config.Labels[LabelSandboxWorkspace] == string(core.SandboxWorkspaceReadOnly)
	if wsRO && sandboxPathUnderHome(clean) {
		return 0, invalid("workspace /home/user is read-only")
	}

	if archiveTarGz {
		// Resolve nearest confined ancestor and fail closed on any error (B4).
		canonAnc, rel, err := resolveNearestConfinedAncestor(ctx, r.cli, ins.ID, clean)
		if err != nil {
			return 0, err
		}
		targetDir := canonAnc
		if rel != "" {
			wantDir := path.Join(canonAnc, rel)
			if !isConfinedSandboxPath(wantDir) {
				return 0, invalid("path escapes sandbox workspace")
			}
			if wsRO && sandboxPathUnderHome(wantDir) {
				return 0, invalid("workspace /home/user is read-only")
			}
			if _, code, merr := execIO(ctx, r.cli, ins.ID, SandboxUser, []string{"mkdir", "-p", "--", wantDir}, nil, 4<<10); merr != nil || code != 0 {
				return 0, fmt.Errorf("create extract directory failed (exit %d)", code)
			}
			resolvedDir, ftype, exists, rerr := resolveSandboxCanonicalPath(ctx, r.cli, ins.ID, wantDir)
			if rerr != nil {
				return 0, rerr
			}
			if !exists || !isConfinedSandboxPath(resolvedDir) {
				return 0, invalid("path escapes sandbox workspace")
			}
			if ftype != "directory" {
				return 0, invalid("target path is not a directory")
			}
			targetDir = resolvedDir
		} else {
			ftype, exists, serr := statSandboxFileType(ctx, r.cli, ins.ID, targetDir)
			if serr != nil {
				return 0, serr
			}
			if !exists || ftype != "directory" {
				return 0, invalid("target path is not a directory")
			}
		}
		// Re-check read-only workspace on the canonical resolved path (blocks /tmp symlink -> /home/user) (B6).
		if wsRO && sandboxPathUnderHome(targetDir) {
			return 0, invalid("workspace /home/user is read-only")
		}

		cw := &countingReader{r: &io.LimitedReader{R: src, N: maxBytes + 1}}
		br := bufio.NewReader(cw)
		gz, err := gzip.NewReader(br)
		if err != nil {
			return 0, invalid("invalid gzip stream: %v", err)
		}
		gz.Multistream(false)
		defer gz.Close()

		// Bound decompressed bytes against gzip bombs (B5).
		maxUncomp := min(maxBytes*4, core.MaxSandboxStreamFileBytes)
		if maxUncomp < maxBytes {
			maxUncomp = maxBytes
		}
		uncomp := &boundReader{r: gz, rem: maxUncomp}

		pr, pw := io.Pipe()
		var entriesDone, benignPipe atomic.Bool
		sanErrCh := make(chan error, 1)
		go func() {
			err := sanitizeTarStream(uncomp, pw, maxUncomp, &entriesDone, &benignPipe)
			_ = pw.CloseWithError(err)
			sanErrCh <- err
		}()
		var stageRand [8]byte
		_, _ = rand.Read(stageRand[:])
		stageDir := path.Join(targetDir, ".berth-stage-"+hex.EncodeToString(stageRand[:]))
		code, extErr := execSafeTarExtract(ctx, r.cli, ins.ID, SandboxUser, targetDir, stageDir, pr, &entriesDone)
		_ = pr.Close()
		sanErr := <-sanErrCh
		if cw.n > maxBytes {
			return 0, invalid("upload exceeds maximum size of %d bytes", maxBytes)
		}
		if sanErr != nil && !(benignPipe.Load() && extErr == nil && code == 0) {
			return 0, sanErr
		}
		if extErr != nil {
			return 0, extErr
		}
		if code == 42 {
			return 0, invalid("refusing to extract archive over pre-existing symlink or conflicting directory")
		}
		if code != 0 {
			return 0, fmt.Errorf("extract archive failed (exit %d)", code)
		}
		if err := gz.Close(); err != nil {
			return 0, invalid("invalid gzip trailer: %v", err)
		}
		trailing, drainErr := io.Copy(io.Discard, br)
		if drainErr != nil {
			return 0, invalid("failed reading gzip trailer: %v", drainErr)
		}
		if cw.n > maxBytes {
			return 0, invalid("upload exceeds maximum size of %d bytes", maxBytes)
		}
		if trailing > 0 {
			return 0, invalid("unexpected trailing data after gzip archive")
		}
		return cw.n, nil
	}

	// Single-file streaming write: resolve nearest confined ancestor and fail closed on any error (B4).
	parentDir := path.Dir(clean)
	canonAnc, rel, err := resolveNearestConfinedAncestor(ctx, r.cli, ins.ID, parentDir)
	if err != nil {
		return 0, err
	}
	canonDir := canonAnc
	if rel != "" {
		wantDir := path.Join(canonAnc, rel)
		if !isConfinedSandboxPath(wantDir) {
			return 0, invalid("path escapes sandbox workspace")
		}
		if wsRO && sandboxPathUnderHome(wantDir) {
			return 0, invalid("workspace /home/user is read-only")
		}
		if _, code, merr := execIO(ctx, r.cli, ins.ID, SandboxUser, []string{"mkdir", "-p", "--", wantDir}, nil, 4<<10); merr != nil || code != 0 {
			return 0, fmt.Errorf("create parent directory failed (exit %d)", code)
		}
		resolvedDir, ftype, exists, rerr := resolveSandboxCanonicalPath(ctx, r.cli, ins.ID, wantDir)
		if rerr != nil {
			return 0, rerr
		}
		if !exists || !isConfinedSandboxPath(resolvedDir) {
			return 0, invalid("path escapes sandbox workspace")
		}
		if ftype != "directory" {
			return 0, invalid("parent path is not a directory")
		}
		canonDir = resolvedDir
	}

	target := path.Join(canonDir, path.Base(clean))
	if !isStrictChildSandboxPath(target) {
		return 0, invalid("path escapes sandbox workspace")
	}
	if wsRO && sandboxPathUnderHome(target) {
		return 0, invalid("workspace /home/user is read-only")
	}
	// Reject existing symlinks, FIFOs, sockets, directories, and device nodes BEFORE writing (B4).
	ftype, exists, err := statSandboxFileType(ctx, r.cli, ins.ID, target)
	if err != nil {
		return 0, err
	}
	if exists && !isRegularFileType(ftype) {
		return 0, invalid("refusing to overwrite non-regular file target (%s)", ftype)
	}

	// Stream into a sibling temp file first and atomically move into place so oversize/aborted
	// uploads never leave partial data or follow a racing symlink.
	var tmpRand [8]byte
	_, _ = rand.Read(tmpRand[:])
	tmpPath := path.Join(canonDir, ".berth-tmp-"+hex.EncodeToString(tmpRand[:]))
	cleanupTmp := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _, _ = execIO(cctx, r.cli, ins.ID, SandboxUser, []string{"rm", "-f", "--", tmpPath}, nil, 4<<10)
		cancel()
	}

	written, err := execStreamInLimited(ctx, r.cli, ins.ID, SandboxUser, []string{"/bin/sh", "-c", sandboxStreamWriteTempScript, "--", tmpPath}, src, maxBytes)
	if err != nil {
		cleanupTmp()
		return 0, err
	}
	if mode > 0 {
		oct := fmt.Sprintf("%04o", mode)
		if _, code, cerr := execIO(ctx, r.cli, ins.ID, SandboxUser, []string{"chmod", oct, "--", tmpPath}, nil, 4<<10); cerr != nil || code != 0 {
			cleanupTmp()
			return 0, fmt.Errorf("chmod %s failed (exit %d)", oct, code)
		}
	}
	// Re-check target immediately before rename and prefer mv -f -T (no-target-directory).
	ftype2, exists2, err := statSandboxFileType(ctx, r.cli, ins.ID, target)
	if err != nil {
		cleanupTmp()
		return 0, err
	}
	if exists2 && !isRegularFileType(ftype2) {
		cleanupTmp()
		return 0, invalid("refusing to overwrite non-regular file target (%s)", ftype2)
	}
	_, mvCode, mvErr := execIO(ctx, r.cli, ins.ID, SandboxUser, []string{"mv", "-f", "-T", "--", tmpPath, target}, nil, 4<<10)
	if mvErr != nil || mvCode != 0 {
		// BusyBox mv may lack -T; target was just verified non-directory/non-symlink via lstat.
		_, mvCode, mvErr = execIO(ctx, r.cli, ins.ID, SandboxUser, []string{"mv", "-f", "--", tmpPath, target}, nil, 4<<10)
		if mvErr != nil || mvCode != 0 {
			cleanupTmp()
			return 0, fmt.Errorf("finalize file write failed (exit %d)", mvCode)
		}
	}
	return written, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type streamLimitWriter struct {
	w   io.Writer
	max int64
	n   int64
}

var errStreamTooLarge = errors.New("stream exceeds maximum allowed size")

func (l *streamLimitWriter) Write(p []byte) (int, error) {
	if l.n+int64(len(p)) > l.max {
		return 0, errStreamTooLarge
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}

type redactStreamWriter struct {
	st  *redact.Stream
	dst io.Writer
}

func (rw *redactStreamWriter) Write(p []byte) (int, error) {
	out := rw.st.Write(p)
	if len(out) > 0 {
		if _, err := rw.dst.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (rw *redactStreamWriter) Flush() error {
	if out := rw.st.Flush(); len(out) > 0 {
		_, err := rw.dst.Write(out)
		return err
	}
	return nil
}

// execTarGzStreamOutLimited runs an uncompressed tar command inside the container, redacts every
// regular file's bytes on the host via red (Hard Rule 5), and writes the resulting gzipped tar
// archive to dst bounded by maxBytes.
func execTarGzStreamOutLimited(ctx context.Context, cli ExecClient, containerID, user string, argv []string, dst io.Writer, maxBytes int64, red *redact.Redactor) (int64, error) {
	cr, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         user,
		Env:          []string{systemExecPath},
		Cmd:          argv,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return 0, fmt.Errorf("exec create: %w", err)
	}
	att, err := cli.ExecAttach(ctx, cr.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, fmt.Errorf("exec attach: %w", err)
	}
	defer att.Close()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			att.Close()
		case <-done:
		}
	}()

	pr, pw := io.Pipe()
	copyErrCh := make(chan error, 1)
	go func() {
		_, cerr := stdcopy.StdCopy(pw, io.Discard, att.Reader)
		_ = pw.CloseWithError(cerr)
		copyErrCh <- cerr
	}()

	lw := &streamLimitWriter{w: dst, max: maxBytes}
	gz, _ := gzip.NewWriterLevel(lw, gzip.BestSpeed)
	tw := tar.NewWriter(gz)

	maxUncomp := min(maxBytes*4, core.MaxSandboxStreamFileBytes*2)
	if maxUncomp < maxBytes {
		maxUncomp = maxBytes
	}
	tr := tar.NewReader(&boundReader{r: pr, rem: maxUncomp})

	var procErr error
	entries := 0
	doRedact := red != nil && !red.Empty()
	for {
		hdr, rerr := tr.Next()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			procErr = rerr
			break
		}
		entries++
		if entries > sandboxStreamMaxTarEntries {
			procErr = invalid("archive exceeds maximum entry limit of %d", sandboxStreamMaxTarEntries)
			break
		}
		if doRedact && (hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink) && hdr.Linkname != "" {
			hdr.Linkname = red.String(hdr.Linkname)
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			if !doRedact {
				if err := tw.WriteHeader(hdr); err != nil {
					procErr = err
					break
				}
				if _, err := io.Copy(tw, tr); err != nil {
					procErr = err
					break
				}
				continue
			}
			if hdr.Size <= sandboxStreamTarRedactMemCap {
				raw, err := io.ReadAll(io.LimitReader(tr, sandboxStreamTarRedactMemCap+1))
				if err != nil {
					procErr = err
					break
				}
				redacted := red.Redact(raw)
				hdr.Size = int64(len(redacted))
				if err := tw.WriteHeader(hdr); err != nil {
					procErr = err
					break
				}
				if len(redacted) > 0 {
					if _, err := tw.Write(redacted); err != nil {
						procErr = err
						break
					}
				}
			} else {
				if err := writeRedactedLargeTarEntry(tw, hdr, tr, red); err != nil {
					procErr = err
					break
				}
			}
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			procErr = err
			break
		}
	}

	_ = pr.Close()
	copyErr := <-copyErrCh
	close(done)

	if procErr == nil {
		if err := tw.Close(); err != nil {
			procErr = err
		}
	}
	if procErr == nil {
		if err := gz.Close(); err != nil {
			procErr = err
		}
	}
	if errors.Is(procErr, errStreamTooLarge) {
		return lw.n, invalid("archive exceeds maximum stream size of %d bytes", maxBytes)
	}
	if procErr != nil {
		return lw.n, fmt.Errorf("stream archive read: %w", procErr)
	}
	if copyErr != nil {
		return lw.n, fmt.Errorf("stream archive read: %w", copyErr)
	}
	ins, err := cli.ExecInspect(ctx, cr.ID, client.ExecInspectOptions{})
	if err != nil {
		return lw.n, fmt.Errorf("exec inspect: %w", err)
	}
	if ins.ExitCode != 0 {
		return lw.n, fmt.Errorf("read archive stream failed (exit %d)", ins.ExitCode)
	}
	return lw.n, nil
}

func writeRedactedLargeTarEntry(tw *tar.Writer, hdr *tar.Header, src io.Reader, red *redact.Redactor) error {
	f, err := os.CreateTemp("", "berth-sbx-redact-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(tmpName)
	}()
	rw := &redactStreamWriter{st: redact.NewStream(red), dst: f}
	if _, err := io.Copy(rw, src); err != nil {
		return err
	}
	if err := rw.Flush(); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	outHdr := *hdr
	outHdr.Size = st.Size()
	if err := tw.WriteHeader(&outHdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func execSafeTarExtract(ctx context.Context, cli ExecClient, containerID, user, dir, stageDir string, stdin io.Reader, entriesDone *atomic.Bool) (int, error) {
	ex, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         user,
		Env:          []string{systemExecPath},
		Cmd:          []string{"/bin/sh", "-c", sandboxStreamSafeTarExtractScript, "--", dir, stageDir},
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return -1, fmt.Errorf("exec create: %w", err)
	}
	hj, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return -1, fmt.Errorf("exec attach: %w", err)
	}
	defer hj.Close()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			hj.Close()
		case <-done:
		}
	}()

	inErrCh := make(chan error, 1)
	go func() {
		_, cerr := io.Copy(hj.Conn, stdin)
		_ = hj.CloseWrite()
		inErrCh <- cerr
	}()
	_, _ = stdcopy.StdCopy(io.Discard, io.Discard, hj.Reader)
	inErr := <-inErrCh
	close(done)

	ins, err := cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
	if err != nil {
		return -1, fmt.Errorf("exec inspect: %w", err)
	}
	if inErr != nil && !(entriesDone != nil && entriesDone.Load() && isBenignBrokenPipe(inErr) && ins.ExitCode == 0) {
		return ins.ExitCode, fmt.Errorf("stream archive extract: %w", inErr)
	}
	return ins.ExitCode, nil
}

func execStreamOutLimited(ctx context.Context, cli ExecClient, containerID, user string, argv []string, dst io.Writer, maxBytes int64, red *redact.Redactor) (int64, error) {
	env := []string{systemExecPath}
	if len(argv) > 0 && (argv[0] == "tar" || argv[0] == "find") {
		// Sandbox variables must not make an export follow symlinks or run hooks.
		env = append(env, "TAR_OPTIONS=", "LC_ALL=C")
	}
	cr, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         user,
		Env:          env,
		Cmd:          argv,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return 0, fmt.Errorf("exec create: %w", err)
	}
	att, err := cli.ExecAttach(ctx, cr.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, fmt.Errorf("exec attach: %w", err)
	}
	defer att.Close()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			att.Close()
		case <-done:
		}
	}()

	lw := &streamLimitWriter{w: dst, max: maxBytes}
	var outW io.Writer = lw
	var redW *redactStreamWriter
	if red != nil && !red.Empty() {
		redW = &redactStreamWriter{st: redact.NewStream(red), dst: lw}
		outW = redW
	}
	_, copyErr := stdcopy.StdCopy(outW, io.Discard, att.Reader)
	close(done)
	if redW != nil {
		if ferr := redW.Flush(); ferr != nil && copyErr == nil {
			copyErr = ferr
		}
	}
	if errors.Is(copyErr, errStreamTooLarge) {
		return lw.n, invalid("file exceeds maximum stream size of %d bytes", maxBytes)
	}
	if copyErr != nil {
		return lw.n, fmt.Errorf("stream file read: %w", copyErr)
	}
	ins, err := cli.ExecInspect(ctx, cr.ID, client.ExecInspectOptions{})
	if err != nil {
		return lw.n, fmt.Errorf("exec inspect: %w", err)
	}
	if ins.ExitCode != 0 {
		return lw.n, fmt.Errorf("read stream failed (exit %d)", ins.ExitCode)
	}
	return lw.n, nil
}

func execStreamInLimited(ctx context.Context, cli ExecClient, containerID, user string, argv []string, src io.Reader, maxBytes int64) (int64, error) {
	cr, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         user,
		Env:          []string{systemExecPath},
		Cmd:          argv,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return 0, fmt.Errorf("exec create: %w", err)
	}
	att, err := cli.ExecAttach(ctx, cr.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, fmt.Errorf("exec attach: %w", err)
	}
	defer att.Close()

	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			att.Close()
		case <-done:
		}
	}()

	var written int64
	copyInErr := make(chan error, 1)
	go func() {
		cw := &countingReader{r: &io.LimitedReader{R: src, N: maxBytes + 1}}
		_, err := io.Copy(att.Conn, cw)
		written = cw.n
		_ = att.CloseWrite()
		if cw.n > maxBytes {
			copyInErr <- errStreamTooLarge
			return
		}
		copyInErr <- err
	}()

	_, _ = stdcopy.StdCopy(io.Discard, io.Discard, att.Reader)
	inErr := <-copyInErr
	close(done)

	if errors.Is(inErr, errStreamTooLarge) {
		return written, invalid("upload exceeds maximum size of %d bytes", maxBytes)
	}
	if inErr != nil {
		return written, fmt.Errorf("stream file write: %w", inErr)
	}
	ins, err := cli.ExecInspect(ctx, cr.ID, client.ExecInspectOptions{})
	if err != nil {
		return written, fmt.Errorf("exec inspect: %w", err)
	}
	if ins.ExitCode != 0 {
		return written, fmt.Errorf("write stream failed (exit %d)", ins.ExitCode)
	}
	return written, nil
}
