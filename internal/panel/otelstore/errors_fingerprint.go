package otelstore

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxFingerprintStackBytes   = 16 << 10 // 16 KiB
	maxFingerprintMessageBytes = 2 << 10  // 2 KiB
	maxErrorTitleChars         = 240
	maxErrorTypeBytes          = 160
	maxErrorCulpritBytes       = 240
	maxStackLinesScan          = 200
	maxAppFramesForFingerprint = 3
)

// All regular expressions use Go's RE2 engine (guaranteed O(n) linear time, zero backtracking).
var (
	reURLQuery    = regexp.MustCompile(`\?[^\s"'<>]+`)
	reISOTime     = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	reUUID        = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reIPv4        = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	reHexToken    = regexp.MustCompile(`(?i)\b(?:0x)?[0-9a-f]{8,}\b`)
	rePrefixedID  = regexp.MustCompile(`\b[a-z]{2,5}_[a-zA-Z0-9]{6,}\b`)
	reQuotedID    = regexp.MustCompile(`'[^'\n]{0,64}\d[^'\n]{0,64}'|"[^"\n]{0,64}\d[^"\n]{0,64}"`)
	reNumber      = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	reGoOffset    = regexp.MustCompile(`\s+\+0x[0-9a-fA-F]+$`)
	reTrailingPos = regexp.MustCompile(`(?::\d+){1,2}$`)
	reTmpPrefix   = regexp.MustCompile(`^/tmp/[^/]+/`)
)

// FingerprintInput carries sanitized exception metadata for deterministic grouping.
type FingerprintInput struct {
	ErrorType  string
	Message    string
	Stacktrace string
	Route      string
	SpanName   string
}

// FingerprintResult is the normalized grouping identity and display fields for an error issue.
type FingerprintResult struct {
	Fingerprint string
	ErrorType   string
	Title       string
	Culprit     string
	Frames      []string
}

// ComputeFingerprint deterministically hashes an exception into a SHA-256 hex fingerprint.
// Up to the top 3 non-framework application frames (normalized to file:symbol without line/col
// or temporary build prefixes) are hashed with error_type; when no application frames are
// present, normalized message + error_type + culprit are hashed instead.
func ComputeFingerprint(in FingerprintInput) FingerprintResult {
	errType := cleanSingleLine(in.ErrorType, maxErrorTypeBytes)
	if errType == "" {
		errType = "Error"
	}

	title := cleanSingleLine(firstLine(in.Message), maxErrorTitleChars)
	if title == "" {
		title = errType
	}

	frames := ParseStackFrames(in.Stacktrace)

	culprit := ""
	if len(frames) > 0 {
		culprit = frames[0]
	} else if r := cleanSingleLine(in.Route, maxErrorCulpritBytes); r != "" {
		culprit = r
	} else {
		culprit = cleanSingleLine(in.SpanName, maxErrorCulpritBytes)
	}
	culprit = truncateUTF8(culprit, maxErrorCulpritBytes)

	h := sha256.New()
	if len(frames) > 0 {
		_, _ = h.Write([]byte("v1\nframes\n"))
		_, _ = h.Write([]byte(errType))
		_, _ = h.Write([]byte("\n"))
		limit := min(len(frames), maxAppFramesForFingerprint)
		for i := range limit {
			_, _ = h.Write([]byte(frames[i]))
			_, _ = h.Write([]byte("\n"))
		}
	} else {
		normMsg := NormalizeErrorMessage(in.Message)
		_, _ = h.Write([]byte("v1\nmsg\n"))
		_, _ = h.Write([]byte(errType))
		_, _ = h.Write([]byte("\n"))
		_, _ = h.Write([]byte(culprit))
		_, _ = h.Write([]byte("\n"))
		_, _ = h.Write([]byte(normMsg))
	}

	return FingerprintResult{
		Fingerprint: hex.EncodeToString(h.Sum(nil)),
		ErrorType:   errType,
		Title:       title,
		Culprit:     culprit,
		Frames:      frames,
	}
}

