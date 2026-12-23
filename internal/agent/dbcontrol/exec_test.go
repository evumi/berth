package dbcontrol

import (
	"bufio"
	"context"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// fakeEngine answers every exec like the container engine does: the output stream first, then
// the exit code, which it reports as "running, code 0" for the first lateFor inspections.
type fakeEngine struct {
	mu        sync.Mutex
	out       string
	firstOnly bool // only the first command prints out
	code      int
	lateFor   int
	created   []client.ExecCreateOptions
}

func (f *fakeEngine) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, o)
	return client.ExecCreateResult{ID: "ex1"}, nil
}

func (f *fakeEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	f.mu.Lock()
	out := f.out
	if f.firstOnly {
		f.out = ""
	}
	f.mu.Unlock()
	mine, theirs := net.Pipe()
	go func() {
		defer theirs.Close()
		if out != "" {
			h := []byte{1, 0, 0, 0, 0, 0, 0, 0}
			binary.BigEndian.PutUint32(h[4:], uint32(len(out)))
			_, _ = theirs.Write(append(h, out...))
		}
	}()
	var res client.ExecAttachResult
	res.Conn, res.Reader = mine, bufio.NewReader(mine)
	return res, nil
}

func (f *fakeEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lateFor > 0 {
		f.lateFor--
		return client.ExecInspectResult{Running: true}, nil
	}
	return client.ExecInspectResult{ExitCode: f.code}, nil
}

func TestExecWaitsForTheExitCode(t *testing.T) {
	// The engine closes the output and records the code a moment later: until then it says
	// "running, code 0", which the command's failure must not be mistaken for.
	for _, tc := range []struct {
		name    string
		code    int
		wantErr string
	}{
		{"failed", 1, "client exited with status 1"},
		{"timed out", 137, "timed out"},
		{"succeeded", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{api: &fakeEngine{out: "x\n", code: tc.code, lateFor: 3}}
			out, err := r.exec(context.Background(), "c1", step{argv: []string{"true"}, timeout: time.Second, fileOp: true})
			if tc.wantErr == "" {
				if err != nil || string(out) != "x\n" {
					t.Fatalf("out %q, err %v", out, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
