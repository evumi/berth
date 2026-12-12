package catalog

import (
	"encoding/json"
	"fmt"
	"mime"
	"strings"
)

// Error codes the panel documents with safe English messages (docs/API.md). Anything else is
// shown as a bare status so a proxy's words never reach the terminal or a model.
var knownErrorCodes = map[string]bool{
	"not_found": true, "version_conflict": true, "conflict": true, "invalid": true, "forbidden": true, "unauthorized": true, "quota_exceeded": true,
	"internal": true, "rate_limited": true, "unavailable": true, "not_implemented": true, "too_large": true, "durability_unknown": true,
	"storage_unreachable": true, "capability_disabled": true, "read_only": true, "kv_full": true, "confirm_required": true,
	"write_outcome_unknown": true, "query_timeout": true, "database_permission": true, "database_busy": true,
	// DNS provider / certificate scope errors (docs/DNS-PROVIDERS-AND-DB-TLS.md §5).
	"no_provider_for_zone": true, "ambiguous_provider": true, "shared_name_not_owned": true,
	"certificate_pending": true, "publicly_trusted": true,
	// A paused service takes no deployment, scale or run (docs/API.md "Pause and resume").
	"service_paused": true,
	// A release freeze holds production releases (docs/API.md "Release controls").
	"release_frozen": true,
	// A deployment-region change would strand node-local data (docs/API.md "Deployment regions").
	"data_migration_required": true,
	// Deleting a DNS provider that certificates still renew through (docs/API.md "Organization
	// HTTPS certificates"): name a replacement, or the organizations still use it.
	"provider_in_use": true, "provider_shared_in_use": true,
	// A remote template could not be fetched; nothing was created (docs/API.md "Templates").
	"template_fetch_failed": true,
	// Storage clusters (docs/API.md "Object storage"): one change at a time, majority rules.
	"cluster_busy": true, "quorum": true,
	// Nodes and agents.
	"agent_outdated": true, "agent_too_old": true, "deregistered": true, "node_busy": true, "node_offline": true, "node_unreachable": true,
	"instance_conflict": true, "instance_unverified": true, "ipv6_unverified": true, "not_running": true, "not_ready": true,
	"still_finishing": true, "timeout": true, "output_overflow": true, "system_resolver": true,
	// Other documented codes.
	"analytics_in_use": true, "github_error": true, "https_redirect": true, "kind_unsupported": true,
	"not_integration": true, "not_production": true, "plugin_disabled": true, "queue_full": true, "secret_key_name": true,
	"secret_pattern": true, "upload_offset": true, "url_not_allowed": true,
}

// IsKnownErrorCode reports whether code is one whose message the CLI shows (the panel's own
// consistency test checks that every documented code is here).
func IsKnownErrorCode(code string) bool { return knownErrorCodes[code] }

// PanelErrorDetail is a documented panel error, safe to show.
type PanelErrorDetail struct {
	Code, Message, Field, RequiredScope, LiveDeploymentID string
	// Candidates is set for ambiguous_provider only (docs/DNS-PROVIDERS-AND-DB-TLS.md §3.3):
	// the DNS provider ids the caller can resubmit with --provider.
	Candidates []string
}

// ParsePanelError returns the documented error in a JSON error body, or false for anything
// else (unknown codes, other media types, a proxy's page).
func ParsePanelError(contentType string, body []byte) (PanelErrorDetail, bool) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return PanelErrorDetail{}, false
	}
	var envelope struct {
		LiveDeploymentID string `json:"live_deployment_id"`
		Error            struct {
			Code          string   `json:"code"`
			Message       string   `json:"message"`
			Field         string   `json:"field"`
			RequiredScope string   `json:"required_scope"`
			Candidates    []string `json:"candidates"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) != nil {
		return PanelErrorDetail{}, false
	}
	e := envelope.Error
	if !knownErrorCodes[e.Code] || e.Message == "" {
		return PanelErrorDetail{}, false
	}
	if e.Code != "version_conflict" || ValidID(envelope.LiveDeploymentID) != nil {
		envelope.LiveDeploymentID = ""
	}
	return PanelErrorDetail{LiveDeploymentID: envelope.LiveDeploymentID, Code: e.Code, Message: e.Message, Field: e.Field, RequiredScope: e.RequiredScope, Candidates: e.Candidates}, true
}

// PanelError formats a documented panel error as one quoted line, or "" when the body is not
// one. Control characters are quoted so an error cannot inject terminal escape sequences.
func PanelError(contentType string, body []byte) string {
	e, ok := ParsePanelError(contentType, body)
	if !ok {
		return ""
	}
	return FormatPanelError(e)
}

// FormatPanelError is PanelError for an already parsed error. A caller with its own hint for
// a missing scope clears RequiredScope first.
func FormatPanelError(e PanelErrorDetail) string {
	detail := e.Code + ": " + e.Message
	if e.Field != "" {
		detail += " (field: " + e.Field + ")"
	}
	if len(e.Candidates) > 0 {
		detail += "; candidates: " + strings.Join(e.Candidates, ", ")
	}
	if e.RequiredScope != "" {
		detail += "; sign in again and grant scope " + e.RequiredScope
	}
	return fmt.Sprintf("%q", detail)
}
