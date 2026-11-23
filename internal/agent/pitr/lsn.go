package pitr

import (
	"fmt"
	"strconv"
	"strings"
)

// LSN is a PostgreSQL write-ahead log position.
type LSN uint64

// ParseLSN reads "X/Y" (both parts hexadecimal).
func ParseLSN(s string) (LSN, error) {
	hi, lo, ok := strings.Cut(s, "/")
	if !ok || hi == "" || lo == "" || len(hi) > 8 || len(lo) > 8 {
		return 0, fmt.Errorf("invalid LSN %q", s)
	}
	h, err := strconv.ParseUint(hi, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid LSN %q", s)
	}
	l, err := strconv.ParseUint(lo, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid LSN %q", s)
	}
	return LSN(h<<32 | l), nil
}

func (l LSN) String() string { return fmt.Sprintf("%X/%X", uint32(l>>32), uint32(l)) }

// SegmentStart is the first position of the segment l is in.
func (l LSN) SegmentStart(segSize uint64) LSN { return l - LSN(uint64(l)%segSize) }

// SegNo is the number of the segment l is in.
func (l LSN) SegNo(segSize uint64) uint64 { return uint64(l) / segSize }

// SegLSN is the first position of segment segno.
func SegLSN(segno, segSize uint64) LSN { return LSN(segno * segSize) }

// WALFileName is PostgreSQL's name of a segment file: timeline, log id and segment, eight hex
// characters each.
func WALFileName(tli uint32, segno, segSize uint64) string {
	per := uint64(1<<32) / segSize
	return fmt.Sprintf("%08X%08X%08X", tli, uint32(segno/per), uint32(segno%per))
}

// ParseWALFileName is the inverse of WALFileName.
func ParseWALFileName(name string, segSize uint64) (tli uint32, segno uint64, ok bool) {
	if len(name) != 24 {
		return 0, 0, false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'F') {
			return 0, 0, false
		}
	}
	t, _ := strconv.ParseUint(name[:8], 16, 32)
	id, _ := strconv.ParseUint(name[8:16], 16, 32)
	seg, _ := strconv.ParseUint(name[16:], 16, 32)
	per := uint64(1<<32) / segSize
	if seg >= per {
		return 0, 0, false
	}
	return uint32(t), id*per + seg, true
}

// HistoryFileName is the name of a timeline history file.
func HistoryFileName(tli uint32) string { return fmt.Sprintf("%08X.history", tli) }
