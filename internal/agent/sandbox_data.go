package agent

import (
	"context"
	"errors"
	"io"
	"sync"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agent/sandboxdata"
	"github.com/evumi/berth/internal/agentpb"
)

// SandboxStreamRuntime is optionally implemented by *docker.Runtime and *meshRuntime for
// direct streaming file upload/download and directory tar.gz sync (P2d).
type SandboxStreamRuntime interface {
	SandboxStreamReadFile(ctx context.Context, sandboxID, orgID, filePath string, archiveTarGz bool, maxBytes int64, dst io.Writer) (int64, error)
	SandboxStreamWriteFile(ctx context.Context, sandboxID, orgID, filePath string, mode int, archiveTarGz bool, maxBytes int64, src io.Reader) (int64, error)
}

var (
	_ SandboxStreamRuntime = (*docker.Runtime)(nil)
	_ SandboxStreamRuntime = (*meshRuntime)(nil)
)

// SandboxWatchRuntime is optionally implemented by *docker.Runtime and *meshRuntime for
// file watching (P2e).
type SandboxWatchRuntime interface {
	SandboxWatchFiles(ctx context.Context, sandboxID, orgID, dirPath string, debounce time.Duration, emit func(sandboxdata.WatchEvent) bool) error
}

// SandboxCodeRuntime is optionally implemented by *docker.Runtime and *meshRuntime for
// stateful code-interpreter execution (P2e).
type SandboxCodeRuntime interface {
	SandboxCodeOp(ctx context.Context, req *agentpb.SandboxCodeOp) (*agentpb.SandboxCodeResult, error)
}

type sandboxDataBackend struct {
	mgr *sandboxManager
}

func (b *sandboxDataBackend) Exec(ctx context.Context, req *agentpb.SandboxExecStart, emit func(*agentpb.SandboxExecOutput) bool) error {
	if b.mgr == nil || b.mgr.rt == nil {
		return errors.New("sandboxes are not available on this node")
	}
	return b.mgr.rt.SandboxExec(ctx, req, emit)
}

func (b *sandboxDataBackend) FileOp(ctx context.Context, req *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error) {
	return b.mgr.FileOp(ctx, req)
}

func (b *sandboxDataBackend) StreamReadFile(ctx context.Context, sandboxID, orgID, filePath string, archiveTarGz bool, maxBytes int64, dst io.Writer) (int64, error) {
	if b.mgr == nil || b.mgr.rt == nil {
		return 0, errors.New("sandboxes are not available on this node")
	}
	sr, ok := b.mgr.rt.(SandboxStreamRuntime)
	if !ok {
		return 0, sandboxdata.ErrUnsupported
	}
	release, err := b.mgr.transfers.acquire(ctx, orgID, sandboxID)
	if err != nil {
		return 0, err
	}
	defer release()
	return sr.SandboxStreamReadFile(ctx, sandboxID, orgID, filePath, archiveTarGz, maxBytes, dst)
}

func (b *sandboxDataBackend) StreamWriteFile(ctx context.Context, sandboxID, orgID, filePath string, mode int, archiveTarGz bool, maxBytes int64, src io.Reader) (int64, error) {
	if b.mgr == nil || b.mgr.rt == nil {
		return 0, errors.New("sandboxes are not available on this node")
	}
	sr, ok := b.mgr.rt.(SandboxStreamRuntime)
	if !ok {
		return 0, sandboxdata.ErrUnsupported
	}
	release, err := b.mgr.transfers.acquire(ctx, orgID, sandboxID)
	if err != nil {
		return 0, err
	}
	defer release()
	return sr.SandboxStreamWriteFile(ctx, sandboxID, orgID, filePath, mode, archiveTarGz, maxBytes, src)
}

func (b *sandboxDataBackend) Usage(ctx context.Context, req *agentpb.SandboxUsage) (*agentpb.SandboxUsageResult, error) {
	return b.mgr.Usage(ctx, req)
}

func (b *sandboxDataBackend) OpenPTY(ctx context.Context, sandboxID, orgID string, argv []string, cols, rows uint32) (sandboxdata.PTYSession, error) {
	if b.mgr == nil || b.mgr.rt == nil {
		return nil, errors.New("sandboxes are not available on this node")
	}
	req := &agentpb.ExecStart{
		SandboxId: sandboxID,
		OrgId:     orgID,
		Argv:      argv,
		Cols:      int32(cols),
		Rows:      int32(rows),
	}
	var handle *ExecHandle
	switch ex := b.mgr.rt.(type) {
	case Execer:
		var err error
		handle, err = ex.Exec(ctx, req)
		if err != nil {
			return nil, err
		}
	case interface {
		Exec(context.Context, *agentpb.ExecStart) (*docker.ExecProcess, error)
	}:
		p, err := ex.Exec(ctx, req)
		if err != nil {
			return nil, err
		}
		handle = &ExecHandle{Proc: p, Argv: p.Argv, Redact: p.Redact}
	default:
		return nil, sandboxdata.ErrUnsupported
	}
	return newSandboxPTYSession(handle), nil
}

