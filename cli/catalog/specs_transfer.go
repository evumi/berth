package catalog

import "errors"

var transferSpecs = []*spec{
	{name: "org export", aliases: []string{"export"}, use: "Export projects, services, variable names and domains to a file (scopes projects:read, services:read, variables:read; values only with --include-values, sealed with a passphrase)",
		method: "POST", path: orgP + "/export", scope: "variables:read", out: OutDownload, emptyObject: true,
		body: []field{list("projects", "project_ids", "Project IDs (comma-separated; default: every project of the organization)"),
			list("services", "service_ids", "Only these service IDs (comma-separated)"),
			boolean("include-values", "include_values", "Include variable values, encrypted with --passphrase-file (scope secrets:reveal; audited, rate limited)"),
			file("passphrase-file", "_.passphrase-file", "Read the encryption passphrase from a file (- for stdin); never pass it on the command line"),
			str("format", "format", "json (default) or yaml")},
		before: exportBody},
	{name: "org import", aliases: []string{"import"}, use: "Import a Berth export or migrate from Coolify, Dokploy, CapRover, Vercel, Railway, Render, Fly.io, Heroku or Docker Compose: --dry-run prints the plan; run again without it to apply",
		method: "POST", path: orgP + "/import", scope: "projects:write", dataFile: true,
		body: []field{file("file", "_.file", "Export or config file, JSON, YAML or TOML (- for stdin)"),
			boolean("dry-run", "_.dry-run", "Only plan: nothing is written"),
			str("from", "source_format", "Source format: berth (default), auto, coolify, dokploy, caprover, vercel, railway, render, fly, heroku or compose"),
			str("project-name", "project_name", "Target project name when importing from an external format"),
			str("conflict", "conflict", "What to do with resources that exist and differ: skip (default), overwrite or rename"),
			str("into-project", "project_id", "Import a one-project file into this existing project ID instead of matching by slug"),
			file("passphrase-file", "_.passphrase-file", "Passphrase of the file's encrypted values (- for stdin)")},
		before: importBody},
}

// passphrase moves --passphrase-file's content into the body.
func passphrase(in *invocation, scratch map[string]any) error {
	f, ok := scratch["passphrase-file"]
	if !ok {
		return nil
	}
	b, err := load(f, "passphrase-file")
	if err != nil {
		return err
	}
	s, ok := b.(string)
	if !ok || s == "" {
		return errors.New("--passphrase-file is empty")
	}
	in.body["passphrase"] = s
	return nil
}

func exportBody(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	if err := passphrase(in, scratch); err != nil {
		return err
	}
	values, _ := in.body["include_values"].(bool)
	if _, ok := in.body["passphrase"]; ok != values {
		return errors.New("--include-values and --passphrase-file are required together")
	}
	return nil
}

func importBody(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	if dry, _ := scratch["dry-run"].(bool); dry {
		in.query.Set("dry_run", "1")
	}
	if f, ok := scratch["file"]; ok {
		b, err := load(f, "file")
		if err != nil {
			return err
		}
		s, ok := b.(string)
		if !ok {
			return errors.New("--file: loader returned no text")
		}
		in.body["document_text"] = s
	}
	if in.body["document_text"] == nil && in.body["document"] == nil {
		return errors.New("--file is required")
	}
	if f, ok := in.body["source_format"].(string); ok && f != "" {
		switch f {
		case "berth", "auto", "coolify", "dokploy", "caprover", "vercel", "compose", "docker-compose", "docker_compose", "railway", "render", "fly", "heroku":
		default:
			return errors.New("--from must be berth, auto, coolify, dokploy, caprover, vercel, railway, render, fly, heroku or compose")
		}
	}
	if c, ok := in.body["conflict"].(string); ok && c != "skip" && c != "overwrite" && c != "rename" {
		return errors.New("--conflict must be skip, overwrite or rename")
	}
	return passphrase(in, scratch)
}