// NormalizeErrorMessage replaces volatile tokens (UUIDs, hex tokens >= 8 chars, IPs, URL
// query strings, ISO timestamps, quoted digit-bearing IDs, prefixed IDs, and standalone
// numbers) with stable placeholders in guaranteed O(n) time.
func NormalizeErrorMessage(msg string) string {
	s := firstLine(msg)
	if len(s) > maxFingerprintMessageBytes {
		s = truncateUTF8(s, maxFingerprintMessageBytes)
	}
	s = reURLQuery.ReplaceAllString(s, "?<query>")
	s = reISOTime.ReplaceAllString(s, "<ts>")
	s = reUUID.ReplaceAllString(s, "<uuid>")
	s = reIPv4.ReplaceAllString(s, "<ip>")
	s = rePrefixedID.ReplaceAllString(s, "<id>")
	s = reHexToken.ReplaceAllString(s, "<hex>")
	s = reQuotedID.ReplaceAllString(s, "'<id>'")
	s = reNumber.ReplaceAllString(s, "<num>")
	return strings.Join(strings.Fields(s), " ")
}

type rawFrame struct {
	file   string
	symbol string
	lang   string
}

// ParseStackFrames extracts up to top 3 non-framework application frames normalized to
// "file:symbol" (or "file" when anonymous) from Go, Node/JS/TS, Python, or Java/Kotlin traces.
func ParseStackFrames(stacktrace string) []string {
	if strings.TrimSpace(stacktrace) == "" {
		return nil
	}
	pythonTrace := isPythonTraceback(stacktrace)
	if len(stacktrace) > maxFingerprintStackBytes {
		if pythonTrace {
			// Python tracebacks put outermost caller frames at the top and the raising
			// culprit frames at the bottom; keep the tail so deep tracebacks preserve culprits.
			stacktrace = truncateTailUTF8(stacktrace, maxFingerprintStackBytes)
		} else {
			stacktrace = truncateUTF8(stacktrace, maxFingerprintStackBytes)
		}
	}
	lines := strings.Split(stacktrace, "\n")
	if len(lines) > maxStackLinesScan {
		if pythonTrace {
			lines = lines[len(lines)-maxStackLinesScan:]
		} else {
			lines = lines[:maxStackLinesScan]
		}
	}

	var parsed []rawFrame
	var pyFrames []rawFrame

	for i := 0; i < len(lines); i++ {
		rawLine := lines[i]
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}

		// 1. Python frame: File "/app/src/orders.py", line 42, in create_order
		if f, ok := parsePythonFrame(line); ok {
			pyFrames = append(pyFrames, f)
			continue
		}

		// 2. Go file line: "\t/workspace/internal/api/orders.go:42 +0x1a4"
		if f, ok := parseGoFileLine(line, lines, i); ok {
			parsed = append(parsed, f)
			continue
		}

		// 3. JS/TS/Node or Java/Kotlin "at ..." frame
		if strings.HasPrefix(line, "at ") {
			if f, ok := parseAtFrame(strings.TrimSpace(line[3:])); ok {
				parsed = append(parsed, f)
			}
		}
	}

	// Python tracebacks print outermost frame first and raising (culprit) frame last.
	if len(pyFrames) > 0 && len(parsed) == 0 {
		for i := len(pyFrames) - 1; i >= 0; i-- {
			parsed = append(parsed, pyFrames[i])
		}
	}

	out := make([]string, 0, maxAppFramesForFingerprint)
	for _, f := range parsed {
		if isFrameworkFrame(f.file, f.symbol) {
			continue
		}
		normFile := normalizeFrameFile(f.file)
		normSym := normalizeFrameSymbol(f.symbol)
		if normFile == "" && normSym == "" {
			continue
		}
		label := normFile
		if normFile != "" && normSym != "" {
			label = normFile + ":" + normSym
		} else if normSym != "" {
			label = normSym
		}
		label = truncateUTF8(label, maxErrorCulpritBytes)
		out = append(out, label)
		if len(out) >= maxAppFramesForFingerprint {
			break
		}
	}
	return out
}

