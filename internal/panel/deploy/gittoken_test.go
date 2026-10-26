package deploy

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestScopedGitToken(t *testing.T) {
	svc := func(org, repo string) *core.Service {
		return &core.Service{OrgID: org, Source: core.Source{Type: core.SourceGit, RepoURL: repo}}
	}
	s := NewScopedGitToken(" tok123\n", "git.corp.example, GitLab.example.com:8443", "org_a,org_b")
	for _, tc := range []struct {
		name string
		src  ScopedGitToken
		svc  *core.Service
		want string
	}{
		{"listed host and org", s, svc("org_a", "https://git.corp.example/team/app.git"), "tok123"},
		{"host match ignores case, keeps port", s, svc("org_b", "https://gitlab.example.com:8443/x/y"), "tok123"},
		{"attacker host", s, svc("org_a", "https://evil.example/steal.git"), ""},
		{"suffix is not a match", s, svc("org_a", "https://git.corp.example.evil.example/x"), ""},
		{"port must match", s, svc("org_a", "https://gitlab.example.com/x/y"), ""},
		{"other org", s, svc("org_c", "https://git.corp.example/team/app.git"), ""},
		{"not https", s, svc("org_a", "http://git.corp.example/team/app.git"), ""},
		{"no hosts: opt-in", NewScopedGitToken("tok123", "", "org_a"), svc("org_a", "https://git.corp.example/x"), ""},
		{"no orgs: opt-in", NewScopedGitToken("tok123", "git.corp.example", ""), svc("org_a", "https://git.corp.example/x"), ""},
	} {
		got, err := tc.src.GitToken(context.Background(), tc.svc)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q %v, want %q", tc.name, got, err, tc.want)
		}
	}
}
