package dbimport

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// fakeDocker runs a pretend client: it reads stdin to the end, then writes stderr and exits
// with the code exit returns for that input.
type fakeDocker struct {
	t       *testing.T
	labels  map[string]string
	stderr  string
	exit    func(stdin []byte) int
	mu      sync.Mutex
	stdin   []byte
	done    chan struct{}
	code    int
	argv    []string
	env     []string
	copied  bool
	removed bool
	// linger keeps the client running after its input ends (pg_restore applying), until
	// end is closed (exit code lingerCode).
	linger     bool
	end        chan struct{}
	lingerCode int
	onStdin    func() // called once stdin was read to its end
}

func (f *fakeDocker) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{Container: container.InspectResponse{ID: "c1", Config: &container.Config{Labels: f.labels},
		State: &container.State{Running: true}}}, nil
}

func (f *fakeDocker) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	if len(o.Cmd) > 0 && o.Cmd[0] == "rm" {
		f.removed = true
		return client.ExecCreateResult{ID: "rm"}, nil
	}
	f.argv, f.env = o.Cmd, o.Env
	return client.ExecCreateResult{ID: "e1"}, nil
}

func (f *fakeDocker) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return client.ExecAttachResult{}, err
	}
	f.done = make(chan struct{})
	go func() {
		defer close(f.done)
		srv, err := ln.Accept()
		_ = ln.Close()
		if err != nil {
			return
		}
		defer srv.Close()
		in, _ := io.ReadAll(srv)
		f.mu.Lock()
		f.stdin = in
		f.code = f.exit(in)
		f.mu.Unlock()
		if f.onStdin != nil {
			f.onStdin()
		}
		if f.linger {
			<-f.end
			f.mu.Lock()
			f.code = f.lingerCode
			f.mu.Unlock()
		}
		if f.stderr != "" {
			// stdcopy framing: stream id, three zero bytes, big-endian length.
			hdr := []byte{byte(stdcopy.Stderr), 0, 0, 0, 0, 0, 0, byte(len(f.stderr))}
			_, _ = srv.Write(append(hdr, f.stderr...))
		}
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		return client.ExecAttachResult{}, err
	}
	return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(conn, "")}, nil
}

func (f *fakeDocker) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if f.linger {
		select {
		case <-f.done:
		default:
			return client.ExecInspectResult{Running: true}, nil
		}
	}
	<-f.done
	f.mu.Lock()
	defer f.mu.Unlock()
	return client.ExecInspectResult{Running: false, ExitCode: f.code}, nil
}

func (f *fakeDocker) ExecStart(context.Context, string, client.ExecStartOptions) (client.ExecStartResult, error) {
	return client.ExecStartResult{}, nil
}

func (f *fakeDocker) CopyToContainer(context.Context, string, client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	f.copied = true
	return client.CopyToContainerResult{}, nil
}

// fakeSource replays chunks, then an error or nothing.
type fakeSource struct {
	chunks []*agentpb.VolumeChunk
	err    error
}

func (s *fakeSource) Recv() (*agentpb.VolumeChunk, error) {
	if len(s.chunks) == 0 {
		if s.err != nil {
			return nil, s.err
		}
		return nil, io.EOF
	}
	c := s.chunks[0]
	s.chunks = s.chunks[1:]
	return c, nil
}

// stream cuts b into chunks and ends it with a verified eof chunk.
func stream(b []byte, size int) []*agentpb.VolumeChunk {
	var out []*agentpb.VolumeChunk
	for rest := b; len(rest) > 0; {
		n := min(size, len(rest))
		out = append(out, &agentpb.VolumeChunk{Data: rest[:n]})
		rest = rest[n:]
	}
	sum := sha256.Sum256(b)
	return append(out, &agentpb.VolumeChunk{Eof: true, Sha256: hex.EncodeToString(sum[:])})
}

