package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type cachedLogRedactor struct {
	gen       uint64
	fileLabel string
	sig       [32]byte
	strict    []string
	red       *redact.Redactor
}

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

	red, err := r.logRedactor(ctx, ins, instance, req.GetRedact())
	if err != nil {
		return err
	}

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

// pruneLogRedactors forgets the compiled redactors (which hold secret values) of containers that
// are gone, however they were removed. One still needed for a stopped container is rebuilt.
func (r *Runtime) pruneLogRedactors(running map[string]bool) {
	r.redactMu.Lock()
	defer r.redactMu.Unlock()
	maps.DeleteFunc(r.logRedactorCache, func(id string, _ cachedLogRedactor) bool { return !running[id] })
}

// logRedactor returns a cached immutable *redact.Redactor keyed by (containerID, redactGen)
// when possible, avoiding repeated secret splitting and Aho-Corasick DFA compilation on every
// StreamLogs call. When LabelFiles is set, files are still re-read so post-start key rotations
// are always reflected, while reusing the compiled DFA if the secret signature is unchanged.
func (r *Runtime) logRedactor(ctx context.Context, ins container.InspectResponse, instance string, reqRedact []string) (*redact.Redactor, error) {
	fileLabel := ins.Config.Labels[LabelFiles]
	r.redactMu.Lock()
	gen := r.redactGen
	if fileLabel == "" {
		if c, ok := r.logRedactorCache[ins.ID]; ok && c.gen == gen && c.fileLabel == "" && secretsSubset(reqRedact, c.strict) {
			r.redactMu.Unlock()
			return c.red, nil
		}
	}
	instRedact := append([]string(nil), r.redact[instance]...)
	r.redactMu.Unlock()

	fv, err := r.fileSecrets(ctx, ins.ID, fileLabel)
	if err != nil {
		return nil, err
	}
	baseStrict := make([]string, 0, len(instRedact)+len(fv))
	baseStrict = append(baseStrict, instRedact...)
	baseStrict = append(baseStrict, fv...)
	envVals := envSecrets(ins.Config.Env, ins.Config.Labels[LabelRedactEnv])

	// Check if reqRedact is already covered by baseStrict so we can reuse/populate the base cache.
	if len(reqRedact) == 0 || secretsSubset(reqRedact, baseStrict) {
		allStrict, tokenOnly := splitContainerSecrets(baseStrict, envVals, ins.Config.Env)
		sig := secretsSignaturePair(allStrict, tokenOnly)
		r.redactMu.Lock()
		if c, ok := r.logRedactorCache[ins.ID]; ok && c.gen == gen && c.fileLabel == fileLabel && c.sig == sig {
			r.redactMu.Unlock()
			return c.red, nil
		}
		r.redactMu.Unlock()

		red := redact.NewSplit(allStrict, tokenOnly)
		r.redactMu.Lock()
		if r.redactGen == gen {
			if r.logRedactorCache == nil {
				r.logRedactorCache = map[string]cachedLogRedactor{}
			}
			r.logRedactorCache[ins.ID] = cachedLogRedactor{
				gen:       gen,
				fileLabel: fileLabel,
				sig:       sig,
				strict:    allStrict,
				red:       red,
			}
		}
		r.redactMu.Unlock()
		return red, nil
	}

	strict := make([]string, 0, len(reqRedact)+len(baseStrict))
	strict = append(strict, reqRedact...)
	strict = append(strict, baseStrict...)
	return containerRedactor(strict, envVals, ins.Config.Env), nil
}

func secretsSignaturePair(a, b []string) [32]byte {
	combined := make([]string, 0, len(a)+1+len(b))
	combined = append(combined, a...)
	combined = append(combined, "\x00")
	combined = append(combined, b...)
	return secretsSignature(combined)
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
				if t, ok := parseRFC3339NanoBytes(hdr); ok {
					p.at = t
					p.hdr = hdr[:0]
					b = b[i+1:]
					continue
				}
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

// parseRFC3339NanoBytes is a zero-allocation fast path for standard Docker RFC 3339 UTC
// timestamps ("2026-11-12T02:47:37.808563613Z" or without fractional seconds). Non-UTC offsets
// and malformed inputs return ok=false so the caller falls back to time.Parse.
func parseRFC3339NanoBytes(b []byte) (time.Time, bool) {
	n := len(b)
	if n < 20 || n > 30 || b[4] != '-' || b[7] != '-' || b[10] != 'T' || b[13] != ':' || b[16] != ':' || b[n-1] != 'Z' {
		return time.Time{}, false
	}
	year, ok1 := parse2(b[0], b[1])
	year2, ok2 := parse2(b[2], b[3])
	mon, ok3 := parse2(b[5], b[6])
	day, ok4 := parse2(b[8], b[9])
	hour, ok5 := parse2(b[11], b[12])
	min, ok6 := parse2(b[14], b[15])
	sec, ok7 := parse2(b[17], b[18])
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7) {
		return time.Time{}, false
	}
	y := year*100 + year2
	if mon < 1 || mon > 12 || day < 1 || day > daysInMonth(y, mon) || hour > 23 || min > 59 || sec > 59 {
		return time.Time{}, false
	}
	nsec := 0
	if n > 20 {
		if b[19] != '.' || n == 21 {
			return time.Time{}, false
		}
		mult := 100_000_000
		for i := 20; i < n-1; i++ {
			c := b[i]
			if c < '0' || c > '9' {
				return time.Time{}, false
			}
			nsec += int(c-'0') * mult
			mult /= 10
		}
	}
	return time.Date(y, time.Month(mon), day, hour, min, sec, nsec, time.UTC), true
}

func parse2(a, b byte) (int, bool) {
	if a < '0' || a > '9' || b < '0' || b > '9' {
		return 0, false
	}
	return int(a-'0')*10 + int(b-'0'), true
}

func daysInMonth(year, mon int) int {
	switch mon {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			return 29
		}
		return 28
	default:
		return 31
	}
}
