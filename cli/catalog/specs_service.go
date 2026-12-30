package catalog

import (
	"errors"
	"fmt"
	"maps"
	"strings"
)

var serviceSpecs = []*spec{
	// ---- services ----
	{name: "service list", use: "List services of a project with their environments", method: "GET", path: projP + "/services", scope: "services:read", aliases: []string{"services"}},
	{name: "service get", use: "Show a service", method: "GET", path: svcP, scope: "services:read"},
	{name: "service create", use: "Create a service (does not deploy); --data-file for anything the flags do not cover", method: "POST", path: projP + "/services", scope: "services:write", dataFile: true,
		body:   append([]field{req("name", "name", "Service name")}, serviceFields...),
		before: serviceBody},
	{name: "service update", use: "Change settings (merged onto the stored service; \"\" clears a string, --command \"\" clears the command)", method: "PATCH", path: svcP, scope: "services:write", dataFile: true,
		body: append(append([]field(nil), serviceFields...), serviceOTelFields...), before: serviceBody},
	{name: "service scale", use: "Change replicas, CPU or memory", method: "PATCH", path: svcP, scope: "services:write",
		body:   []field{num("replicas", "replicas", "Replicas"), num("cpu", "resources.cpu_milli", "CPU limit (milli)"), num("memory", "resources.memory_mb", "Memory limit (MiB)")},
		before: needsBody("one of --replicas, --cpu or --memory is required")},
	{name: "service scale-now", use: "Set a fixed replica count and apply it now to production, without a redeploy (not while autoscaling is on)", method: "POST", path: svcP + "/scale", scope: "deploy",
		body: []field{field{flag: "replicas", key: "replicas", usage: "Replicas, 1-20", kind: KindInt, required: true}, str("env", "environment_id", "Production environment ID (default production; a preview is refused with 422)")}},
	{name: "service scale-events", use: "Replica count history, newest first, with the decisions that were blocked", method: "GET", path: svcP + "/scale-events", scope: "services:read",
		query: []qparam{q("limit", "limit", "1-200 (default 50)")}},
	{name: "service pause", use: "Stop a service in every environment and keep it stopped; settings, variables, domains, volumes and history stay", method: "POST", path: svcP + "/pause", scope: "deploy"},
	{name: "service resume", use: "Start a paused service again from the image of its last live deployment (no rebuild)", method: "POST", path: svcP + "/resume", scope: "deploy"},
	{name: "service sleep", use: "Scale an eligible Scale-to-Zero stateless HTTP service down to zero production containers now", method: "POST", path: svcP + "/sleep", scope: "deploy"},
	{name: "service wake", use: "Wake a sleeping Scale-to-Zero service from the image of its last live production deployment (no rebuild)", method: "POST", path: svcP + "/wake", scope: "deploy"},
	{name: "service delete", use: "Delete a service with everything it runs and stores", method: "DELETE", path: svcP, scope: "services:write",
		query: []qparam{q("confirm", "confirm", "Service slug; required when a dedicated database or role was created for the service")}},
	{name: "service check", use: "Zero-downtime readiness hints", method: "GET", path: svcP + "/check", scope: "services:read"},
	{name: "service production", use: "Production status", method: "GET", path: svcP + "/production", scope: "services:read"},
	{name: "service instances", use: "Running instances", method: "GET", path: svcP + "/instances", scope: "services:read", query: []qparam{envQuery}},
	{name: "service terminal", use: "Open a shell in a running instance (scope terminal, step-up)", method: "GET", path: orgP + "/instances/{instance}/terminal", scope: "terminal", out: OutTerminal, aliases: []string{"ssh", "service ssh"}},
	{name: "service diagnostics", use: "Read-only engine view of a running instance: state, exit code, image digest, command, mounts, ports, memory, CPU, processes; works without a shell in the image (scope terminal, step-up)", method: "GET", path: orgP + "/instances/{instance}/diagnostics", scope: "terminal"},
	{name: "service metrics", use: "CPU, memory and network per instance (1-minute points)", method: "GET", path: svcP + "/metrics", scope: "services:read",
		query: []qparam{envQuery, q("since", "since", "RFC 3339 start (default 1 h ago, at most 7 days)")}},
	{name: "service build-integration", use: "GitHub Actions build integration (owner)", method: "GET", path: svcP + "/build/integration", scope: "services:read"},
	{name: "service build-workflow", use: "Generated GitHub Actions workflow file (owner)", method: "GET", path: svcP + "/build/workflow", scope: "services:read"},
	{name: "service links", use: "Linked services of a database", method: "GET", path: svcP + "/links", scope: "services:read"},
	{name: "service link", use: "Link an application to a database", method: "POST", path: svcP + "/links", scope: "services:write", body: []field{req("to", "service_id", "Application service ID")}},
	{name: "service unlink", use: "Remove a link (the URL variable stays)", method: "DELETE", path: svcP + "/links/{target}", scope: "services:write"},
	{name: "service backups", use: "List backups of a database or volume service", method: "GET", path: svcP + "/backups", scope: "services:read", query: []qparam{q("limit", "limit", "Newest first")}},
	{name: "service backup", use: "Run a backup now", method: "POST", path: svcP + "/backups", scope: "services:write", emptyObject: true, body: []field{str("env", "environment_id", "Environment (default production)")}},
	{name: "service backup-schedule", use: "Backup schedule: --frequency sets a whole schedule (unset retention follows the storage); --hour alone changes only the hour, -1 pauses", method: "PUT", path: svcP + "/backup-schedule", scope: "services:write",
		body:   append([]field{num("hour", "hour", "0-23 in the schedule's timezone, or -1 to pause (alone)")}, backupScheduleFields...),
		before: backupScheduleBody},
	{name: "service log-search", use: "Search stored runtime or build log lines, newest first", method: "GET", path: svcP + "/logs/search", scope: "logs:read",
		query: []qparam{envQuery, q("source", "source", "runtime (default) or build"), q("from", "from", "RFC 3339 start (default 1 h ago)"), q("to", "to", "RFC 3339 end (exclusive)"),
			q("query", "q", "Case-insensitive substring (at most 256 bytes)"), q("regex", "regex", "1: --query is an RE2 regular expression"), q("stream", "stream", "stdout or stderr"),
			q("instance", "instance", "Only this instance"), q("node", "node", "Only this node"), q("limit", "limit", "1-500 (default 100)"), q("cursor", "cursor", "The previous page's next")}},
	{name: "service log-context", use: "Stored lines of the same instance around one search hit, oldest first", method: "GET", path: svcP + "/logs/context", scope: "logs:read",
		query: []qparam{envQuery, q("line", "id", "ID of a log-search hit"), q("before", "before", "Older lines, 0-200 (default 25)"), q("after", "after", "Newer lines, 0-200 (default 25)")}},
	{name: "service log-retention", use: "Stored runtime log history policy", method: "GET", path: svcP + "/logs/retention", scope: "logs:read", query: []qparam{envQuery}},
	{name: "service http-metrics", use: "Requests per minute and status codes", method: "GET", path: svcP + "/http-metrics", scope: "services:read", query: []qparam{envQuery, q("since", "since", "RFC 3339 start (default 1 h ago, at most 7 days)")}},
	{name: "service backup-schedule-preview", use: "Normalize a backup schedule and show its next runs; nothing is saved", method: "POST", path: orgP + "/backup-schedule/preview", scope: "services:write",
		body: append([]field{num("hour", "hour", "daily, weekly, monthly: 0-23 in the schedule's timezone (default 0)")}, backupScheduleFields...),
		before: func(in *invocation) error {
			if !in.set["frequency"] {
				return errors.New("--frequency is required")
			}
			// -1 pauses a saved schedule; a preview always describes an enabled one.
			if h, ok := in.body["hour"].(int); ok && (h < 0 || h > 23) {
				return errors.New("--hour must be 0-23 (-1 pauses only in backup-schedule)")
			}
			return backupScheduleBody(in)
		}},
	{name: "service placement", use: "Placement plan for the saved deployment regions", method: "GET", path: svcP + "/placement", scope: "services:read", query: []qparam{envQuery}},
	{name: "service placement-check", use: "The placement plan a region list would give, without saving it", method: "POST", path: svcP + "/placement/check", scope: "services:write",
		body: []field{{flag: "regions", key: "deployment_regions", usage: "Regions, comma-separated (\"\" = automatic)", kind: KindList, required: true}, str("env", "environment_id", "Environment ID (default production)")}},
	{name: "service node-migrations", use: "Nodes a service with volumes can move to, and its recent moves (platform admin)", method: "GET", path: svcP + "/node-migrations", scope: "platform:admin", query: []qparam{envQuery}},
	{name: "service node-migrate", use: "Stop a service with volumes, copy them to a node and start it there (platform admin)", method: "POST", path: svcP + "/node-migrations", scope: "platform:admin",
		body: []field{req("to", "node_id", "Destination node ID"), req("confirm", "confirm", "Exact service name"), str("env", "environment_id", "Environment ID (default production)")}},
	{name: "service migrate-backend", use: "Republish loopback-published instances on the node's mesh address (queues a deployment; --confirm restarts a stateful service)", method: "POST", path: svcP + "/migrate-backend", scope: "deploy",
		body: []field{str("env", "environment_id", "Environment ID (default production)"), boolean("confirm", "confirm", "Allow the one restart of a stateful service")}},
	{name: "service storage", use: "Database volume size threshold, usage and backups", method: "GET", path: svcP + "/storage", scope: "services:read", query: []qparam{envQuery}},
	{name: "service storage-set", use: "Raise a database volume's size threshold (nothing changes on disk)", method: "PUT", path: svcP + "/storage", scope: "services:write", query: []qparam{envQuery},
		body: []field{{flag: "size-gb", key: "size_gb", usage: "1-16384", kind: KindInt, required: true}}},
	{name: "service org-share", use: "Share a Postgres or Redis database with the organization's other projects (owner)", method: "PUT", path: svcP + "/org-share", scope: "services:write",
		body:   []field{boolean("shared", "shared", "true or false")},
		before: needsBool("shared")},
	{name: "service cache", use: "Edge cache setting of a service", method: "GET", path: svcP + "/cache", scope: "services:read"},
	{name: "service cache-set", use: "Turn the edge cache off or on for a service", method: "PUT", path: svcP + "/cache", scope: "services:write",
		body:   []field{boolean("off", "off", "true turns caching off (its entries go)")},
		before: needsBool("off")},
	{name: "service cache-purge", use: "Purge cached responses of every hostname of the service", method: "POST", path: svcP + "/cache/purge", scope: "services:write",
		body: []field{str("prefix", "prefix", "Absolute path prefix (default the whole host)")}},
	{name: "service public-ports", use: "Public TCP/UDP port exposure configuration and status for a service", method: "GET", path: svcP + "/public-ports", scope: "services:read"},
	{name: "service public-ports-set", use: "Replace a service's public TCP/UDP ports (JSON list via --ports or --data-file; [] clears)", method: "PUT", path: svcP + "/public-ports", scope: "services:write", dataFile: true,
		body:   []field{{flag: "ports", key: "ports", usage: "JSON list [{container_port, protocol, host_port, mode, allow_cidrs, proxy_protocol, listener_node_id, rate_limit_pps}] ([] clears)", kind: KindJSON}},
		before: needsBody("--ports or --data-file is required")},
	{name: "service geo", use: "Geographic routing of a service", method: "GET", path: svcP + "/geo", scope: "services:read"},
	{name: "service geo-set", use: "Route a public stateless HTTP service by country (an omitted environment is turned off)", method: "PUT", path: svcP + "/geo", scope: "services:write",
		body: []field{boolean("production", "production", "In production"), boolean("previews", "previews", "In previews")},
		before: func(in *invocation) error {
			if len(in.body) == 0 {
				return errors.New("--production or --previews is required")
			}
			for _, k := range []string{"production", "previews"} {
				if in.body[k] == nil {
					in.body[k] = false
				}
			}
			return nil
		}},
	{name: "service preview-database", use: "Preview mode of a database: shared or environment", method: "PUT", path: svcP + "/preview-database", scope: "services:write", body: []field{req("mode", "mode", "shared or environment")}},
	{name: "service deploy-hooks", use: "List deploy hooks of a service (production only)", method: "GET", path: svcP + "/deploy-hooks", scope: "services:read"},
	{name: "service deploy-hook-create", use: "Create a production deploy hook for a service (token is shown once)", method: "POST", path: svcP + "/deploy-hooks", scope: "deploy", dataFile: true,
		body: []field{
			req("name", "name", "Hook name (1-64 characters)"),
			str("mode", "mode", "rebuild, redeploy or pull_image"),
			boolean("allow-ref-override", "allow_ref_override", "Allow caller to pass a commit SHA ref (Git services, rebuild mode)"),
			str("env", "environment_id", "Production environment ID (default production)"),
		}},
	{name: "service deploy-hook-delete", use: "Delete a deploy hook of a service", method: "DELETE", path: svcP + "/deploy-hooks/{hook}", scope: "services:write"},
	{name: "service deploy-trusts", use: "List the GitHub repositories whose Actions jobs may deploy a service", method: "GET", path: svcP + "/deploy-trusts", scope: "services:read"},
	{name: "service deploy-trust-create", use: "Let GitHub Actions jobs of a repository deploy a service to production without a token", method: "POST", path: svcP + "/deploy-trusts", scope: "services:write", dataFile: true,
		body: []field{
			req("env", "environment_id", "Production environment ID (or BERTH_ENV)"),
			str("repository-id", "repository_id", "GitHub's numeric repository ID (default: the connected repository)"),
			str("repository-owner-id", "repository_owner_id", "GitHub's numeric owner ID; the trust then ends if the repository is transferred"),
			str("repository", "repository", "OWNER/NAME, shown in lists and the audit log"),
			str("ref", "ref", "Full ref the workflow must run on, for example refs/heads/main"),
			str("github-environment", "github_environment", "GitHub environment the job must use (required if --ref is not set)"),
		}},
	{name: "service deploy-trust-delete", use: "Delete a deploy trust and revoke its grants", method: "DELETE", path: svcP + "/deploy-trusts/{trust}", scope: "services:write"},
	{name: "service backup-settings", use: "Volume backup settings", method: "GET", path: svcP + "/backup-settings", scope: "services:read", query: []qparam{envQuery}},
	{name: "service backup-settings-set", use: "Set volume backup mode and excludes", method: "PUT", path: svcP + "/backup-settings", scope: "services:write",
		body: []field{str("consistency-mode", "consistency_mode", "online or quiesce"), list("exclude-globs", "exclude_globs", "Comma-separated exclude globs")}},
	{name: "service backup-restore", use: "Restore a backup (owner)", method: "POST", path: svcP + "/backups/{backup}/restore", scope: "services:write", emptyObject: true,
		body: []field{str("name", "name", "New database name"), str("version", "version", "Target database version"),
			str("confirm", "confirm", "Exact service slug (volume restore)"), str("mode", "mode", "in_place or clone"),
			str("new-service-name", "new_service_name", "New service name (clone)"), str("target-node", "target_node_id", "Target worker node ID")}},
	{name: "service backup-restores", use: "List restores of a backup", method: "GET", path: svcP + "/backups/{backup}/restores", scope: "services:read",
		query: []qparam{q("limit", "limit", "1-200 (default 50)")}},
	{name: "service backup-restore-get", use: "Show a backup restore", method: "GET", path: svcP + "/backups/{backup}/restores/{restore}", scope: "services:read"},
	{name: "service backup-download", use: "Prepare backup download URL (owner)", method: "POST", path: svcP + "/backups/{backup}/download", scope: "secrets:reveal", emptyObject: true,
		body: []field{str("format", "format", "raw or decrypted"), str("volume", "volume", "Volume name")}},

	// ---- deployments ----
	{name: "deployment create", use: "Queue a deployment", method: "POST", path: svcP + "/deployments", scope: "deploy", wait: true, aliases: []string{"deploy"},
		body: []field{req("env", "environment_id", "Environment ID (or BERTH_ENV)"), str("ref", "ref", "Commit SHA (7 to 40 lowercase hex characters)"), str("mode", "mode", "rebuild (default), redeploy or image"),
			str("image", "image", "Deploy this image instead: repository@sha256:digest, from the repository the service already uses (implies --mode image)"),
			str("override-reason", "override_reason", "Owners only (scope deploy:approve): release past the project's release policy; at most 500 characters")},
		before: func(in *invocation) error {
			mode, _ := in.body["mode"].(string)
			image, hasImage := in.body["image"].(string)
			if mode == "" {
				mode = "rebuild"
				if hasImage {
					mode = "image"
				}
				in.body["mode"] = mode
			}
			if mode != "rebuild" && mode != "redeploy" && mode != "image" {
				return errors.New("--mode must be rebuild, redeploy or image")
			}
			// An empty --image, such as an unset CI variable, must not become a plain deployment.
			if hasImage != (mode == "image") || hasImage && !imageDigest.MatchString(image) {
				return errors.New("--mode image needs --image repository@sha256:digest, and --image works only with it")
			}
			ref, _ := in.body["ref"].(string)
			if mode == "redeploy" && ref != "" {
				return errors.New("--ref cannot be used with --mode redeploy")
			}
			if ref != "" && !commitSHA.MatchString(ref) {
				return errors.New("--ref must be a commit SHA (7 to 40 lowercase hex characters)")
			}
			if ref == "" {
				in.body["ref"] = ""
			}
			return nil
		}},
	{name: "deployment list", use: "Deployments of a service, newest first", method: "GET", path: svcP + "/deployments", scope: "services:read",
		query: []qparam{envQuery, q("status", "status", "Comma-separated statuses"), q("before", "before", "Cursor from the previous page's next"), q("limit", "limit", "1-100 (default 20)")}},
	{name: "deployment get", use: "A deployment with its events and instances", method: "GET", path: depP, scope: "services:read"},
	{name: "deployment rollback", use: "New deployment reusing this deployment's image", method: "POST", path: depP + "/rollback", scope: "deploy", wait: true,
		body: []field{str("override-reason", "override_reason", "Owners only (scope deploy:approve): release past the project's release policy; at most 500 characters")}},
	{name: "deployment approvals", use: "Approvals of a release held by the release policy, and whether you may decide", method: "GET", path: depP + "/approvals", scope: "services:read"},
	{name: "deployment approve", use: "Approve a held release (the policy says who may; the release starts once enough approved)", method: "POST", path: depP + "/approve", scope: "deploy:approve", emptyObject: true,
		body: []field{str("comment", "comment", "At most 500 characters")}},
	{name: "deployment reject", use: "Reject a held release: it is cancelled", method: "POST", path: depP + "/reject", scope: "deploy:approve", emptyObject: true,
		body: []field{str("comment", "comment", "At most 500 characters")}},
	{name: "deployment cancel", use: "Cancel before it switches traffic", method: "POST", path: depP + "/cancel", scope: "deploy"},
	{name: "deployment log", use: "The stored build and run log (text)", method: "GET", path: depP + "/build-log", scope: "logs:read", out: OutText, aliases: []string{"deployment build-log"}},
	{name: "deployment watch", use: "Follow a deployment's status, events and log until it ends", method: "GET", path: depP + "/stream", scope: "logs:read", out: OutSSE, aliases: []string{"deployment stream"}},

	// ---- logs ----
	{name: "logs", use: "Container logs of a service (--follow to stream)", method: "GET", path: svcP + "/logs", scope: "logs:read", out: OutSSE,
		query: []qparam{envQuery, q("tail", "tail", "Lines of history (default 200, at most 10000)"), q("instance", "instance", "Only this instance"), q("since", "since", "RFC 3339 time to start after")},
		body:  []field{boolean("follow", "_.follow", "Keep streaming new lines")},
		before: func(in *invocation) error {
			scratch, _ := in.body["_"].(map[string]any)
			if follow, _ := scratch["follow"].(bool); !follow {
				in.query.Set("follow", "0")
			}
			delete(in.body, "_")
			return nil
		}},

	// ---- domains ----
	{name: "domain list", use: "Domains of a service", method: "GET", path: svcP + "/domains", scope: "services:read", query: []qparam{envQuery}},
	{name: "domain add", use: "Attach a hostname", method: "POST", path: svcP + "/domains", scope: "services:write",
		body: []field{req("env", "environment_id", "Environment ID (or BERTH_ENV)"), req("hostname", "hostname", "Hostname")}},
	{name: "domain remove", use: "Detach a domain", method: "DELETE", path: orgP + "/domains/{domain}", scope: "services:write"},
	{name: "domain dns-check", use: "Check a domain's DNS now (also wakes its certificate request); shows dns and certificate state", method: "POST", path: svcP + "/domains/{domain}/dns-check", scope: "services:write"},
	{name: "domain dns-auto", use: "Turn automatic DNS records on (also retries now) or off (Berth's records are deleted) for a custom domain", method: "POST", path: svcP + "/domains/{domain}/dns-auto", scope: "services:write",
		body: []field{boolean("enabled", "enabled", "Write the records through the organization's DNS provider")}, before: needsBool("enabled")},
	{name: "domain dns-targets", use: "Where a custom domain may point (CNAME target, ingress addresses)", method: "GET", path: svcP + "/domain-dns-targets", scope: "services:read", query: []qparam{envQuery}},
}