func gz(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

func TestRun(t *testing.T) {
	dump := []byte(strings.Repeat("INSERT INTO t VALUES (1);\n", 5000))
	ok := func([]byte) int { return 0 }
	pg := func(comp string) *agentpb.RunImport {
		return &agentpb.RunImport{ContainerId: "c1", Kind: "postgres", Format: "pg_plain", Compression: comp, DbEnv: pgEnv()}
	}
	truncated := stream(dump, 4096)
	truncated = truncated[:len(truncated)-3]
	badSum := stream(dump, 4096)
	badSum[len(badSum)-1].Sha256 = strings.Repeat("0", 64)
	tests := []struct {
		name       string
		req        *agentpb.RunImport
		src        *fakeSource
		exit       func([]byte) int
		stderr     string
		labels     map[string]string
		wantStdin  []byte
		wantErr    string
		noCommit   bool
		wantAppled int64
	}{
		{name: "plain sql commits after the verified stream", req: pg("none"), src: &fakeSource{chunks: stream(dump, 7000)}, exit: ok,
			wantStdin: append(append([]byte("BEGIN;\n"), dump...), "\nCOMMIT;\n"...), wantAppled: int64(len(dump))},
		{name: "gzip is decompressed on the way", req: pg("gzip"), src: &fakeSource{chunks: stream(gz(dump), 1000)}, exit: ok,
			wantStdin: append(append([]byte("BEGIN;\n"), dump...), "\nCOMMIT;\n"...), wantAppled: int64(len(dump))},
		{name: "a stream cut short never commits", req: pg("none"), src: &fakeSource{chunks: truncated, err: errors.New("transport is closing")}, exit: ok,
			wantErr: "transport is closing", noCommit: true},
		{name: "a checksum mismatch never commits", req: pg("none"), src: &fakeSource{chunks: badSum}, exit: ok, wantErr: "checksum", noCommit: true},
		{name: "a stream without eof never commits", req: pg("none"), src: &fakeSource{chunks: truncated}, exit: ok, wantErr: "ended early", noCommit: true},
		{name: "corrupt gzip", req: pg("gzip"), src: &fakeSource{chunks: stream(append(gz(dump)[:200], 1, 2, 3), 64)}, exit: ok, wantErr: "", noCommit: true},
		{name: "client error is reported redacted", req: pg("none"), src: &fakeSource{chunks: stream(dump, 7000)},
			exit: func([]byte) int { return 3 }, stderr: "ERROR: password authentication failed: " + secret + "\n",
			wantErr: "psql exited with code 3: ERROR: password authentication failed: ***"},
		{name: "mysql output", req: &agentpb.RunImport{ContainerId: "c1", Kind: "mysql", Format: "mysql_sql", DbEnv: myEnv()},
			src: &fakeSource{chunks: stream(dump, 7000)}, exit: ok, wantStdin: dump, wantAppled: int64(len(dump))},
		{name: "unmanaged container", req: pg("none"), src: &fakeSource{}, exit: ok, labels: map[string]string{}, wantErr: "not managed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			labels := tc.labels
			if labels == nil {
				labels = map[string]string{LabelInstance: "inst_1"}
			}
			fd := &fakeDocker{t: t, labels: labels, exit: tc.exit, stderr: tc.stderr}
			var logs []string
			var lmu sync.Mutex
			r := &Runner{Docker: fd}
			res, err := r.Run(context.Background(), tc.req, func(context.Context) (Source, error) { return tc.src, nil },
				func(stderr bool, line []byte) { lmu.Lock(); logs = append(logs, string(line)); lmu.Unlock() })
			if tc.wantErr != "" || tc.noCommit {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("secret in error: %v", err)
				}
				if tc.noCommit {
					if fd.done != nil {
						<-fd.done
					}
					if bytes.Contains(fd.stdin, []byte("COMMIT;")) {
						t.Fatal("a failed stream reached COMMIT")
					}
				}
				for _, l := range logs {
					if strings.Contains(l, secret) {
						t.Fatalf("secret in log line %q", l)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			<-fd.done
			if !bytes.Equal(fd.stdin, tc.wantStdin) {
				t.Fatalf("stdin = %d bytes, want %d", len(fd.stdin), len(tc.wantStdin))
			}
			if res.GetAppliedBytes() != tc.wantAppled || res.GetReceivedBytes() == 0 || len(res.GetSha256()) != 64 {
				t.Fatalf("result = %+v", res)
			}
			for _, e := range fd.env {
				if strings.HasPrefix(e, "PGPASSWORD=") || strings.HasPrefix(e, "MYSQL_PWD=") {
					return
				}
			}
			t.Fatalf("credentials not in exec env: %v", fd.env)
		})
	}
}

func TestOutputCap(t *testing.T) {
	var n int
	o := newOutput(nil, func(bool, []byte) { n++ })
	for range MaxLogLines + 50 {
		o.line(false, []byte("x\n"))
	}
	if n != MaxLogLines+1 {
		t.Fatalf("emitted %d lines", n)
	}
}

// blockingSource replays chunks, then blocks until stop ends (a FetchImport stream that the
// stop cancels).
type blockingSource struct {
	chunks []*agentpb.VolumeChunk
	stop   context.Context
	served chan struct{}
}

func (s *blockingSource) Recv() (*agentpb.VolumeChunk, error) {
	if len(s.chunks) == 0 {
		close(s.served)
		<-s.stop.Done()
		return nil, s.stop.Err()
	}
	c := s.chunks[0]
	s.chunks = s.chunks[1:]
	return c, nil
}

func TestStop(t *testing.T) {
	oldKilled, oldUnkilled := killedWait, unkilledWait
	killedWait, unkilledWait = 2*time.Second, 300*time.Millisecond
	defer func() { killedWait, unkilledWait = oldKilled, oldUnkilled }()
	dump := []byte("CREATE TABLE t (id int);\n")
	req := func(format string) *agentpb.RunImport {
		return &agentpb.RunImport{ContainerId: "c1", Kind: "postgres", Format: format, DbEnv: map[string]string{"PGUSER": "app", "PGPASSWORD": "pw-123456", "PGDATABASE": "app"}}
	}
	for _, tc := range []struct {
		name     string
		format   string
		midFeed  bool // stop while the dump is still streaming
		killErr  error
		endsWith int  // exit code when the client ends on its own (kill failed)
		never    bool // the client never ends
		want     error
	}{
		{name: "killed after the whole dump", format: "pg_custom", want: ErrCanceled},
		{name: "stopped while streaming", format: "pg_plain", midFeed: true, want: ErrCanceled},
		{name: "unkillable client finishes the import", format: "pg_custom", killErr: errors.New("gVisor"), endsWith: 0, want: nil},
		{name: "unkillable client fails", format: "pg_custom", killErr: errors.New("gVisor"), endsWith: 1, want: ErrCanceled},
		{name: "unkillable client keeps running", format: "pg_custom", killErr: errors.New("gVisor"), never: true, want: ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := &fakeDocker{t: t, labels: map[string]string{LabelInstance: "i"}, exit: func([]byte) int { return 0 }, linger: !tc.midFeed, end: make(chan struct{}), lingerCode: tc.endsWith}
			var killed atomic.Int32
			r := &Runner{Docker: f, Kill: func(context.Context, string, string) error {
				killed.Add(1)
				if tc.killErr != nil {
					if !tc.never {
						go func() { time.Sleep(20 * time.Millisecond); close(f.end) }()
					}
					return tc.killErr
				}
				f.lingerCode = 137
				close(f.end)
				return nil
			}}
			var src Source
			if tc.midFeed {
				bs := &blockingSource{chunks: stream(dump, 8)[:2], stop: stop, served: make(chan struct{})}
				go func() { <-bs.served; cancel() }()
				src = bs
			} else {
				src = &fakeSource{chunks: stream(dump, 8)}
				f.onStdin = cancel
			}
			res, err := r.Run(stop, req(tc.format), func(context.Context) (Source, error) { return src, nil }, nil)
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if killed.Load() != 1 {
				t.Fatalf("kill called %d times", killed.Load())
			}
			if res == nil {
				t.Fatal("no result")
			}
			if tc.midFeed && bytes.Contains(f.stdin, []byte("COMMIT")) {
				t.Fatalf("a stopped plain import was committed: %q", f.stdin)
			}
			if tc.never {
				close(f.end)
			}
		})
	}
	// Stopped before it started: nothing runs.
	stop, cancel := context.WithCancel(context.Background())
	cancel()
	f := &fakeDocker{t: t, labels: map[string]string{LabelInstance: "i"}, exit: func([]byte) int { return 0 }}
	if _, err := (&Runner{Docker: f}).Run(stop, req("pg_plain"), func(context.Context) (Source, error) { return &fakeSource{}, nil }, nil); !errors.Is(err, ErrCanceled) || f.argv != nil {
		t.Fatalf("stopped before start: %v, argv %v", err, f.argv)
	}
}
