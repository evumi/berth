package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// transferRuntime reads uploads to their end and answers file operations at once.
type transferRuntime struct{ SandboxRuntime }

func (transferRuntime) SandboxStreamWriteFile(_ context.Context, _, _, _ string, _ int, _ bool, _ int64, src io.Reader) (int64, error) {
	return io.Copy(io.Discard, src)
}

func (transferRuntime) SandboxStreamReadFile(context.Context, string, string, string, bool, int64, io.Writer) (int64, error) {
	return 0, nil
}

func (transferRuntime) SandboxFileOp(context.Context, *agentpb.SandboxFileOp) (*agentpb.SandboxFileResult, error) {
	return &agentpb.SandboxFileResult{}, nil
}

func newTransferManager() *sandboxManager {
	return &sandboxManager{rt: transferRuntime{},
		fileOps:   newOpLimiter(sandboxFileConcurrency, sandboxPerOrgFileOps, sandboxPerSandboxFileOps),
		transfers: newOpLimiter(sandboxTransferConcurrency, sandboxPerOrgTransfers, sandboxPerSandboxTransfers)}
}

// Eight stalled uploads of one organization used to hold every file slot of the node.
func TestStalledTransfersDoNotBlockTheNode(t *testing.T) {
	m := newTransferManager()
	b := &sandboxDataBackend{mgr: m}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	var bodies []*io.PipeWriter
	const uploads = 12 // six sandboxes, two uploads each: more than one organization may run
	for i := range uploads {
		r, w := io.Pipe()
		bodies = append(bodies, w)
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = b.StreamWriteFile(ctx, fmt.Sprintf("sbx_a%d", i/2), "org_a", "/home/user/x", 0, false, 1<<20, r)
		}()
	}
	for len(m.transfers.node) < sandboxPerOrgTransfers {
		if ctx.Err() != nil {
			t.Fatal("the uploads did not start")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if n := len(m.transfers.node); n != sandboxPerOrgTransfers {
		t.Fatalf("one organization holds %d of %d transfer slots", n, sandboxTransferConcurrency)
	}
	for _, op := range []*agentpb.SandboxFileOp{{SandboxId: "sbx_b", OrgId: "org_b", Op: "list"}, {SandboxId: "sbx_a0", OrgId: "org_a", Op: "list"}} {
		if _, err := m.FileOp(ctx, op); err != nil {
			t.Fatalf("file operation of %s: %v", op.OrgId, err)
		}
	}
	r, w := io.Pipe()
	go func() { _, _ = w.Write([]byte("x")); w.Close() }()
	if n, err := b.StreamWriteFile(ctx, "sbx_b", "org_b", "/home/user/x", 0, false, 1<<20, r); n != 1 || err != nil {
		t.Fatalf("another organization's upload: %d, %v", n, err)
	}
	for _, w := range bodies {
		w.Close()
	}
	for range uploads {
		<-done
	}
	if len(m.transfers.node) != 0 || len(m.transfers.keyed) != 0 || len(m.fileOps.keyed) != 0 {
		t.Fatalf("slots left: %d, %v, %v", len(m.transfers.node), m.transfers.keyed, m.fileOps.keyed)
	}
}

func TestOpLimiterLevels(t *testing.T) {
	short := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	l := newOpLimiter(4, 3, 2)
	var held []func()
	take := func(org, sandbox string, want error) {
		t.Helper()
		release, err := l.acquire(short(), org, sandbox)
		if !errors.Is(err, want) {
			t.Fatalf("%s/%s: %v, want %v", org, sandbox, err, want)
		}
		if err == nil {
			held = append(held, release)
		}
	}
	take("a", "a1", nil)
	take("a", "a1", nil)
	take("a", "a1", context.DeadlineExceeded) // two per sandbox
	take("a", "a2", nil)
	take("a", "a3", context.DeadlineExceeded) // three per organization
	take("b", "b1", nil)
	take("b", "b2", context.DeadlineExceeded) // four on the node
	held[0]()
	take("b", "b2", nil)
	for _, release := range held[1:] {
		release()
	}
	take("", "", nil) // old panels may leave ids out
	held[len(held)-1]()
	if len(l.keyed) != 0 || len(l.node) != 0 {
		t.Fatalf("left behind: %v, %d", l.keyed, len(l.node))
	}
}
