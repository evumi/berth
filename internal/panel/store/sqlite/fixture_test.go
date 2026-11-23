package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/testutil/dbtemplate"
)

var fixtureSchema dbtemplate.Template

func openTest(t *testing.T) *DB {
	t.Helper()
	if pgEnabled() {
		return openTestPG(t)
	}
	path := fixtureSchema.Clone(t, func(path string) error {
		db, err := Open(path)
		if err != nil {
			return err
		}
		return db.Close()
	})
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// graph is one org with one of everything.
type graph struct {
	user, member *core.User
	org          *core.Org
	project      *core.Project
	prod         *core.Environment
	preview      *core.Environment
	service      *core.Service
	variable     *core.Variable
	svcVariable  *core.Variable
	domain       *core.Domain
	deployment   *core.Deployment
	instance     *core.Instance
	install      *core.GitHubInstallation
	repoID       int64
	// Set by addGitFixture (git_test.go): a GitLab connection, a webhook on repository 55 and a
	// service connected through it.
	gitConn    *core.GitConnection
	gitHook    *core.GitRepoHook
	gitService *core.Service
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func buildGraph(t *testing.T, db *DB, name string, repoID int64) *graph {
	t.Helper()
	ctx := context.Background()
	g := &graph{repoID: repoID}
	g.user = &core.User{Email: name + "@example.com", Name: name, PasswordHash: "x"}
	must(t, db.System().CreateUser(ctx, g.user))
	g.member = &core.User{Email: name + "-member@example.com", Name: name + " member", PasswordHash: "x"}
	must(t, db.System().CreateUser(ctx, g.member))
	g.org = &core.Org{Slug: name, Name: name}
	must(t, db.System().CreateOrg(ctx, g.org, g.user.ID, &core.OrgKey{WrappedDEK: []byte("wrapped-" + name), KEKVersion: 1}))
	os := db.Org(g.org.ID)
	must(t, os.AddMember(ctx, g.member.ID, core.RoleMember))

	g.project = &core.Project{Slug: "app", Name: "App"}
	env, err := os.CreateProject(ctx, g.project)
	must(t, err)
	g.prod = env
	g.preview = &core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "pr-7", PRNumber: 7, PRRepoID: repoID}
	must(t, os.CreateEnvironment(ctx, g.preview))

	g.service = &core.Service{ProjectID: g.project.ID, Slug: "web", Name: "web", Port: 8080, Public: true,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://example.com/r.git", GitHubRepoID: repoID}}
	g.service.Defaults()
	must(t, os.CreateService(ctx, g.service))

	g.variable = &core.Variable{EnvironmentID: g.prod.ID, Key: "DATABASE_URL", Ciphertext: []byte("c"), Nonce: []byte("n"), Last4: "ab"}
	must(t, os.SetVariable(ctx, g.variable))
	g.svcVariable = &core.Variable{EnvironmentID: g.prod.ID, ServiceID: g.service.ID, Key: "DATABASE_URL", Ciphertext: []byte("c2"), Nonce: []byte("n2")}
	must(t, os.SetVariable(ctx, g.svcVariable))

	g.domain = &core.Domain{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Hostname: name + ".example.com"}
	must(t, os.CreateDomain(ctx, g.domain))

	g.deployment = &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "manual", Image: "img:" + name}
	must(t, os.CreateDeployment(ctx, g.deployment))
	must(t, os.UpdateDeploymentStatus(ctx, g.deployment.ID, core.DeployQueued, core.DeployLive, "", time.Now()))
	must(t, os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: g.deployment.ID, Message: "hello " + name}))
	must(t, os.AppendBuildLog(ctx, g.deployment.ID, []byte("log "+name)))

	g.instance = &core.Instance{DeploymentID: g.deployment.ID, NodeID: "nod_x", State: core.InstanceHealthy, Weight: 1}
	must(t, os.CreateInstance(ctx, g.instance))
	must(t, db.System().PutMetrics(ctx, []store.MetricPoint{{OrgID: g.org.ID, InstanceID: g.instance.ID, At: time.Now().Add(-time.Minute), CPUMilli: 5}}))
	must(t, os.Audit(ctx, &core.AuditEntry{ActorID: g.user.ID, Action: "test", Target: "org:" + g.org.ID}))
	g.install = &core.GitHubInstallation{InstallationID: repoID * 10, AccountLogin: name}
	must(t, os.AddInstallation(ctx, g.install))
	must(t, os.SetPreviewCopyKeys(ctx, g.project.ID, []string{"DATABASE_URL"}))
	must(t, os.SetPreviewLink(ctx, &store.PreviewLink{EnvironmentID: g.preview.ID, InstallationID: g.install.InstallationID,
		RepoID: repoID, RepoFullName: name + "/app", HeadRepoID: repoID, CommentID: 99}))
	must(t, os.SetPushHead(ctx, &store.PushHead{RepoID: repoID, Branch: "main", SHA: name, PushedAt: time.Unix(1000, 0)}))
	return g
}
