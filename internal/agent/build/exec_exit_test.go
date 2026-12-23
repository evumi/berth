package build

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

// lateEngine closes the output at once and reports "running, code 0" for the first inspections
// before the real exit code, like the container engine.
type lateEngine struct {
	code, lateFor int
}

func (f *lateEngine) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	return client.ExecCreateResult{ID: "ex1"}, nil
}

func (f *lateEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	mine, theirs := net.Pipe()
	theirs.Close()
	var res client.ExecAttachResult
	res.Conn, res.Reader = mine, bufio.NewReader(mine)
	return res, nil
}

func (f *lateEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if f.lateFor > 0 {
		f.lateFor--
		return client.ExecInspectResult{Running: true}, nil
	}
	return client.ExecInspectResult{ExitCode: f.code}, nil
}

func TestExecSimpleWaitsForTheExitCode(t *testing.T) {
	err := execSimple(context.Background(), &lateEngine{code: 1, lateFor: 3}, "bk", []string{"mount"})
	if err == nil || !strings.Contains(err.Error(), "exit 1") {
		t.Fatalf("a failed command read as %v", err)
	}
	if err := execSimple(context.Background(), &lateEngine{lateFor: 3}, "bk", []string{"mount"}); err != nil {
		t.Fatal(err)
	}
}
