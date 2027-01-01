package catalog

import (
	"encoding/json"
	"errors"
	"strings"
)

var sandboxSpecs = []*spec{
	// ---- isolated sandboxes ----
	{name: "sandbox publish-static", aliases: []string{"sandbox publish"}, use: "Publish a sandbox file or folder (also needs deploy and, for creation or settings, services:write)", method: "POST", path: sbxP + "/publish-static", scope: "sandboxes:write", dataFile: true, wait: true,
		before: func(in *invocation) error {
			// The source sandbox and destination service can be in different projects.
			draft, _ := in.body["_"].(map[string]any)
			delete(in.body, "_")
			if project, ok := draft["sandbox-project"].(string); ok {
				if ValidID(project) != nil {
					return errors.New("invalid --sandbox-project ID")
				}
				in.path = strings.Replace(in.path, "/sandboxes/", "/projects/"+project+"/sandboxes/", 1)
			}
			return nil
		},
		body: []field{
			req("path", "path", "Path inside the sandbox workspace under /home/user"),
			str("sandbox-project", "_.sandbox-project", "Source project ID for project-scoped access to this sandbox"),
			str("project-id", "project_id", "Destination project ID"),
			str("service-id", "service_id", "Existing static service ID"),
			str("name", "name", "Name for a new static service"),
			str("env", "env", "Destination environment ID"),
			str("message", "message", "Deployment note"),
			num("ttl-seconds", "ttl_seconds", "Lifetime in seconds (0 clears it)"),
			boolean("auto-evumi", "auto_evumi", "Enable automatic Evumi analytics (use =false to disable, needs services:write)"),
			boolean("auto-viewer", "auto_viewer", "Preview a single asset"),
			boolean("directory-listing", "directory_listing", "Show directory listings"),
		}},
	{name: "sandbox templates", use: "List built-in and organization custom sandbox templates and platform limits", method: "GET", path: orgP + "/sandboxes/templates", scope: "sandboxes:read"},
	{name: "sandbox template-create", use: "Save an organization custom sandbox template preset", method: "POST", path: orgP + "/sandboxes/templates", scope: "sandboxes:write", dataFile: true,
		body: []field{
			req("name", "name", "Unique template name within the organization (up to 64 characters)"),
			str("description", "description", "Optional short description (up to 240 characters)"),
			req("image", "image", "Container image reference (e.g. archlinux:base or ghcr.io/org/dev:latest)"),
			str("registry-credential-id", "registry_credential_id", "Organization registry credential ID for a private --image"),
			num("cpu-milli", "cpu_milli", "Default CPU limit in millicores, 100-16000 (default 1000)"),
			num("memory-mb", "memory_mb", "Default memory limit in MiB, 128-16384 (default 512)"),
			num("disk-mb", "disk_mb", "Default workspace tmpfs/disk limit in MiB, 64-4096 (default 256)"),
			num("pids-limit", "pids_limit", "Default maximum process count, 32-2048 (default 256)"),
			str("network-mode", "network_mode", "Default network mode: isolated (default), internet or allowlist"),
			list("egress-allowlist", "egress_allowlist", "Default allowed outbound domains for allowlist mode (comma-separated)"),
			str("runtime-mode", "runtime_mode", "Default runtime: runsc (gVisor) or standard"),
			str("rootfs-mode", "rootfs_mode", "Default rootfs mode: readonly (default) or writable"),
			num("idle-timeout-seconds", "idle_timeout_seconds", "Default idle timeout in seconds, 60-3600 (default 300)"),
			raw("env", "env", "JSON object of default environment variables {KEY: VALUE} (encrypted, never echoed)"),
		}},
	{name: "sandbox template-get", use: "Show one organization custom sandbox template (env returns key names and last4 only)", method: "GET", path: orgP + "/sandboxes/templates/{template}", scope: "sandboxes:read"},
	{name: "sandbox template-update", use: "Update an organization custom sandbox template", method: "PATCH", path: orgP + "/sandboxes/templates/{template}", scope: "sandboxes:write", dataFile: true,
		body: []field{
			str("name", "name", "New template name"),
			str("description", "description", "New description"),
			str("image", "image", "New container image reference"),
			str("registry-credential-id", "registry_credential_id", "Registry credential ID (empty string clears it)"),
			num("cpu-milli", "cpu_milli", "CPU limit in millicores, 100-16000"),
			num("memory-mb", "memory_mb", "Memory limit in MiB, 128-16384"),
			num("disk-mb", "disk_mb", "Workspace tmpfs/disk limit in MiB, 64-4096"),
			num("pids-limit", "pids_limit", "Maximum process count, 32-2048"),
			str("network-mode", "network_mode", "isolated, internet or allowlist"),
			list("egress-allowlist", "egress_allowlist", "Allowed outbound domains for allowlist mode (comma-separated)"),
			str("runtime-mode", "runtime_mode", "runsc or standard"),
			str("rootfs-mode", "rootfs_mode", "readonly or writable"),
			num("idle-timeout-seconds", "idle_timeout_seconds", "Idle timeout in seconds, 60-3600"),
			raw("env", "env", "Replace default environment variables with JSON object {KEY: VALUE} (pass {} to clear)"),
		},
		before: needsBody("at least one field or --data-file is required")},
	{name: "sandbox template-delete", use: "Delete an organization custom sandbox template", method: "DELETE", path: orgP + "/sandboxes/templates/{template}", scope: "sandboxes:write"},
	{name: "sandbox list", use: "List isolated sandboxes of the organization", method: "GET", path: orgP + "/sandboxes", scope: "sandboxes:read", aliases: []string{"sandboxes"},
		query: []qparam{
			q("status", "status", "Filter by status (creating, running, stopping, stopped, pausing, paused, resuming, expired, failed)"),
			q("node-id", "node_id", "Filter by node ID"),
			q("project-id", "project_id", "Filter by project ID"),
			q("external-user-id", "external_user_id", "Filter by downstream external user ID"),
			q("limit", "limit", "Maximum sandboxes to return"),
		}},
	{name: "sandbox get", use: "Show one sandbox (env returns key names and last4 only)", method: "GET", path: sbxP, scope: "sandboxes:read"},
	{name: "sandbox stats", use: "Show live CPU, RAM, and /home/user, /tmp, / mount usage for one sandbox", method: "GET", path: sbxP + "/stats", scope: "sandboxes:read"},
	{name: "sandbox create", use: "Create and start an isolated sandbox container", method: "POST", path: orgP + "/sandboxes", scope: "sandboxes:write", dataFile: true, emptyObject: true,
		body: []field{
			str("name", "name", "Display name (up to 64 characters)"),
			str("project-id", "project_id", "Optional project ID to associate with this sandbox"),
			str("template", "template", "Built-in template key (code-interpreter, claude-code, codex, bosun-claude-code, bosun-codex, alpine, void, debian, arch, base, python, node, bun, go, rust)"),
			str("template-id", "template_id", "Organization custom template ID (stpl_..., alternative to --template/--image)"),
			str("image", "image", "Custom container image (alternative to --template/--template-id)"),
			str("registry-credential-id", "registry_credential_id", "Organization registry credential ID for a private --image (org owners only)"),
			str("node-id", "node_id", "Pin scheduling to a specific node ID (platform admins only)"),
			num("cpu-milli", "cpu_milli", "CPU limit in millicores, 100-16000 (default 1000)"),
			num("memory-mb", "memory_mb", "Memory limit in MiB, 128-16384 (default 512)"),
			num("disk-mb", "disk_mb", "Workspace tmpfs/volume limit in MiB (default 256; volume up to 51200)"),
			num("pids-limit", "pids_limit", "Maximum process count, 32-2048 (default 256)"),
			str("network-mode", "network_mode", "isolated (default), internet or allowlist"),
			list("egress-allowlist", "egress_allowlist", "Allowed outbound domains for allowlist mode, comma-separated (replaces template defaults rather than appending)"),
			str("runtime-mode", "runtime_mode", "runsc (default gVisor) or standard (requires platform opt-in)"),
			str("rootfs-mode", "rootfs_mode", "readonly (default) or writable"),
			str("storage-mode", "storage_mode", "Workspace storage: tmpfs (default) or volume (persistent named volume)"),
			str("workspace-mode", "workspace_mode", "Workspace write policy: workspace-write (default) or read-only"),
			str("lifecycle-mode", "lifecycle_mode", "ephemeral (default, 24h cap) or persistent (requires --storage-mode volume)"),
			str("idle-action", "idle_action", "Idle timeout action: kill (default), stop, or pause"),
			str("external-user-id", "external_user_id", "Downstream end-user ID for usage ledger attribution"),
			num("idle-timeout-seconds", "idle_timeout_seconds", "Idle timeout in seconds, 60-3600 (default 300)"),
			str("from-snapshot-id", "from_snapshot_id", "Restore /home/user from this sandbox snapshot ID"),
			raw("env", "env", "JSON object of environment variables {KEY: VALUE} (encrypted, never echoed)"),
			raw("egress-secrets", "egress_secrets", "JSON array of host-side egress proxy credential injection rules"),
			raw("startup", "startup", "JSON startup process {\"argv\":[...],\"cwd\":\"/home/user\",\"env\":{...},\"restart\":\"always|on-failure|never\"}, run on create and on every start"),
		}},
	{name: "sandbox exec", use: "Run a non-TTY command inside a running sandbox", method: "POST", path: sbxP + "/exec", scope: "sandboxes:write", dataFile: true,
		body: []field{
			str("cmd", "cmd", "Shell command string run via /bin/sh -c inside the sandbox (mutually exclusive with --argv)"),
			raw("argv", "argv", "JSON array of command arguments, e.g. [\"python3\",\"-c\",\"print(1)\"] (mutually exclusive with --cmd)"),
			str("cwd", "cwd", "Working directory inside the sandbox (default /home/user)"),
			raw("env", "env", "JSON object of per-command environment overrides {KEY: VALUE}"),
			str("stdin", "stdin", "Optional stdin content"),
			str("stdin-encoding", "stdin_encoding", "utf8 (default) or base64"),
			num("timeout-ms", "timeout_ms", "Command timeout in milliseconds, 1000-600000 (default 60000)"),
			num("max-output-bytes", "max_output_bytes", "Maximum combined stdout+stderr bytes (default 2097152)"),
		},
		before: sandboxExecValidate},
	{name: "sandbox terminal", use: "Open an interactive PTY shell in a running sandbox (runs as UID 1000:1000 in /home/user)", method: "GET", path: sbxP + "/terminal", scope: "sandboxes:write", out: OutTerminal, aliases: []string{"sandbox ssh"}},
	{name: "sandbox file-read", use: "Read a file from a running sandbox", method: "GET", path: sbxP + "/files", scope: "sandboxes:write",
		query: []qparam{
			q("path", "path", "Absolute file path inside the sandbox (required)"),
			q("encoding", "encoding", "utf8 (default) or base64"),
		},
		before: sandboxPathRequired},
	{name: "sandbox file-list", use: "List files in a directory inside a running sandbox", method: "GET", path: sbxP + "/files", scope: "sandboxes:write",
		query: []qparam{
			q("path", "path", "Absolute directory path inside the sandbox (default /home/user)"),
			q("depth", "depth", "Maximum recursion depth, 1-4 (default 1)"),
		},
		before: func(in *invocation) error {
			in.query.Set("list", "1")
			if in.query.Get("path") == "" {
				in.query.Set("path", "/home/user")
			}
			return nil
		}},
	{name: "sandbox file-write", use: "Write a file inside a running sandbox", method: "PUT", path: sbxP + "/files", scope: "sandboxes:write", dataFile: true,
		body: []field{
			req("path", "path", "Absolute file path inside the sandbox"),
			str("content", "content", "File content (UTF-8 string, or base64 when --encoding base64)"),
			str("encoding", "encoding", "utf8 (default) or base64"),
			str("mode", "mode", "Optional octal file mode, e.g. 0644 or 0755"),
		}},
	{name: "sandbox file-delete", use: "Delete a file or directory inside a running sandbox", method: "DELETE", path: sbxP + "/files", scope: "sandboxes:write",
		query:  []qparam{q("path", "path", "Absolute file or directory path inside the sandbox (required)")},
		before: sandboxPathRequired},
	{name: "sandbox update", use: "Change the image of a stopped volume sandbox; it applies on the next start", method: "PATCH", path: sbxP, scope: "sandboxes:write", dataFile: true,
		body: []field{
			str("image", "image", "Container image (alternative to --template/--template-id)"),
			str("template", "template", "Built-in template key whose image to use"),
			str("template-id", "template_id", "Organization custom template ID whose image to use"),
			str("registry-credential-id", "registry_credential_id", "Registry credential ID for a private --image, empty string clears it (org owners only)"),
		},
		before: needsBody("at least one field or --data-file is required")},
	{name: "sandbox timeout", use: "Extend or update a running sandbox's idle timeout (within the 24h hard limit)", method: "PATCH", path: sbxP + "/timeout", scope: "sandboxes:write",
		body: []field{{flag: "idle-timeout-seconds", key: "idle_timeout_seconds", usage: "Idle timeout in seconds, 60-3600", kind: KindInt, required: true}}},
	{name: "sandbox stop", use: "Stop a volume-backed sandbox while preserving its workspace volume", method: "POST", path: sbxP + "/stop", scope: "sandboxes:write", emptyObject: true},
	{name: "sandbox start", use: "Start a stopped volume-backed sandbox", method: "POST", path: sbxP + "/start", scope: "sandboxes:write", emptyObject: true},
	{name: "sandbox pause", use: "Checkpoint and pause a running sandbox (gVisor memory pause, optional --fallback stop)", method: "POST", path: sbxP + "/pause", scope: "sandboxes:write", emptyObject: true,
		body: []field{
			boolean("archive", "archive_to_s3", "Archive encrypted memory checkpoint to organization S3"),
			str("fallback", "fallback", "Fallback action when memory checkpointing is unavailable (stop)"),
		}},
	{name: "sandbox resume", use: "Resume a paused sandbox from its memory checkpoint", method: "POST", path: sbxP + "/resume", scope: "sandboxes:write", emptyObject: true,
		body: []field{
			str("fallback", "fallback", "Fallback mode when memory restore fails (cold_start)"),
			boolean("allow-cold-fallback", "allow_cold_fallback", "Alias for --fallback cold_start"),
		},
		before: func(in *invocation) error {
			if v, ok := in.body["allow_cold_fallback"].(bool); ok {
				delete(in.body, "allow_cold_fallback")
				if v {
					if _, has := in.body["fallback"]; !has {
						in.body["fallback"] = "cold_start"
					}
				}
			}
			return nil
		}},
	{name: "sandbox revert", use: "Revert /home/user in a running sandbox to a workspace snapshot", method: "POST", path: sbxP + "/revert", scope: "sandboxes:write",
		body: []field{req("snapshot-id", "snapshot_id", "Sandbox snapshot ID to restore")}},
	{name: "sandbox fork", use: "Fork a running sandbox into a new sandbox on the same node", method: "POST", path: sbxP + "/fork", scope: "sandboxes:write", emptyObject: true,
		body: []field{
			str("name", "name", "Display name for the forked sandbox"),
			str("storage-mode", "storage_mode", "tmpfs or volume"),
			str("workspace-mode", "workspace_mode", "workspace-write or read-only"),
			str("lifecycle-mode", "lifecycle_mode", "ephemeral or persistent"),
			str("idle-action", "idle_action", "kill, stop, or pause"),
			num("disk-mb", "disk_mb", "Workspace size limit in MiB"),
		}},
	{name: "sandbox token-create", use: "Issue a short-lived single-sandbox scoped token (bst_v1.*) for downstream data-plane access", method: "POST", path: sbxP + "/tokens", scope: "sandboxes:write", emptyObject: true,
		body: []field{
			list("capabilities", "capabilities", "Capabilities (exec,files:read,files:write,pty,processes,watch,interpreter,stats)"),
			num("ttl-seconds", "ttl_seconds", "Token lifetime in seconds, 60-14400 (default 900)"),
			str("external-user-id", "external_user_id", "Downstream external user ID"),
		}},
	{name: "sandbox token-revoke", use: "Revoke one sandbox token JTI or all tokens for this sandbox", method: "POST", path: sbxP + "/tokens/revoke", scope: "sandboxes:write", emptyObject: true,
		body: []field{
			str("jti", "jti", "Specific token JTI to revoke"),
			boolean("all", "all", "Revoke all tokens for this sandbox by bumping token_epoch"),
		}},
	{name: "sandbox proc-start", use: "Start a managed background process in a running sandbox", method: "POST", path: sbxP + "/processes", scope: "sandboxes:write", dataFile: true,
		body: []field{
			str("cmd", "cmd", "Shell command string (mutually exclusive with --argv)"),
			raw("argv", "argv", "JSON array of command arguments (mutually exclusive with --cmd)"),
			str("cwd", "cwd", "Working directory (default /home/user)"),
			raw("env", "env", "JSON object of environment overrides"),
			str("tag", "tag", "Optional label/tag for the process"),
		}},
	{name: "sandbox proc-list", use: "List managed background processes in a running sandbox", method: "GET", path: sbxP + "/processes", scope: "sandboxes:read"},
	{name: "sandbox proc-logs", use: "Read recent redacted logs of a managed background process", method: "GET", path: sbxP + "/processes/{proc}/logs", scope: "sandboxes:read",
		query: []qparam{q("tail-bytes", "tail_bytes", "Number of trailing log bytes to return")}},
	{name: "sandbox proc-kill", use: "Kill a managed background process in a running sandbox", method: "DELETE", path: sbxP + "/processes/{proc}", scope: "sandboxes:write"},
	{name: "sandbox code-run", use: "Execute code in a stateful code-interpreter context inside a running sandbox", method: "POST", path: sbxP + "/code/run", scope: "sandboxes:write", dataFile: true,
		body: []field{
			str("context-id", "context_id", "Existing context ID (default creates/reuses default Python context)"),
			str("language", "language", "Language (default python)"),
			req("code", "code", "Code snippet to execute"),
			num("timeout-ms", "timeout_ms", "Execution timeout in milliseconds"),
		}},
	{name: "sandbox usage", use: "Query aggregated sandbox compute and storage usage from the immutable ledger", method: "GET", path: orgP + "/sandboxes/usage", scope: "sandboxes:read",
		query: []qparam{
			q("granularity", "granularity", "hour or day (default day)"),
			q("group-by", "group_by", "org, project, external_user, template, or sandbox"),
			q("from", "from", "Start time (RFC3339 or YYYY-MM-DD)"),
			q("to", "to", "End time (RFC3339 or YYYY-MM-DD)"),
			q("project-id", "project_id", "Filter by project ID"),
			q("external-user-id", "external_user_id", "Filter by downstream external user ID"),
			q("template", "template", "Filter by template"),
		}},
	{name: "sandbox kill", use: "Immediately terminate and destroy a sandbox container", method: "POST", path: sbxP + "/kill", scope: "sandboxes:write", emptyObject: true,
		body: []field{str("reason", "reason", "Optional reason for terminating the sandbox")}},
	{name: "sandbox delete", use: "Destroy (if running) and delete a sandbox record", method: "DELETE", path: sbxP, scope: "sandboxes:write"},
	{name: "sandbox port-expose", use: "Expose a temporary HTTPS preview URL for a container port on a running sandbox", method: "POST", path: sbxP + "/ports", scope: "sandboxes:write",
		body: []field{
			{flag: "container-port", key: "container_port", usage: "Container TCP port number (1-65535)", kind: KindInt, required: true},
			boolean("protected", "protected", "Protect the preview URL with organization auth / access token (default true)"),
		}},
	{name: "sandbox port-unexpose", use: "Remove an exposed temporary HTTPS preview port from a sandbox", method: "DELETE", path: sbxP + "/ports/{port}", scope: "sandboxes:write"},
	{name: "sandbox snapshots", use: "List encrypted sandbox workspace snapshots in the organization", method: "GET", path: orgP + "/sandboxes/snapshots", scope: "sandboxes:read"},
	{name: "sandbox snapshot-create", use: "Capture /home/user from a running sandbox into an encrypted workspace snapshot", method: "POST", path: sbxP + "/snapshots", scope: "sandboxes:write",
		body: []field{req("name", "name", "Snapshot name")}},
	{name: "sandbox snapshot-delete", use: "Delete a sandbox workspace snapshot", method: "DELETE", path: orgP + "/sandboxes/snapshots/{snapshot}", scope: "sandboxes:write"},

	// ---- platform sandbox settings (admin) ----
	{name: "platform sandbox-settings", use: "Platform sandbox runtime, template pre-pull and warm pool settings", method: "GET", path: "/platform/sandboxes/settings", scope: "platform:admin"},
	{name: "platform sandbox-settings-set", use: "Replace platform sandbox settings", method: "PUT", path: "/platform/sandboxes/settings", scope: "platform:admin", dataFile: true,
		body: []field{
			boolean("allow-standard-runtime", "allow_standard_runtime", "Allow explicit opt-in to standard runc/crun runtime (default false)"),
			list("prepull-templates", "prepull_templates", "Template keys to pre-pull in the background on workers (comma-separated)"),
			raw("warm-pool", "warm_pool", "JSON object mapping template key to per-node warm container count, e.g. {\"python\":2}"),
		},
		before: needsBody("one of --allow-standard-runtime, --prepull-templates, --warm-pool or --data-file is required")},
}

func sandboxPathRequired(in *invocation) error {
	if in.query.Get("path") == "" {
		return errors.New("--path is required")
	}
	return nil
}

func sandboxExecValidate(in *invocation) error {
	cmdVal, _ := in.body["cmd"].(string)
	hasCmd := cmdVal != ""
	hasArgv := in.body["argv"] != nil
	if hasCmd && hasArgv {
		return errors.New("--cmd and --argv are mutually exclusive")
	}
	if !hasCmd && !hasArgv {
		return errors.New("one of --cmd or --argv is required")
	}
	if hasArgv {
		raw, err := json.Marshal(in.body["argv"])
		var arr []string
		if err != nil || json.Unmarshal(raw, &arr) != nil || len(arr) == 0 {
			return errors.New("--argv must be a non-empty JSON array of strings")
		}
	}
	return nil
}
