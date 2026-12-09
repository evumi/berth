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

	strict := append([]string(nil), req.GetRedact()...)
	r.redactMu.Lock()
	strict = append(strict, r.redact[instance]...)
	r.redactMu.Unlock()
	fv, err := r.fileSecrets(ctx, ins.ID, ins.Config.Labels[LabelFiles])
	if err != nil {
		return err
	}
	strict = append(strict, fv...)
	envVals := envSecrets(ins.Config.Env, ins.Config.Labels[LabelRedactEnv])
	red := containerRedactor(strict, envVals, ins.Config.Env)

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

	newPipe := newFramedLogPipe
	if ins.Config.Tty {
		newPipe = newLogPipe
	}
	stdout := newPipe(red, instance, false, emit)
	stderr := newPipe(red, instance, true, emit)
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

// splitContainerSecrets splits a container's secret values into strict (substring-matched)
// and tokenOnly (whole-token-matched plain form, core.SplitLogValues). Non-env secrets (strict)
// are kept strictly separate from SplitLogValues so they are never downgraded even if their
// value happens to coincide with a short non-secret env variable.
func splitContainerSecrets(strict, envVals, env []string) (allStrict, tokenOnly []string) {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	envStrict, tokenOnly := core.SplitLogValues(envVals, m)
	allStrict = make([]string, 0, len(strict)+len(envStrict))
	allStrict = append(allStrict, strict...)
	allStrict = append(allStrict, envStrict...)
	return allStrict, tokenOnly
}

// containerRedactor matches strict secrets by substring and short non-secret-named env values
// by whole token (core.SplitLogValues).
func containerRedactor(strict, envVals, env []string) *redact.Redactor {
	return redact.NewSplit(splitContainerSecrets(strict, envVals, env))
}

// envSecrets returns the values of the env keys listed in the redact-env label.
func envSecrets(env []string, keysLabel string) []string {
	if keysLabel == "" {
		return nil
	}
	keys := map[string]bool{}
	for k := range strings.SplitSeq(keysLabel, ",") {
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

// logPipe strips Docker's per-entry RFC 3339 timestamp, then line-buffers and redacts.
//
// The daemon's log copier stores a line longer than partialSize as several entries, and with
// Timestamps every entry gets a timestamp, continuations included. Continuation timestamps are
// stripped too, so the line is whole again before redaction and a value across a split matches.
type logPipe struct {
	lw *redact.LineWriter
	// framed: every Write is one entry (one stdcopy frame) and so starts with a header.
	// Otherwise (TTY, a raw stream) an unfinished entry ends after partialSize payload bytes.
	framed  bool
	atStart bool
	run     int // payload bytes of the current entry (unframed)
	hdr     []byte
	at      time.Time
}

// partialSize is the daemon log copier's buffer (daemon/logger/copier.go): a line without a
// newline is logged in entries of this many bytes.
const partialSize = 16 << 10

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

// newFramedLogPipe is a logPipe for stdcopy.StdCopy, which writes one frame per Write.
func newFramedLogPipe(red *redact.Redactor, instance string, stderr bool, emit func(LogLine)) *logPipe {
	p := newLogPipe(red, instance, stderr, emit)
	p.framed = true
	return p
}

const maxTimestampLen = 40

func (p *logPipe) Write(b []byte) (int, error) {
	n := len(b)
	if p.framed && len(p.hdr) == 0 {
		p.atStart = true
	}
	for len(b) > 0 {
		if p.atStart {
			i := bytes.IndexByte(b, ' ')
			if i < 0 && len(p.hdr)+len(b) <= maxTimestampLen {
				p.hdr = append(p.hdr, b...)
				return n, nil
			}
			p.atStart = false
			if i >= 0 && len(p.hdr)+i <= maxTimestampLen {
				hdr := append(p.hdr, b[:i]...)
				if t, err := time.Parse(time.RFC3339Nano, string(hdr)); err == nil {
					p.at = t
					p.hdr = hdr[:0]
					b = b[i+1:]
					continue
				}
			}
			// not a timestamp header: it is payload, passed through unchanged
			if len(p.hdr) > 0 {
				b = append(p.hdr, b...)
				p.hdr = nil
			}
			continue
		}
		i := bytes.IndexByte(b, '\n')
		end := len(b)
		if i >= 0 {
			end = i + 1
		}
		if room := partialSize - p.run; !p.framed && (i < 0 && len(b) >= room || i >= room) {
			// a full entry: a newline right after it still comes in an entry of its own
			end = room
		}
		_, _ = p.lw.Write(b[:end])
		b = b[end:]
		switch {
		case i >= 0 && end == i+1:
			p.run, p.atStart = 0, true
		case !p.framed:
			if p.run += end; p.run == partialSize {
				p.run, p.atStart = 0, true
			}
		}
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
