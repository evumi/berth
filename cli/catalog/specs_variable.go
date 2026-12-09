package catalog

import (
	"errors"
	"fmt"
	"strconv"
)

var variableSpecs = []*spec{
	// ---- variables ----
	{name: "variable list", use: "Variables of an environment (metadata and last4, never values)", method: "GET", path: envP + "/variables", scope: "variables:read"},
	{name: "variable set", use: "Upsert one variable, or many with --data-file {items:[...]}", method: "PUT", path: envP + "/variables", scope: "variables:write", dataFile: true,
		body:   []field{str("key", "_.key", "Variable key"), str("value", "_.value", "Value (prefer --value-file or --data-file over the command line)"), file("value-file", "_.value-file", "Read the value from a file (- for stdin)"), str("service", "_.service", "Only this service (default: all services of the environment)"), boolean("build-time", "_.build-time", "Available at build time")},
		before: variableSetBody},
	{name: "variable delete", use: "Delete a variable", method: "DELETE", path: orgP + "/variables/{variable}", scope: "variables:write"},
	{name: "variable copy", use: "Copy selected environment or service variables within a project, server side", method: "POST", path: envP + "/variables/copy", scope: "variables:write",
		body: []field{req("from", "from_environment", "Source environment ID"), req("keys", "keys", "Keys (comma-separated)"), str("from-service", "from_service_id", "Copy effective values of this service"), str("to-service", "to_service_id", "Target service (required with --from-service)")},
		before: func(in *invocation) error {
			source, _ := in.body["from_service_id"].(string)
			target, _ := in.body["to_service_id"].(string)
			if (source == "") != (target == "") {
				return errors.New("--from-service and --to-service are required together")
			}
			if s, ok := in.body["keys"].(string); ok {
				in.body["keys"] = splitList(s)
			}
			return nil
		}},
	{name: "variable reveal", use: "Show one variable's value (scope secrets:reveal; audited, rate limited)", method: "POST", path: envP + "/variables/{variable}/reveal", scope: "secrets:reveal"},

	{name: "service-file list", use: "A service's config files in an environment (path, mode, size and SHA-256, never the content)", method: "GET", path: envP + "/services/{service}/files", scope: "variables:read"},
	{name: "service-file set", use: "Create or replace one config file; takes effect at the next deployment", method: "PUT", path: envP + "/services/{service}/files", scope: "variables:write",
		body: []field{req("path", "path", "Absolute path inside the container"), str("content", "_.content", "Content (prefer --content-file over the command line)"), file("content-file", "_.content-file", "Read the content from a file (- for stdin; ends with one newline)"),
			str("mode", "_.mode", "Octal mode (default 0444)"), num("uid", "uid", "Owner user ID (default 0)"), num("gid", "gid", "Owner group ID (default 0)")},
		before: serviceFileBody},
	{name: "service-file delete", use: "Delete a config file; takes effect at the next deployment", method: "DELETE", path: envP + "/services/{service}/files/{file}", scope: "variables:write"},
	{name: "variable inherited", use: "Org variables a service inherits in an environment (metadata only, with the level that overrides each)", method: "GET", path: svcP + "/inherited-variables", scope: "variables:read", query: []qparam{envQuery}},

	// ---- org variables ----
	{name: "org-variable list", use: "Org variables (metadata, scope and last4, never values)", method: "GET", path: orgP + "/org-variables", scope: "variables:read"},
	{name: "org-variable set", use: "Create or replace an org variable by key; prints the services to redeploy", method: "POST", path: orgP + "/org-variables", scope: "variables:write",
		body:   append([]field{req("key", "key", "Variable key")}, orgVariableFields...),
		before: orgVariableValue(true)},
	{name: "org-variable update", use: "Change an org variable's value or scope; prints the services to redeploy", method: "PATCH", path: orgP + "/org-variables/{variable}", scope: "variables:write", emptyObject: true,
		body:   orgVariableFields,
		before: orgVariableValue(false)},
	{name: "org-variable delete", use: "Delete an org variable; prints the services to redeploy", method: "DELETE", path: orgP + "/org-variables/{variable}", scope: "variables:write"},
	{name: "org-variable affected", use: "Services and environments an org variable reaches (redeploy each with deployment create --mode redeploy)", method: "GET", path: orgP + "/org-variables/{variable}/affected", scope: "variables:read"},
	{name: "org-variable reveal", use: "Show one org variable's value (scope secrets:reveal; audited, rate limited)", method: "POST", path: orgP + "/org-variables/{variable}/reveal", scope: "secrets:reveal"},

	// ---- config ----
	{name: "config get", use: "The environment's configuration document", method: "GET", path: penvP + "/config", scope: "variables:read"},
	{name: "config set", use: "Write the document (--data-file holds {document, base_version} or use --document/--base-version)", method: "PUT", path: penvP + "/config", scope: "variables:write", dataFile: true,
		body: []field{raw("document", "document", "JSON object"), num("base-version", "base_version", "The stored version (0 before the first write)")}},
	{name: "config versions", use: "Versions, newest first", method: "GET", path: penvP + "/config/versions", scope: "variables:read", query: []qparam{q("before", "before", "Version number"), q("limit", "limit", "1-50")}},
	{name: "config version", use: "One version with its document", method: "GET", path: penvP + "/config/versions/{version}", scope: "variables:read"},
	{name: "config rollback", use: "New version equal to an older one", method: "POST", path: penvP + "/config/rollback", scope: "variables:write",
		body: []field{num("to", "version", "Version to restore"), num("base-version", "base_version", "The stored version")},
		before: func(in *invocation) error {
			if !in.set["to"] || !in.set["base-version"] {
				return errors.New("--to and --base-version are required")
			}
			return nil
		}},
	{name: "config tokens", use: "Config token metadata per environment", method: "GET", path: projP + "/config/tokens", scope: "variables:read"},
	{name: "config rotate-token", use: "Rotate the config token (old one valid 10 more minutes)", method: "POST", path: projP + "/config/rotate-token", scope: "variables:write", emptyObject: true,
		body: []field{str("env", "environment_id", "Only this environment (default: all)")}},
}

