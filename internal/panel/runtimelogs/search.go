package runtimelogs

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// InputError is a search parameter the caller must fix (HTTP 422 with Field).
type InputError struct {
	Field   string
	Message string
}

func (e *InputError) Error() string { return e.Field + ": " + e.Message }

// Search limits. A request examines at most ScanBudget stored lines, ScanBytes bytes of line
// text and ScanTime of wall time; when it stops there before filling a page it returns a
// cursor so the client can keep going ("load older").
const (
	DefaultLimit = 100
	MaxLimit     = 500
	ScanBudget   = 20000
	scanBatch    = 1000
	maxQueryLen  = 256
	maxMatches   = 32
)

// Variables so tests can shrink them.
var (
	ScanBytes = int64(32 << 20)
	ScanTime  = 2 * time.Second
	now       = time.Now
)

// Query is a runtime log search of one service in one environment.
type Query struct {
	ServiceID     string
	EnvironmentID string
	InstanceID    string
	NodeID        string
	Stream        string // "", "stdout" or "stderr"
	From, To      time.Time
	Text          string
	Regex         bool
	Limit         int
	Cursor        string
	// ReceivedSince hides lines past the retention window that the sweep has not removed yet.
	ReceivedSince time.Time
}

// Hit is a matching line. Matches are [start, end) offsets in UTF-16 code units (what a
// browser string indexes), so the UI can highlight regex matches without re-running them.
type Hit struct {
	core.RuntimeLogLine
	Stream  string   `json:"stream"`
	Matches [][2]int `json:"matches,omitempty"`
}

// Page is one search result page, newest first.
type Page struct {
	Items   []Hit  `json:"items"`
	Next    string `json:"next"`
	Scanned int    `json:"scanned"`
	// Partial: the scan budget ran out before the page filled; Next continues the scan.
	Partial bool `json:"partial"`
}

// matcher finds match ranges in a line; nil matches every line without ranges.
type matcher func(line string) ([][2]int, bool)

func newMatcher(text string, regex bool) (matcher, error) {
	if text == "" {
		return nil, nil
	}
	if len(text) > maxQueryLen {
		return nil, &InputError{Field: "q", Message: fmt.Sprintf("the query must be at most %d bytes", maxQueryLen)}
	}
	if regex {
		// RE2 runs in time linear in the input, so a user pattern cannot blow up a scan.
		re, err := regexp.Compile("(?i)" + text)
		if err != nil {
			return nil, &InputError{Field: "q", Message: "the query is not a valid regular expression"}
		}
		return func(line string) ([][2]int, bool) {
			idx := re.FindAllStringIndex(line, maxMatches)
			var out [][2]int
			for _, m := range idx {
				if m[1] > m[0] {
					out = append(out, [2]int{m[0], m[1]})
				}
			}
			return utf16Ranges(line, out), len(idx) > 0
		}, nil
	}
	needle := []rune(text)
	for i, r := range needle {
		needle[i] = toLower(r)
	}
	return func(line string) ([][2]int, bool) {
		r := foldIndexAll(line, needle)
		return utf16Ranges(line, r), len(r) > 0
	}, nil
}

// foldIndexAll finds non-overlapping case-insensitive occurrences of needle (lowercase runes)
// in s and returns their byte ranges in s. Comparing rune by rune keeps offsets in s exact
// even where a case change would alter the byte length, and allocates only for matches.
func foldIndexAll(s string, needle []rune) [][2]int {
	if len(needle) == 0 {
		return nil
	}
	first := needle[0]
	var out [][2]int
	for i := 0; i < len(s) && len(out) < maxMatches; {
		r, n := utf8.DecodeRuneInString(s[i:])
		if toLower(r) != first {
			i += n
			continue
		}
		j, ok := i+n, true
		for _, want := range needle[1:] {
			if j >= len(s) {
				ok = false
				break
			}
			r2, n2 := utf8.DecodeRuneInString(s[j:])
			if toLower(r2) != want {
				ok = false
				break
			}
			j += n2
		}
		if !ok {
			i += n
			continue
		}
		out = append(out, [2]int{i, j})
		i = j
	}
	return out
}

func toLower(r rune) rune {
	if r < utf8.RuneSelf {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}
	return unicode.ToLower(r)
}

// utf16Ranges converts byte ranges of s to UTF-16 offsets.
func utf16Ranges(s string, byteRanges [][2]int) [][2]int {
	if len(byteRanges) == 0 {
		return nil
	}
	out := make([][2]int, 0, len(byteRanges))
	u, b := 0, 0
	conv := func(target int) int {
		for b < target && b < len(s) {
			r, n := utf8.DecodeRuneInString(s[b:])
			if r >= 0x10000 {
				u += 2 // a surrogate pair
			} else {
				u++
			}
			b += n
		}
		return u
	}
	for _, r := range byteRanges {
		start := conv(r[0])
		end := conv(r[1])
		out = append(out, [2]int{start, end})
	}
	return out
}