// inferSourceType sets source.type from the source flags given (image or git).
func inferSourceType(in *invocation) error {
	src, ok := in.body["source"].(map[string]any)
	if !ok {
		return nil
	}
	if src["type"] != nil {
		return nil
	}
	_, image := src["image"]
	_, git := src["repo_url"]
	if _, ok := src["git_repo_id"]; ok {
		git = true
	}
	_, db := src["database_kind"]
	switch {
	case image && git, image && db, git && db:
		return errors.New("--image, --repo-url and --database-kind are exclusive")
	case image:
		src["type"] = "image"
	case git:
		src["type"] = "git"
	case db:
		src["type"] = "database"
	}
	return nil
}

// serviceFields are every core.Service field a client may send (docs/API.md "Services"),
// shared by create and update. Nested fields use dotted keys; volumes and duckdb are built in
// serviceBody from their own flags.
var serviceFields = []field{
	str("image", "source.image", "Image source (sets source.type=image)"),
	str("registry-credential", "source.registry_credential_id", "Pull credential ID for a private image (owner)"),
	str("repo-url", "source.repo_url", "Git source (sets source.type=git)"),
	str("branch", "source.branch", "Git branch"),
	str("subdir", "source.subdir", "Build directory"),
	str("git-connection", "source.git_connection_id", "GitLab/Gitea connection ID (with --git-repo)"),
	num("git-repo", "source.git_repo_id", "Repository ID from `git repos`"),
	str("dockerfile", "source.dockerfile_path", "Dockerfile path"),
	str("database-kind", "source.database_kind", "postgres, mysql, redis, mongodb or libsql (sets source.type=database; create only)"),
	str("database-version", "source.database_version", "Database version (create only)"),
	list("link-to", "link_to", "Application service IDs a new database links to (create only)"),
	num("backup-hour", "backup_hour", "UTC hour of the daily backup of a new database (create only)"),
	boolean("per-environment-previews", "per_environment_previews", "One database copy per preview instead of a shared one (create only)"),
	str("database-pool-mode", "source.database_pool_mode", "postgres: transaction (default) or session"),
	num("volume-size-gb", "volume_size_gb", "Data volume size threshold of a database, GiB"),
	list("regions", "deployment_regions", "Node regions it may run in, in order, comma-separated (\"\" = automatic)"),
	str("production-deploy", "production_deploy", "auto or manual: push-driven production deploys (owner)"),
	boolean("instance-addressing", "instance_addressing", "Give every instance its own address (BERTH_INSTANCE_HOST)"),
	str("kind", "kind", "http (default), grpc, background or static (zero-container edge site)"),
	str("static-artifact-kind", "static.artifact_kind", "site, doc, slides, data, diagram, gallery or empty for automatic"),
	str("static-title", "static.title", "Artifact title (up to 120 characters)"),
	str("static-description", "static.description", "Artifact description (up to 500 characters)"),
	list("static-tags", "static.tags", "Up to ten comma-separated artifact tags"),
	boolean("static-state-enabled", "static.state_enabled", "Enable artifact state in project KV"),
	boolean("static-state-public-write", "static.state_public_write", "Allow public updates to artifact state"),
	raw("static-proxy-routes", "static.proxy_routes", "JSON array of same-project service proxies"),
	str("static-output-dir", "static.output_dir", "Build output directory"),
	raw("static-build-command", "static.build_command", "Build command as a JSON array of arguments"),
	boolean("static-spa", "static.spa_fallback", "Serve the root index page for unmatched routes"),
	boolean("static-clean-urls", "static.clean_urls", "Serve HTML pages at extensionless URLs"),
	str("static-not-found", "static.not_found_page", "Not-found page"),
	boolean("static-directory-listing", "static.directory_listing", "List files in directories without an index page"),
	boolean("static-auto-viewer", "static.auto_viewer", "Preview a single asset when there is no index page"),
	boolean("auto-evumi", "static.auto_evumi", "Enable automatic Evumi analytics for this static site (use =false to disable)"),
	str("static-storage-backend", "static.storage_backend", "local, internal_s3, external_s3 or empty to inherit"),
	str("static-storage-bucket", "static.storage_bucket", "Berth storage bucket"),
	boolean("static-auto-enable-storage", "static.auto_enable_storage", "Provision Berth storage if needed"),
	raw("static-redirects", "static.redirects", "Redirect rules as a JSON array"),
	raw("static-headers", "static.headers", "Header rules as a JSON array"),
	str("static-ttl", "_.static-ttl", "Site lifetime, e.g. 24h or 7d (0 clears it)"),
	num("port", "port", "Container port (0 = not exposed)"),
	boolean("public", "public", "Route a domain to it"),
	num("replicas", "replicas", "Replicas (autoscaling owns it while --autoscale is set)"),
	raw("autoscale", "autoscale", "JSON {min, max, cpu_percent, memory_percent, qps_per_replica, p95_latency_ms, in_flight_per_replica}, replaced as a whole; null turns autoscaling off"),
	boolean("scale-to-zero-enabled", "scale_to_zero.enabled", "Enable idle Scale-to-Zero for a stateless public HTTP service"),
	num("scale-to-zero-idle-minutes", "scale_to_zero.idle_minutes", "Idle minutes before Scale-to-Zero sleeps (5-1440, default 15)"),
	num("scale-to-zero-wake-timeout", "scale_to_zero.wake_timeout_seconds", "Wake wait timeout in seconds (5-180, default 60)"),
	str("strategy", "strategy", "bluegreen, recreate or canary"),
	num("canary-percent", "canary_percent", "1-99, with strategy canary"),
	num("cpu", "resources.cpu_milli", "CPU limit (milli)"),
	num("cpu-request", "resources.cpu_request_milli", "CPU reservation (milli, 0 = automatic)"),
	num("memory", "resources.memory_mb", "Memory limit (MiB)"),
	num("memory-request", "resources.memory_request_mb", "Memory reservation (MiB, 0 = the whole limit; at least a quarter of it): what the team quota counts"),
	str("memory-priority", "resources.memory_priority", "Who survives when a node runs out of memory: low, normal, high (\"\" = automatic: databases high)"),
	str("health-path", "health.path", "HTTP health path (\"\" = TCP connect)"),
	str("health-grpc-service", "health.grpc_service", "grpc.health.v1 service name for kind grpc (\"\" = the whole server)"),
	raw("health-command", "health.command", "Liveness argv for kind background as a JSON array, e.g. '[\"/app/check\",\"--queue\",\"a,b\"]' (exec form: no shell, $PORT is not expanded; [] removes it)"),
	num("health-interval", "health.interval_seconds", "Seconds between probes"),
	num("health-timeout", "health.timeout_seconds", "Seconds per probe"),
	num("health-threshold", "health.healthy_threshold", "Passes in a row"),
	num("start-timeout", "health.start_timeout_seconds", "Seconds for the whole start-up check"),
	num("drain-seconds", "drain_seconds", "Drain seconds"),
	num("stop-grace-seconds", "stop_grace_seconds", "Stop grace seconds"),
	list("command", "command", "Command argv (comma-separated)"),
	boolean("stateful", "stateful", "Never two copies (recreate, one replica)"),
	boolean("volume-overlap", "volume_overlap", "Let two copies share the volumes during a deploy"),
	str("volume", "_.volume", "Volumes as name:/mount/path, comma-separated (\"\" removes all)"),
	str("duckdb-mount", "_.duckdb-mount", "Embedded DuckDB mount path (default /data/duckdb); sets duckdb"),
	str("duckdb-storage", "_.duckdb-storage", "DuckDB storage: local or r2"),
	str("duckdb-r2-bucket", "_.duckdb-r2-bucket", "R2 bucket"),
	str("duckdb-r2-endpoint", "_.duckdb-r2-endpoint", "R2 endpoint host[:port], no scheme"),
	str("duckdb-r2-region", "_.duckdb-r2-region", "R2 region (default auto)"),
	str("duckdb-r2-prefix", "_.duckdb-r2-prefix", "R2 key prefix"),
	boolean("no-duckdb", "_.no-duckdb", "Remove the embedded DuckDB (sends duckdb: null)"),
}

