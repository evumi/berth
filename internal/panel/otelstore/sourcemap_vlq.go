package otelstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	// MaxSourceMapRawBytes bounds one uploaded Source Map v3 JSON document (5 MiB uncompressed).
	MaxSourceMapRawBytes = 5 << 20
	// MaxSourceMapsPerRelease bounds uploaded maps per (service, release).
	MaxSourceMapsPerRelease = 50
	maxSourceMapLines       = 200_000
	maxSourceMapSegments    = 2_000_000
)

// SourceMap is a parsed ECMA-426 Source Map v3 document with indexed VLQ mappings per generated line.
type SourceMap struct {
	Version        int
	File           string
	SourceRoot     string
	Sources        []string
	Names          []string
	SourcesContent []string
	lines          [][]vlqSegment // 0-based generated line -> segments sorted by genCol
}

type vlqSegment struct {
	genCol    int32
	sourceIdx int32 // -1 when unmapped
	origLine  int32 // 0-based
	origCol   int32 // 0-based
	nameIdx   int32 // -1 when absent
}

// SourceLocation is a resolved original source position (1-based line and column).
type SourceLocation struct {
	Source      string
	Line        int
	Column      int
	Name        string
	ContextLine string
}

type rawSourceMapV3 struct {
	Version        int      `json:"version"`
	File           string   `json:"file"`
	SourceRoot     string   `json:"sourceRoot"`
	Sources        []string `json:"sources"`
	Names          []string `json:"names"`
	Mappings       *string  `json:"mappings"`
	SourcesContent []string `json:"sourcesContent"`
}

