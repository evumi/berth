package redact

// Stream redacts interactive output (a terminal), where waiting for a newline as LineWriter does
// would hide prompts. Write returns at once everything that can no longer become part of a
// match and keeps back only the tail that is still a prefix of some pattern; Flush releases that
// tail. Callers flush after a short quiet period, so a secret the program prints in two parts
// with a pause in between can escape: redaction of a terminal is best effort.
//
// Stream is not safe for concurrent use.
type Stream struct {
	R    *Redactor
	held []byte
}

// NewStream returns a Stream for r (nil r: nothing is redacted or held).
func NewStream(r *Redactor) *Stream { return &Stream{R: r} }

// Write returns the redacted bytes that are safe to emit now (possibly empty). The result does
// not alias p.
func (s *Stream) Write(p []byte) []byte {
	buf := append(s.held, p...)
	s.held = nil
	if s.R.Empty() {
		return buf
	}
	sp, st := s.R.scan(buf)
	cut := len(buf) - int(s.R.depth[st])
	// Never cut inside a match: keep the whole match back.
	for _, x := range sp {
		if x.start < cut && cut < x.end {
			cut = x.start
			break
		}
	}
	var head []span
	for _, x := range sp {
		if x.end <= cut {
			head = append(head, x)
		}
	}
	if cut < len(buf) {
		s.held = append([]byte(nil), buf[cut:]...)
	}
	if len(head) == 0 {
		return buf[:cut:cut]
	}
	return apply(buf[:cut], head)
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
	return s.R.Redact(b)
}