var serviceOTelFields = []field{
	str("otel-mode", "otel.mode", "OTel mode: auto, on, off"),
	str("otel-service-name", "otel.service_name", "OTel service.name"),
	str("otel-protocol", "otel.protocol", "OTLP: http/protobuf, grpc"),
	raw("otel-sampler-ratio", "otel.traces_sampler_ratio", "SDK sampler ratio (0-1)"),
	num("otel-slow-ms", "otel.slow_threshold_ms", "Slow threshold ms"),
	raw("otel-store-normal-ratio", "otel.store_normal_ratio", "Normal trace ratio (0-1)"),
	list("otel-signals", "otel.signals", "Signals: traces,metrics,logs"),
	boolean("otel-include-previews", "otel.include_previews", "Instrument previews"),
	boolean("otel-edge-tracing", "otel.edge_tracing", "Traefik edge spans"),
	boolean("otel-browser-rum", "otel.browser_rum", "Browser RUM edge endpoint"),
	list("otel-browser-origins", "otel.browser_allowed_origins", "Extra RUM https origins"),
}

// serviceBody finishes a create or update body: source.type from the source flags given,
// volumes from --volume, duckdb from --duckdb-*.
func serviceBody(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	if err := gitSourceCheck(in); err != nil {
		return err
	}
	if err := inferSourceType(in); err != nil {
		return err
	}
	if err := staticServiceBody(in, scratch); err != nil {
		return err
	}
	if v, ok := scratch["volume"].(string); ok {
		volumes := []any{}
		for _, item := range splitList(v) {
			name, mount, found := strings.Cut(item, ":")
			if !found || name == "" || !strings.HasPrefix(mount, "/") {
				return fmt.Errorf("--volume %q must be name:/mount/path", item)
			}
			volumes = append(volumes, map[string]any{"name": name, "mount_path": mount})
		}
		in.body["volumes"] = volumes
	}
	if remove, _ := scratch["no-duckdb"].(bool); remove {
		for k := range scratch {
			if strings.HasPrefix(k, "duckdb-") {
				return errors.New("--no-duckdb cannot be combined with --duckdb-* flags")
			}
		}
		in.body["duckdb"] = nil
		return nil
	}
	duck := map[string]any{}
	r2 := map[string]any{}
	for k, v := range scratch {
		switch k {
		case "duckdb-mount":
			duck["mount_path"] = v
		case "duckdb-storage":
			duck["storage"] = v
		case "duckdb-r2-bucket":
			r2["bucket"] = v
		case "duckdb-r2-endpoint":
			r2["endpoint"] = v
		case "duckdb-r2-region":
			r2["region"] = v
		case "duckdb-r2-prefix":
			r2["prefix"] = v
		}
	}
	if len(r2) > 0 {
		if duck["storage"] == nil {
			duck["storage"] = "r2"
		}
		duck["r2"] = r2
	}
	if len(duck) > 0 {
		if existing, ok := in.body["duckdb"].(map[string]any); ok {
			maps.Copy(existing, duck)
		} else {
			in.body["duckdb"] = duck
		}
	}
	return nil
}