func (b *sandboxDataBackend) ProcessOp(ctx context.Context, req *agentpb.SandboxProcessOp) (*agentpb.SandboxProcessResult, error) {
	if b.mgr == nil {
		return nil, sandboxdata.ErrUnsupported
	}
	return b.mgr.ProcessOp(ctx, req)
}

func (b *sandboxDataBackend) WatchFiles(ctx context.Context, sandboxID, orgID, dirPath string, debounce time.Duration, emit func(sandboxdata.WatchEvent) bool) error {
	if b.mgr == nil || b.mgr.rt == nil {
		return sandboxdata.ErrUnsupported
	}
	wr, ok := b.mgr.rt.(SandboxWatchRuntime)
	if !ok {
		return sandboxdata.ErrUnsupported
	}
	return wr.SandboxWatchFiles(ctx, sandboxID, orgID, dirPath, debounce, emit)
}

func (b *sandboxDataBackend) CodeOp(ctx context.Context, req *agentpb.SandboxCodeOp) (*agentpb.SandboxCodeResult, error) {
	if b.mgr == nil || b.mgr.rt == nil {
		return nil, sandboxdata.ErrUnsupported
	}
	cr, ok := b.mgr.rt.(SandboxCodeRuntime)
	if !ok {
		return nil, sandboxdata.ErrUnsupported
	}
	return cr.SandboxCodeOp(ctx, req)
}

// sandboxPTYSession wraps an ExecHandle with streaming secret redaction for direct data-plane PTYs.
type sandboxPTYSession struct {
	proc   ExecProc
	events chan sandboxdata.PTYEvent
	once   sync.Once
	done   chan struct{}
}

func newSandboxPTYSession(h *ExecHandle) *sandboxPTYSession {
	s := &sandboxPTYSession{
		proc:   h.Proc,
		events: make(chan sandboxdata.PTYEvent, 64),
		done:   make(chan struct{}),
	}
	shell := ""
	if len(h.Argv) > 0 {
		shell = h.Argv[0]
	}
	s.events <- sandboxdata.PTYEvent{Started: true, Shell: shell}
	red := redact.NewStream(redact.New(h.Redact))

	type readChunk struct {
		data []byte
		err  error
	}
	rawCh := make(chan readChunk, 16)
	go func() {
		defer close(rawCh)
		buf := make([]byte, 16<<10)
		for {
			n, err := h.Proc.Read(buf)
			var cp []byte
			if n > 0 {
				cp = append([]byte(nil), buf[:n]...)
			}
			select {
			case rawCh <- readChunk{data: cp, err: err}:
			case <-s.done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	go func() {
		defer close(s.events)
		const quietFlush = 30 * time.Millisecond
		var flushT *time.Timer
		var flushC <-chan time.Time
		stopFlush := func() {
			if flushT != nil {
				if !flushT.Stop() {
					select {
					case <-flushT.C:
					default:
					}
				}
				flushC = nil
			}
		}
		emitData := func(out []byte) bool {
			if len(out) == 0 {
				return true
			}
			cp := append([]byte(nil), out...)
			select {
			case s.events <- sandboxdata.PTYEvent{Data: cp}:
				return true
			case <-s.done:
				return false
			}
		}
		for {
			select {
			case <-s.done:
				stopFlush()
				return
			case <-flushC:
				flushC = nil
				if !emitData(red.Flush()) {
					return
				}
			case chunk, ok := <-rawCh:
				if !ok {
					stopFlush()
					_ = emitData(red.Flush())
					return
				}
				if len(chunk.data) > 0 {
					if !emitData(red.Write(chunk.data)) {
						stopFlush()
						return
					}
					if flushT == nil {
						flushT = time.NewTimer(quietFlush)
					} else {
						stopFlush()
						flushT.Reset(quietFlush)
					}
					flushC = flushT.C
				}
				if chunk.err != nil {
					stopFlush()
					_ = emitData(red.Flush())
					ecCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					code, _, _ := h.Proc.ExitCode(ecCtx)
					cancel()
					select {
					case s.events <- sandboxdata.PTYEvent{Exited: true, ExitCode: code}:
					case <-s.done:
					}
					return
				}
			}
		}
	}()
	return s
}

func (s *sandboxPTYSession) Events() <-chan sandboxdata.PTYEvent { return s.events }

func (s *sandboxPTYSession) Write(b []byte) error {
	_, err := s.proc.Write(b)
	return err
}

func (s *sandboxPTYSession) Resize(cols, rows uint32) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.proc.Resize(ctx, int32(cols), int32(rows))
}

func (s *sandboxPTYSession) Close() {
	s.once.Do(func() {
		close(s.done)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = s.proc.Signal(ctx, syscall.SIGHUP)
		_, _ = s.proc.Signal(ctx, syscall.SIGKILL)
		cancel()
		_ = s.proc.Close()
	})
}
