package logdrains

import (
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

// resource identifies where a record came from. Every field is an id or name Berth assigned;
// none is user log content.
type resource struct {
	OrgID, ProjectID, ProjectName, EnvironmentID, EnvironmentName string
	ServiceID, ServiceName, DeploymentID, InstanceID, NodeID      string
}

type resourceKey struct {
	orgID, projectID, environmentID, serviceID, deploymentID, instanceID, nodeID string
}

func (r resource) key() resourceKey {
	return resourceKey{
		orgID:         r.OrgID,
		projectID:     r.ProjectID,
		environmentID: r.EnvironmentID,
		serviceID:     r.ServiceID,
		deploymentID:  r.DeploymentID,
		instanceID:    r.InstanceID,
		nodeID:        r.NodeID,
	}
}

func (r resource) attributes() []*commonpb.KeyValue {
	var out []*commonpb.KeyValue
	add := func(k, v string) {
		if v != "" {
			out = append(out, str(k, v))
		}
	}
	add("service.name", r.ServiceName)
	add("service.instance.id", r.InstanceID)
	add("berth.org", r.OrgID)
	add("berth.project", r.ProjectID)
	add("berth.project.name", r.ProjectName)
	add("berth.environment", r.EnvironmentID)
	add("berth.environment.name", r.EnvironmentName)
	add("berth.service", r.ServiceID)
	add("berth.deployment", r.DeploymentID)
	add("berth.instance", r.InstanceID)
	add("berth.node", r.NodeID)
	return out
}

// record is one log line on its way to a drain.
type record struct {
	res      resource
	at       time.Time
	observed time.Time
	stderr   bool
	build    bool
	system   bool // a panel-written notice, not container output
	line     string
}

// size approximates the record's memory for the byte-bounded queues.
func (r *record) size() int64 { return int64(len(r.line)) + 256 }

func str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: validUTF8(v)}}}
}

// validUTF8 makes s marshalable: proto3 strings must be UTF-8, and one bad record would
// otherwise fail its whole batch.
func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// buildRequest groups records by resource into one export request.
func buildRequest(recs []*record, version string) *collogspb.ExportLogsServiceRequest {
	req := &collogspb.ExportLogsServiceRequest{}
	scopes := make(map[resourceKey]*logspb.ScopeLogs, 4)
	for _, r := range recs {
		k := r.res.key()
		sl, ok := scopes[k]
		if !ok {
			sl = &logspb.ScopeLogs{
				Scope:      &commonpb.InstrumentationScope{Name: "berth", Version: version},
				LogRecords: make([]*logspb.LogRecord, 0, len(recs)),
			}
			scopes[k] = sl
			req.ResourceLogs = append(req.ResourceLogs, &logspb.ResourceLogs{
				Resource:  &resourcepb.Resource{Attributes: r.res.attributes()},
				ScopeLogs: []*logspb.ScopeLogs{sl},
			})
		}
		// Parse structured JSON metadata once per line for both severity and trace context.
		jm := parseJSONLogMeta(r.line)
		num, text := severityWithMeta(r.line, r.stderr, jm)
		stream, source := "stdout", "runtime"
		if r.stderr {
			stream = "stderr"
		}
		if r.build {
			source = "build"
		} else if r.system {
			source = "berth"
		}
		var attrs []*commonpb.KeyValue
		if !r.build {
			attrs = []*commonpb.KeyValue{str("berth.log.source", source), str("log.iostream", stream)}
		} else {
			attrs = []*commonpb.KeyValue{str("berth.log.source", source)}
		}
		lr := &logspb.LogRecord{
			TimeUnixNano:         uint64(r.at.UnixNano()),
			ObservedTimeUnixNano: uint64(r.observed.UnixNano()),
			SeverityNumber:       num,
			SeverityText:         text,
			Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: validUTF8(r.line)}},
			Attributes:           attrs,
		}
		if !r.system {
			if tid, sid := extractTraceContextWithMeta(r.line, jm); len(tid) > 0 || len(sid) > 0 {
				lr.TraceId = tid
				lr.SpanId = sid
			}
		}
		sl.LogRecords = append(sl.LogRecords, lr)
	}
	return req
}

type jsonLogMeta struct {
	valid   bool
	level   string
	traceID []byte
	spanID  []byte
}

