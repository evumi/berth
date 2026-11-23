package dbimport

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/dbdump"
)

// LabelInstance marks containers the agent manages; imports only run in those.
const LabelInstance = "berth.instance"

// MaxLogLines caps the client output sent to the panel; the rest is counted, not sent.
const MaxLogLines = 2000

// chunkLimit is the largest FetchImport data chunk accepted.
const chunkLimit = 1 << 20

// Source is a FetchImport stream.
type Source interface {
	Recv() (*agentpb.VolumeChunk, error)
}

// Docker is the part of the moby client the runner uses.
type Docker interface {
	ContainerInspect(ctx context.Context, id string, opts client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ExecCreate(ctx context.Context, id string, opts client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, id string, opts client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, id string, opts client.ExecInspectOptions) (client.ExecInspectResult, error)
	ExecStart(ctx context.Context, id string, opts client.ExecStartOptions) (client.ExecStartResult, error)
	CopyToContainer(ctx context.Context, id string, opts client.CopyToContainerOptions) (client.CopyToContainerResult, error)
}

// Runner applies dumps through the local Docker daemon.
type Runner struct {
	Docker Docker
	// Kill ends an exec process and its children (docker.KillExecTree). Without it, or when it
	// fails (gVisor hides the PID), a stopped import only loses its input and is waited for
	// until the in-container time limit ends it.
	Kill func(ctx context.Context, execID, containerID string) error
}

// ErrCanceled: the import was stopped and its client is confirmed gone without having been
// handed the whole dump (Postgres rolled back; MySQL and MongoDB may keep what was applied).
var ErrCanceled = errors.New("the import was stopped")

// ErrOutcomeUnknown: the import was stopped but the client's end could not be confirmed.
var ErrOutcomeUnknown = errors.New("the import was stopped but the database client's outcome is unknown")

// LogFunc receives each redacted output line of the client.
type LogFunc func(stderr bool, line []byte)

// Run applies one dump. open starts the FetchImport stream. The returned error is redacted.
// Cancelling stop stops the import: the client is killed and Run returns once it is confirmed
// gone (ErrCanceled), or nil when it had already applied the whole dump. Run never returns
// while the client may still be running, except with ErrOutcomeUnknown.
func (r *Runner) Run(stop context.Context, req *agentpb.RunImport, open func(context.Context) (Source, error), logf LogFunc) (*agentpb.ImportResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(stop), MaxDuration+2*time.Minute)
	defer cancel()
	p, err := BuildPlan(req)
	if err != nil {
		return nil, err
	}
	red := redact.New(p.Secrets)
	scrub := func(err error) error { return errors.New(red.String(err.Error())) }
	ins, err := r.Docker.ContainerInspect(ctx, req.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("database container: %w", err)
	}
	c := ins.Container
	if c.Config == nil || c.Config.Labels[LabelInstance] == "" {
		return nil, errors.New("the container is not managed by Berth")
	}
	if c.State == nil || !c.State.Running {
		return nil, errors.New("the database container is not running")
	}
	if stop.Err() != nil {
		return nil, ErrCanceled
	}
	src, err := open(stop)
	if err != nil {
		if stop.Err() != nil {
			return nil, ErrCanceled
		}
		return nil, fmt.Errorf("fetch the dump from the panel: %w", err)
	}
	in := &chunkReader{src: src, h: sha256.New()}
	dec, err := dbdump.Decompress(dbdump.Compression(req.GetCompression()), in)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	if p.File != nil {
		if err := r.copyFile(ctx, c.ID, p.Path, p.File); err != nil {
			return nil, fmt.Errorf("prepare client credentials: %w", scrub(err))
		}
		defer r.removeFile(context.WithoutCancel(ctx), c.ID, p.Path)
	}
	applied, err := r.exec(stop, ctx, c.ID, p, dec, in, red, logf)
	if errors.Is(err, ErrCanceled) || errors.Is(err, ErrOutcomeUnknown) {
		return &agentpb.ImportResult{ReceivedBytes: in.n, AppliedBytes: applied}, err
	}
	if err != nil {
		return nil, scrub(err)
	}
	return &agentpb.ImportResult{ReceivedBytes: in.n, AppliedBytes: applied, Sha256: hex.EncodeToString(in.h.Sum(nil))}, nil
}

