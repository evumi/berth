package github

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/github/githubtest"
)

func TestProductionComment(t *testing.T) {
	const sha1, sha2 = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	tests := []struct {
		name         string
		pulls        []githubtest.Pull
		wantComments int
		wantEdits    int
	}{
		{"open same-repo PR", []githubtest.Pull{{Repo: "o/web", Number: 5, Branch: "feat", HeadRepo: "o/web"}}, 1, 1},
		{"no open PR", nil, 0, 0},
		{"fork PR with the same branch", []githubtest.Pull{{Repo: "o/web", Number: 6, Branch: "feat", HeadRepo: "fork/web"}}, 0, 0},
		{"PR from another branch", []githubtest.Pull{{Repo: "o/web", Number: 7, Branch: "other", HeadRepo: "o/web"}}, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gh := githubtest.New(t)
			gh.AddInstallation(7, "o", time.Now(), githubtest.Repo{ID: 11, FullName: "o/web", DefaultBranch: "main"})
			for _, p := range tc.pulls {
				gh.AddPull(p)
			}
			st := memstore.New()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			org := &core.Org{ID: "org", Slug: "org"}
			check(st.System().CreateOrg(ctx, org, "user", &core.OrgKey{}))
			os := st.Org(org.ID)
			check(os.AddInstallation(ctx, &core.GitHubInstallation{ID: "i", InstallationID: 7, AccountLogin: "o"}))
			project := &core.Project{Slug: "p"}
			env, err := os.CreateProject(ctx, project)
			check(err)
			svc := &core.Service{ProjectID: project.ID, Slug: "web", Name: "Web", Public: true, Port: 80,
				Source: core.Source{Type: core.SourceGit, GitHubRepoID: 11, Branch: "feat"}}
			check(os.CreateService(ctx, svc))
			check(os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "web.example.com"}))
			f := NewFeedback(New(Config{AppID: gh.AppID, PrivateKey: gh.Key, WebhookSecret: "s", APIURL: gh.URL, PanelURL: "https://panel.test", Sleep: func(context.Context, time.Duration) error { return nil }}), st, nil)

			deploy := func(sha string) *core.Deployment {
				d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, CommitSHA: sha, Status: core.DeployLive}
				check(os.CreateDeployment(ctx, d))
				check(f.reportDeployment(ctx, org.ID, d.ID))
				return d
			}
			deploy(sha1)
			got := gh.Comments()
			if len(got) != tc.wantComments {
				t.Fatalf("comments = %d, want %d: %+v", len(got), tc.wantComments, got)
			}
			if tc.wantComments == 0 {
				return
			}
			deploy(sha2)
			got = gh.Comments()
			if len(got) != 1 || got[0].Edits != tc.wantEdits || got[0].Number != 5 {
				t.Fatalf("second deploy: %+v", got)
			}
			for _, want := range []string{"<!-- berth:production env=" + env.ID + " -->", "| Web | Ready | https://web.example.com | `2222222` |", "/deployments/"} {
				if !strings.Contains(got[0].Body, want) {
					t.Fatalf("missing %q in %s", want, got[0].Body)
				}
			}
			if strings.Contains(got[0].Body, "1111111") {
				t.Fatal("stale commit in comment:", got[0].Body)
			}
		})
	}
}
