package catalog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// StaticFile represents one inline upload. An explicit empty string is a valid
// empty file, while a missing content field is an invalid operation.
type StaticFile struct {
	Path     string  `json:"path"`
	Content  *string `json:"content"`
	Encoding string  `json:"encoding,omitempty"`
}

// ValidateStaticChanges rejects malformed changes before an MCP auto-create
// or an accidental overwrite. The panel validates every input again.
func ValidateStaticChanges(files []StaticFile, deleted []string) error {
	if len(files)+len(deleted) == 0 || len(files) > 20000 || len(deleted) > 20000 {
		return errors.New("provide at least one file to upsert or delete (up to 20000 per list)")
	}
	seen := make(map[string]bool, len(files)+len(deleted))
	valid := func(path string) bool {
		if path == "." || ReservedStaticPath(path) || seen[path] {
			return false
		}
		seen[path] = true
		return true
	}
	for _, file := range files {
		if !valid(file.Path) || file.Content == nil || file.Encoding != "" && file.Encoding != "utf8" && file.Encoding != "base64" {
			return errors.New("files require unique relative paths, content and optional encoding utf8 or base64")
		}
	}
	for _, path := range deleted {
		if !valid(path) {
			return errors.New("delete requires unique relative paths that are not also upserted")
		}
	}
	return nil
}

func staticPublishFields(files ...field) []field {
	return append(files,
		str("env", "environment_id", "Environment ID (default production)"),
		str("message", "message", "Deployment note"),
		str("source", "source", "Publication channel: cli, mcp or web"),
		str("base-deployment-id", "base_deployment_id", "Reject if the live deployment has changed"),
		boolean("force", "force", "Replace even if identical or the base has changed"),
		num("ttl-seconds", "ttl_seconds", "Lifetime in seconds (0 clears it)"),
		boolean("spa", "spa_fallback", "Serve the root index page for unmatched routes"),
		boolean("clean-urls", "clean_urls", "Serve HTML pages at extensionless URLs"),
		boolean("auto-viewer", "auto_viewer", "Preview a single asset"),
		boolean("auto-evumi", "auto_evumi", "Enable automatic Evumi analytics (use =false to disable, needs services:write)"),
		boolean("directory-listing", "directory_listing", "Show directory listings"),
		str("artifact-kind", "artifact_kind", "site, doc, slides, data, diagram, gallery or empty for automatic"),
		str("title", "title", "Artifact title (up to 120 characters)"),
		str("description", "description", "Artifact description (up to 500 characters)"),
		list("tags", "tags", "Up to ten comma-separated tags"),
	)
}

func staticPublishBody(in *invocation) error {
	if in.body["source"] == nil {
		in.body["source"] = "cli"
	}
	if base, ok := in.body["base_deployment_id"].(string); ok && base != "" && ValidID(base) != nil {
		return errors.New("invalid --base-deployment-id")
	}
	if in.method == "PATCH" {
		var files []StaticFile
		var deleted []string
		for key, target := range map[string]any{"upsert": &files, "delete": &deleted} {
			if data := in.body[key]; data != nil {
				b, err := json.Marshal(data)
				if err != nil || json.Unmarshal(b, target) != nil {
					return errors.New("upsert and delete must be arrays of file objects and paths respectively")
				}
			}
		}
		if err := ValidateStaticChanges(files, deleted); err != nil {
			return err
		}
		if in.body["force"] == true && in.body["base_deployment_id"] != nil {
			return errors.New("--base-deployment-id and --force cannot be used together")
		}
	}
	return nil
}

func defaultStaticRange(in *invocation) error {
	if in.query.Get("range") == "" {
		in.query.Set("range", "7d")
	}
	return nil
}

// StaticTrafficSummary keeps the full series, URLs and referrers out of a
// stats result, including when a tool has a small response budget.
func StaticTrafficSummary(data []byte) ([]byte, error) {
	var report struct {
		Summary json.RawMessage `json:"summary"`
	}
	if json.Unmarshal(data, &report) != nil || len(report.Summary) == 0 || report.Summary[0] != '{' {
		return nil, errors.New("the panel returned no edge traffic summary")
	}
	return report.Summary, nil
}