// exec runs the client with dump on stdin. The plan's suffix (Postgres: COMMIT) is written only
// when the whole stream arrived and verified; otherwise stdin is closed without it. When stop
// ends, stdin is closed without the suffix, the client is killed and exec waits (ctx bounds
// it) until Docker reports it ended.
func (r *Runner) exec(stop, ctx context.Context, containerID string, p *Plan, dump io.Reader, in *chunkReader, red *redact.Redactor, logf LogFunc) (int64, error) {
	env := make([]string, 0, len(p.Env))
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	tool := p.Argv[0]
	if len(p.Argv) > 4 && tool == "timeout" {
		tool = p.Argv[4]
	}
	ex, err := r.Docker.ExecCreate(ctx, containerID, client.ExecCreateOptions{Cmd: p.Argv, Env: env, AttachStdin: true, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return 0, fmt.Errorf("start %s: %w", tool, err)
	}
	att, err := r.Docker.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, fmt.Errorf("attach %s: %w", tool, err)
	}
	defer att.Close()
	killed := make(chan error, 1)
	afterStop := context.AfterFunc(stop, func() {
		att.Close()
		err := errors.New("no way to kill the client")
		if r.Kill != nil {
			err = r.Kill(ctx, ex.ID, containerID)
		}
		killed <- err
	})
	defer afterStop()
	afterTimeout := context.AfterFunc(ctx, func() { att.Close() })
	defer afterTimeout()

	out := newOutput(red, logf)
	outDone := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(out.writer(false), out.writer(true), att.Reader)
		out.flush()
		outDone <- err
	}()

	counter := &countingWriter{w: att.Conn}
	feedErr := func() error {
		if _, err := counter.Write(p.Prefix); err != nil {
			return errStdin
		}
		if _, err := io.Copy(counter, readerOnly{dump}); err != nil {
			switch {
			case counter.err != nil:
				return errStdin
			case in.err != nil:
				return in.err
			}
			return fmt.Errorf("decompress the dump: %w", err)
		}
		// The decompressor may stop at its own end marker: the stream must still end with a
		// verified eof chunk and carry nothing after the compressed data.
		if n, err := io.Copy(io.Discard, in); err != nil || n != 0 {
			if err == nil {
				return errors.New("unexpected data after the end of the compressed dump")
			}
			return in.failure()
		}
		if !in.verified {
			return errors.New("the dump stream ended early")
		}
		if _, err := counter.Write(p.Suffix); err != nil {
			return errStdin
		}
		return nil
	}()
	applied := max(counter.n-int64(len(p.Prefix))-int64(len(p.Suffix)), 0)
	if stop.Err() != nil {
		<-outDone
		return applied, r.stopped(ctx, ex.ID, feedErr == nil, killed)
	}
	if feedErr != nil && !errors.Is(feedErr, errStdin) {
		// Close without the suffix: the client sees end of input in an open transaction
		// (Postgres plain SQL rolls back; pg_restore fails on the truncated archive).
		att.Close()
		<-outDone
		return applied, feedErr
	}
	_ = att.CloseWrite()
	copyErr := <-outDone
	if stop.Err() != nil {
		return applied, r.stopped(ctx, ex.ID, true, killed)
	}
	exit, inspErr := r.exitCode(ctx, ex.ID)
	switch {
	case ctx.Err() != nil:
		return applied, fmt.Errorf("%s did not finish in time", tool)
	case inspErr != nil:
		return applied, inspErr
	case exit != 0:
		msg := strings.TrimSpace(out.tail())
		if msg == "" {
			msg = "no error output"
		}
		if exit == 137 {
			msg = "killed (time limit or out of memory)"
		}
		return applied, fmt.Errorf("%s exited with code %d: %s", tool, exit, msg)
	case feedErr != nil:
		// The client stopped reading but exited 0: it did not apply the whole dump.
		return applied, fmt.Errorf("%s stopped reading the dump before its end", tool)
	case copyErr != nil:
		return applied, fmt.Errorf("read %s output: %w", tool, copyErr)
	}
	return applied, nil
}

// How long a stopped client is waited for: briefly after a kill, up to the in-container time
// limit when it could not be killed (variables for tests).
var (
	killedWait   = 30 * time.Second
	unkilledWait = MaxDuration + time.Minute
)

