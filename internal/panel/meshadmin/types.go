// Package meshadmin is the panel's side of the mesh's Headscale: what it is and how it does
// (for every Headscale the panel talks to), and, once an admin hands it over, installing,
// upgrading, rolling back and restarting it, its certificate and its API key
// (docs/proposals/managed-headscale.md). The work on the machine itself is done as root by
// "berth-panel headscale" (internal/panel/headscale), started by the control node's agent.
package meshadmin

import (
	"time"

	"github.com/evumi/berth/internal/panel/headscale"
)

// Modes.
const (
	ModeDisabled = "disabled" // no Headscale configured: a single node, or a private LAN
	ModeExternal = "external" // configured, watched, run by the operator
	ModeManaged  = "managed"  // handed over to Berth
)

// Certificate modes of a managed Headscale.
const (
	CertFiles = "files" // something else (Certbot) renews and writes the files
	CertBerth = "berth" // the panel issues, installs and renews
)

// Health states.
const (
	HealthOK      = "ok"
	HealthDown    = "down"
	HealthUnknown = "unknown" // not asked yet, or an operation is running on it
)

// Status is GET /platform/mesh (docs/API.md "Mesh"). It never carries a key.
type Status struct {
	Mode string `json:"mode"`
	// ConfigSource is where the Headscale settings come from: "flags" (start-up flags or
	// BERTH_HEADSCALE_*, which win), "database" (set up from the page), "" (none).
	ConfigSource string `json:"config_source"`
	// PrivateNetwork: several nodes reach each other without a mesh (--backend-ip).
	PrivateNetwork bool   `json:"private_network"`
	LoginServer    string `json:"login_server"`
	Container      string `json:"container"`

	Health      string     `json:"health"`
	HealthSince *time.Time `json:"health_since"`
	HealthError string     `json:"health_error"`
	Version     string     `json:"version"` // "": could not be read
	NodesOnline int        `json:"nodes_online"`
	NodesTotal  int        `json:"nodes_total"`
	MemoryMB    *int       `json:"memory_mb"` // null: not reported
	CheckedAt   *time.Time `json:"checked_at"`

	Certificates []Certificate `json:"certificates"`
	CertMode     string        `json:"cert_mode"` // "" unless managed
	// CertBerthBlocked is why the certificate cannot be handed over to Berth (null: it can).
	CertBerthBlocked *Reason `json:"cert_berth_blocked"`
	APIKey           APIKey  `json:"api_key"`

	// Adoption is the check whether Berth can take the Headscale over; null while managed or
	// disabled.
	Adoption *Adoption `json:"adoption"`
	// Drift: the managed container was changed outside Berth, so every operation is refused
	// until an admin looks at it and takes it over again.
	Drift     *Reason    `json:"drift"`
	ManagedAt *time.Time `json:"managed_at"`

	Upgrade   Upgrade    `json:"upgrade"`
	Operation *Operation `json:"operation"` // running or last one; null: none yet
	Issues    []Issue    `json:"issues"`
	// Setup is what one-click set-up would use; null unless disabled.
	Setup *SetupInfo `json:"setup"`
}

// Certificate is what a TLS handshake with one of the mesh's public names showed.
type Certificate struct {
	Host     string     `json:"host"`
	NotAfter *time.Time `json:"not_after"`
	Issuer   string     `json:"issuer"`
	Error    string     `json:"error"`
	// RestartNeeded: the certificate on disk is newer than the one being served (managed only).
	RestartNeeded bool `json:"restart_needed"`
}

// APIKey is the key the panel calls Headscale with.
type APIKey struct {
	Prefix    string     `json:"prefix"`
	ExpiresAt *time.Time `json:"expires_at"`
	Source    string     `json:"source"` // "environment", "database", ""
	// Rotates: Berth replaces it before it expires (managed, and kept in the database).
	Rotates bool   `json:"rotates"`
	Error   string `json:"error"`
}

// Reason is a machine-readable code (the page translates it) with an English message for
// clients that do not know the code. Params fill the translation.
type Reason = headscale.Reason