// parseJSONLogMeta extracts top-level level/severity and W3C trace_id/span_id fields from a
// JSON log object in a single zero-map pass, avoiding double json.Unmarshal per record.
func parseJSONLogMeta(line string) jsonLogMeta {
	s := strings.TrimSpace(line)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' || len(s) > 64<<10 {
		return jsonLogMeta{}
	}
	i := 1
	n := len(s)
	i = skipWS(s, i)
	if i < n && s[i] == '}' {
		return jsonLogMeta{valid: i == n-1}
	}

	var (
		meta      jsonLogMeta
		levelPrio = 99
		tracePrio = 99
		spanPrio  = 99
	)

	for {
		i = skipWS(s, i)
		if i >= n || s[i] != '"' {
			return jsonLogMeta{}
		}
		keyStart := i + 1
		keyEnd, keyEsc, ok := scanStrEnd(s, keyStart)
		if !ok {
			return jsonLogMeta{}
		}
		key := s[keyStart:keyEnd]
		if keyEsc {
			var unesc string
			if json.Unmarshal([]byte(s[i:keyEnd+1]), &unesc) != nil {
				return jsonLogMeta{}
			}
			key = unesc
		}
		i = skipWS(s, keyEnd+1)
		if i >= n || s[i] != ':' {
			return jsonLogMeta{}
		}
		i = skipWS(s, i+1)
		if i >= n {
			return jsonLogMeta{}
		}

		// Determine if this top-level key is one of the level / trace / span fields.
		kind, prio := classifyLogJSONKey(key)
		valStart := i
		valEnd, valType, valEsc, ok := scanJSONValue(s, i)
		if !ok {
			return jsonLogMeta{}
		}
		i = valEnd

		switch kind {
		case logKeyLevel:
			if prio <= levelPrio {
				if lvl, matched := decodeLevelValue(s[valStart:valEnd], valType, valEsc); matched {
					meta.level = lvl
					levelPrio = prio
				}
			}
		case logKeyTrace:
			if prio <= tracePrio && valType == jsonValString {
				if val, ok := decodeStringValue(s[valStart:valEnd], valEsc); ok {
					if b := parseHexID(val, 16); b != nil {
						meta.traceID = b
						tracePrio = prio
					}
				}
			}
		case logKeySpan:
			if prio <= spanPrio && valType == jsonValString {
				if val, ok := decodeStringValue(s[valStart:valEnd], valEsc); ok {
					if b := parseHexID(val, 8); b != nil {
						meta.spanID = b
						spanPrio = prio
					}
				}
			}
		}

		i = skipWS(s, i)
		if i >= n {
			return jsonLogMeta{}
		}
		if s[i] == ',' {
			i++
			continue
		}
		if s[i] == '}' {
			if i != n-1 {
				return jsonLogMeta{}
			}
			meta.valid = true
			return meta
		}
		return jsonLogMeta{}
	}
}

const (
	logKeyNone = iota
	logKeyLevel
	logKeyTrace
	logKeySpan
)

func classifyLogJSONKey(k string) (kind, prio int) {
	switch k {
	case "level":
		return logKeyLevel, 0
	case "severity":
		return logKeyLevel, 1
	case "lvl":
		return logKeyLevel, 2
	case "log.level":
		return logKeyLevel, 3
	case "levelname":
		return logKeyLevel, 4
	case "trace_id":
		return logKeyTrace, 0
	case "traceId":
		return logKeyTrace, 1
	case "trace.id":
		return logKeyTrace, 2
	case "span_id":
		return logKeySpan, 0
	case "spanId":
		return logKeySpan, 1
	case "span.id":
		return logKeySpan, 2
	default:
		return logKeyNone, 0
	}
}

const (
	jsonValOther = iota
	jsonValString
	jsonValNumber
)

func skipWS(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func scanStrEnd(s string, start int) (end int, hasEsc bool, ok bool) {
	for i := start; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			return i, hasEsc, true
		}
		if c == '\\' {
			hasEsc = true
			i++
			if i >= len(s) {
				return 0, true, false
			}
		} else if c < 0x20 {
			return 0, hasEsc, false
		}
	}
	return 0, hasEsc, false
}

func scanJSONValue(s string, start int) (end int, valType int, hasEsc bool, ok bool) {
	n := len(s)
	if start >= n {
		return 0, 0, false, false
	}
	switch s[start] {
	case '"':
		e, esc, valid := scanStrEnd(s, start+1)
		if !valid {
			return 0, 0, false, false
		}
		return e + 1, jsonValString, esc, true
	case '{', '[':
		var stackBuf [64]byte
		stack := stackBuf[:0]
		for i := start; i < n; {
			switch s[i] {
			case '"':
				e, _, valid := scanStrEnd(s, i+1)
				if !valid {
					return 0, 0, false, false
				}
				i = e + 1
			case '{':
				if len(stack) >= 10000 {
					return 0, 0, false, false
				}
				stack = append(stack, '}')
				i++
			case '[':
				if len(stack) >= 10000 {
					return 0, 0, false, false
				}
				stack = append(stack, ']')
				i++
			case '}', ']':
				if len(stack) == 0 || stack[len(stack)-1] != s[i] {
					return 0, 0, false, false
				}
				stack = stack[:len(stack)-1]
				i++
				if len(stack) == 0 {
					return i, jsonValOther, false, true
				}
			default:
				i++
			}
		}
		return 0, 0, false, false
	case 't':
		if strings.HasPrefix(s[start:], "true") {
			return start + 4, jsonValOther, false, true
		}
		return 0, 0, false, false
	case 'f':
		if strings.HasPrefix(s[start:], "false") {
			return start + 5, jsonValOther, false, true
		}
		return 0, 0, false, false
	case 'n':
		if strings.HasPrefix(s[start:], "null") {
			return start + 4, jsonValOther, false, true
		}
		return 0, 0, false, false
	default:
		// Number
		i := start
		if s[i] == '-' {
			i++
		}
		if i >= n || s[i] < '0' || s[i] > '9' {
			return 0, 0, false, false
		}
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i < n && s[i] == '.' {
			i++
			if i >= n || s[i] < '0' || s[i] > '9' {
				return 0, 0, false, false
			}
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		if i < n && (s[i] == 'e' || s[i] == 'E') {
			i++
			if i < n && (s[i] == '+' || s[i] == '-') {
				i++
			}
			if i >= n || s[i] < '0' || s[i] > '9' {
				return 0, 0, false, false
			}
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
		}
		return i, jsonValNumber, false, true
	}
}

func decodeStringValue(raw string, hasEsc bool) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", false
	}
	if !hasEsc {
		return raw[1 : len(raw)-1], true
	}
	var out string
	if json.Unmarshal([]byte(raw), &out) != nil {
		return "", false
	}
	return out, true
}

