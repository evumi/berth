package pitr

import "fmt"

// segmenter cuts the WAL stream into segments. Streaming always starts at a segment
// boundary, so every segment that completes holds all of its bytes (a restore reads these
// files as they are; PostgreSQL refuses a segment that starts with zeros).
type segmenter struct {
	segSize uint64
	tli     uint32
	pos     LSN    // the next byte expected
	buf     []byte // the current segment's bytes so far, from its start
	dirty   bool   // buf changed since markClean
}

func newSegmenter(tli uint32, start LSN, segSize uint64) (*segmenter, error) {
	if segSize == 0 || uint64(start)%segSize != 0 {
		return nil, fmt.Errorf("WAL streaming must start at a segment boundary, not %v", start)
	}
	return &segmenter{segSize: segSize, tli: tli, pos: start, buf: make([]byte, 0, segSize)}, nil
}

// Pos is the next position expected.
func (s *segmenter) Pos() LSN { return s.pos }

// segStart is the first position of the segment being filled.
func (s *segmenter) segStart() LSN { return s.pos - LSN(len(s.buf)) }

// Partial is the bytes of the segment being filled and its segment number; ok is false when
// it has no bytes.
func (s *segmenter) Partial() (segno uint64, data []byte, ok bool) {
	if len(s.buf) == 0 {
		return 0, nil, false
	}
	return s.segStart().SegNo(s.segSize), s.buf, true
}

func (s *segmenter) Dirty() bool { return s.dirty }
func (s *segmenter) markClean()  { s.dirty = false }

// Write adds data that starts at start, which must be where the last write ended. complete
// is called for each segment that fills up, in order; the data it gets is only valid during
// the call. An error from complete leaves the segment in the buffer (nothing is lost).
func (s *segmenter) Write(start LSN, data []byte, complete func(segno uint64, seg []byte) error) error {
	if start != s.pos {
		return fmt.Errorf("WAL stream is not contiguous: expected %v, got %v", s.pos, start)
	}
	for len(data) > 0 {
		room := int(s.segSize) - len(s.buf)
		n := min(room, len(data))
		s.buf = append(s.buf, data[:n]...)
		data = data[n:]
		s.pos += LSN(n)
		s.dirty = true
		if len(s.buf) == int(s.segSize) {
			segno := (s.pos - LSN(s.segSize)).SegNo(s.segSize)
			if err := complete(segno, s.buf); err != nil {
				// Undo this bytes' acceptance only as far as the segment: the caller restarts
				// the stream from the last archived position anyway.
				return err
			}
			s.buf = s.buf[:0]
			s.dirty = false
		}
	}
	return nil
}
