package redact

// Stream redacts interactive output (a terminal), where waiting for a newline as LineWriter does
// would hide prompts. Write returns at once everything that can no longer become part of a
// match and keeps back only the tail that is still a prefix of some pattern; Flush releases that
// tail. Callers flush after a short quiet period, so a secret the program prints in two parts
// with a pause in between can escape: redaction of a terminal is best effort.
//
// Stream holds back at most MaxLen()-1 bytes. A run of matches longer than that (a value
// printed again and again) is emitted masked as far as it is complete, and its remainder in the
// held tail stays masked (forced), so no fragment of a value is emitted in plaintext.
//
// Stream is not safe for concurrent use.
type Stream struct {
	R    *Redactor
	held []byte
	// forced is how many leading bytes of held continue a run whose head was already emitted
	// as "***"; they are masked without another "***".
	forced int
	// cont: the output so far ends with "***", so a match at the start of held extends it, as
	// Redact merges adjacent matches.
	cont bool
	// prev is the last byte emitted before held (-1: none), the left context of token matches.
	prev int
}

// NewStream returns a Stream for r (nil r: nothing is redacted or held).
func NewStream(r *Redactor) *Stream { return &Stream{R: r, prev: -1} }

// Write returns the redacted bytes that are safe to emit now (possibly empty). The result does
// not alias p.
func (s *Stream) Write(p []byte) []byte {
	buf := append(s.held, p...)
	s.held = nil
	if s.R.Empty() {
		return buf
	}
	sp, st := s.R.scan(buf, s.prev)
	sp = withForced(sp, s.forced, len(buf))
	cut := len(buf) - int(s.R.depth[st])
	// Never cut inside a match: keep the whole match back.
	for _, x := range sp {
		if x.start < cut && cut < x.end {
			cut = x.start
			break
		}
	}
	// A future match ends after len(buf), so it starts at or after len(buf)-keep: bytes before
	// that are final. Holding more would grow without bound under a run of matches.
	keep := s.R.MaxLen() - 1
	var head []span
	forced := 0
	if lim := len(buf) - keep; cut < lim {
		cut = lim
		for _, x := range sp {
			if x.start >= cut {
				break
			}
			if x.end > cut {
				forced = x.end - cut
				x.end = cut
			}
			head = append(head, x)
		}
	} else {
		for _, x := range sp {
			if x.end <= cut {
				head = append(head, x)
			}
		}
		forced = max(0, s.forced-cut)
	}
	var out []byte
	if cut > 0 {
		out = applyForced(buf[:cut], head, s.cont)
		s.cont = len(head) > 0 && head[len(head)-1].end == cut
		s.prev = int(buf[cut-1])
	}
	if cut < len(buf) {
		s.held = append([]byte(nil), buf[cut:]...)
	}
	s.forced = forced
	return out
}

// Pending reports whether bytes are held back.
func (s *Stream) Pending() bool { return len(s.held) > 0 }

// Flush returns the held-back tail, redacted.
func (s *Stream) Flush() []byte {
	b := s.held
	s.held = nil
	if len(b) == 0 {
		return nil
	}
	sp, _ := s.R.scan(b, s.prev)
	sp = withForced(sp, s.forced, len(b))
	cont := s.cont
	s.forced, s.cont = 0, false
	s.prev = int(b[len(b)-1])
	return applyForced(b, sp, cont)
}

// withForced merges the forced prefix [0, forced) into sp.
func withForced(sp []span, forced, n int) []span {
	if forced <= 0 {
		return sp
	}
	f := span{0, min(forced, n)}
	for len(sp) > 0 && sp[0].start <= f.end {
		f.end = max(f.end, sp[0].end)
		sp = sp[1:]
	}
	return append([]span{f}, sp...)
}

// applyForced is apply, except that with cont a span at 0 continues the "***" already emitted.
func applyForced(b []byte, sp []span, cont bool) []byte {
	if len(sp) == 0 {
		return b[:len(b):len(b)]
	}
	out := apply(b, sp)
	if cont && sp[0].start == 0 {
		out = out[len(Mask):]
	}
	return out
}