var base64VLQTable = func() [128]int8 {
	var t [128]int8
	for i := range t {
		t[i] = -1
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	for i := 0; i < len(alphabet); i++ {
		t[alphabet[i]] = int8(i)
	}
	return t
}()

func acquireSourceMapDecodeSlot(ctx context.Context) error {
	if ctx == nil {
		sourceMapDecodeSlots <- struct{}{}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case sourceMapDecodeSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ParseSourceMap validates and decodes a Source Map v3 JSON payload.
func ParseSourceMap(raw []byte) (*SourceMap, error) {
	return ParseSourceMapContext(context.Background(), raw)
}

// ParseSourceMapContext validates and decodes a Source Map v3 JSON payload, respecting ctx
// while waiting for a process-wide decode slot.
func ParseSourceMapContext(ctx context.Context, raw []byte) (*SourceMap, error) {
	if err := acquireSourceMapDecodeSlot(ctx); err != nil {
		return nil, err
	}
	defer func() { <-sourceMapDecodeSlots }()
	return parseSourceMap(raw)
}

func parseSourceMap(raw []byte) (*SourceMap, error) {
	if len(raw) == 0 {
		return nil, errors.New("source map is empty")
	}
	if len(raw) > MaxSourceMapRawBytes {
		return nil, fmt.Errorf("source map exceeds %d MiB limit", MaxSourceMapRawBytes>>20)
	}
	var r rawSourceMapV3
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("invalid source map JSON: %w", err)
	}
	if r.Version != 3 {
		return nil, fmt.Errorf("unsupported source map version %d (only v3 is supported)", r.Version)
	}
	if r.Mappings == nil {
		return nil, errors.New("source map mappings field is required")
	}
	lines, err := decodeMappings(*r.Mappings, len(r.Sources), len(r.Names))
	if err != nil {
		return nil, err
	}
	return &SourceMap{
		Version:        r.Version,
		File:           r.File,
		SourceRoot:     r.SourceRoot,
		Sources:        r.Sources,
		Names:          r.Names,
		SourcesContent: r.SourcesContent,
		lines:          lines,
	}, nil
}

func decodeMappings(mappings string, numSources, numNames int) ([][]vlqSegment, error) {
	var (
		lines     [][]vlqSegment
		curLine   []vlqSegment
		genCol    int32
		sourceIdx int32
		origLine  int32
		origCol   int32
		nameIdx   int32
		totalSegs int
	)

	finishLine := func(segs []vlqSegment) []vlqSegment {
		for k := 1; k < len(segs); k++ {
			if segs[k].genCol < segs[k-1].genCol {
				sort.SliceStable(segs, func(a, b int) bool { return segs[a].genCol < segs[b].genCol })
				break
			}
		}
		return segs
	}

	i := 0
	n := len(mappings)
	for i < n {
		c := mappings[i]
		if c == ';' {
			lines = append(lines, finishLine(curLine))
			if len(lines) > maxSourceMapLines {
				return nil, errors.New("source map exceeds maximum line count")
			}
			curLine = nil
			genCol = 0
			i++
			continue
		}
		if c == ',' {
			i++
			continue
		}
		totalSegs++
		if totalSegs > maxSourceMapSegments {
			return nil, errors.New("source map exceeds maximum mapping segment count")
		}

		// Decode 1, 4, or 5 VLQ integers for this segment per ECMA-426.
		var fields [5]int32
		fc := 0
		for i < n && mappings[i] != ',' && mappings[i] != ';' {
			if fc >= 5 {
				return nil, errors.New("invalid VLQ segment: more than 5 fields")
			}
			val, next, err := decodeVLQInt(mappings, i)
			if err != nil {
				return nil, err
			}
			fields[fc] = val
			fc++
			i = next
		}
		if fc == 0 {
			continue
		}
		if fc != 1 && fc != 4 && fc != 5 {
			return nil, fmt.Errorf("invalid VLQ segment: expected 1, 4, or 5 fields, got %d", fc)
		}
		genCol += fields[0]
		if genCol < 0 {
			return nil, errors.New("invalid VLQ segment: negative generated column")
		}
		seg := vlqSegment{
			genCol:    genCol,
			sourceIdx: -1,
			nameIdx:   -1,
		}
		if fc >= 4 {
			sourceIdx += fields[1]
			origLine += fields[2]
			origCol += fields[3]
			if int(sourceIdx) >= 0 && int(sourceIdx) < numSources && origLine >= 0 && origCol >= 0 {
				seg.sourceIdx = sourceIdx
				seg.origLine = origLine
				seg.origCol = origCol
			}
		}
		if fc >= 5 {
			nameIdx += fields[4]
			if int(nameIdx) >= 0 && int(nameIdx) < numNames {
				seg.nameIdx = nameIdx
			}
		}
		curLine = append(curLine, seg)
	}
	lines = append(lines, finishLine(curLine))
	return lines, nil
}

func decodeVLQInt(s string, pos int) (int32, int, error) {
	var result uint32
	var shift uint
	for {
		if pos >= len(s) {
			return 0, pos, errors.New("truncated VLQ integer")
		}
		ch := s[pos]
		pos++
		if ch >= 128 {
			return 0, pos, errors.New("invalid base64 VLQ character")
		}
		digit := base64VLQTable[ch]
		if digit < 0 {
			return 0, pos, errors.New("invalid base64 VLQ character")
		}
		continuation := (digit & 32) != 0
		val := uint32(digit & 31)
		if shift > 30 || (shift == 30 && (continuation || val > 3)) {
			return 0, pos, errors.New("VLQ integer overflow")
		}
		result |= val << shift
		shift += 5
		if !continuation {
			break
		}
	}
	neg := (result & 1) == 1
	mag := int32(result >> 1)
	if neg {
		return -mag, pos, nil
	}
	return mag, pos, nil
}

// Lookup resolves a 1-based generated line and 1-based generated column to its original source location.
func (m *SourceMap) Lookup(genLine1Based, genCol1Based int) (SourceLocation, bool) {
	if m == nil || genLine1Based < 1 || genLine1Based > len(m.lines) {
		return SourceLocation{}, false
	}
	segs := m.lines[genLine1Based-1]
	if len(segs) == 0 {
		return SourceLocation{}, false
	}
	wantCol := int32(max(genCol1Based-1, 0))
	idx := sort.Search(len(segs), func(i int) bool {
		return segs[i].genCol > wantCol
	}) - 1
	if idx < 0 {
		return SourceLocation{}, false
	}
	seg := segs[idx]
	if seg.sourceIdx < 0 || int(seg.sourceIdx) >= len(m.Sources) {
		return SourceLocation{}, false
	}
	src := m.Sources[seg.sourceIdx]
	if m.SourceRoot != "" && !strings.HasPrefix(src, "/") && !strings.Contains(src, "://") {
		src = strings.TrimRight(m.SourceRoot, "/") + "/" + strings.TrimLeft(src, "/")
	}
	name := ""
	if seg.nameIdx >= 0 && int(seg.nameIdx) < len(m.Names) {
		name = m.Names[seg.nameIdx]
	}
	ctxLine := ""
	if int(seg.sourceIdx) < len(m.SourcesContent) && m.SourcesContent[seg.sourceIdx] != "" && seg.origLine >= 0 {
		ctxLine = extractLine(m.SourcesContent[seg.sourceIdx], int(seg.origLine))
	}
	return SourceLocation{
		Source:      src,
		Line:        int(seg.origLine) + 1,
		Column:      int(seg.origCol) + 1,
		Name:        name,
		ContextLine: ctxLine,
	}, true
}

func extractLine(src string, zeroBasedLine int) string {
	cur := 0
	start := 0
	for i := 0; i <= len(src); i++ {
		if i == len(src) || src[i] == '\n' {
			if cur == zeroBasedLine {
				line := strings.TrimSuffix(src[start:i], "\r")
				if len(line) > 240 {
					line = truncateUTF8(line, 240)
				}
				return line
			}
			cur++
			start = i + 1
		}
	}
	return ""
}

// NormalizeSourceMapPath canonicalizes an uploaded or stacktrace asset path so URL origins,
// query strings, webpack/vite prefixes, and redundant slashes match consistently.
func NormalizeSourceMapPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimPrefix(s, "webpack://")
	s = strings.TrimPrefix(s, "app://")
	s = strings.TrimPrefix(s, "~/")
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Path != "" {
			s = u.Path
		}
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.TrimSuffix(s, ".map")
	s = path.Clean("/" + s)
	if s == "/" || s == "/." {
		return ""
	}
	return s
}

var (
	// Matches JS/Node frames: "at [async] fn [as alias] (file:line:col)" or "at file:line:col"
	reJSAtWithFn = regexp.MustCompile(`^(\s*at\s+)([^()]+?)\s+\((.+):(\d+):(\d+)\)\s*$`)
	reJSAtBare   = regexp.MustCompile(`^(\s*at\s+)(.+):(\d+):(\d+)\s*$`)
	// Matches Firefox/Safari frames: "fn@file:line:col"
	reJSAtSign = regexp.MustCompile(`^(\s*)([^@\s]*)@(.+):(\d+):(\d+)\s*$`)
)

// SymbolicateStacktrace resolves JS/TS stacktrace frames using lookup(normalizedPath) and returns
// the symbolicated stacktrace alongside the count of resolved frames.
func SymbolicateStacktrace(stack string, lookup func(filePath string) *SourceMap) (string, int) {
	if strings.TrimSpace(stack) == "" || lookup == nil {
		return stack, 0
	}
	lines := strings.Split(stack, "\n")
	cache := map[string]*SourceMap{}
	getMap := func(rawFile string) *SourceMap {
		norm := NormalizeSourceMapPath(rawFile)
		if norm == "" {
			return nil
		}
		if sm, ok := cache[norm]; ok {
			return sm
		}
		sm := lookup(norm)
		cache[norm] = sm
		return sm
	}

	resolved := 0
	for i, line := range lines {
		if m := reJSAtWithFn.FindStringSubmatch(line); m != nil {
			prefix, fn, file, lineStr, colStr := m[1], m[2], m[3], m[4], m[5]
			if loc, ok := resolveFrame(getMap(file), lineStr, colStr); ok {
				name := fn
				if loc.Name != "" {
					name = loc.Name
				}
				lines[i] = fmt.Sprintf("%s%s (%s:%d:%d)", prefix, name, loc.Source, loc.Line, loc.Column)
				resolved++
			}
			continue
		}
		if m := reJSAtBare.FindStringSubmatch(line); m != nil {
			prefix, file, lineStr, colStr := m[1], m[2], m[3], m[4]
			if loc, ok := resolveFrame(getMap(file), lineStr, colStr); ok {
				if loc.Name != "" {
					lines[i] = fmt.Sprintf("%s%s (%s:%d:%d)", prefix, loc.Name, loc.Source, loc.Line, loc.Column)
				} else {
					lines[i] = fmt.Sprintf("%s%s:%d:%d", prefix, loc.Source, loc.Line, loc.Column)
				}
				resolved++
			}
			continue
		}
		if m := reJSAtSign.FindStringSubmatch(line); m != nil {
			indent, fn, file, lineStr, colStr := m[1], m[2], m[3], m[4], m[5]
			if loc, ok := resolveFrame(getMap(file), lineStr, colStr); ok {
				name := fn
				if loc.Name != "" {
					name = loc.Name
				}
				if name != "" {
					lines[i] = fmt.Sprintf("%sat %s (%s:%d:%d)", indent, name, loc.Source, loc.Line, loc.Column)
				} else {
					lines[i] = fmt.Sprintf("%sat %s:%d:%d", indent, loc.Source, loc.Line, loc.Column)
				}
				resolved++
			}
		}
	}
	if resolved == 0 {
		return stack, 0
	}
	return strings.Join(lines, "\n"), resolved
}

// extractStacktraceFilePaths returns the unique normalized JS/TS asset paths referenced
// by stacktrace frames in encounter order, matching the frames SymbolicateStacktrace resolves.
func extractStacktraceFilePaths(stack string) []string {
	if strings.TrimSpace(stack) == "" {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	add := func(rawFile string) {
		norm := NormalizeSourceMapPath(rawFile)
		if norm == "" {
			return
		}
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	for _, line := range strings.Split(stack, "\n") {
		if m := reJSAtWithFn.FindStringSubmatch(line); m != nil {
			add(m[3])
			continue
		}
		if m := reJSAtBare.FindStringSubmatch(line); m != nil {
			add(m[2])
			continue
		}
		if m := reJSAtSign.FindStringSubmatch(line); m != nil {
			add(m[3])
		}
	}
	return out
}

func resolveFrame(sm *SourceMap, lineStr, colStr string) (SourceLocation, bool) {
	if sm == nil {
		return SourceLocation{}, false
	}
	ln, err1 := strconv.Atoi(lineStr)
	col, err2 := strconv.Atoi(colStr)
	if err1 != nil || err2 != nil || ln <= 0 || col <= 0 {
		return SourceLocation{}, false
	}
	return sm.Lookup(ln, col)
}