func parsePythonFrame(line string) (rawFrame, bool) {
	if !strings.HasPrefix(line, `File "`) {
		return rawFrame{}, false
	}
	rest := line[len(`File "`):]
	endQuote := strings.IndexByte(rest, '"')
	if endQuote <= 0 {
		return rawFrame{}, false
	}
	file := rest[:endQuote]
	tail := rest[endQuote+1:]
	sym := ""
	if _, after, ok := strings.Cut(tail, ", in "); ok {
		sym = strings.TrimSpace(after)
	}
	return rawFrame{file: file, symbol: sym, lang: "python"}, true
}

func parseGoFileLine(line string, lines []string, idx int) (rawFrame, bool) {
	clean := reGoOffset.ReplaceAllString(line, "")
	clean = strings.TrimSpace(clean)
	// Must end with .go:<digits>
	colon := strings.LastIndexByte(clean, ':')
	if colon <= 3 {
		return rawFrame{}, false
	}
	filePart := clean[:colon]
	lineNum := clean[colon+1:]
	if !strings.HasSuffix(filePart, ".go") || !isAllDigits(lineNum) {
		return rawFrame{}, false
	}
	// Reject lines with whitespace inside filePart unless preceded by nothing unusual.
	if strings.ContainsAny(filePart, " \t()") {
		return rawFrame{}, false
	}
	sym := ""
	if idx > 0 {
		prev := strings.TrimSpace(lines[idx-1])
		if prev != "" && !strings.HasPrefix(prev, "goroutine ") && !strings.HasPrefix(prev, "created by ") {
			sym = stripGoArgs(prev)
		} else if strings.HasPrefix(prev, "created by ") {
			sym = stripGoArgs(strings.TrimSpace(strings.TrimPrefix(prev, "created by ")))
		}
	}
	return rawFrame{file: filePart, symbol: sym, lang: "go"}, true
}

func stripGoArgs(sig string) string {
	// Go frames look like:
	//   github.com/acme/shop/internal/payments.(*Client).Charge(0xc00012, ...)
	// Find the LAST '(' whose matching args are call parameters, while keeping (*Type).
	if idx := strings.LastIndexByte(sig, '('); idx > 0 {
		// Ensure we don't strip a receiver like "(*Client)" when there are no trailing args.
		if !strings.Contains(sig[idx:], ").") {
			sig = sig[:idx]
		}
	}
	// Also strip trailing " in goroutine N"
	if before, _, ok := strings.Cut(sig, " in goroutine "); ok {
		sig = before
	}
	return strings.TrimSpace(sig)
}

func parseAtFrame(rest string) (rawFrame, bool) {
	if rest == "" {
		return rawFrame{}, false
	}
	rest = strings.TrimPrefix(rest, "async ")
	rest = strings.TrimSpace(rest)

	// Form A: "<symbol> (<loc>)" (JS/TS) or "<pkg.Class.method>(<File.java>:<line>)" (Java/Kotlin)
	if open := strings.LastIndexByte(rest, '('); open > 0 && strings.HasSuffix(rest, ")") {
		sym := strings.TrimSpace(rest[:open])
		loc := strings.TrimSpace(rest[open+1 : len(rest)-1])
		if loc == "" {
			return rawFrame{}, false
		}
		// Java/Kotlin has no space before '(' and typically module/pkg.Class.method(File.java:42)
		if rest[open-1] != ' ' {
			file := stripLineCol(loc)
			if file == "Native Method" || file == "Unknown Source" {
				file = ""
			}
			return rawFrame{file: file, symbol: sym, lang: "java"}, true
		}
		// JS/TS: "chargeIntent (/app/src/worker/payments.ts:84:11)"
		file := stripLineCol(loc)
		return rawFrame{file: file, symbol: sym, lang: "js"}, true
	}

	// Form B: anonymous JS/TS frame: "/app/dist/server.js:120:5"
	if strings.ContainsAny(rest, "/\\:") && !strings.ContainsAny(rest, " \t") {
		file := stripLineCol(rest)
		if file != "" {
			return rawFrame{file: file, symbol: "", lang: "js"}, true
		}
	}
	return rawFrame{}, false
}

