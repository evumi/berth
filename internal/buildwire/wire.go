// Package buildwire defines the lightweight contract shared between berth-agent and the
// on-demand berth-builder process. It intentionally imports only the Go standard library so
// berth-agent stays free of BuildKit, Railpack, go-git and containerd dependencies.
package buildwire

import "time"

// Protocol is the local Unix-socket IPC protocol version spoken between berth-agent and
// berth-builder.
const Protocol = 1

// PlanWorkerCommand is the internal subcommand berth-builder invokes on itself to run Railpack
// planning in an isolated short-lived subprocess.
const PlanWorkerCommand = "__berth-plan-worker"

// BasicAuthUser is the HTTP basic-auth username sent with git tokens (GitHub App installation
// tokens and most personal access tokens).
const BasicAuthUser = "x-access-token"

// Mode selects how per-org buildkitd containers run.
type Mode string

const (
	ModeAuto     Mode = "auto"
	ModeRootless Mode = "rootless"
	ModeStandard Mode = "standard"
)

// Pinned buildkitd images (manifest list digests). Keep BuildkitVersion in step with the
// github.com/moby/buildkit client version in go.mod.
const (
	BuildkitVersion              = "v0.34.1"
	DefaultBuildkitImage         = "moby/buildkit:" + BuildkitVersion + "@sha256:99368f3e46177c6405b9740e4461d91cee004128daeecca78d4ceac50ec1da5c"
	DefaultBuildkitRootlessImage = "moby/buildkit:" + BuildkitVersion + "-rootless@sha256:f68752a5a94acfcdad2d07867b7075601a421638e17fc5f28efc1c814d0c4f89"
)

// Buildkit labels shared with berth-agent's Docker/Podman storage inspection.
const (
	LabelBuildkit = "berth.buildkit"
	LabelOrg      = "berth.org"
	LabelPool     = "berth.buildkit.pool"
)

// DefaultIdleGrace is how long berth-builder stays alive after its last active RPC and after
// every managed buildkitd container has been reaped, before exiting to return memory to the OS.
const DefaultIdleGrace = 60 * time.Second

// MaxRequestBytes caps IPC request payloads (editable worker sources can reach 16 MiB raw).
const MaxRequestBytes = 32 << 20

// CacheUsage is the build cache of one buildkitd, from BuildKit's own disk usage API.
type CacheUsage struct {
	Org         string `json:"org"`
	Preview     bool   `json:"preview"`
	Running     bool   `json:"running"`     // false: not measured (stopped daemon not started for a report)
	Bytes       int64  `json:"bytes"`       // all cache records
	Reclaimable int64  `json:"reclaimable"` // records no build uses: what PruneCache(0) frees
}

// InitRequest initializes a freshly spawned berth-builder over the private Unix socket.
// Passing configuration over the socket keeps flags and paths clean and out of argv.
type InitRequest struct {
	Protocol              int               `json:"protocol"`
	EngineKind            string            `json:"engine_kind,omitempty"`
	EngineSocket          string            `json:"engine_socket,omitempty"`
	Mode                  Mode              `json:"mode,omitempty"`
	BuildkitImage         string            `json:"buildkit_image,omitempty"`
	BuildkitRootlessImage string            `json:"buildkit_rootless_image,omitempty"`
	RailpackFrontend      string            `json:"railpack_frontend,omitempty"`
	NamePrefix            string            `json:"name_prefix,omitempty"`
	Labels                map[string]string `json:"labels,omitempty"`
	BuildkitMemoryBytes   int64             `json:"buildkit_memory_bytes,omitempty"`
	BuildkitNanoCPUs      int64             `json:"buildkit_nano_cpus,omitempty"`
	BuildkitPidsLimit     int64             `json:"buildkit_pids_limit,omitempty"`
	BuildConcurrency      int               `json:"build_concurrency,omitempty"`
	IdleTimeoutNS           int64             `json:"idle_timeout_ns,omitempty"`
	IdleGraceNS             int64             `json:"idle_grace_ns,omitempty"`
	StartTimeoutNS          int64             `json:"start_timeout_ns,omitempty"`
	CloneTimeoutNS          int64             `json:"clone_timeout_ns,omitempty"`
	CloneStallTimeoutNS     int64             `json:"clone_stall_timeout_ns,omitempty"`
	MaxRepoBytes            int64             `json:"max_repo_bytes,omitempty"`
	AllowPrivateGit         bool              `json:"allow_private_git,omitempty"`
	AllowLocalGit           bool              `json:"allow_local_git,omitempty"`
	AllowPrivateStaticDials bool              `json:"allow_private_static_dials,omitempty"`
	StateDir                string            `json:"state_dir,omitempty"`
	TempDir               string            `json:"temp_dir,omitempty"`
	HasNetworkHook        bool              `json:"has_network_hook,omitempty"`
	HasDialDeny           bool              `json:"has_dial_deny,omitempty"`
	HasStaticUploader     bool              `json:"has_static_uploader,omitempty"`
}

// InitResponse acknowledges InitRequest and reports the builder's binary version.
type InitResponse struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version"`
}

// BuildRequest carries a marshaled agentpb.Build message.
type BuildRequest struct {
	BuildPB []byte `json:"build_pb"`
}

// BuildEvent is one NDJSON line streamed back from POST /v1/build.
type BuildEvent struct {
	Type     string `json:"type"` // "log" | "result" | "error"
	Chunk    []byte `json:"chunk,omitempty"`
	ResultPB []byte `json:"result_pb,omitempty"`
	Error    string `json:"error,omitempty"`
}

// PruneCacheRequest asks berth-builder to prune BuildKit cache across all org daemons.
type PruneCacheRequest struct {
	KeepBytes int64 `json:"keep_bytes"`
}

// PruneCacheResponse reports freed bytes and any partial error from PruneCache.
type PruneCacheResponse struct {
	FreedBytes int64  `json:"freed_bytes"`
	Error      string `json:"error,omitempty"`
}

// CacheUsageResponse reports running and stopped buildkitd cache measurements.
type CacheUsageResponse struct {
	Usage []CacheUsage `json:"usage"`
	Error string       `json:"error,omitempty"`
}

// DialDenyRule is the wire representation of netguard.Rule.
type DialDenyRule struct {
	Prefix  string `json:"prefix"`
	MinPort uint16 `json:"min_port,omitempty"`
	MaxPort uint16 `json:"max_port,omitempty"`
}

// DialDenyResponse is returned by berth-agent on POST /v1/dial-deny.
type DialDenyResponse struct {
	Rules []DialDenyRule `json:"rules"`
	Error string         `json:"error,omitempty"`
}

// UploadStaticRequest is sent by berth-builder to berth-agent on POST /v1/upload-static so
// static site bundles are uploaded over the agent's mTLS control connection without exposing
// panel credentials to berth-builder.
type UploadStaticRequest struct {
	TargetPB   []byte `json:"target_pb"`
	BundlePath string `json:"bundle_path"`
	SHA256     string `json:"sha256"`
}

// ErrorResponse is a generic error payload for non-streaming IPC endpoints.
type ErrorResponse struct {
	Error string `json:"error,omitempty"`
}
