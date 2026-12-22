package build

import (
	"slices"
	"strings"
	"testing"

	"github.com/railwayapp/railpack/core/plan"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// deployEnv is the platform's build metadata of one deployment of the same service.
func deployEnv(deployment, sha string) map[string]string {
	return core.DeploymentVariables(&core.Deployment{ID: deployment, OrgID: "org_a", CommitSHA: sha},
		&core.Service{ID: "svc_a", ProjectID: "prj_a", Slug: "web", Source: core.Source{Type: core.SourceGit}},
		&core.Environment{ID: "env_a", Name: "production", Kind: core.EnvProduction}, nil)
}

// Every deployment has its own id and usually its own commit. The install hash used to contain
// both, so no deployment ever reused the layer that installs the dependencies.
func TestInstallHashIsStableAcrossDeployments(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	hashes := func(deployment, sha, token string) (install, build string) {
		secrets := map[string][]byte{"NPM_TOKEN": []byte(token)}
		for k, v := range deployEnv(deployment, sha) {
			secrets[k] = []byte(v)
		}
		attrs := map[string]string{}
		applyDockerfileBuildArgs(attrs, &agentpb.Build{WorkerApp: true}, secrets, key)
		return attrs["build-arg:BERTH_INSTALL_HASH"], attrs["build-arg:BERTH_SECRETS_HASH"]
	}
	i1, b1 := hashes("dep_1", strings.Repeat("a", 40), "t1")
	i2, b2 := hashes("dep_2", strings.Repeat("b", 40), "t1")
	if i1 == "" || i1 != i2 {
		t.Fatalf("install hash changed between two deployments: %q, %q", i1, i2)
	}
	if b1 == b2 {
		t.Fatal("the build step must run in every deployment")
	}
	i3, b3 := hashes("dep_2", strings.Repeat("b", 40), "t2")
	if i3 == i2 || b3 == b2 {
		t.Fatal("a changed secret must run the install and the build step again")
	}
	if i1 == b1 {
		t.Fatal("the two hashes must differ while the metadata is present")
	}
	attrs := map[string]string{}
	setSecretHashes(attrs, key, nil)
	if len(attrs) != 0 {
		t.Fatalf("no secrets, no hashes: %v", attrs)
	}
}

func TestReuseInstallSteps(t *testing.T) {
	all := []string{"BERTH", "BERTH_DEPLOYMENT_ID", "BERTH_GIT_COMMIT_SHA", "GOPRIVATE_TOKEN"}
	p := &plan.BuildPlan{Secrets: slices.Clone(all), Steps: []plan.Step{
		{Name: "packages:mise", Secrets: []string{}},
		{Name: "install", Secrets: []string{"*"}},
		{Name: "install:node", Secrets: []string{"NODE_ENV", "*"}},
		{Name: "install:composer", Secrets: []string{"COMPOSER_AUTH"}},
		{Name: "installer", Secrets: []string{"*"}},
		{Name: "build", Secrets: []string{"*"}},
	}}
	reuseInstallSteps(p)
	stable := []string{"BERTH", "GOPRIVATE_TOKEN"}
	for i, want := range [][]string{{}, stable, stable, {"COMPOSER_AUTH"}, {"*"}, {"*"}} {
		if !slices.Equal(p.Steps[i].Secrets, want) {
			t.Errorf("step %s: secrets %v, want %v", p.Steps[i].Name, p.Steps[i].Secrets, want)
		}
	}
	if !slices.Equal(p.Secrets, all) {
		t.Fatalf("commands must still receive every variable: %v", p.Secrets)
	}
}