// variableSetBody turns --key/--value into {items:[...]}, or passes --data-file through.
func variableSetBody(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	key, _ := scratch["key"].(string)
	if key == "" {
		if in.body["items"] == nil {
			return errors.New("--key with --value or --value-file, or --data-file {items:[...]}, is required")
		}
		return nil
	}
	value, hasValue := scratch["value"].(string)
	if f, ok := scratch["value-file"]; ok {
		if hasValue {
			return errors.New("--value and --value-file are exclusive")
		}
		b, err := load(f, "value-file")
		if err != nil {
			return err
		}
		s, ok := b.(string)
		if !ok {
			return errors.New("--value-file: loader returned no text")
		}
		value, hasValue = s, true
	}
	if !hasValue {
		return errors.New("--value or --value-file is required with --key")
	}
	item := map[string]any{"key": key, "value": value}
	if svc, ok := scratch["service"].(string); ok && svc != "" {
		if err := ValidID(svc); err != nil {
			return fmt.Errorf("--service: %w", err)
		}
		item["service_id"] = svc
	}
	if bt, ok := scratch["build-time"].(bool); ok {
		item["build_time"] = bt
	}
	in.body["items"] = []any{item}
	return nil
}

// serviceFileBody fills content from --content-file and turns --mode (octal text) into a number.
func serviceFileBody(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	content, hasContent := scratch["content"].(string)
	if f, ok := scratch["content-file"]; ok {
		if hasContent {
			return errors.New("--content and --content-file are exclusive")
		}
		b, err := load(f, "content-file")
		if err != nil {
			return err
		}
		s, ok := b.(string)
		if !ok {
			return errors.New("--content-file: loader returned no text")
		}
		// The loader drops trailing newlines (it is made for values); a text file ends in one.
		if s != "" {
			s += "\n"
		}
		content, hasContent = s, true
	}
	if !hasContent {
		return errors.New("--content or --content-file is required")
	}
	in.body["content"] = content
	if m, ok := scratch["mode"].(string); ok && m != "" {
		n, err := strconv.ParseUint(m, 8, 32)
		if err != nil || n > 0o777 {
			return errors.New("--mode must be an octal number up to 0777")
		}
		in.body["mode"] = int(n)
	}
	return nil
}

var orgVariableFields = []field{
	str("value", "value", "Value (prefer --value-file over the command line)"), file("value-file", "_.value-file", "Read the value from a file (- for stdin)"),
	boolean("build-time", "build_time", "Also available at build time (as a BuildKit secret)"),
	boolean("production", "production", "Applies to production environments (default true)"),
	boolean("previews", "previews", "Applies to preview environments (default false)"),
	list("projects", "project_ids", "Only these projects (comma-separated; empty: every project)"),
	list("services", "service_ids", "Only these services (comma-separated; with --projects, either matches)"),
}

// orgVariableValue moves --value-file into value; create requires a value.
func orgVariableValue(required bool) func(in *invocation) error {
	return func(in *invocation) error {
		scratch, _ := in.body["_"].(map[string]any)
		delete(in.body, "_")
		if f, ok := scratch["value-file"]; ok {
			if in.body["value"] != nil {
				return errors.New("--value and --value-file are exclusive")
			}
			b, err := load(f, "value-file")
			if err != nil {
				return err
			}
			in.body["value"] = b
		}
		if required && in.body["value"] == nil {
			return errors.New("--value or --value-file is required")
		}
		return nil
	}
}
