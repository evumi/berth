package dbbrowse

import (
	"bufio"
	"context"
	"net"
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

func TestExecWaitsForTheExitCode(t *testing.T) {
	for _, tc := range []struct {
		code    int
		wantErr bool
	}{{1, true}, {0, false}} {
		r := &Runner{api: &lateEngine{code: tc.code, lateFor: 3}}
		_, err := r.exec(context.Background(), "c1", []string{"psql"}, nil)
		if (err != nil) != tc.wantErr {
			t.Errorf("exit code %d: err = %v, want error %v", tc.code, err, tc.wantErr)
		}
	}
}
