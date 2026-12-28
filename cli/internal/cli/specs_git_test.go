package cli

import (
	"bytes"
	"strings"
	"testing"
)

var gitCases = []specCase{
	{spec: "git connections", args: []string{"git", "connections", "--org", "org_1"}, method: "GET", uri: org + "/git/connections"},
	{spec: "git connect", args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab", "--url", "https://gitlab.com", "--token-file", "@FILE@"}, file: "glpat-from-file\n", method: "POST", uri: org + "/git/connections",
		body: `{"provider":"gitlab","base_url":"https://gitlab.com","token":"glpat-from-file"}`},
	{spec: "git connect", args: []string{"git", "connect", "--org", "org_1", "--provider", "gitea", "--url", "https://git.example.com", "--name", "team gitea", "--token-env", "GITEA_TOKEN"}, env: map[string]string{"GITEA_TOKEN": "  gta-from-env "}, method: "POST", uri: org + "/git/connections",
		body: `{"provider":"gitea","base_url":"https://git.example.com","name":"team gitea","token":"gta-from-env"}`},
	{spec: "git rotate", args: []string{"git", "rotate", "--org", "org_1", "--connection", "gcn_1", "--token-file", "@FILE@"}, file: "new-token", method: "PATCH", uri: org + "/git/connections/gcn_1", body: `{"token":"new-token"}`},
	{spec: "git rename", args: []string{"git", "rename", "--org", "org_1", "--connection", "gcn_1", "--name", "work"}, method: "PATCH", uri: org + "/git/connections/gcn_1", body: `{"name":"work"}`},
	{spec: "git disconnect", args: []string{"git", "disconnect", "--org", "org_1", "--connection", "gcn_1"}, method: "DELETE", uri: org + "/git/connections/gcn_1"},
	{spec: "git repos", args: []string{"git", "repos", "--org", "org_1", "--connection", "gcn_1"}, method: "GET", uri: org + "/git/connections/gcn_1/repos"},

	{spec: "platform git-trusted-hosts", args: []string{"platform", "git-trusted-hosts"}, method: "GET", uri: "/api/v1/platform/git-trusted-hosts"},
	{spec: "platform git-trusted-hosts-set", args: []string{"platform", "git-trusted-hosts-set", "--hosts", "git.internal:443, gitlab.corp"}, method: "PUT", uri: "/api/v1/platform/git-trusted-hosts", body: `{"hosts":["git.internal:443","gitlab.corp"]}`},
	{spec: "platform git-trusted-hosts-set", args: []string{"platform", "git-trusted-hosts-set", "--hosts", ""}, method: "PUT", uri: "/api/v1/platform/git-trusted-hosts", body: `{"hosts":[]}`},

	// Services and Workers through a connection.
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "app", "--git-connection", "gcn_1", "--git-repo", "42", "--branch", "main"}, method: "POST", uri: org + "/projects/prj_1/services",
		body: `{"name":"app","source":{"type":"git","git_connection_id":"gcn_1","git_repo_id":42,"branch":"main"}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--git-connection", "gcn_2", "--git-repo", "7"}, method: "PATCH", uri: org + "/services/svc_1",
		body: `{"source":{"type":"git","git_connection_id":"gcn_2","git_repo_id":7}}`},
	{spec: "worker create", args: []string{"worker", "create", "--org", "org_1", "--project", "prj_1", "--git-connection", "gcn_1", "--git-repo", "42"}, method: "POST", uri: prj + "/worker", body: `{"source":{"git_connection_id":"gcn_1","git_repo_id":42}}`},

	// validation
	{args: []string{"git", "connect", "--org", "org_1", "--url", "https://gitlab.com"}, errContains: "--provider is required"},
	{args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab"}, errContains: "--url is required"},
	{args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab", "--url", "https://gitlab.com", "--token", "x"}, errContains: "flag provided but not defined: -token"},
	{args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab", "--url", "https://gitlab.com", "--token-file", "@FILE@", "--token-env", "GIT_T"}, file: "t", env: map[string]string{"GIT_T": "t"}, errContains: "--token-file and --token-env are exclusive"},
	{args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab", "--url", "https://gitlab.com", "--token-env", "GIT_T_UNSET"}, errContains: "no access token in environment variable GIT_T_UNSET"},
	{args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab", "--url", "https://gitlab.com", "--token-file", "@FILE@"}, file: "\n", errContains: "no access token"},
	{args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab", "--url", "https://gitlab.com", "--token-file", "@FILE@"}, file: "a\nb", errContains: "spans several lines"},
	{args: []string{"git", "rename", "--org", "org_1", "--connection", "gcn_1"}, errContains: "--name is required"},
	{args: []string{"git", "disconnect", "--org", "org_1"}, errContains: "--connection"},
	{args: []string{"platform", "git-trusted-hosts-set"}, errContains: "--hosts is required"},
	{args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "app", "--git-connection", "gcn_1"}, errContains: "--git-connection and --git-repo go together"},
	{args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--git-repo", "5"}, errContains: "--git-connection and --git-repo go together"},
	{args: []string{"worker", "create", "--org", "org_1", "--project", "prj_1", "--git-connection", "gcn_1", "--git-repo", "42", "--github-repo-id", "9"}, errContains: "exclusive"},
}

// With neither token flag the token is read from stdin (a terminal gets a hidden prompt).
func TestGitConnectReadsTheTokenFromStdin(t *testing.T) {
	prev := stdin
	t.Cleanup(func() { stdin = prev })
	stdin = strings.NewReader("glpat-piped\n")
	runCase(t, specCase{spec: "git connect", args: []string{"git", "connect", "--org", "org_1", "--provider", "gitlab", "--url", "https://gitlab.com"}, method: "POST", uri: org + "/git/connections",
		body: `{"provider":"gitlab","base_url":"https://gitlab.com","token":"glpat-piped"}`})
	stdin = strings.NewReader("glpat-dash\n")
	runCase(t, specCase{spec: "git rotate", args: []string{"git", "rotate", "--org", "org_1", "--connection", "gcn_1", "--token-file", "-"}, method: "PATCH", uri: org + "/git/connections/gcn_1", body: `{"token":"glpat-dash"}`})
	stdin = strings.NewReader("")
	runCase(t, specCase{args: []string{"git", "rotate", "--org", "org_1", "--connection", "gcn_1"}, errContains: "no access token"})
	// git rename has no token flags and never reads stdin.
	stdin = strings.NewReader("unused")
	runCase(t, specCase{spec: "git rename", args: []string{"git", "rename", "--org", "org_1", "--connection", "gcn_1", "--name", "n"}, method: "PATCH", uri: org + "/git/connections/gcn_1", body: `{"name":"n"}`})
}

// No command carries a token as a flag value, so none can leave one in shell history.
func TestGitCommandsHaveNoTokenValueFlag(t *testing.T) {
	for _, name := range []string{"git connect", "git rotate", "git rename"} {
		for _, p := range getRegistry().byName[name].cmd.Params {
			if p.Name == "token" || p.Name == "password" {
				t.Errorf("%s has a --%s flag", name, p.Name)
			}
		}
	}
}

func TestGitTables(t *testing.T) {
	var out bytes.Buffer
	err := printGitConnections([]byte(`{"connections":[
		{"id":"gcn_1","provider":"gitlab","name":"gitlab.com","account":"bot","token_last4":"a1b2","token_expires_at":"2027-01-01T00:00:00Z","status":"ok","services":3,"webhook_url":"https://p/x"},
		{"id":"gcn_2","provider":"gitea","name":"git.corp","account":"ci","token_last4":"","status":"error","problem":"the Git instance refused the access token","services":0}]}`), &out)
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"ID", "PROVIDER", "ACCOUNT", "TOKEN", "EXPIRES", "STATUS", "SERVICES", "••••a1b2", "2027-01-01 00:00:00", "error: the Git instance refused"} {
		if !strings.Contains(got, want) {
			t.Errorf("connections table lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "webhook") || strings.Contains(got, "https://p/x") {
		t.Errorf("unrequested column:\n%s", got)
	}
	out.Reset()
	if err := printGitRepos([]byte(`{"repos":[{"id":42,"full_name":"group/app","default_branch":"main","private":true,"can_admin":false}]}`), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"group/app", "42", "main", "true", "no (no webhook rights)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("repos table lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := printGitConnections([]byte(`{"connections":[]}`), &out); err != nil || !strings.Contains(out.String(), "(no items)") {
		t.Errorf("empty: %q %v", out.String(), err)
	}
}