var staticSpecs = []*spec{
	{name: "static list", use: "List accessible static sites and traffic across the organization", method: "GET", path: orgP + "/artifacts", scope: "services:read",
		query: []qparam{q("project", "project_id", "Only this project (or BERTH_PROJECT)"), q("range", "range", "Traffic window (default 7d)")}, before: defaultStaticRange},
	{name: "static stats", use: "Show the edge traffic summary for a static site", method: "GET", path: svcP + "/edge-traffic", scope: "services:read",
		query: []qparam{envQuery, q("range", "range", "Traffic window: today, 24h, 7d (default), 30d, 90d, 180d, 1y or 3y")}, before: defaultStaticRange},
	{name: "static publish-files", use: "Publish a complete set of inline static files (JSON, up to 16 MiB)", method: "POST", path: svcP + "/static-files", scope: "deploy", dataFile: true, wait: true,
		before: staticPublishBody, body: staticPublishFields(
			field{flag: "files", key: "files", kind: KindJSON, required: true, usage: "Array of {path,content,encoding?} (utf8 or base64)"},
		)},
	{name: "static patch", use: "Update selected artifact files and follow the deployment (settings also need services:write)", method: "PATCH", path: svcP + "/static-files", scope: "deploy", dataFile: true, wait: true,
		before: staticPublishBody, body: staticPublishFields(
			raw("upsert", "upsert", "Array of {path,content,encoding?} to add or replace (utf8 or base64)"),
			raw("delete", "delete", "Array of paths to remove from the current artifact"),
		)},
	{name: "static diff", use: "Compare two retained artifact deployments", method: "GET", path: svcP + "/static-diff", scope: "services:read",
		query: []qparam{q("from", "from", "Original deployment ID (required)"), q("to", "to", "New deployment ID (required)")},
		before: func(in *invocation) error {
			if ValidID(in.query.Get("from")) != nil || ValidID(in.query.Get("to")) != nil {
				return errors.New("provide deployment IDs with --from and --to")
			}
			return nil
		}},
	{name: "static fork", use: "Create and deploy a copy of a static snapshot (also needs deploy)", method: "POST", path: svcP + "/static-fork", scope: "services:write", dataFile: true, wait: true,
		body: []field{
			req("name", "name", "Name of the new artifact"),
			str("project", "project_id", "Target project ID (defaults to the source project)"),
			str("deployment", "deployment_id", "Retained source deployment ID (defaults to live)"),
			str("env", "environment_id", "Source environment ID"),
			str("message", "message", "Deployment note"),
			num("ttl-seconds", "ttl_seconds", "Lifetime of the copy in seconds (0 for no expiry)"),
			boolean("auto-evumi", "auto_evumi", "Enable automatic Evumi analytics for the copy (use =false to disable)"),
		}},
	{name: "static files", use: "List files and rules of a retained static deployment", method: "GET", path: depP + "/static-files", scope: "services:read"},
	{name: "static file-read", use: "Read one file from a retained static deployment (up to 4 MiB)", method: "GET", path: depP + "/static-files/{path}", scope: "services:read", tail: "path", out: OutText},
}

// ReservedStaticPath reports unsafe paths and private platform directories.
func ReservedStaticPath(rel string) bool {
	if !fs.ValidPath(rel) || strings.Contains(rel, "\\") || strings.IndexFunc(rel, unicode.IsControl) != -1 {
		return true
	}
	for part := range strings.SplitSeq(rel, "/") {
		switch part {
		case "_berth", "_berth_manifest.json", ".__berth_br", ".__berth_gz", "._berth_br", "._berth_gz", ".git", ".berth":
			return true
		}
	}
	return false
}

func escapeRelativePath(p string) (string, error) {
	if !fs.ValidPath(p) || p == "." || strings.Contains(p, "\\") || strings.IndexFunc(p, unicode.IsControl) != -1 {
		return "", errors.New("--path must be a relative file path without dot segments or control characters")
	}
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/"), nil
}

// StaticTTL parses a whole-second lifetime shared by publish and service settings.
func StaticTTL(value string) (int, error) {
	const limit = 365 * 24 * time.Hour
	invalid := errors.New("expected a lifetime from 1s to 365d, or 0 to clear it")
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 1 || n > 365 {
			return 0, invalid
		}
		return n * 86400, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 || d > limit || d%time.Second != 0 || d == 0 && value != "0" {
		return 0, invalid
	}
	return int(d / time.Second), nil
}

func staticServiceBody(in *invocation, scratch map[string]any) error {
	if in.body["kind"] == "static" && in.method == "POST" {
		if in.body["source"] == nil {
			in.body["source"] = map[string]any{"type": "static"}
		}
		if in.body["port"] == nil {
			in.body["port"] = 0
		}
		if in.body["public"] == nil {
			in.body["public"] = true
		}
	}
	if in.set["static-build-command"] {
		var argv []string
		cfg, _ := in.body["static"].(map[string]any)
		raw, _ := cfg["build_command"].(json.RawMessage)
		if json.Unmarshal(raw, &argv) != nil || argv == nil {
			return errors.New("--static-build-command requires a JSON array of strings")
		}
	}
	if v, ok := scratch["static-ttl"].(string); ok {
		seconds, err := StaticTTL(v)
		if err != nil {
			return err
		}
		var expiry *time.Time
		if seconds != 0 {
			expiry = new(time.Now().UTC().Add(time.Duration(seconds) * time.Second))
		}
		setPath(in.body, "static.expires_at", expiry)
	}
	return nil
}
