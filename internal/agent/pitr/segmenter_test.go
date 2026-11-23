package pitr

import (
	"bytes"
	"errors"
	"testing"
)

func TestSegmenterCutsSegments(t *testing.T) {
	const seg = 64
	s, err := newSegmenter(1, 2*seg, seg)
	if err != nil {
		t.Fatal(err)
	}
	var done []uint64
	var all [][]byte
	complete := func(segno uint64, b []byte) error {
		done = append(done, segno)
		all = append(all, bytes.Clone(b))
		return nil
	}
	data := make([]byte, 200)
	for i := range data {
		data[i] = byte(i)
	}
	// Uneven chunks that cross segment boundaries.
	pos := LSN(2 * seg)
	for _, n := range []int{10, 70, 5, 115} {
		if err := s.Write(pos, data[pos-2*seg:pos-2*seg+LSN(n)], complete); err != nil {
			t.Fatal(err)
		}
		pos += LSN(n)
	}
	if len(done) != 3 || done[0] != 2 || done[1] != 3 || done[2] != 4 {
		t.Fatalf("completed segments %v", done)
	}
	for i, b := range all {
		if !bytes.Equal(b, data[i*seg:(i+1)*seg]) {
			t.Fatalf("segment %d content differs", i)
		}
	}
	if s.Pos() != 2*seg+200 {
		t.Fatalf("pos = %v", s.Pos())
	}
	segno, part, ok := s.Partial()
	if !ok || segno != 5 || len(part) != 200-3*seg || !s.Dirty() {
		t.Fatalf("partial = %d %d %v dirty=%v", segno, len(part), ok, s.Dirty())
	}
	s.markClean()
	if s.Dirty() {
		t.Fatal("still dirty")
	}
}

func TestSegmenterRefusesGaps(t *testing.T) {
	s, _ := newSegmenter(1, 0, 64)
	if err := s.Write(0, make([]byte, 10), func(uint64, []byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(11, []byte{1}, nil); err == nil {
		t.Fatal("a gap was accepted")
	}
	if err := s.Write(9, []byte{1}, nil); err == nil {
		t.Fatal("an overlap was accepted")
	}
}

func TestSegmenterNeedsBoundary(t *testing.T) {
	if _, err := newSegmenter(1, 10, 64); err == nil {
		t.Fatal("a mid-segment start was accepted")
	}
}

func TestSegmenterKeepsBufferOnFailure(t *testing.T) {
	s, _ := newSegmenter(1, 0, 8)
	boom := errors.New("boom")
	if err := s.Write(0, make([]byte, 8), func(uint64, []byte) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if _, part, ok := s.Partial(); !ok || len(part) != 8 {
		t.Fatalf("the full segment was dropped: %d %v", len(part), ok)
	}
}