func stripLineCol(loc string) string {
	loc = strings.TrimSpace(loc)
	// Strip webpack/file URI query suffixes like "?v=123" before stripping :line:col
	if q := strings.IndexByte(loc, '?'); q > 0 {
		loc = loc[:q]
	}
	return reTrailingPos.ReplaceAllString(loc, "")
}

var frameworkFileMarkers = []string{
	"node_modules/",
	"node:internal/",
	"internal/modules/",
	"webpack/bootstrap",
	"/usr/local/go/src/",
	"/go/pkg/mod/",
	"/usr/lib/python",
	"/usr/local/lib/python",
	"site-packages/",
	"dist-packages/",
	"<frozen ",
	"go.opentelemetry.io/",
	"@opentelemetry/",
}

var frameworkSymbolPrefixes = []string{
	"runtime.",
	"runtime/",
	"reflect.",
	"testing.",
	"net/http.HandlerFunc",
	"net/http.(*ServeMux)",
	"net/http.(*conn)",
	"java.base/",
	"java.lang.",
	"java.util.",
	"javax.",
	"jakarta.",
	"sun.reflect.",
	"jdk.internal.",
	"org.springframework.",
	"org.apache.catalina.",
	"org.apache.tomcat.",
	"io.netty.",
	"kotlin.coroutines.",
	"go.opentelemetry.io/",
}

func isFrameworkFrame(file, symbol string) bool {
	f := strings.ReplaceAll(file, "\\", "/")
	s := symbol
	for _, m := range frameworkFileMarkers {
		if strings.Contains(f, m) {
			return true
		}
	}
	for _, p := range frameworkSymbolPrefixes {
		if strings.HasPrefix(s, p) || strings.Contains(s, "/"+p) {
			return true
		}
	}
	if strings.Contains(s, "node:internal/") || strings.Contains(s, "node_modules/") {
		return true
	}
	// Go stdlib source files sometimes appear as "runtime/panic.go" without /usr/local/go/src/.
	if strings.HasPrefix(f, "runtime/") || f == "<anonymous>" {
		return true
	}
	return false
}

func normalizeFrameFile(file string) string {
	f := strings.TrimSpace(strings.ReplaceAll(file, "\\", "/"))
	for _, prefix := range []string{"file://", "webpack:///", "webpack://", "app:///"} {
		f = strings.TrimPrefix(f, prefix)
	}
	f = reTmpPrefix.ReplaceAllString(f, "")
	for _, prefix := range []string{"/app/", "/workspace/", "/build/", "/var/task/", "/srv/", "/opt/app/", "/go/src/"} {
		if strings.HasPrefix(f, prefix) {
			f = strings.TrimPrefix(f, prefix)
			break
		}
	}
	f = strings.TrimPrefix(f, "./")
	// For remaining absolute paths (e.g. /Users/dev/repo/pkg/foo.go), keep at most the last 3
	// path segments so build-host directory differences never split fingerprints.
	if strings.HasPrefix(f, "/") {
		parts := strings.Split(strings.TrimPrefix(f, "/"), "/")
		if len(parts) > 3 {
			parts = parts[len(parts)-3:]
		}
		f = strings.Join(parts, "/")
	}
	return f
}

func normalizeFrameSymbol(sym string) string {
	s := strings.TrimSpace(sym)
	// For Go full import paths like "github.com/acme/shop/internal/payments.(*Client).Charge"
	// or Java module prefixes like "app/com.acme.Service.run", keep the trailing package/class symbol.
	if strings.Contains(s, "/") {
		if idx := strings.LastIndexByte(s, '/'); idx >= 0 && idx+1 < len(s) {
			s = s[idx+1:]
		}
	}
	if s == "<anonymous>" || s == "Object.<anonymous>" || s == "<module>" {
		return ""
	}
	return s
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func cleanSingleLine(s string, maxBytes int) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")), " ")
	return truncateUTF8(s, maxBytes)
}

func isPythonTraceback(stacktrace string) bool {
	return strings.Contains(stacktrace, "Traceback (") || strings.Contains(stacktrace, `File "`)
}

func truncateTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := len(s) - maxBytes
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
