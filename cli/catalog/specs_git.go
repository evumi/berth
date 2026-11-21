package catalog

import (
	"errors"
	"fmt"
)

// Git connections (GitLab and Gitea instances, docs/proposals/git-providers.md). Creating or
// replacing a token is a human-only action: the token comes from a hidden prompt, stdin or an
// environment variable in the CLI and never from a flag value or an MCP tool argument.
var gitSpecs = []*spec{
	{name: "git connections", use: "Git connections (GitLab, Gitea) of the organization; only the last four characters of a token are shown", method: "GET", path: orgP + "/git/connections", scope: "projects:read"},
	{name: "git connect", use: "Connect a GitLab or Gitea instance with an access token (owner); the token is read from a hidden prompt, stdin or --token-env", method: "POST", path: orgP + "/git/connections", scope: "org:admin",
		body:   append([]field{req("provider", "provider", "gitlab or gitea"), req("url", "base_url", "https URL of the instance without a path, e.g. https://gitlab.com"), str("name", "name", "Display name (default: the host)")}, gitTokenFlags...),
		before: gitTokenInput},
	{name: "git rotate", use: "Replace a connection's access token (owner); the new token is validated first and read like `git connect` does", method: "PATCH", path: orgP + "/git/connections/{connection}", scope: "org:admin",
		body: gitTokenFlags, before: gitTokenInput},
	{name: "git rename", use: "Rename a connection (owner)", method: "PATCH", path: orgP + "/git/connections/{connection}", scope: "org:admin",
		body: []field{req("name", "name", "New display name")}},
	{name: "git disconnect", use: "Remove a connection and the webhooks Berth made; its services stay and keep their repository URL (owner)", method: "DELETE", path: orgP + "/git/connections/{connection}", scope: "org:admin"},
	{name: "git repos", use: "Repositories reachable through a connection (can_admin false: pushes will not deploy automatically)", method: "GET", path: orgP + "/git/connections/{connection}/repos", scope: "projects:read"},
}

// gitTokenFlags are the ways the CLI reads an access token. There is deliberately no --token
// flag: a value on the command line lands in shell history and process listings. With neither
// flag the CLI asks on the terminal (input hidden) or reads standard input.
var gitTokenFlags = []field{
	file("token-file", "_.token-file", "Read the access token from a file (- for stdin; with neither flag: a hidden prompt on a terminal, else stdin)"),
	file("token-env", "_.token-env", "Name of an environment variable that holds the access token"),
}

// gitTokenInput turns the token flags into the body's token. A missing token is left for the
// CLI to ask for, and for the panel to refuse.
func gitTokenInput(in *invocation) error {
	scratch, _ := in.body["_"].(map[string]any)
	delete(in.body, "_")
	if len(scratch) > 1 {
		return errors.New("--token-file and --token-env are exclusive")
	}
	for flag, v := range scratch {
		s, err := load(v, flag)
		if err != nil {
			return err
		}
		in.body["token"] = s
	}
	return nil
}

// gitSourceCheck validates the Git connection fields of a service or Worker source: both IDs
// together, and never next to a GitHub repository (the server would not know which wins).
func gitSourceCheck(in *invocation) error {
	src, _ := in.body["source"].(map[string]any)
	conn, repo := src["git_connection_id"], src["git_repo_id"]
	if conn == nil && repo == nil {
		return nil
	}
	if conn == nil || repo == nil {
		return errors.New("--git-connection and --git-repo go together")
	}
	if src["github_repo_id"] != nil {
		return fmt.Errorf("--git-connection/--git-repo and --github-repo-id are exclusive")
	}
	return nil
}
