package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestStaticGitTokenIsOptInAndScoped(t *testing.T) {
	t.Setenv("BERTH_GIT_TOKEN", "ghp_operator")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	evil := &core.Service{OrgID: "org_a", Source: core.Source{RepoURL: "https://evil.example/x.git"}}
	good := &core.Service{OrgID: "org_a", Source: core.Source{RepoURL: "https://git.corp.example/x.git"}}

	// The env alone no longer hands the token to every host and org.
	s, err := staticGitToken(githubFlags{}, log)
	if err != nil {
		t.Fatal(err)
	}
	if tok, _ := s.GitToken(context.Background(), good); tok != "" {
		t.Fatalf("unscoped token sent: %q", tok)
	}
	s, _ = staticGitToken(githubFlags{gitTokenHosts: "git.corp.example", gitTokenOrgs: "org_a"}, log)
	if tok, _ := s.GitToken(context.Background(), evil); tok != "" {
		t.Fatalf("token sent to an unlisted host: %q", tok)
	}
	if tok, _ := s.GitToken(context.Background(), good); tok != "ghp_operator" {
		t.Fatalf("listed host got %q", tok)
	}
	f := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(f, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ = staticGitToken(githubFlags{gitTokenFile: f, gitTokenHosts: "git.corp.example", gitTokenOrgs: "org_a"}, log)
	if tok, _ := s.GitToken(context.Background(), good); tok != "from-file" {
		t.Fatalf("file token = %q", tok)
	}
}