// stopped waits for a stopped client to end. complete: it was handed the whole dump (and the
// suffix), so a clean exit means the import finished before the stop took effect.
func (r *Runner) stopped(ctx context.Context, execID string, complete bool, killed <-chan error) error {
	wait := killedWait
	select {
	case err := <-killed:
		if err != nil {
			// The client only lost its input: the in-container time limit is the bound.
			wait = unkilledWait
		}
	case <-ctx.Done():
		return ErrOutcomeUnknown
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		res, err := r.Docker.ExecInspect(wctx, execID, client.ExecInspectOptions{})
		switch {
		case err == nil && !res.Running:
			if res.ExitCode == 0 && complete {
				return nil
			}
			return ErrCanceled
		case wctx.Err() != nil:
			return ErrOutcomeUnknown
		}
		select {
		case <-wctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

var (
	errStdin  = errors.New("the database client closed its input")
	errStream = errors.New("dump stream failed")
)

// readerOnly hides WriterTo/ReaderFrom so io.Copy goes through Read (and our error mapping).
type readerOnly struct{ io.Reader }

// chunkReader reads FetchImport chunks, hashing them, and returns io.EOF only after an eof
// chunk whose sha256 matches.
type chunkReader struct {
	src      Source
	h        hash.Hash
	buf      []byte
	n        int64
	verified bool
	err      error
}

func (c *chunkReader) failure() error {
	if c.err != nil {
		return c.err
	}
	return errStream
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for len(c.buf) == 0 {
		if c.verified {
			return 0, io.EOF
		}
		if c.err != nil {
			return 0, errStream
		}
		ch, err := c.src.Recv()
		if err != nil {
			c.err = fmt.Errorf("dump stream: %w", err)
			if err == io.EOF {
				c.err = errors.New("the dump stream ended early")
			}
			return 0, errStream
		}
		if ch.GetEof() {
			if len(ch.GetData()) != 0 || ch.GetSha256() != hex.EncodeToString(c.h.Sum(nil)) {
				c.err = errors.New("the dump stream checksum does not match")
				return 0, errStream
			}
			c.verified = true
			return 0, io.EOF
		}
		if len(ch.GetData()) == 0 || len(ch.GetData()) > chunkLimit {
			c.err = errors.New("invalid dump stream chunk")
			return 0, errStream
		}
		c.buf = ch.GetData()
		_, _ = c.h.Write(c.buf)
		c.n += int64(len(c.buf))
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

type countingWriter struct {
	w   io.Writer
	n   int64
	err error // the first write error (the client closed stdin)
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	if err != nil && c.err == nil {
		c.err = err
	}
	return n, err
}

// output turns client output into redacted lines for the panel (capped) and keeps the last
// stderr lines for the error message.
type output struct {
	mu     sync.Mutex
	logf   LogFunc
	lines  int
	tailB  []string
	stdout *redact.LineWriter
	stderr *redact.LineWriter
}

func newOutput(red *redact.Redactor, logf LogFunc) *output {
	o := &output{logf: logf}
	o.stdout = redact.NewLineWriter(red, func(l []byte) { o.line(false, l) })
	o.stderr = redact.NewLineWriter(red, func(l []byte) { o.line(true, l) })
	o.stdout.MaxLine, o.stderr.MaxLine = 4096, 4096
	return o
}

func (o *output) writer(stderr bool) io.Writer {
	if stderr {
		return o.stderr
	}
	return o.stdout
}

func (o *output) line(stderr bool, l []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if stderr {
		o.tailB = append(o.tailB, strings.TrimRight(string(l), "\r\n"))
		if len(o.tailB) > 8 {
			o.tailB = o.tailB[len(o.tailB)-8:]
		}
	}
	o.lines++
	if o.logf == nil {
		return
	}
	switch {
	case o.lines <= MaxLogLines:
		o.logf(stderr, l)
	case o.lines == MaxLogLines+1:
		o.logf(true, []byte("[berth] further client output is not shown\n"))
	}
}

func (o *output) flush() {
	o.stdout.Flush()
	o.stderr.Flush()
}

func (o *output) tail() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := strings.Join(o.tailB, "\n")
	if len(s) > 2000 {
		s = s[len(s)-2000:]
	}
	return s
}

// exitCode waits briefly for the exec to be reported finished.
func (r *Runner) exitCode(ctx context.Context, execID string) (int, error) {
	for range 100 {
		res, err := r.Docker.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			return 0, fmt.Errorf("inspect import client: %w", err)
		}
		if !res.Running {
			return res.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return 0, errors.New("the import client did not finish")
}

func (r *Runner) copyFile(ctx context.Context, containerID, path string, body []byte) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	name := path[strings.LastIndex(path, "/")+1:]
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := tw.Write(body); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	// Through exec, not the archive API: under gVisor a /tmp file copied in that way is not
	// visible inside the container (docker.ExecWriteTar).
	return docker.ExecWriteTar(ctx, r.Docker, containerID, path[:strings.LastIndex(path, "/")], &buf)
}

func (r *Runner) removeFile(ctx context.Context, containerID, path string) {
	ex, err := r.Docker.ExecCreate(ctx, containerID, client.ExecCreateOptions{Cmd: []string{"rm", "-f", "--", path}})
	if err != nil {
		return
	}
	_, _ = r.Docker.ExecStart(ctx, ex.ID, client.ExecStartOptions{})
}