func decodeLevelValue(raw string, valType int, hasEsc bool) (string, bool) {
	switch valType {
	case jsonValString:
		return decodeStringValue(raw, hasEsc)
	case jsonValNumber:
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return "", false
		}
		// pino/bunyan numeric levels.
		switch {
		case n >= 60:
			return "fatal", true
		case n >= 50:
			return "error", true
		case n >= 40:
			return "warn", true
		case n >= 30:
			return "info", true
		case n >= 20:
			return "debug", true
		case n > 0:
			return "trace", true
		}
	}
	return "", false
}

var levelWord = regexp.MustCompile(`(?i)(?:^|[^a-z])(trace|debug|info|notice|warn|warning|error|err|fatal|panic|critical|crit|emerg|alert)(?:[^a-z]|$)`)
var logfmtLevel = regexp.MustCompile(`(?i)(?:^|\s)(?:level|lvl|severity)=["']?([a-z]+)`)

// severity detects a line's level from a JSON level field, a logfmt level=..., or a level word
// near the start of the line. Undetected lines are INFO on stdout and ERROR on stderr.
func severity(line string, stderr bool) (logspb.SeverityNumber, string) {
	return severityWithMeta(line, stderr, parseJSONLogMeta(line))
}

func severityWithMeta(line string, stderr bool, jm jsonLogMeta) (logspb.SeverityNumber, string) {
	if jm.valid && jm.level != "" {
		if n, t := levelNumber(jm.level); n != logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED {
			return n, t
		}
	}
	if m := logfmtLevel.FindStringSubmatch(line); m != nil {
		if n, t := levelNumber(m[1]); n != logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED {
			return n, t
		}
	}
	head := line
	if len(head) > 64 {
		head = head[:64]
	}
	if m := levelWord.FindStringSubmatch(head); m != nil {
		if n, t := levelNumber(m[1]); n != logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED {
			return n, t
		}
	}
	if stderr {
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	}
	return logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
}

func levelNumber(level string) (logspb.SeverityNumber, string) {
	switch strings.ToLower(level) {
	case "trace":
		return logspb.SeverityNumber_SEVERITY_NUMBER_TRACE, "TRACE"
	case "debug":
		return logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG, "DEBUG"
	case "info", "information", "notice":
		return logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
	case "warn", "warning":
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN"
	case "error", "err":
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	case "fatal", "panic", "critical", "crit", "emerg", "emergency", "alert":
		return logspb.SeverityNumber_SEVERITY_NUMBER_FATAL, "FATAL"
	}
	return logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED, ""
}

var (
	logfmtTraceID = regexp.MustCompile(`(?i)(?:^|\s)(?:trace_id|traceId)=["']?([0-9a-f]{32})["']?(?:$|\s|[,;])`)
	logfmtSpanID  = regexp.MustCompile(`(?i)(?:^|\s)(?:span_id|spanId)=["']?([0-9a-f]{16})["']?(?:$|\s|[,;])`)
)

// extractTraceContext parses W3C 32-hex trace_id (16 bytes) and 16-hex span_id (8 bytes)
// from structured JSON or logfmt log lines for OTLP trace-log correlation.
func extractTraceContext(line string) (traceID, spanID []byte) {
	return extractTraceContextWithMeta(line, parseJSONLogMeta(line))
}

func extractTraceContextWithMeta(line string, jm jsonLogMeta) (traceID, spanID []byte) {
	if jm.valid && (len(jm.traceID) > 0 || len(jm.spanID) > 0) {
		return jm.traceID, jm.spanID
	}
	if m := logfmtTraceID.FindStringSubmatch(line); m != nil {
		traceID = parseHexID(m[1], 16)
	}
	if m := logfmtSpanID.FindStringSubmatch(line); m != nil {
		spanID = parseHexID(m[1], 8)
	}
	return traceID, spanID
}

func parseHexID(raw string, wantBytes int) []byte {
	raw = strings.TrimSpace(raw)
	if len(raw) != wantBytes*2 {
		return nil
	}
	b, err := hex.DecodeString(raw)
	if err != nil || len(b) != wantBytes {
		return nil
	}
	nonZero := false
	for _, x := range b {
		if x != 0 {
			nonZero = true
			break
		}
	}
	if !nonZero {
		return nil
	}
	return b
}
