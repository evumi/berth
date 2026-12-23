package docker

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/client"
)

// lateScripted reports each exec as running, with code 0, for its first inspections.
type lateScripted struct {
	*scriptedExec
	running int
}

func (l *lateScripted) ExecInspect(ctx context.Context, id string, o client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if l.running > 0 {
		l.running--
		return client.ExecInspectResult{Running: true}, nil
	}
	return l.scriptedExec.ExecInspect(ctx, id, o)
}

// The engine can report a command as running for a moment after its output ended: a tar that
// failed must not read as a snapshot or a restore that worked.
func TestSnapshotTarExecsWaitForTheExitCode(t *testing.T) {
	late := func(code int) *lateScripted {
		return &lateScripted{scriptedExec: &scriptedExec{t: t, steps: []scriptedStep{{code: code}}}, running: 3}
	}
	argv := []string{"tar", "-cz", "-f", "-", "-C", SandboxHomeDir, "."}
	if err := execTarStreamOut(context.Background(), late(2), "c1", SandboxUser, argv, io.Discard); err == nil {
		t.Error("stream out: a failed tar read as a success")
	}
	if err := execTarStreamOut(context.Background(), late(127), "c1", SandboxUser, argv, io.Discard); !errors.Is(err, ErrSandboxUtilityMissing) {
		t.Errorf("stream out: a missing tar read as %v", err)
	}
	if err := execTarStreamOut(context.Background(), late(0), "c1", SandboxUser, argv, io.Discard); err != nil {
		t.Errorf("stream out: %v", err)
	}
	var done atomic.Bool
	if code, err := execTarExtract(context.Background(), late(2), "c1", SandboxUser, "/home/user", bytes.NewReader(nil), &done); err != nil || code != 2 {
		t.Errorf("extract: code %d, err %v; want 2 from the finished command", code, err)
	}
}
