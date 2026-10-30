package build

import (
	"bytes"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/redact"
)

// Redactor removes secret values from log output (Config.NewRedactor can replace the default).
type Redactor interface {
	Redact([]byte) []byte
}

// NewRedactor returns the agent redactor (internal/agent/redact): every value of at least
// redact.MinLen bytes and its base64, query- and path-escaped forms become "***", as does each
// line of a multi-line value (redact.Lines), and overlapping matches are merged so no part of
// either secret survives.
func NewRedactor(values []string) Redactor {
	return redact.New(values)
}

// lineWriter buffers output into whole lines so a secret is never split across two chunks
// before redaction, then hands each redacted batch of lines to emit.
type lineWriter struct {
	mu         sync.Mutex
	buf        []byte
	redact     Redactor
	emit       func([]byte)
	lastOutput time.Time
	// lw is used with the agent redactor: it cuts long lines without splitting a secret.
	lw *redact.LineWriter
}

// maxLine bounds memory for output without newlines (progress bars, minified dumps).
const maxLine = 64 << 10

func newLineWriter(r Redactor, emit func([]byte)) *lineWriter {
	w := &lineWriter{redact: r, emit: emit}
	if ar, ok := r.(*redact.Redactor); ok {
		// Lines of one Write are batched into one emit, as without lw.
		w.lw = &redact.LineWriter{R: ar, MaxLine: maxLine, Emit: func(b []byte) { w.buf = append(w.buf, b...) }}
	}
	return w
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lw != nil {
		_, _ = w.lw.Write(p)
		w.emitPending()
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	if i := bytes.LastIndexByte(w.buf, '\n'); i >= 0 {
		w.flushLocked(i + 1)
	}
	if len(w.buf) > maxLine {
		w.flushLocked(len(w.buf))
	}
	return len(p), nil
}

func (w *lineWriter) Line(s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.emitLocked(w.redact.Redact([]byte(s + "\n")))
}

func (w *lineWriter) idleLine(now time.Time, interval time.Duration, s string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if now.Sub(w.lastOutput) >= interval {
		w.emitLocked(w.redact.Redact([]byte(s + "\n")))
	}
}

func (w *lineWriter) emitLocked(chunk []byte) {
	w.lastOutput = time.Now()
	if w.emit != nil {
		w.emit(chunk)
	}
}

func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lw != nil {
		w.lw.Flush()
		w.emitPending()
		return
	}
	if len(w.buf) > 0 {
		w.flushLocked(len(w.buf))
	}
}

// emitPending hands the lines lw has already redacted (in buf) to emit.
func (w *lineWriter) emitPending() {
	if len(w.buf) == 0 {
		return
	}
	chunk := w.buf
	w.buf = nil
	w.emitLocked(chunk)
}

func (w *lineWriter) flushLocked(n int) {
	chunk := make([]byte, n)
	copy(chunk, w.buf[:n])
	w.buf = append(w.buf[:0], w.buf[n:]...)
	w.emitLocked(w.redact.Redact(chunk))
}
