package build

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
)

const buildQuietInterval = 15 * time.Second

// A stage announces work before it blocks. Heartbeats describe waiting, never an invented
// percentage, and only appear while the underlying operation has no visible output.
func runStage(ctx context.Context, out *lineWriter, name string, fn func() error) error {
	return runStageEvery(ctx, out, name, buildQuietInterval, fn)
}

func runStageEvery(ctx context.Context, out *lineWriter, name string, interval time.Duration, fn func() error) error {
	started := time.Now()
	out.Line("==> " + name)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case now := <-t.C:
				out.idleLine(now, interval, fmt.Sprintf("... %s: still running (%s elapsed; waiting for output)", name, elapsed(now.Sub(started))))
			}
		}
	}()
	err := fn()
	close(stop)
	<-stopped // no heartbeat from this stage can appear in the next one
	duration := elapsed(time.Since(started))
	if err != nil {
		return fmt.Errorf("%s failed after %s: %w", name, duration, err)
	}
	out.Line(fmt.Sprintf("==> %s completed in %s", name, duration))
	return nil
}

func elapsed(d time.Duration) time.Duration {
	if d < time.Second {
		return d.Round(10 * time.Millisecond)
	}
	if d < time.Minute {
		return d.Round(100 * time.Millisecond)
	}
	return d.Round(time.Second)
}

// waitNotice owns only its ticker goroutine; stop waits for it before the caller returns.
func waitNotice(ctx context.Context, out *lineWriter, label string, interval time.Duration) func() {
	started := time.Now()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			case now := <-ticker.C:
				out.idleLine(now, interval, fmt.Sprintf("... %s (%s elapsed)", label, elapsed(now.Sub(started))))
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop) }); <-done }
}

// Git emits carriage-return progress on its sideband stderr even without a terminal. Give
// that stream its own redaction buffer, then rate-limit percentage updates to one per second.
// Stage/heartbeat lines must never be inserted into a partly received credential.
type gitProgress struct {
	mu      sync.Mutex
	lines   *lineWriter
	out     *lineWriter
	now     func() time.Time
	last    time.Time
	pending string
	stage   string
}

func newGitProgress(out *lineWriter) *gitProgress {
	p := &gitProgress{out: out, now: time.Now}
	p.lines = newLineWriter(out.redact, func(b []byte) {
		for line := range strings.SplitSeq(string(b), "\n") {
			// Normalize controls, then redact again before truncation: a remote can insert
			// controls inside a token that only becomes contiguous after normalization.
			line = boundedPrintableProgress(string(out.redact.Redact([]byte(printableProgress(line)))))
			if line == "" {
				continue
			}
			now := p.now()
			stage := progressStage(line)
			if stage != p.stage {
				p.flushPending()
				p.last = time.Time{}
				p.stage = stage
			}
			final := strings.HasSuffix(strings.ToLower(line), "done.") || strings.HasSuffix(strings.ToLower(line), "done")
			if strings.Contains(line, "%") && strings.Contains(line, "(") {
				if !final && !p.last.IsZero() && now.Sub(p.last) < time.Second {
					p.pending = line
					continue
				}
				p.pending = ""
				p.last = now
			} else {
				p.flushPending()
			}
			out.Line("git: " + line)
		}
	})
	return p
}

func progressStage(line string) string {
	if before, _, ok := strings.Cut(line, "%"); ok {
		if j := strings.LastIndex(before, ":"); j >= 0 {
			return line[:j]
		}
	}
	return ""
}

func printableProgress(line string) string {
	var b strings.Builder
	for _, r := range line {
		if !unicode.IsPrint(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// Called after normalization and redaction so no truncated secret prefix can escape.
func boundedPrintableProgress(line string) string {
	var b strings.Builder
	for _, r := range line {
		if b.Len()+len(string(r)) > 1024 {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (p *gitProgress) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = p.lines.Write(bytes.ReplaceAll(b, []byte{'\r'}, []byte{'\n'}))
	return len(b), nil
}

func (p *gitProgress) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lines.Flush()
	p.flushPending()
}

func (p *gitProgress) flushPending() {
	if p.pending != "" {
		p.out.Line("git: " + p.pending)
		p.pending = ""
	}
}

type downloadProgress struct {
	out       *lineWriter
	current   int64
	total     int64
	last      time.Time
	lastBytes int64
	started   time.Time
	now       func() time.Time
}

func (p *downloadProgress) Write(b []byte) (int, error) {
	p.current += int64(len(b))
	now := p.time()
	if p.started.IsZero() {
		p.started, p.last = now, now
	}
	if now.Sub(p.last) >= 5*time.Second {
		p.report()
	}
	return len(b), nil
}

func (p *downloadProgress) report() {
	now := p.time()
	seconds := now.Sub(p.last).Seconds()
	rate := float64(0)
	if !p.last.IsZero() && seconds > 0 {
		rate = float64(p.current-p.lastBytes) / 1024 / seconds
	}
	p.last, p.lastBytes = now, p.current
	if p.total > 0 {
		p.out.Line(fmt.Sprintf("mise: downloaded %.1f / %.1f MiB (%.1f KiB/s)", float64(p.current)/(1<<20), float64(p.total)/(1<<20), rate))
	} else {
		p.out.Line(fmt.Sprintf("mise: downloaded %.1f MiB (%.1f KiB/s)", float64(p.current)/(1<<20), rate))
	}
}

func (p *downloadProgress) time() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}
