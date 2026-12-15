package redact

import "bytes"

// DefaultMaxLine bounds how much a LineWriter buffers while waiting for a newline.
const DefaultMaxLine = 64 << 10

// lineWriterSlabSize batches immutable unredacted lines into a single backing slice so
// callers that retain emitted slices (e.g. async gRPC send queues) never race with reuse.
const lineWriterSlabSize = 16 << 10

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

func (w *LineWriter) appendBytes(p []byte) {
	if len(w.buf)+len(p) > cap(w.buf) {
		need := len(w.buf) + len(p)
		alloc := need
		if alloc < lineWriterSlabSize {
			alloc = lineWriterSlabSize
		}
		nb := make([]byte, len(w.buf), alloc)
		copy(nb, w.buf)
		w.buf = nb
	}
	w.buf = append(w.buf, p...)
}

func (w *LineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.appendBytes(p)
			w.spill()
			break
		}
		w.appendBytes(p[:i+1])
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
	keep := max(w.R.MaxLen()-1, 0)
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
			rem := copy(w.buf, w.buf[cut:])
			w.buf = w.buf[:rem]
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
		rem := copy(w.buf, w.buf[cut:])
		w.buf = w.buf[:rem]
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
	n := len(w.buf)
	sp := w.spans()
	w.forced = max(0, w.forced-n)
	if len(sp) == 0 {
		// Hand out an exclusive sub-slice and advance past it so retained slices stay immutable
		// while the remaining slab capacity serves subsequent lines without per-line allocations.
		line := w.buf[:n:n]
		if cap(w.buf)-n > 0 && cap(w.buf) <= DefaultMaxLine {
			w.buf = w.buf[n:n]
		} else {
			w.buf = nil
		}
		w.Emit(line)
		return
	}
	out := apply(w.buf, sp)
	if cap(w.buf) <= DefaultMaxLine {
		w.buf = w.buf[:0]
	} else {
		w.buf = nil
	}
	w.Emit(out)
}

// Flush emits any buffered partial line.
func (w *LineWriter) Flush() {
	if len(w.buf) > 0 {
		w.emitAll()
	}
}
