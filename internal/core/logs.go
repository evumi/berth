package core

import (
	"strings"
	"time"
	"unicode/utf8"
)

// RuntimeLogLine is one stored line of a container's output (ARCHITECTURE §7 "Runtime log
// history"). Line is the agent's already-redacted text; the panel never sees the original.
type RuntimeLogLine struct {
	ID            int64     `json:"id"`
	OrgID         string    `json:"-"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	DeploymentID  string    `json:"deployment_id"`
	InstanceID    string    `json:"instance_id"`
	NodeID        string    `json:"node_id"`
	At            time.Time `json:"at"`
	Stderr        bool      `json:"stderr"`
	Line          string    `json:"line"`
	// System marks a line the panel wrote itself (a "lines were dropped" notice), never
	// container output. Clients use it, not the text, to style such lines.
	System bool `json:"system"`
}

// RuntimeLogLineMax is the longest stored line in bytes; longer lines are cut there, on a rune
// boundary.
const RuntimeLogLineMax = 16 << 10

// CleanRuntimeLogLine cuts s to at most max bytes without splitting a UTF-8 sequence and
// replaces invalid UTF-8 with U+FFFD, so the line is valid for JSON, SQLite text and OTLP
// (proto3 strings must be UTF-8). max <= 0 means RuntimeLogLineMax.
func CleanRuntimeLogLine(s string, max int) string {
	if max <= 0 {
		max = RuntimeLogLineMax
	}
	if len(s) > max {
		cut := max
		// Back up to the start of the sequence the cut lands in (at most 3 continuation bytes).
		for i := 0; i < 3 && cut > 0 && s[cut]&0xC0 == 0x80; i++ {
			cut--
		}
		s = s[:cut]
	}
	if utf8.ValidString(s) {
		return s
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) > max { // replacement characters are 3 bytes; cut again on a boundary
		return CleanRuntimeLogLine(s, max)
	}
	return s
}

// LogDrain protocols.
const (
	LogDrainHTTP = "http" // OTLP/HTTP protobuf
	LogDrainGRPC = "grpc" // OTLP/gRPC
)

// LogDrainHeader is the metadata of one custom header; its value is sealed and never returned.
type LogDrainHeader struct {
	Name  string `json:"name"`
	Last4 string `json:"last4"`
}

// LogDrain exports an org's runtime (and optionally build) logs to an OTLP endpoint.
// ProjectIDs empty means every project of the org.
type LogDrain struct {
	ID               string           `json:"id"`
	OrgID            string           `json:"-"`
	Name             string           `json:"name"`
	Protocol         string           `json:"protocol"`
	Endpoint         string           `json:"endpoint"`
	Headers          []LogDrainHeader `json:"headers"`
	ProjectIDs       []string         `json:"project_ids"`
	IncludeBuildLogs bool             `json:"include_build_logs"`
	Enabled          bool             `json:"enabled"`
	CreatedBy        string           `json:"created_by,omitempty"`
	CreatedAt        time.Time        `json:"created_at"`
	UpdatedAt        time.Time        `json:"updated_at"`
	// Persisted delivery outcome (survives restarts); counters live in LogDrainStatus.
	LastSuccessAt  time.Time `json:"-"`
	LastErrorAt    time.Time `json:"-"`
	LastErrorClass string    `json:"-"`
}

// LogDrainStatus is a drain's delivery state. Counters count log records since the panel
// started; the times and the error class survive restarts.
type LogDrainStatus struct {
	LastSuccessAt  time.Time `json:"last_success_at"`
	LastErrorAt    time.Time `json:"last_error_at"`
	LastErrorClass string    `json:"last_error_class"`
	Sent           int64     `json:"sent"`
	Dropped        int64     `json:"dropped"`
	Failed         int64     `json:"failed"`
	Queued         int       `json:"queued"`
}

// LogDrainTestResult is the outcome of sending one test record.
type LogDrainTestResult struct {
	OK         bool   `json:"ok"`
	ErrorClass string `json:"error_class,omitempty"`
	StatusCode int    `json:"status_code,omitempty"`
}
