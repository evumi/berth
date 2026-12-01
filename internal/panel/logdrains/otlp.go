package logdrains

import (
	"encoding/hex"
	"encoding/json"
	"regexp"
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

func (r resource) key() string {
	return strings.Join([]string{r.OrgID, r.ProjectID, r.EnvironmentID, r.ServiceID, r.DeploymentID, r.InstanceID, r.NodeID}, "|")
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
	scopes := map[string]*logspb.ScopeLogs{}
	for _, r := range recs {
		k := r.res.key()
		sl, ok := scopes[k]
		if !ok {
			sl = &logspb.ScopeLogs{Scope: &commonpb.InstrumentationScope{Name: "berth", Version: version}}
			scopes[k] = sl
			req.ResourceLogs = append(req.ResourceLogs, &logspb.ResourceLogs{
				Resource:  &resourcepb.Resource{Attributes: r.res.attributes()},
				ScopeLogs: []*logspb.ScopeLogs{sl},
			})
		}
		num, text := severity(r.line, r.stderr)
		stream, source := "stdout", "runtime"
		if r.stderr {
			stream = "stderr"
		}
		if r.build {
			source = "build"
		} else if r.system {
			source = "berth"
		}
		lr := &logspb.LogRecord{
			TimeUnixNano:         uint64(r.at.UnixNano()),
			ObservedTimeUnixNano: uint64(r.observed.UnixNano()),
			SeverityNumber:       num,
			SeverityText:         text,
			Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: validUTF8(r.line)}},
			Attributes:           []*commonpb.KeyValue{str("berth.log.source", source)},
		}
		if !r.build {
			lr.Attributes = append(lr.Attributes, str("log.iostream", stream))
		}
		if !r.system {
			if tid, sid := extractTraceContext(r.line); len(tid) > 0 || len(sid) > 0 {
				lr.TraceId = tid
				lr.SpanId = sid
			}
		}
		sl.LogRecords = append(sl.LogRecords, lr)
	}
	return req
}

var levelWord = regexp.MustCompile(`(?i)(?:^|[^a-z])(trace|debug|info|notice|warn|warning|error|err|fatal|panic|critical|crit|emerg|alert)(?:[^a-z]|$)`)
var logfmtLevel = regexp.MustCompile(`(?i)(?:^|\s)(?:level|lvl|severity)=["']?([a-z]+)`)

// severity detects a line's level from a JSON level field, a logfmt level=..., or a level word
// near the start of the line. Undetected lines are INFO on stdout and ERROR on stderr.
func severity(line string, stderr bool) (logspb.SeverityNumber, string) {
	if lvl := jsonLevel(line); lvl != "" {
		if n, t := levelNumber(lvl); n != logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED {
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

func jsonLevel(line string) string {
	s := strings.TrimSpace(line)
	if len(s) < 2 || s[0] != '{' || len(s) > 64<<10 {
		return ""
	}
	var v map[string]json.RawMessage
	if json.Unmarshal([]byte(s), &v) != nil {
		return ""
	}
	for _, k := range []string{"level", "severity", "lvl", "log.level", "levelname"} {
		raw, ok := v[k]
		if !ok {
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return text
		}
		var n float64
		if json.Unmarshal(raw, &n) == nil {
			// pino/bunyan numeric levels.
			switch {
			case n >= 60:
				return "fatal"
			case n >= 50:
				return "error"
			case n >= 40:
				return "warn"
			case n >= 30:
				return "info"
			case n >= 20:
				return "debug"
			case n > 0:
				return "trace"
			}
		}
	}
	return ""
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
	s := strings.TrimSpace(line)
	if len(s) >= 2 && s[0] == '{' && len(s) <= 64<<10 {
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(s), &obj) == nil {
			for _, k := range []string{"trace_id", "traceId", "trace.id"} {
				if raw, ok := obj[k]; ok {
					var val string
					if json.Unmarshal(raw, &val) == nil {
						if b := parseHexID(val, 16); b != nil {
							traceID = b
							break
						}
					}
				}
			}
			for _, k := range []string{"span_id", "spanId", "span.id"} {
				if raw, ok := obj[k]; ok {
					var val string
					if json.Unmarshal(raw, &val) == nil {
						if b := parseHexID(val, 8); b != nil {
							spanID = b
							break
						}
					}
				}
			}
			if len(traceID) > 0 || len(spanID) > 0 {
				return traceID, spanID
			}
		}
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
