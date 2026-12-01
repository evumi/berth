package core

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// ScriptVersion is immutable. Source contains code, never platform credentials.
type ScriptVersion struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"project_id"`
	Kind      string    `json:"kind"`
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	SHA256    string    `json:"sha256"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

func (v ScriptVersion) Validate() error {
	switch v.Kind {
	case "request", "webhook", "deploy", "notification", "otel_sampling", "otel_alert", "otel_error_group":
	default:
		return ErrInvalid
	}
	if len(v.Source) == 0 || len(v.Source) > 64<<10 || len(v.Name) == 0 || len(v.Name) > 100 {
		return ErrInvalid
	}
	sum := sha256.Sum256([]byte(v.Source))
	if v.SHA256 != hex.EncodeToString(sum[:]) {
		return ErrInvalid
	}
	return nil
}

// ScriptBinding activates an exact immutable version. Empty VersionID disables.
// A binding applies to every environment of its project.
type ScriptBinding struct {
	ProjectID  string `json:"project_id"`
	Kind       string `json:"kind"`
	VersionID  string `json:"version_id"`
	FailClosed bool   `json:"fail_closed"`
	Revision   int64  `json:"revision"`
}
type ScriptDecision struct {
	DeploymentID string    `json:"deployment_id"`
	VersionID    string    `json:"version_id"`
	Allow        bool      `json:"allow"`
	Reason       string    `json:"reason"`
	At           time.Time `json:"at"`
}
type ScriptProfile struct {
	VersionID  string `json:"version_id"`
	Source     string `json:"source"`
	SHA256     string `json:"sha256"`
	FailClosed bool   `json:"fail_closed"`
}
