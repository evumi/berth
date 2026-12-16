package core

import (
	"strings"
	"time"
)

const EdgeLogLimit = 200

const EdgeBackendErrorMessage = "edge: backend error"

type EdgeLogEntry struct {
	Sequence int64     `json:"sequence"`
	At       time.Time `json:"at"`
	Level    string    `json:"level"`
	Message  string    `json:"message"`
}

type EdgeLogSnapshot struct {
	BootID  string         `json:"boot_id,omitempty"`
	State   string         `json:"state"` // ready, offline, unsupported
	Entries []EdgeLogEntry `json:"entries"`
}

// Only fixed diagnostic messages cross the node boundary. Attributes can contain
// request URLs, tokens, hostnames or raw errors and must never enter this buffer.
var edgeLogMessages = map[string]bool{
	"edge: runtime events lost before collection":                     true,
	"edge: listener started":                                          true,
	"edge: listener stopped":                                          true,
	"edge: routes applied":                                            true,
	"edge: table applied but not persisted":                           true,
	"edge: invalid host skipped":                                      true,
	"edge: invalid backend skipped":                                   true,
	"WAF profiles pending; affected hosts use their failure policy":   true,
	"edge: read table state":                                          true,
	"edge: table state is corrupt; waiting for the panel":             true,
	"edge: saved table not applied":                                   true,
	"edge: gate callback refused":                                     true,
	"edge: backend error":                                             true,
	"edge: backend error (upstream closed connection)":                true,
	"edge: backend error (connection reset)":                          true,
	"edge: backend error (connection refused)":                        true,
	"edge: backend error (dial failed)":                               true,
	"edge: backend error (timeout)":                                   true,
	"edge: backend error (no healthy backend)":                        true,
	"edge: injection budget exhausted; page sent without the toolbar": true,
	"edge proxy is off (--edge off): protected hostnames answer 503 on this node and toolbars are not injected":               true,
	"EDGE PROXY NOT RUNNING: protected hostnames answer 503 on this node until the agent restarts with a free --edge address": true,
	"edge proxy stopped; protected and toolbar hostnames answer 502":                                                          true,
}

func ValidEdgeLogMessage(message string) bool { return edgeLogMessages[message] }

// NormalizeEdgeLogMessage collapses classified backend error messages back to the
// legacy message for older panels whose allowlist predates them.
func NormalizeEdgeLogMessage(message string, detailedBackendErrors bool) string {
	if !detailedBackendErrors && strings.HasPrefix(message, EdgeBackendErrorMessage+" (") {
		return EdgeBackendErrorMessage
	}
	return message
}

type StoredEdgeLog struct {
	ID int64 `json:"id"`
	EdgeLogEntry
}
type EdgeLogPage struct {
	State         string          `json:"state"`
	Entries       []StoredEdgeLog `json:"entries"`
	Next          string          `json:"next"`
	RetentionDays int             `json:"retention_days"`
	MaxMB         int             `json:"max_mb"`
}
