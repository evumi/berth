package catalog

import "errors"

var storageSpecs = []*spec{
	// ---- storage ----
	{name: "storage get", use: "Storage view: status, buckets, bindings, replicas, domains", method: "GET", path: storageP, scope: "capabilities:read", query: []qparam{envQuery}},
	{name: "storage standbys", use: "Choose at most two standby nodes for managed storage (owner; a removed standby is deleted with its volumes)", method: "PUT", path: storageP + "/standbys", scope: "capabilities:write",
		body: []field{{flag: "nodes", key: "nodes", usage: "Node IDs, comma-separated (\"\" removes every standby)", kind: KindList, required: true},
			list("read-nodes", "read_nodes", "Standbys that serve reads, comma-separated, each one of --nodes (\"\" clears every read role; omitted keeps the roles)")}},
	{name: "storage cluster-set", use: "Run storage as a Raft cluster of 3 or 5 members, or add members to one (a superset of the current nodes; single-node storage is moved with storage migrate)", method: "PUT", path: storageP + "/cluster", scope: "capabilities:write",
		body: []field{{flag: "nodes", key: "nodes", usage: "Node IDs, comma-separated: online workers, distinct, 3 or 5 in all", kind: KindList, required: true},
			num("replicas", "replicas", "Copies of every object, 2 up to the member count (default min(members, 3))"), boolean("allow-stretch", "allow_stretch", "Allow members in more than one region")}},
	{name: "storage member-remove", use: "Take a member out of the storage cluster (drains it, then deletes its service and volumes; 409 below 3 members or without a live majority)", method: "POST", path: storageP + "/cluster/members/{member}/remove", scope: "capabilities:write"},
	{name: "storage member-replace", use: "Replace a member that is gone for good with a fresh one (default: on its own node)", method: "POST", path: storageP + "/cluster/members/{member}/replace", scope: "capabilities:write",
		body: []field{str("node", "node_id", "Node of the new member (default: the old member's node)")}},
	{name: "storage cluster-repair", use: "Run a replica repair scan on every member until nothing is left to do", method: "POST", path: storageP + "/cluster/repair", scope: "capabilities:write"},
	{name: "storage migrate", use: "Move single-node storage into a new cluster without losing data (owner); on a failed migration, run it again without flags to retry", method: "POST", path: storageP + "/cluster/migrate", scope: "capabilities:write", emptyObject: true,
		body: []field{list("nodes", "nodes", "Node IDs of the new cluster, comma-separated (not needed to retry a failed migration)"), num("replicas", "replicas", "Copies of every object (default min(members, 3))"),
			boolean("allow-stretch", "allow_stretch", "Allow members in more than one region")}},
	{name: "storage migrate-cancel", use: "Stop a migration that has not switched over yet and delete the members it created (owner)", method: "POST", path: storageP + "/cluster/migrate/cancel", scope: "capabilities:write"},
	{name: "storage archive-rollback", use: "Switch back to the storage a migration retired; what the cluster has written since is copied back (owner; a failed rollback is retried by running it again)", method: "POST", path: storageP + "/archive/rollback", scope: "capabilities:write",
		body: []field{req("confirm", "confirm", "Exact project name")}},
	{name: "storage archive-delete", use: "Delete the retired storage's services and volumes for good (owner)", method: "DELETE", path: storageP + "/archive", scope: "capabilities:write",
		body: []field{req("confirm", "confirm", "Exact project name")}},
	{name: "storage set", use: "Enable (managed or attached) or disable object storage", method: "PUT", path: storageP, scope: "capabilities:write", dataFile: true, query: []qparam{envQuery},
		body: []field{boolean("enabled", "enabled", "true or false"), str("mode", "mode", "managed or attached"), str("service", "service_id", "Existing VaultS3 service to attach"), str("node", "node_id", "Node for a managed source"),
			str("access-key", "access_key", "Attach: admin access key"), str("secret-key", "secret_key", "Attach: admin secret key")},
		before: func(in *invocation) error {
			if in.body["enabled"] == nil {
				return errors.New("--enabled or --enabled=false is required")
			}
			return nil
		}},
	{name: "storage bucket-create", use: "Create or adopt a bucket", method: "POST", path: storageP + "/buckets", scope: "capabilities:write", query: []qparam{envQuery},
		body: []field{req("name", "name", "Bucket name"), boolean("existing", "existing", "Adopt an existing backend bucket")}},
	{name: "storage bucket-update", use: "Public flag and CORS rules", method: "PATCH", path: storageP + "/buckets/{bucket}", scope: "capabilities:write", dataFile: true, query: []qparam{envQuery},
		body: []field{boolean("public", "public", "Anonymous GET of objects"), raw("cors", "cors", "JSON array of CORS rules")}},
	{name: "storage bucket-cache", use: "A bucket's CDN cache setting: mode, TTL, stale-while-revalidate and largest cached object", method: "GET", path: storageP + "/buckets/{bucket}/cache", scope: "capabilities:read", query: []qparam{envQuery}},
	{name: "storage bucket-cache-set", use: "Change a bucket's CDN cache setting (given fields replace the current ones; every ingress node drops what it cached for the bucket)", method: "PUT", path: storageP + "/buckets/{bucket}/cache", scope: "capabilities:write", query: []qparam{envQuery},
		body: []field{str("mode", "mode", "ttl (default), revalidate or off"), num("ttl-seconds", "ttl_seconds", "Fresh time, 0 to 31536000"), num("swr-seconds", "swr_seconds", "Stale-while-revalidate time, 0 to 31536000"),
			num("max-object-mb", "max_object_mb", "Largest cached object, 1-256 MiB")},
		before: needsBody("one of --mode, --ttl-seconds, --swr-seconds or --max-object-mb is required")},
	{name: "storage bucket-cache-purge", use: "Purge what the ingress nodes cached for a bucket's public download domains", method: "POST", path: storageP + "/buckets/{bucket}/cache/purge", scope: "capabilities:write", query: []qparam{envQuery},
		body: []field{str("prefix", "prefix", "Absolute path prefix as visitors request it (default the whole bucket)")}},
	{name: "storage objects", use: "List objects", method: "GET", path: storageP + "/buckets/{bucket}/objects", scope: "databases:read",
		query: []qparam{envQuery, q("prefix", "prefix", "Key prefix"), q("cursor", "cursor", "Page cursor"), q("limit", "limit", "Page size")}},
	{name: "storage upload", use: "Upload a file as an object", method: "PUT", path: storageP + "/buckets/{bucket}/objects/content", scope: "databases:query", out: OutUpload,
		query: []qparam{envQuery, q("key", "key", "Object key"), q("overwrite", "overwrite", "true to replace an existing object")},
		before: func(in *invocation) error {
			if in.query.Get("key") == "" {
				return errors.New("--key is required")
			}
			return nil
		}},
	{name: "storage download", use: "Download an object", method: "GET", path: storageP + "/buckets/{bucket}/objects/content", scope: "databases:read", out: OutDownload,
		query: []qparam{envQuery, q("key", "key", "Object key")},
		before: func(in *invocation) error {
			if in.query.Get("key") == "" {
				return errors.New("--key is required")
			}
			return nil
		}},
	{name: "storage delete", use: "Delete objects", method: "POST", path: storageP + "/buckets/{bucket}/objects/delete", scope: "databases:query", query: []qparam{envQuery}, body: []field{req("keys", "keys", "Object keys (comma-separated)")},
		before: func(in *invocation) error {
			if s, ok := in.body["keys"].(string); ok {
				in.body["keys"] = splitList(s)
			}
			return nil
		}},
	{name: "storage presign", use: "A signed URL for a direct GET or PUT", method: "POST", path: storageP + "/buckets/{bucket}/presign", scope: "databases:query", query: []qparam{envQuery},
		body: []field{req("key", "key", "Object key"), str("method", "method", "GET (default) or PUT"), str("content-type", "content_type", "Content-Type of a PUT"), num("expires-seconds", "expires_seconds", "At most 3600")},
		before: func(in *invocation) error {
			if in.body["method"] == nil {
				in.body["method"] = "GET"
			}
			return nil
		}},
	{name: "storage bind", use: "Give a service credentials for a bucket", method: "POST", path: storageP + "/bindings", scope: "capabilities:write", query: []qparam{envQuery},
		body: []field{req("service", "service_id", "Service ID (or BERTH_SERVICE)"), req("bucket", "bucket", "Bucket ID"), req("permission", "permission", "read or write")}},
	{name: "storage unbind", use: "Revoke a binding", method: "DELETE", path: storageP + "/bindings/{binding}", scope: "capabilities:write", query: []qparam{envQuery}},
	{name: "storage replica-add", use: "Replicate a bucket to another node or an S3 endpoint", method: "POST", path: storageP + "/replicas", scope: "capabilities:write", dataFile: true, query: []qparam{envQuery},
		body: []field{str("mode", "mode", "node or s3"), str("source-bucket", "source_bucket", "Source bucket ID"), str("node", "node_id", "Destination node (node mode)"), str("endpoint", "endpoint", "S3 endpoint"),
			str("region", "region", "Region"), str("bucket", "bucket", "Destination bucket"), str("prefix", "prefix", "Key prefix"), str("access-key", "access_key", "Access key"), str("secret-key", "secret_key", "Secret key"), num("interval-seconds", "interval_seconds", "Scan interval")}},
	{name: "storage replica-sync", use: "Scan a replica now", method: "POST", path: storageP + "/replicas/{replica}/sync", scope: "capabilities:write", query: []qparam{envQuery}},
	{name: "storage replica-remove", use: "Stop a replica (destination objects stay)", method: "DELETE", path: storageP + "/replicas/{replica}", scope: "capabilities:write", query: []qparam{envQuery}},
	{name: "storage domains", use: "S3 endpoints and public bucket domains", method: "GET", path: storageP + "/domains", scope: "capabilities:read", query: []qparam{envQuery}},
	{name: "storage domain-add", use: "Add a public bucket domain or an API endpoint alias", method: "POST", path: storageP + "/domains", scope: "capabilities:write", query: []qparam{envQuery},
		body: []field{req("hostname", "hostname", "Hostname"), str("bucket", "bucket", "Public bucket ID"), str("kind", "kind", "endpoint for an API alias")}},
	{name: "storage domain-remove", use: "Remove a storage domain", method: "DELETE", path: storageP + "/domains/{domain}", scope: "capabilities:write", query: []qparam{envQuery}},
	{name: "storage domain-dns-check", use: "Check a storage domain's DNS", method: "POST", path: storageP + "/domains/{domain}/dns-check", scope: "capabilities:write", query: []qparam{envQuery}},
	{name: "storage endpoint", use: "Select the primary API endpoint alias", method: "PUT", path: storageP + "/endpoint", scope: "capabilities:write", query: []qparam{envQuery}, body: []field{req("domain", "domain_id", "Domain ID")}},

	// ---- d2 ----
	{name: "d2 get", use: "Project libSQL status and bindings", method: "GET", path: projP + "/d2", scope: "services:read", query: []qparam{envQuery}},
	{name: "d2 set", use: "Enable or disable the project database", method: "PUT", path: projP + "/d2", scope: "services:write", query: []qparam{envQuery}, body: []field{boolean("enabled", "enabled", "true or false")},
		before: needsBool("enabled")},
	{name: "d2 bind", use: "Bind a service", method: "POST", path: projP + "/d2/bindings", scope: "services:write", query: []qparam{envQuery}, body: []field{req("service", "service_id", "Service ID (or BERTH_SERVICE)")}},
	{name: "d2 unbind", use: "Unbind a service", method: "DELETE", path: projP + "/d2/bindings/{service}", scope: "services:write", query: []qparam{envQuery}},
	{name: "d2 browse", use: "Browse a table (scope databases:read)", method: "POST", path: projP + "/d2/data", scope: "databases:read", emptyObject: true, query: []qparam{envQuery},
		body: []field{str("collection", "collection", "Table"), num("offset", "offset", "Row offset"), str("cursor", "cursor", "Page cursor")}},
	{name: "d2 query", use: "Run one SQL statement (scope databases:query)", method: "POST", path: projP + "/d2/query", scope: "databases:query", query: []qparam{envQuery},
		body: []field{req("sql", "sql", "SQL text"), str("mode", "mode", "read (default) or write"), boolean("confirm-write", "confirm_write", "Required with --mode write")}},

	// ---- workers ----
	{name: "worker get", use: "The project's Worker document", method: "GET", path: projP + "/worker", scope: "services:read"},
	{name: "worker create", use: "Create the project's Worker (editor starter or a Git repository)", method: "POST", path: projP + "/worker", scope: "services:write", dataFile: true, emptyObject: true,
		body: []field{str("database", "database", "none or libsql"), boolean("d2", "d2", "Bind the project libSQL"), str("repo-url", "source.repo_url", "Git repository"), str("branch", "source.branch", "Branch"), str("subdir", "source.subdir", "Directory"),
			num("github-repo-id", "source.github_repo_id", "GitHub repository ID (clone URL and default branch come from the GitHub App)"),
			str("git-connection", "source.git_connection_id", "GitLab/Gitea connection ID (with --git-repo)"), num("git-repo", "source.git_repo_id", "Repository ID from `git repos`")},
		before: gitSourceCheck},
	{name: "worker save", use: "Save a source revision from a directory (--dir) or a JSON body (--data-file)", method: "PUT", path: projP + "/worker", scope: "services:write", dataFile: true,
		body: []field{file("dir", "_.dir", "Directory to pack as files (text files only; .git, node_modules and .berth are left out)"),
			req("revision", "revision", "The current revision the save is based on"), str("database", "database", "none or libsql (default: unchanged)"),
			raw("dependencies", "dependencies", "JSON object of package name to version"),
			field{flag: "app", key: "_.app", usage: "Pack as an app Worker (1000 files, 1 MiB each, 8 MiB; default: editor limits)", kind: KindBool, cliOnly: true}},
		before: workerSaveBody},
	{name: "worker versions", use: "Newest saved revisions", method: "GET", path: projP + "/worker/versions", scope: "services:read"},
	{name: "worker version", use: "One retained revision with its files", method: "GET", path: projP + "/worker/versions/{revision}", scope: "services:read"},
	{name: "worker deploy", use: "Queue a Worker deployment", method: "POST", path: projP + "/worker/deploy", scope: "deploy",
		body: []field{req("env", "environment_id", "Environment ID (or BERTH_ENV)"), str("revision", "revision", "Saved revision (default: current draft)"), str("ref", "ref", "Git commit (Git Workers)"), str("promote", "source_deployment_id", "Preview deployment to promote"),
			str("override-reason", "override_reason", "Owners only (scope deploy:approve): release past the project's release policy; at most 500 characters")}},
	{name: "worker invoke", use: "Call a live instance", method: "POST", path: projP + "/worker/invoke", scope: "services:write",
		body: []field{req("env", "environment_id", "Environment ID (or BERTH_ENV)"), str("method", "method", "HTTP method (default GET)"), req("path", "path", "Absolute path"), raw("headers", "headers", "JSON object"), str("body", "body", "Request body")},
		before: func(in *invocation) error {
			if in.body["method"] == nil {
				in.body["method"] = "GET"
			}
			return nil
		}},
}

// workerSaveBody takes the files the CLI packed from --dir (its loader honours --app), or
// checks that the data body carried them.
func workerSaveBody(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	if dir, ok := scratch["dir"]; ok {
		if in.body["files"] != nil {
			return errors.New("--dir and files in --data-file are exclusive")
		}
		files, err := load(dir, "dir")
		if err != nil {
			return err
		}
		in.body["files"] = files
		if in.body["dependencies"] == nil {
			// An app's packages come from package.json; an editor Worker without --data-file
			// keeps the dependencies it had only if the panel treats an absent list as such,
			// so send an empty object, which is what a save without dependencies means.
			in.body["dependencies"] = map[string]any{}
		}
	}
	if in.body["files"] == nil {
		return errors.New("--dir or --data-file with files is required")
	}
	return nil
}
