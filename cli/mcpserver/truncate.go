package mcpserver

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Marker stands where a result was cut.
const Marker = "--- TRUNCATED ---"

// truncateJSON shrinks v until it marshals within limit bytes and stays valid JSON: arrays keep
// their first elements, long strings their start, and each cut carries Marker. When even the
// smallest shape is too big the whole value is replaced by a marker object.
func truncateJSON(v any, limit int) (any, bool) {
	if size(v) <= limit {
		return v, false
	}
	strCap, arrCap := 4096, longestArray(v)
	for {
		arrCap = max1(arrCap / 2)
		strCap = max(strCap/2, 64)
		out := shrink(v, strCap, arrCap)
		if size(out) <= limit {
			return out, true
		}
		if arrCap == 1 && strCap == 64 {
			return map[string]any{Marker: "the result is too large to show; narrow the request"}, true
		}
	}
}

func max1(n int) int { return max(n, 1) }

func size(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return 1 << 30
	}
	return len(b)
}

func longestArray(v any) int {
	n := 0
	switch t := v.(type) {
	case []any:
		n = len(t)
		for _, e := range t {
			n = max(n, longestArray(e))
		}
	case map[string]any:
		for _, e := range t {
			n = max(n, longestArray(e))
		}
	}
	return max(n, 2)
}

func shrink(v any, strCap, arrCap int) any {
	switch t := v.(type) {
	case string:
		return cutString(t, strCap)
	case []any:
		n := min(len(t), arrCap)
		out := make([]any, 0, n+1)
		for _, e := range t[:n] {
			out = append(out, shrink(e, strCap, arrCap))
		}
		if n < len(t) {
			out = append(out, Marker)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = shrink(e, strCap, arrCap)
		}
		return out
	}
	return v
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
