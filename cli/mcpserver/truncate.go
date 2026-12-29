package mcpserver

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Marker stands where a result was cut.
const Marker = "--- TRUNCATED ---"

const (
	markerJSONBytes = 2 + len(Marker)      // `"--- TRUNCATED ---"`
	strSuffixBytes  = 1 + len(Marker)      // ` --- TRUNCATED ---`
	minCutStrBytes  = 2 + strSuffixBytes   // `" --- TRUNCATED ---"`
)

// truncateJSON shrinks v until it marshals within limit bytes and stays valid JSON: arrays keep
// their first elements, long strings their start, and each cut carries Marker. When even the
// smallest shape is too big the whole value is replaced by a marker object.
//
// It operates in a single budget-aware pass and aborts immediately once an array or string fills
// the remaining budget, avoiding repeated O(N log N) deep copies and full-tree json.Marshal calls.
func truncateJSON(v any, limit int) (any, bool) {
	if limit <= 0 {
		return map[string]any{Marker: "the result is too large to show; narrow the request"}, true
	}
	if _, ok := jsonSizeBounded(v, limit); ok {
		return v, false
	}
	out, used, ok := truncateValue(v, limit)
	if !ok || used > limit {
		return map[string]any{Marker: "the result is too large to show; narrow the request"}, true
	}
	return out, true
}

func size(v any) int {
	if n, ok := jsonSizeBounded(v, 1<<30); ok {
		return n
	}
	return 1 << 30
}

// jsonSizeBounded computes the exact encoding/json.Marshal byte size of v, stopping as soon as
// the accumulated size exceeds budget.
func jsonSizeBounded(v any, budget int) (int, bool) {
	if budget < 0 {
		return 0, false
	}
	switch t := v.(type) {
	case nil:
		return 4, 4 <= budget
	case bool:
		if t {
			return 4, 4 <= budget
		}
		return 5, 5 <= budget
	case string:
		n := jsonStringSize(t)
		return n, n <= budget
	case json.Number:
		n := len(t)
		if n == 0 {
			n = 1 // "0"
		}
		return n, n <= budget
	case int:
		var buf [32]byte
		n := len(strconv.AppendInt(buf[:0], int64(t), 10))
		return n, n <= budget
	case int64:
		var buf [32]byte
		n := len(strconv.AppendInt(buf[:0], t, 10))
		return n, n <= budget
	case uint64:
		var buf [32]byte
		n := len(strconv.AppendUint(buf[:0], t, 10))
		return n, n <= budget
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 1 << 30, false
		}
		var buf [64]byte
		n := len(strconv.AppendFloat(buf[:0], t, 'g', -1, 64))
		return n, n <= budget
	case []any:
		if len(t) == 0 {
			return 2, 2 <= budget
		}
		total := 2 + len(t) - 1
		if total > budget {
			return total, false
		}
		for _, e := range t {
			sz, ok := jsonSizeBounded(e, budget-total)
			if !ok {
				return total + sz, false
			}
			total += sz
			if total > budget {
				return total, false
			}
		}
		return total, true
	case map[string]any:
		if len(t) == 0 {
			return 2, 2 <= budget
		}
		total := 2 + len(t) - 1
		if total > budget {
			return total, false
		}
		for k, e := range t {
			total += jsonStringSize(k) + 1
			if total > budget {
				return total, false
			}
			sz, ok := jsonSizeBounded(e, budget-total)
			if !ok {
				return total + sz, false
			}
			total += sz
			if total > budget {
				return total, false
			}
		}
		return total, true
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return 1 << 30, false
		}
		return len(b), len(b) <= budget
	}
}

// jsonStringSize returns the exact byte length encoding/json.Marshal produces for s (including quotes).
func jsonStringSize(s string) int {
	n := 2
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch b {
			case '"', '\\', '\n', '\r', '\t':
				n += 2
			case '<', '>', '&':
				n += 6 // \u003c etc. (encoding/json escapes HTML by default)
			default:
				if b < 0x20 {
					n += 6 // \u00xx
				} else {
					n++
				}
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 {
			n += 6 // \ufffd
		} else if r == '\u2028' || r == '\u2029' {
			n += 6 // \u2028 / \u2029
		} else {
			n += width
		}
		i += width
	}
	return n
}

func jsonRuneEncodedLen(s string, i int) (encoded int, width int) {
	b := s[i]
	if b < utf8.RuneSelf {
		switch b {
		case '"', '\\', '\n', '\r', '\t':
			return 2, 1
		case '<', '>', '&':
			return 6, 1
		default:
			if b < 0x20 {
				return 6, 1
			}
			return 1, 1
		}
	}
	r, w := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && w == 1 {
		return 6, 1
	}
	if r == '\u2028' || r == '\u2029' {
		return 6, w
	}
	return w, w
}

func truncateValue(v any, budget int) (any, int, bool) {
	if budget <= 0 {
		return nil, 0, false
	}
	switch t := v.(type) {
	case string:
		return truncateStringBudget(t, budget)
	case []any:
		return truncateSliceBudget(t, budget)
	case map[string]any:
		return truncateMapBudget(t, budget)
	default:
		sz, ok := jsonSizeBounded(v, budget)
		if !ok {
			return nil, 0, false
		}
		return v, sz, true
	}
}

func truncateStringBudget(s string, budget int) (string, int, bool) {
	// Fast scan up to budget: if the whole string fits, return it untouched.
	total := 2
	for i := 0; i < len(s); {
		enc, w := jsonRuneEncodedLen(s, i)
		total += enc
		if total > budget {
			return cutStringToBudget(s, budget)
		}
		i += w
	}
	return s, total, true
}

