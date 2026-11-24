package deploy

import (
	"sort"
	"strconv"
	"strings"
)

// gtidSet is a MySQL GTID set ("uuid:1-5:7,uuid2:3"): transaction numbers per source, as
// merged, ordered, non-overlapping intervals. A tagged GTID (MySQL 8.4, "uuid:tag:1-5") keeps its
// tag as part of the source.
type gtidSet map[string][][2]uint64

// parseGTIDSet reads a gtid_executed value. An empty set is valid; anything malformed is not,
// so a status the panel cannot read never counts as "nothing missing".
func parseGTIDSet(s string) (gtidSet, bool) {
	g := gtidSet{}
	s = strings.Join(strings.Fields(s), "")
	if s == "" {
		return g, true
	}
	for _, part := range strings.Split(s, ",") {
		fields := strings.Split(part, ":")
		if len(fields) < 2 || fields[0] == "" {
			return nil, false
		}
		src := fields[0]
		for _, f := range fields[1:] {
			lo, hi, isRange := strings.Cut(f, "-")
			a, err := strconv.ParseUint(lo, 10, 64)
			if err != nil {
				// A tag: it belongs to the source, the intervals follow.
				if isRange || f == "" {
					return nil, false
				}
				src += ":" + f
				continue
			}
			b := a
			if isRange {
				if b, err = strconv.ParseUint(hi, 10, 64); err != nil || b < a {
					return nil, false
				}
			}
			if a == 0 {
				return nil, false
			}
			g[src] = append(g[src], [2]uint64{a, b})
		}
	}
	for src, iv := range g {
		g[src] = mergeIntervals(iv)
	}
	return g, true
}

func mergeIntervals(iv [][2]uint64) [][2]uint64 {
	sort.Slice(iv, func(i, j int) bool { return iv[i][0] < iv[j][0] })
	out := iv[:0:0]
	for _, x := range iv {
		if n := len(out); n > 0 && x[0] <= out[n-1][1]+1 {
			out[n-1][1] = max(out[n-1][1], x[1])
			continue
		}
		out = append(out, x)
	}
	return out
}

// add merges o into g.
func (g gtidSet) add(o gtidSet) {
	for src, iv := range o {
		g[src] = mergeIntervals(append(append([][2]uint64(nil), g[src]...), iv...))
	}
}

// missingFrom counts the transactions in want that g lacks.
func (g gtidSet) missingFrom(want gtidSet) uint64 {
	var n uint64
	for src, iv := range want {
		have := g[src]
		for _, w := range iv {
			n += w[1] - w[0] + 1
			for _, h := range have {
				lo, hi := max(w[0], h[0]), min(w[1], h[1])
				if lo <= hi {
					n -= hi - lo + 1
				}
			}
		}
	}
	return n
}
