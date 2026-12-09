package core

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrDiagnosticsUnsupported: the node's agent predates instance diagnostics.
var ErrDiagnosticsUnsupported = errors.New("the node's agent is too old to report instance diagnostics")

// ErrDiagnosticsGone: the agent no longer finds the instance's container.
var ErrDiagnosticsGone = errors.New("the instance's container is not on its node")

// InstanceDiagnostics is a read-only view of one running instance built from what the
// container engine reports; nothing runs inside the image, so it works without a shell.
// Environment values are never part of it; the command and process cells are redacted on the
// agent like the container's logs. Pointers are nil where the engine gave no answer; Notes says
// what could not be collected.
type InstanceDiagnostics struct {
	CollectedAt  time.Time  `json:"collected_at"`
	State        string     `json:"state"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	RestartCount int        `json:"restart_count"`
	// ExitCode and ExitMessage describe the last exit; absent while the container has not
	// exited. ExitMessage is the wording the deployment timeline uses.
	ExitCode    *int   `json:"exit_code,omitempty"`
	ExitMessage string `json:"exit_message,omitempty"`
	OOMKilled   bool   `json:"oom_killed"`
	EngineError string `json:"engine_error,omitempty"`

	Image       string   `json:"image"`
	ImageID     string   `json:"image_id,omitempty"`
	RepoDigests []string `json:"repo_digests,omitempty"`
	// Entrypoint and Command are what the container was created with, redacted. CommandOmitted is
	// true when the agent withheld them because the values to redact could not be loaded.
	Entrypoint     []string `json:"entrypoint,omitempty"`
	Command        []string `json:"command,omitempty"`
	CommandOmitted bool     `json:"command_omitted,omitempty"`
	// Runtime is the OCI runtime: runsc (gVisor), runc, crun or empty for the engine default.
	Runtime string `json:"runtime,omitempty"`

	Mounts []DiagnosticMount `json:"mounts"`
	Ports  []DiagnosticPort  `json:"ports"`

	MemoryUsageBytes *int64 `json:"memory_usage_bytes,omitempty"`
	// MemoryLimitBytes is 0 when the container has no memory limit.
	MemoryLimitBytes int64 `json:"memory_limit_bytes"`
	// CPUMilli is 1000 per core in use over the engine's last sampling interval.
	CPUMilli *int `json:"cpu_milli,omitempty"`

	ProcessTitles []string   `json:"process_titles,omitempty"`
	Processes     [][]string `json:"processes,omitempty"`
	Notes         []string   `json:"notes,omitempty"`
}

// DiagnosticMount is one mount of the container. Kind: volume | anonymous_volume | tmpfs | bind.
// Never a host path. SizeBytes is nil when the volume was not sized.
type DiagnosticMount struct {
	Target    string `json:"target"`
	Kind      string `json:"kind"`
	Name      string `json:"name,omitempty"`
	ReadOnly  bool   `json:"read_only"`
	SizeBytes *int64 `json:"size_bytes,omitempty"`
}

// DiagnosticPort is a port the container exposes; HostPort is 0 when it is not published.
type DiagnosticPort struct {
	ContainerPort int    `json:"container_port"`
	Protocol      string `json:"protocol"`
	HostPort      int    `json:"host_port,omitempty"`
}

// InstanceDiagnoser asks a node's agent for the diagnostics of an instance's container
// (agentsrv.Registry). Callers have loaded the instance through its org. It fails with
// ErrDiagnosticsUnsupported for an old agent and ErrDiagnosticsGone for a missing container.
type InstanceDiagnoser interface {
	DiagnoseInstance(ctx context.Context, nodeID, instanceID, containerID string) (*InstanceDiagnostics, error)
}

// InstanceExitMessage words a container exit for people (the deployment timeline and the
// diagnostics view). action "oom" is the engine's out-of-memory event. Exit code 137 only says
// SIGKILL: with a memory limit it is reported as "usually out of memory", since gVisor may not
// raise the oom event; without one it stays a plain SIGKILL. memoryMB is the container's memory
// limit, 0 for none.
func InstanceExitMessage(instanceID, action string, exitCode int32, memoryMB int) string {
	id := instanceID
	if action == "oom" {
		if memoryMB > 0 {
			return fmt.Sprintf("Instance %s hit its container memory limit (%d MB) and was killed (out of memory).", id, memoryMB)
		}
		return fmt.Sprintf("Instance %s hit its container memory limit and was killed (out of memory).", id)
	}
	if exitCode == 137 {
		if memoryMB > 0 {
			return fmt.Sprintf("Instance %s was killed (exit code 137, usually out of memory; its container memory limit is %d MB).", id, memoryMB)
		}
		return fmt.Sprintf("Instance %s exited with code 137 (killed by SIGKILL). Without an out-of-memory event this does not by itself mean it ran out of memory.", id)
	}
	return fmt.Sprintf("Instance %s exited with code %d.", id, exitCode)
}
