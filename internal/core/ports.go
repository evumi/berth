package core

import (
	"context"
	"time"
)

// Interfaces the API layer consumes and the orchestrator side implements. They live here so
// both can be written in parallel against the same signatures.

type LogLine struct {
	InstanceID string    `json:"instance_id"`
	At         time.Time `json:"at"`
	Stderr     bool      `json:"stderr"`
	Line       string    `json:"line"` // already redacted by the agent
}

type LogOptions struct {
	InstanceID string // empty: all live instances of the service in the environment
	Tail       int
	Follow     bool
	Since      time.Time
}

// LogSource streams container logs. The channel closes when ctx ends or the stream finishes.
// Callers have already checked that serviceID and envID belong to orgID.
type LogSource interface {
	ServiceLogs(ctx context.Context, orgID, serviceID, envID string, opts LogOptions) (<-chan LogLine, error)
}

// DeployUpdate is one message on a deployment's live stream. Exactly one field is set.
type DeployUpdate struct {
	Status   DeployStatus `json:"status,omitempty"`
	Event    *DeployEvent `json:"event,omitempty"`
	BuildLog []byte       `json:"build_log,omitempty"`
}

// DeployNotifier connects the API with the orchestrator. The API creates queued Deployment rows
// itself and then calls Kick; cancellation is a status CAS (queued|building|starting → cancelled)
// done by the API followed by Kick.
type DeployNotifier interface {
	Kick()
	// Subscribe returns live updates for one deployment until unsubscribe is called or the
	// deployment reaches a terminal status (then the channel closes).
	Subscribe(orgID, deploymentID string) (updates <-chan DeployUpdate, unsubscribe func())
}

// NodeAdmin manages nodes (platform admin only; the API checks that).
type NodeAdmin interface {
	// CreateJoinToken returns the plain token once, and the one-line install command.
	CreateJoinToken(ctx context.Context, ingress bool, createdBy string) (token, command string, expires time.Time, err error)
	RemoveNode(ctx context.Context, nodeID string) error
}

// CertRequester is told about new or removed hostnames so certificates follow domains.
type CertRequester interface {
	DomainsChanged()
}

// RouteRefresher re-renders and pushes routes, e.g. after a domain is added or a service removed.
type RouteRefresher interface {
	RefreshRoutes(ctx context.Context) error
}

// ServiceStopper stops and removes every instance of a service (service deletion).
type ServiceStopper interface {
	StopService(ctx context.Context, orgID, serviceID string) error
}

// Teardown deletes services and projects with everything they run (ARCHITECTURE §17): the
// deployments in progress are cancelled first, every container is stopped and removed (queued
// durably per node when a node cannot be reached), routes and domains go, and volumes are
// removed once the containers are gone. Backups in S3 are kept.
type Teardown interface {
	DeleteService(ctx context.Context, orgID, serviceID string) (*TeardownReport, error)
	DeleteProject(ctx context.Context, orgID, projectID string) (*TeardownReport, error)
}

// TeardownReport says what a delete stopped and removed (audit, API response). It never
// carries a variable value.
type TeardownReport struct {
	Services []string `json:"services"` // service ids deleted
	// Containers stopped and removed now, and queued for a node that could not be reached.
	ContainersStopped int `json:"containers_stopped"`
	ContainersQueued  int `json:"containers_queued"`
	// Deployments cancelled (queued or in progress).
	DeploymentsCancelled int `json:"deployments_cancelled"`
	// Volumes removed now (Docker volume names) and volume removals queued for a node that
	// could not be reached or that still had a container using them.
	VolumesRemoved []string `json:"volumes_removed"`
	VolumesQueued  int      `json:"volumes_queued"`
	// Domains released (hostnames; their certificates are no longer renewed).
	Domains []string `json:"domains"`
	// ExternalPorts closed (database external access).
	ExternalPorts []int `json:"external_ports"`
	// UnlinkedVariables are generated link variables removed from services that were linked
	// to a deleted database ("<service id>/<environment id>/<key>"; keys only, never values).
	UnlinkedVariables []string `json:"unlinked_variables"`
	// Warnings are steps that did not complete now and finish later (route pushes, queued
	// removals).
	Warnings []string `json:"warnings,omitempty"`
}

// TerminalRequest opens an interactive TTY shell in a managed service instance or isolated
// sandbox container (ARCHITECTURE §13). Callers have already loaded the instance or sandbox
// through its org. Exactly one of InstanceID or (SandboxID + OrgID) must be set.
type TerminalRequest struct {
	InstanceID  string
	SandboxID   string
	OrgID       string
	ContainerID string
	Argv        []string // empty: the agent starts the first of /bin/sh, /bin/bash, /bin/ash, busybox sh
	Cols, Rows  int
}

// TerminalEvent is one message of a terminal session: output bytes, or Started once the
// process runs.
type TerminalEvent struct {
	Data    []byte
	Started bool
	Shell   string // with Started
}

// TerminalEnd says how a session ended. Code is empty for a normal exit or a close, else
// not_found | no_shell | session_limit | idle_timeout | max_duration | invalid | input_overflow |
// output_overflow | node_offline | node_busy | unavailable | internal. ExitCode is -1 when unknown.
type TerminalEnd struct {
	ExitCode int
	Code     string
	Message  string
}

// TerminalSession is a running terminal. Events closes when the session ends; End is valid
// after that. Close hangs the process up; it is safe to call more than once.
type TerminalSession interface {
	Events() <-chan TerminalEvent
	End() TerminalEnd
	Input(data []byte) error
	Resize(cols, rows int) error
	Close()
}

// TerminalOpener relays terminals to node agents (agentsrv.Registry).
type TerminalOpener interface {
	OpenTerminal(ctx context.Context, nodeID string, req TerminalRequest) (TerminalSession, error)
}
