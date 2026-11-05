package edge

import (
	"bytes"
	"strings"
)

// maxTrackerTag bounds a tag the sniffer waits to see closed; longer ones are not trackers.
const maxTrackerTag = 4 << 10

// trackerSniff spots a page's own analytics tracker: a <script> with data-domain, or a
// <meta name="evumi-site">. It reads the decoded body in order and keeps only the start of a
// tag that is not closed yet, so memory does not grow with the page.
type trackerSniff struct {
	tail     []byte // from a '<' that is not finished, or the last few bytes
	consumed int64
	found    int64 // offset of the first tracker tag, -1 when none
}

func newTrackerSniff() *trackerSniff { return &trackerSniff{found: -1} }

// before reports whether a tracker starts before the decoded offset at.
func (t *trackerSniff) before(at int64) bool { return t.found >= 0 && t.found < at }

func (t *trackerSniff) write(p []byte) {
	base := t.consumed - int64(len(t.tail))
	t.consumed += int64(len(p))
	data := append(t.tail, p...)
	t.tail = nil
	for i := 0; ; {
		j := bytes.IndexByte(data[i:], '<')
		if j < 0 {
			break
		}
		i += j
		kind := tagKind(data[i:])
		if kind == "" {
			i++
			continue
		}
		end := bytes.IndexByte(data[i:], '>')
		if end < 0 {
			if len(data)-i <= maxTrackerTag {
				t.tail = append([]byte(nil), data[i:]...)
				return
			}
			i++
			continue
		}
		tag := strings.ToLower(string(data[i : i+end+1]))
		if t.found < 0 && end < maxTrackerTag && isTracker(kind, tag) {
			t.found = base + int64(i)
		}
		i += end + 1
	}
	t.tail = append([]byte(nil), data[max(0, len(data)-8):]...)
}

// tagKind returns "script" or "meta" when b starts with that tag name (case-insensitive) and a
// delimiter follows, "" otherwise.
func tagKind(b []byte) string {
	for _, k := range []string{"script", "meta"} {
		if len(b) > len(k)+1 && bytes.EqualFold(b[1:1+len(k)], []byte(k)) && isTagEnd(b[1+len(k)]) {
			return k
		}
	}
	return ""
}

func isTagEnd(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '\f', '/', '>':
		return true
	}
	return false
}

func isTracker(kind, tag string) bool {
	if kind == "script" {
		return strings.Contains(tag, "data-domain")
	}
	return strings.Contains(tag, "evumi-site")
}
