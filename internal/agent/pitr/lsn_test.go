package pitr

import "testing"

func TestLSN(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want LSN
		bad  bool
	}{
		{in: "0/0", want: 0},
		{in: "0/1000000", want: 0x1000000},
		{in: "1/A0000028", want: 1<<32 | 0xA0000028},
		{in: "FFFFFFFF/FFFFFFFF", want: ^LSN(0)},
		{in: "", bad: true},
		{in: "10", bad: true},
		{in: "/1", bad: true},
		{in: "0/", bad: true},
		{in: "0/G", bad: true},
		{in: "100000000/0", bad: true},
	} {
		got, err := ParseLSN(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("ParseLSN(%q) accepted", tc.in)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseLSN(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
		if got.String() != tc.in {
			t.Errorf("String() = %q, want %q", got.String(), tc.in)
		}
	}
}

func TestWALFileName(t *testing.T) {
	const seg = 16 << 20
	for _, tc := range []struct {
		tli   uint32
		lsn   LSN
		name  string
		start LSN
	}{
		{1, 0x1000028, "000000010000000000000001", 0x1000000},
		{2, 0x5_0000000 + 0x2000000, "000000020000000000000052", 0x5_0000000 + 0x2000000},
		{1, 1<<32 | 0xFF000010, "0000000100000001000000FF", 1<<32 | 0xFF000000},
	} {
		name := WALFileName(tc.tli, tc.lsn.SegNo(seg), seg)
		if name != tc.name {
			t.Errorf("WALFileName(%d, %v) = %s, want %s", tc.tli, tc.lsn, name, tc.name)
		}
		if got := tc.lsn.SegmentStart(seg); got != tc.start {
			t.Errorf("SegmentStart(%v) = %v, want %v", tc.lsn, got, tc.start)
		}
		tli, segno, ok := ParseWALFileName(name, seg)
		if !ok || tli != tc.tli || SegLSN(segno, seg) != tc.start {
			t.Errorf("ParseWALFileName(%s) = %d %d %v", name, tli, segno, ok)
		}
	}
	for _, bad := range []string{"", "0000000100000000", "00000001000000000000000G", "000000010000000000000001.partial", "0000000100000000FFFFFFFFF"} {
		if _, _, ok := ParseWALFileName(bad, seg); ok {
			t.Errorf("ParseWALFileName(%q) accepted", bad)
		}
	}
	// 64 MB segments have 64 per log id.
	if got := WALFileName(1, 65, 64<<20); got != "000000010000000100000001" {
		t.Errorf("64 MB segment name = %s", got)
	}
}
