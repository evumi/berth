package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// File I/O on a running container through exec, for where the engine's archive API cannot see
// the container's filesystem: under gVisor the root filesystem lives in the sandbox. Podman's
// archive API then fails outright (404/500), and Docker's writes to /tmp land beside gVisor's
// own /tmp mount, invisible inside. A process in the container sees what the application sees.

// ExecClient is the part of the moby client exec I/O needs.
type ExecClient interface {
	ExecCreate(ctx context.Context, id string, opts client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, id string, opts client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, id string, opts client.ExecInspectOptions) (client.ExecInspectResult, error)
}

// errExecOutput is returned when a command writes more than its bound.
var errExecOutput = errors.New("exec output too large")

// systemExecPath pins PATH for agent-internal container utilities (tar, df, readlink, stat,
// dd, find, ls, rm, mv, etc.) so a user-modified container PATH cannot shadow them.
const systemExecPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// ExecIO runs argv in the container with stdin (nil: none) and returns its stdout, at most max
// bytes, and its exit code. Stderr is dropped: it may echo file contents.
func ExecIO(ctx context.Context, c ExecClient, id string, argv []string, stdin io.Reader, max int64) ([]byte, int, error) {
	return execIOWithEnv(ctx, c, id, "", nil, argv, stdin, max)
}

// execIO runs an agent-internal command as user ("" = the image's) with a fixed system PATH so
// container-side PATH overrides cannot shadow system utilities.
func execIO(ctx context.Context, c ExecClient, id, user string, argv []string, stdin io.Reader, max int64) ([]byte, int, error) {
	return execIOWithEnv(ctx, c, id, user, []string{systemExecPath}, argv, stdin, max)
}

func execIOWithEnv(ctx context.Context, c ExecClient, id, user string, env, argv []string, stdin io.Reader, max int64) ([]byte, int, error) {
	ex, err := c.ExecCreate(ctx, id, client.ExecCreateOptions{
		User:         user,
		Env:          env,
		Cmd:          argv,
		AttachStdin:  stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, -1, fmt.Errorf("exec create: %w", err)
	}
	att, err := c.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, -1, fmt.Errorf("exec attach: %w", err)
	}
	// Watch ctx.Done() and close the hijacked connection so StdCopy/io.Copy unblock immediately
	// on cancellation or timeout (e.g. a FIFO or hung command) without leaking goroutines.
	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			att.Close()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-watchDone
		att.Close()
	}()

	werr := make(chan error, 1)
	if stdin != nil {
		go func() {
			_, err := io.Copy(att.Conn, stdin)
			_ = att.CloseWrite()
			werr <- err
		}()
	} else {
		werr <- nil
	}
	var out bytes.Buffer
	lim := &limitWriter{w: &out, n: max}
	_, copyErr := stdcopy.StdCopy(lim, io.Discard, att.Reader)
	if lim.over {
		att.Close()
		<-werr
		return out.Bytes(), -1, errExecOutput
	}
	if ctx.Err() != nil {
		att.Close()
		<-werr
		return nil, -1, ctx.Err()
	}
	if copyErr != nil && !errors.Is(copyErr, io.EOF) {
		att.Close()
		<-werr
		return nil, -1, fmt.Errorf("exec output: %w", copyErr)
	}
	if err := <-werr; err != nil {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		return nil, -1, fmt.Errorf("exec input: %w", err)
	}
	code, err := ExecExit(ctx, c, ex.ID)
	if err != nil {
		return nil, -1, err
	}
	return out.Bytes(), code, nil
}

// execExitWait bounds the wait for the exit code of a command whose output has ended.
const execExitWait = 3 * time.Second

// ExecExit is the exit code of an exec whose output has ended. The engine closes the streams
// when the process exits and records the code a moment later: until then it reports the exec as
// running with code 0, which reads like success (a failed write reported as done, a missing file
// as an existing one). Every caller that inspects after the output ended needs this wait.
func ExecExit(ctx context.Context, c ExecClient, id string) (int, error) {
	deadline := time.Now().Add(execExitWait)
	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 100*time.Millisecond) {
		in, err := c.ExecInspect(ctx, id, client.ExecInspectOptions{})
		if err != nil {
			return -1, fmt.Errorf("exec inspect: %w", err)
		}
		if !in.Running {
			return in.ExitCode, nil
		}
		if time.Now().After(deadline) {
			return -1, errors.New("exec inspect: the command still runs although its output ended")
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// ExecWriteTar unpacks tarball at dir inside the container. tar run as root keeps the archive's
// owners and modes, as the archive API does with CopyUIDGID.
func ExecWriteTar(ctx context.Context, c ExecClient, id, dir string, tarball io.Reader) error {
	// As root, like the archive API, which ignores the image's USER.
	_, code, err := execIO(ctx, c, id, "0", []string{"tar", "-x", "-f", "-", "-C", dir}, tarball, 64<<10)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("tar in the container exited with %d", code)
	}
	return nil
}

// ExecReadTar is a tar of p (a file or a directory) named like the archive API's: the base
// name first, so readers of CopyFromContainer read it unchanged.
func ExecReadTar(ctx context.Context, c ExecClient, id, p string, max int64) (io.Reader, error) {
	out, code, err := execIO(ctx, c, id, "0", []string{"tar", "-c", "-f", "-", "-C", path.Dir(p), path.Base(p)}, nil, max)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("tar in the container exited with %d", code)
	}
	return bytes.NewReader(out), nil
}

// ExecRuns reports whether argv[0] exists and starts in the container: exit codes 126 and 127
// are a missing or unusable binary, anything else ran.
func ExecRuns(ctx context.Context, c ExecClient, id string, argv []string) bool {
	_, code, err := ExecIO(ctx, c, id, argv, nil, 64<<10)
	return err == nil && code != 126 && code != 127 && code >= 0
}

type limitWriter struct {
	w    io.Writer
	n    int64
	over bool
}

func (l *limitWriter) Write(b []byte) (int, error) {
	if int64(len(b)) > l.n {
		if l.n > 0 {
			n, _ := l.w.Write(b[:l.n])
			l.n -= int64(n)
		}
		l.over = true
		return 0, errExecOutput
	}
	l.n -= int64(len(b))
	return l.w.Write(b)
}

// staleFilestore is runsc refusing to start a container whose overlay still holds the filestore
// of a sandbox that was killed (a node rebooting under it): the failed start removes the file,
// so the next one succeeds.
const staleFilestore = "already has a filestore file"

// startContainer starts a container, once more when gVisor stopped at a stale filestore.
func (r *Runtime) startContainer(ctx context.Context, id string) error {
	_, err := r.cli.ContainerStart(ctx, id, client.ContainerStartOptions{})
	if err != nil && strings.Contains(err.Error(), staleFilestore) {
		r.log.Info("gVisor filestore of a killed sandbox; starting again", "container", id)
		_, err = r.cli.ContainerStart(ctx, id, client.ContainerStartOptions{})
	}
	return err
}