func encodeCursor(at time.Time, id int64, extra ...string) string {
	parts := append([]string{strconv.FormatInt(at.UnixNano(), 10), strconv.FormatInt(id, 10)}, extra...)
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Join(parts, ".")))
}

func decodeCursor(c string, n int) (time.Time, int64, []string, error) {
	bad := &InputError{Field: "cursor", Message: "the cursor is not valid"}
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, 0, nil, bad
	}
	parts := strings.Split(string(raw), ".")
	if len(parts) != n {
		return time.Time{}, 0, nil, bad
	}
	at, err1 := strconv.ParseInt(parts[0], 10, 64)
	id, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return time.Time{}, 0, nil, bad
	}
	return time.Unix(0, at).UTC(), id, parts[2:], nil
}

func streamName(stderr bool) string {
	if stderr {
		return "stderr"
	}
	return "stdout"
}

func clampLimit(n int) int {
	if n <= 0 {
		return DefaultLimit
	}
	return min(n, MaxLimit)
}

// Search pages through stored runtime logs newest first. The store filters by org, service,
// environment, time, stream, instance and node; text matching runs here so it is Unicode
// case-insensitive and can be a regular expression.
func Search(ctx context.Context, os store.OrgStore, q Query) (Page, error) {
	page := Page{Items: []Hit{}}
	match, err := newMatcher(q.Text, q.Regex)
	if err != nil {
		return page, err
	}
	f := store.RuntimeLogFilter{ServiceID: q.ServiceID, EnvironmentID: q.EnvironmentID, InstanceID: q.InstanceID,
		NodeID: q.NodeID, From: q.From, To: q.To, ReceivedSince: q.ReceivedSince}
	switch q.Stream {
	case "":
	case "stdout", "stderr":
		v := q.Stream == "stderr"
		f.Stderr = &v
	default:
		return page, &InputError{Field: "stream", Message: "stream must be stdout or stderr"}
	}
	if q.Cursor != "" {
		at, id, _, err := decodeCursor(q.Cursor, 2)
		if err != nil {
			return page, err
		}
		f.Before = store.RuntimeLogCursor{At: at, ID: id}
	}
	limit := clampLimit(q.Limit)
	start := now()
	var scannedBytes int64
	// stop ends a page early at the last examined line; the cursor continues after it.
	stop := func(last core.RuntimeLogLine) (Page, error) {
		page.Partial = len(page.Items) < limit
		page.Next = encodeCursor(last.At, last.ID)
		return page, nil
	}
	var last core.RuntimeLogLine
	for {
		f.Limit = scanBatch
		if match == nil {
			f.Limit = limit - len(page.Items) + 1
		}
		batch, err := os.RuntimeLogs(ctx, f)
		if err != nil {
			return page, err
		}
		for _, l := range batch {
			if len(page.Items) == limit {
				prev := page.Items[limit-1]
				page.Next = encodeCursor(prev.At, prev.ID)
				return page, nil
			}
			if page.Scanned > 0 && (scannedBytes >= ScanBytes || page.Scanned%256 == 0 && now().Sub(start) >= ScanTime) {
				return stop(last)
			}
			page.Scanned++
			scannedBytes += int64(len(l.Line))
			last = l
			h := Hit{RuntimeLogLine: l, Stream: streamName(l.Stderr)}
			if match != nil {
				m, ok := match(l.Line)
				if !ok {
					continue
				}
				h.Matches = m
			}
			page.Items = append(page.Items, h)
		}
		if len(batch) < f.Limit {
			return page, nil
		}
		f.Before = store.RuntimeLogCursor{At: last.At, ID: last.ID}
		if page.Scanned >= ScanBudget || scannedBytes >= ScanBytes || now().Sub(start) >= ScanTime {
			return stop(last)
		}
		if err := ctx.Err(); err != nil {
			return page, err
		}
	}
}

