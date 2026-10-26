package redact

import "bytes"

// DefaultMaxLine bounds how much a LineWriter buffers while waiting for a newline.
const DefaultMaxLine = 64 << 10

// LineWriter buffers written bytes into lines so that a secret split across two Write calls is
// still redacted, and calls Emit with each redacted line (including its trailing '\n'). A line
// longer than MaxLine is emitted in pieces; the cut never falls inside a match and enough bytes
// are kept back that a secret straddling the cut is still caught.
//
// LineWriter is not safe for concurrent use.
type LineWriter struct {
	R       *Redactor
	Emit    func(line []byte)
	MaxLine int
	buf     []byte
	// forced is how many leading bytes of buf continue a match whose head was already emitted
	// masked; they stay masked even though the whole match is no longer visible in buf.
	forced int
}

// NewLineWriter returns a LineWriter with the default line limit.
func NewLineWriter(r *Redactor, emit func(line []byte)) *LineWriter {
	return &LineWriter{R: r, Emit: emit, MaxLine: DefaultMaxLine}
}

func (w *LineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.buf = append(w.buf, p...)
			w.spill()
			break
		}
		w.buf = append(w.buf, p[:i+1]...)
		p = p[i+1:]
		w.emitAll()
	}
	return n, nil
}

func (w *LineWriter) spill() {
	limit := w.MaxLine
	if limit <= 0 {
		limit = DefaultMaxLine
	}
	keep := w.R.MaxLen() - 1
	if keep < 0 {
		keep = 0
	}
	// with limit >= 2*maxLen, a single match starting at 0 always ends before the cut
	if limit < 2*(keep+1) {
		limit = 2 * (keep + 1)
	}
	for len(w.buf) > limit {
		cut := len(w.buf) - keep
		sp := w.spans()
		for _, s := range sp {
			if s.start < cut && cut < s.end {
				cut = s.start
			}
		}
		if cut == 0 {
			// The buffer is one run of overlapping matches. Cutting it anywhere else than
			// len-keep would let a secret that starts in the tail and ends in the next write
			// escape, so emit the head masked, keep the tail, and carry the run's remainder
			// in the tail as forced.
			cut = len(w.buf) - keep
			var head []span
			forced := 0
			for _, s := range sp {
				if s.start >= cut {
					break
				}
				if s.end > cut {
					forced = s.end - cut
					s.end = cut
				}
				head = append(head, s)
			}
			w.Emit(apply(w.buf[:cut], head))
			w.buf = append([]byte(nil), w.buf[cut:]...)
			w.forced = forced
			continue
		}
		var head []span
		for _, s := range sp {
			if s.end <= cut {
				head = append(head, s)
			}
		}
		w.Emit(apply(w.buf[:cut], head))
		w.buf = append([]byte(nil), w.buf[cut:]...)
		w.forced = max(0, w.forced-cut)
	}
}

// spans is R.spans(buf) merged with the forced prefix.
func (w *LineWriter) spans() []span {
	sp := w.R.spans(w.buf)
	if w.forced <= 0 {
		return sp
	}
	f := span{0, min(w.forced, len(w.buf))}
	for len(sp) > 0 && sp[0].start <= f.end {
		f.end = max(f.end, sp[0].end)
		sp = sp[1:]
	}
	return append([]span{f}, sp...)
}

// emitAll emits the whole buffer redacted and empties it.
func (w *LineWriter) emitAll() {
	sp := w.spans()
	if len(sp) == 0 {
		w.Emit(w.buf)
	} else {
		w.Emit(apply(w.buf, sp))
	}
	w.forced = max(0, w.forced-len(w.buf))
	w.buf = w.buf[:0:0]
}

// Flush emits any buffered partial line.
func (w *LineWriter) Flush() {
	if len(w.buf) > 0 {
		w.emitAll()
	}
}