// Adoption is the last check, read-only on the machine.
type Adoption struct {
	Available bool       `json:"available"`
	Reasons   []Reason   `json:"reasons"` // why not; empty when available
	CheckedAt *time.Time `json:"checked_at"`
}

// Upgrade is what the updates page shows.
type Upgrade struct {
	Available bool     `json:"available"`
	Target    string   `json:"target"`  // the version this Berth release is verified with
	Blocked   []Reason `json:"blocked"` // why it cannot start now
	// RelayedNodes lose each other while Headscale restarts: they reach peers through its DERP.
	RelayedNodes []NodeRef `json:"relayed_nodes"`
	// Previous: the version a manual rollback would return to, kept until PreviousUntil.
	Previous      string     `json:"previous"`
	PreviousUntil *time.Time `json:"previous_until"`
}

type NodeRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Operation kinds.
const (
	OpSetup       = "setup"
	OpUpgrade     = "upgrade"
	OpRollback    = "rollback"
	OpRestart     = "restart"
	OpCertificate = "certificate"
)

// Operation states. A rolled back operation ended with the old version running again.
const (
	OpRunning    = "running"
	OpDone       = "done"
	OpFailed     = "failed"
	OpRolledBack = "rolled_back"
)

// Operation is the running or last operation. Steps, in order:
//
//	setup        preflight, dns, certificate, install, api_key, restart, join
//	upgrade      prepare, pull, backup, trial, switch, verify, nodes, commit
//	rollback     prepare, switch, verify, commit
//	restart      restart, verify
//	certificate  issue, install, restart, verify
type Operation struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	State      string     `json:"state"`
	Step       string     `json:"step"`
	From       string     `json:"from"`
	To         string     `json:"to"`
	Error      string     `json:"error"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	// MissingNodes were in the mesh before the operation and did not come back.
	MissingNodes []NodeRef `json:"missing_nodes"`
	// DNS: the record the admin has to add while the "dns" step waits.
	DNS *DNSRecord `json:"dns,omitempty"`
	// Cancelling: a set-up that is being given up. Once it is, there is no operation.
	Cancelling bool `json:"cancelling,omitempty"`
}

type DNSRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// Issue severities.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Issue codes. Those about single nodes list them in Nodes; the page shows them there.
const (
	IssueDown            = "control_down"       // params: since
	IssueVersionConflict = "version_conflict"   // nodes; params: version, min_version
	IssueHoldTailscale   = "hold_tailscale"     // do not upgrade Tailscale; params: version, min_version
	IssueInsecure        = "insecure_version"   // params: version, min_version
	IssueOldTailscale    = "old_tailscale"      // nodes; params: min_version
	IssueUnverified      = "unverified_version" // params: version
	IssueCertExpiring    = "cert_expiring"      // params: host, days (negative: expired)
	IssueCertRestart     = "cert_restart"       // params: host
	IssueKeyExpiring     = "api_key_expiring"   // params: days (negative: expired)
	IssueKeyRefused      = "api_key_refused"    // Headscale does not accept the panel's API key
	IssueUpgradeFailed   = "upgrade_failed"     // params: from, to, state
	IssueRollbackFailed  = "rollback_failed"    // params: from, to, state
	IssueNodesMissing    = "nodes_missing"      // nodes
	IssueCertOverwritten = "cert_overwritten"   // params: host
	IssueEnvKeyUnused    = "env_api_key_unused" // the key in panel.env is no longer used
)

type Issue struct {
	Code     string            `json:"code"`
	Severity string            `json:"severity"`
	Message  string            `json:"message"` // English fallback
	Params   map[string]string `json:"params,omitempty"`
	Nodes    []NodeRef         `json:"nodes,omitempty"`
}

// SetupInfo is what the page offers before a set-up.
type SetupInfo struct {
	Domain     string   `json:"domain"`      // suggested, "mesh.<platform domain>" ("": none)
	PublicIP   string   `json:"public_ip"`   // where the domain must point
	DNSManaged bool     `json:"dns_managed"` // the record is created through a connected DNS provider
	Blocked    []Reason `json:"blocked"`     // empty: ready
	// TailscaleCommand installs the verified client ("": it is installed).
	TailscaleCommand string `json:"tailscale_command"`
}