// Context returns the lines around a stored line of the same service, environment and
// instance: up to before older lines, the line itself and up to after newer ones, oldest first.
func Context(ctx context.Context, os store.OrgStore, serviceID, envID string, id int64, before, after int, receivedSince time.Time) ([]Hit, int64, error) {
	l, err := os.RuntimeLogLine(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	if l.ServiceID != serviceID || l.EnvironmentID != envID {
		return nil, 0, fmt.Errorf("runtime log line %d: %w", id, core.ErrNotFound)
	}
	cur := store.RuntimeLogCursor{At: l.At, ID: l.ID}
	base := store.RuntimeLogFilter{ServiceID: serviceID, EnvironmentID: envID, InstanceID: l.InstanceID, ReceivedSince: receivedSince}
	var older, newer []core.RuntimeLogLine
	if before > 0 {
		f := base
		f.Before, f.Limit = cur, before
		if older, err = os.RuntimeLogs(ctx, f); err != nil {
			return nil, 0, err
		}
	}
	if after > 0 {
		f := base
		f.Asc, f.After, f.Limit = true, cur, after
		if newer, err = os.RuntimeLogs(ctx, f); err != nil {
			return nil, 0, err
		}
	}
	out := make([]Hit, 0, len(older)+1+len(newer))
	for _, o := range slices.Backward(older) {
		out = append(out, Hit{RuntimeLogLine: o, Stream: streamName(o.Stderr)})
	}
	out = append(out, Hit{RuntimeLogLine: *l, Stream: streamName(l.Stderr)})
	for _, x := range newer {
		out = append(out, Hit{RuntimeLogLine: x, Stream: streamName(x.Stderr)})
	}
	return out, l.ID, nil
}

// BuildHit is a matching line of a stored deployment (build) log. Build output carries no
// per-line time, so At is the deployment's creation time.
type BuildHit struct {
	DeploymentID string    `json:"deployment_id"`
	LineNo       int       `json:"line_no"` // 1-based
	At           time.Time `json:"at"`
	Line         string    `json:"line"`
	Matches      [][2]int  `json:"matches,omitempty"`
}

// BuildPage is one page of build log hits, newest deployment first.
type BuildPage struct {
	Items   []BuildHit `json:"items"`
	Next    string     `json:"next"`
	Scanned int        `json:"scanned"`
	Partial bool       `json:"partial"`
}

// maxBuildLogsPerPage bounds how many stored deployment logs (up to 1 MB each) one request reads.
const maxBuildLogsPerPage = 20

// SearchBuild searches the stored deployment logs of deployments created in [From, To).
func SearchBuild(ctx context.Context, os store.OrgStore, q Query) (BuildPage, error) {
	page := BuildPage{Items: []BuildHit{}}
	match, err := newMatcher(q.Text, q.Regex)
	if err != nil {
		return page, err
	}
	limit := clampLimit(q.Limit)
	var deps []core.Deployment
	skip := 0
	f := store.DeploymentFilter{EnvironmentID: q.EnvironmentID, Limit: maxBuildLogsPerPage + 1}
	if q.Cursor != "" {
		// The cursor names the deployment to continue with (inclusive) and its first line.
		_, _, extra, err := decodeCursor(q.Cursor, 4)
		if err != nil {
			return page, err
		}
		n, err := strconv.Atoi(extra[1])
		if err != nil || n < 0 {
			return page, &InputError{Field: "cursor", Message: "the cursor is not valid"}
		}
		d, err := os.Deployment(ctx, extra[0])
		if err != nil {
			return page, err
		}
		if d.ServiceID != q.ServiceID || d.EnvironmentID != q.EnvironmentID {
			return page, &InputError{Field: "cursor", Message: "the cursor is not valid"}
		}
		deps, skip = append(deps, *d), n
		f.Before, f.Limit = store.DeploymentCursor{At: d.CreatedAt, ID: d.ID}, maxBuildLogsPerPage
	} else if !q.To.IsZero() {
		f.Before = store.DeploymentCursor{At: q.To}
	}
	more, err := os.DeploymentPage(ctx, q.ServiceID, f)
	if err != nil {
		return page, err
	}
	deps = append(deps, more...)
	for i, d := range deps {
		if !q.From.IsZero() && d.CreatedAt.Before(q.From) {
			return page, nil
		}
		if i == maxBuildLogsPerPage {
			page.Partial, page.Next = true, encodeCursor(d.CreatedAt, 0, d.ID, "0")
			return page, nil
		}
		if !q.To.IsZero() && !d.CreatedAt.Before(q.To) {
			continue
		}
		data, err := os.BuildLog(ctx, d.ID)
		if err != nil {
			return page, err
		}
		page.Scanned++
		lines := bytes.Split(data, []byte("\n"))
		for n := skip; n < len(lines); n++ {
			text := strings.TrimSuffix(string(lines[n]), "\r")
			if text == "" {
				continue
			}
			h := BuildHit{DeploymentID: d.ID, LineNo: n + 1, At: d.CreatedAt, Line: text}
			if match != nil {
				m, ok := match(text)
				if !ok {
					continue
				}
				h.Matches = m
			}
			if len(page.Items) == limit {
				page.Next = encodeCursor(d.CreatedAt, 0, d.ID, strconv.Itoa(n))
				return page, nil
			}
			page.Items = append(page.Items, h)
		}
		skip = 0
	}
	return page, nil
}
