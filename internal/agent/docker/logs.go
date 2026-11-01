package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// DefaultTail is used when StreamLogs has neither tail nor since, so an unbounded history is
// never sent by accident.
const DefaultTail = 1000

// LogLine is one redacted line of container output (including its trailing '\n' when the
// container wrote one). Lines longer than 64 KiB arrive in several pieces.
type LogLine struct {
	InstanceID string
	At         time.Time
	Stderr     bool
	Data       []byte
}

// Logs streams a managed container's logs. Every line is redacted with the values in
// req.redact, the RunContainer.redact values seen by this agent, the values of the
// container's own non-system env variables (keys recorded in the berth.redact-env label) and
// the contents of its files (paths in the berth.files label), so redaction also holds after an
// agent restart.
func (r *Runtime) Logs(ctx context.Context, req *agentpb.StreamLogs, emit func(LogLine)) error {
	ins, found, err := r.inspectManaged(ctx, req.GetContainerId())
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("container %s not found", req.GetContainerId())
	}
	instance := ins.Config.Labels[LabelInstance]
	if req.GetInstanceId() != "" && req.GetInstanceId() != instance {
		return invalid("container does not belong to instance %s", req.GetInstanceId())
	}

	values := append([]string(nil), req.GetRedact()...)
	r.redactMu.Lock()
	values = append(values, r.redact[instance]...)
	r.redactMu.Unlock()
	values = append(values, envSecrets(ins.Config.Env, ins.Config.Labels[LabelRedactEnv])...)
	fv, err := r.fileSecrets(ctx, ins.ID, ins.Config.Labels[LabelFiles])
	if err != nil {
		return err
	}
	red := redact.New(append(values, fv...))

	opts := client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Timestamps: true, Follow: req.GetFollow(),
	}
	switch {
	case req.GetTail() > 0:
		opts.Tail = strconv.Itoa(int(req.GetTail()))
	case req.GetSinceUnix() > 0:
		opts.Tail = "all"
	default:
		opts.Tail = strconv.Itoa(DefaultTail)
	}
	if s := req.GetSinceUnix(); s > 0 {
		opts.Since = strconv.FormatInt(s, 10)
	}
	rc, err := r.cli.ContainerLogs(ctx, ins.ID, opts)
	if err != nil {
		return fmt.Errorf("container logs: %w", err)
	}
	defer rc.Close()

	stdout := newLogPipe(red, instance, false, emit)
	stderr := newLogPipe(red, instance, true, emit)
	if ins.Config.Tty {
		_, err = io.Copy(stdout, rc)
	} else {
		_, err = stdcopy.StdCopy(stdout, stderr, rc)
	}
	stdout.flush()
	stderr.flush()
	if err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("container logs: %w", err)
	}
	return nil
}

// envSecrets returns the values of the env keys listed in the redact-env label.
func envSecrets(env []string, keysLabel string) []string {
	if keysLabel == "" {
		return nil
	}
	keys := map[string]bool{}
	for _, k := range strings.Split(keysLabel, ",") {
		keys[k] = true
	}
	var out []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		// Recheck old labels too, so an agent restart applies the current policy.
		if ok && keys[k] && !core.PublicLogVariable(k, v) {
			out = append(out, v)
		}
	}
	return out
}

// logPipe strips Docker's per-line RFC 3339 timestamp, then line-buffers and redacts.
type logPipe struct {
	lw      *redact.LineWriter
	atStart bool
	hdr     []byte
	at      time.Time
}

func newLogPipe(red *redact.Redactor, instance string, stderr bool, emit func(LogLine)) *logPipe {
	p := &logPipe{atStart: true}
	p.lw = redact.NewLineWriter(red, func(line []byte) {
		at := p.at
		if at.IsZero() {
			at = time.Now()
		}
		emit(LogLine{InstanceID: instance, At: at, Stderr: stderr, Data: line})
	})
	return p
}

const maxTimestampLen = 40

func (p *logPipe) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		if p.atStart {
			i := bytes.IndexByte(b, ' ')
			if i < 0 && len(p.hdr)+len(b) <= maxTimestampLen {
				p.hdr = append(p.hdr, b...)
				return n, nil
			}
			if i < 0 || len(p.hdr)+i > maxTimestampLen {
				// not a timestamp header: pass through unchanged
				_, _ = p.lw.Write(p.hdr)
				p.hdr = p.hdr[:0]
				p.atStart = false
				continue
			}
			p.hdr = append(p.hdr, b[:i]...)
			if t, err := time.Parse(time.RFC3339Nano, string(p.hdr)); err == nil {
				p.at = t
			} else {
				_, _ = p.lw.Write(append(p.hdr, ' '))
			}
			p.hdr = p.hdr[:0]
			p.atStart = false
			b = b[i+1:]
			continue
		}
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			_, _ = p.lw.Write(b)
			return n, nil
		}
		_, _ = p.lw.Write(b[:i+1])
		b = b[i+1:]
		p.atStart = true
	}
	return n, nil
}

func (p *logPipe) flush() {
	if len(p.hdr) > 0 {
		_, _ = p.lw.Write(p.hdr)
		p.hdr = nil
	}
	p.lw.Flush()
}