func cutStringToBudget(s string, budget int) (string, int, bool) {
	if budget < minCutStrBytes {
		return "", 0, false
	}
	maxPrefix := budget - minCutStrBytes
	used := 0
	cut := 0
	for cut < len(s) {
		enc, w := jsonRuneEncodedLen(s, cut)
		if used+enc > maxPrefix {
			break
		}
		used += enc
		cut += w
	}
	return s[:cut] + " " + Marker, minCutStrBytes + used, true
}

func truncateSliceBudget(t []any, budget int) ([]any, int, bool) {
	if len(t) == 0 {
		if budget < 2 {
			return nil, 0, false
		}
		return t, 2, true
	}
	if budget < 2+markerJSONBytes {
		return nil, 0, false
	}
	used := 2 // "[]"
	out := make([]any, 0, min(len(t), 64))
	for i, elem := range t {
		comma := 0
		if len(out) > 0 {
			comma = 1
		}
		isLast := i == len(t)-1
		reserve := 0
		if !isLast {
			reserve = 1 + markerJSONBytes // "," + `"--- TRUNCATED ---"`
		}
		elemBudget := budget - used - comma - reserve
		if elemBudget <= 0 {
			break
		}
		if sz, ok := jsonSizeBounded(elem, elemBudget); ok {
			out = append(out, elem)
			used += comma + sz
			continue
		}
		if len(out) == 0 {
			// Even the first element did not fit whole; shrink it in place to fit elemBudget.
			shrunk, sz, ok := truncateValue(elem, elemBudget)
			if ok {
				out = append(out, shrunk)
				used += sz
			}
		}
		// Budget is full; stop scanning the rest of the array immediately.
		break
	}
	if len(out) < len(t) {
		comma := 0
		if len(out) > 0 {
			comma = 1
		}
		if used+comma+markerJSONBytes > budget {
			return nil, 0, false
		}
		out = append(out, Marker)
		used += comma + markerJSONBytes
	}
	return out, used, true
}

func truncateMapBudget(m map[string]any, budget int) (map[string]any, int, bool) {
	if len(m) == 0 {
		if budget < 2 {
			return nil, 0, false
		}
		return m, 2, true
	}
	keys := make([]string, 0, len(m))
	keyCost := make(map[string]int, len(m))
	fixed := 2 + len(m) - 1 // "{}" + commas
	for k := range m {
		keys = append(keys, k)
		kc := jsonStringSize(k) + 1 // `"k":`
		keyCost[k] = kc
		fixed += kc
	}
	sort.Strings(keys)

	// If even the key headers (plus minimal value bytes) exceed budget, keep a prefix of keys.
	if fixed+len(m) > budget {
		return truncateLargeKeyMap(m, keys, keyCost, budget)
	}

	out := make(map[string]any, len(m))
	rem := budget - fixed
	pending := keys

	// Water-filling over map keys: accept all small keys untouched so metadata fields like
	// "next" or "total" are preserved intact, giving the remaining budget to large values.
	for len(pending) > 0 {
		fair := rem / len(pending)
		if fair <= 0 {
			break
		}
		var next []string
		progressed := false
		for _, k := range pending {
			if sz, ok := jsonSizeBounded(m[k], fair); ok {
				out[k] = m[k]
				rem -= sz
				progressed = true
			} else {
				next = append(next, k)
			}
		}
		pending = next
		if !progressed {
			break
		}
	}

	// Truncate the remaining oversized values, sharing rem evenly.
	for idx, k := range pending {
		share := rem / (len(pending) - idx)
		shrunk, sz, ok := truncateValue(m[k], share)
		if !ok {
			return nil, 0, false
		}
		out[k] = shrunk
		rem -= sz
	}
	return out, budget - rem, true
}

func truncateLargeKeyMap(m map[string]any, keys []string, keyCost map[string]int, budget int) (map[string]any, int, bool) {
	const omitNote = "additional keys omitted"
	markerEntry := jsonStringSize(Marker) + 1 + jsonStringSize(omitNote)
	if budget < 2+markerEntry {
		return nil, 0, false
	}
	used := 2
	out := make(map[string]any)
	for _, k := range keys {
		if k == Marker {
			continue
		}
		comma := 0
		if len(out) > 0 {
			comma = 1
		}
		avail := budget - used - comma - 1 - markerEntry - keyCost[k]
		if avail <= 0 {
			break
		}
		if sz, ok := jsonSizeBounded(m[k], avail); ok {
			out[k] = m[k]
			used += comma + keyCost[k] + sz
			continue
		}
		shrunk, sz, ok := truncateValue(m[k], avail)
		if !ok {
			break
		}
		out[k] = shrunk
		used += comma + keyCost[k] + sz
	}
	comma := 0
	if len(out) > 0 {
		comma = 1
	}
	out[Marker] = omitNote
	used += comma + markerEntry
	return out, used, true
}

// cutString keeps the start of s, on a rune boundary.
func cutString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + " " + Marker
}

// tailText keeps the end of a text answer (logs end with what matters), from a line start.
func tailText(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	s = s[len(s)-limit+len(Marker)+1:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	return Marker + "\n" + s, true
}

// lastLines keeps the last n lines of s.
func lastLines(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return ""
	}
	i := len(s)
	for range n {
		j := strings.LastIndexByte(s[:i], '\n')
		if j < 0 {
			return s + "\n"
		}
		i = j
	}
	return s[i+1:] + "\n"
}

// sanitize keeps control characters other than newline and tab out of text from containers.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && (r < 0x80 || r > 0x9f)) {
			return r
		}
		return '?'
	}, s)
}