var weekdayNames = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}

// backupScheduleBody checks the two request shapes: the legacy {hour}, which keeps the rest of
// the stored schedule, or a full schedule with a frequency.
func backupScheduleBody(in *invocation) error {
	if !in.set["frequency"] {
		for _, f := range in.spec.body {
			if f.flag != "hour" && in.set[f.flag] {
				return fmt.Errorf("--%s needs --frequency", f.flag)
			}
		}
		if !in.set["hour"] {
			return errors.New("--hour or --frequency is required")
		}
		return nil
	}
	if days, ok := in.body["weekdays"].([]string); ok {
		out := make([]int, 0, len(days))
		for _, d := range days {
			n, ok := weekdayNames[strings.ToLower(d)]
			if !ok {
				if _, err := fmt.Sscan(d, &n); err != nil || n < 0 || n > 6 || fmt.Sprint(n) != d {
					return fmt.Errorf("--weekdays: %q is not 0-6 or sun..sat", d)
				}
			}
			out = append(out, n)
		}
		in.body["weekdays"] = out
	}
	if r, ok := in.body["retention"].(map[string]any); ok && r["keep_for"] != nil && r["unit"] == nil {
		r["unit"] = "days"
	}
	return nil
}

// backupScheduleFields are a schedule body (service backup-schedule with --frequency, and its preview).
var backupScheduleFields = []field{str("frequency", "frequency", "hourly, daily, weekly, monthly or cron"),
	boolean("enabled", "enabled", "With --frequency: false saves the schedule paused (default true)"),
	num("every-hours", "every_hours", "hourly: 1, 2, 3, 4, 6, 8 or 12"),
	num("minute", "minute", "0-59"),
	list("weekdays", "weekdays", "weekly: days, 0-6 (0 = Sunday) or sun..sat, comma-separated"),
	num("month-day", "month_day", "monthly: 1-28, or -1 for the last day"),
	str("cron", "cron", "cron: 5-field expression, at most hourly"),
	str("timezone", "timezone", "IANA zone (default the panel's)"),
	num("keep-last", "retention.keep_last", "Keep the newest N backups"),
	num("keep-for", "retention.keep_for", "Keep backups for N --keep-unit"),
	str("keep-unit", "retention.unit", "days (default), weeks or months")}
