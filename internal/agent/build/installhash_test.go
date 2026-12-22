package build

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	specs "github.com/opencontainers/image-spec/specs-go/v1"
	railpackbk "github.com/railwayapp/railpack/buildkit"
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

// Railpack v0.43.0 turns any step with a non-wildcard Secrets list into an unpinned
// alpine:latest step that runs unkeyed sha256sum into /used-secrets-hash. writeRailpackPlan must
// preserve "*" on install steps so the build only uses Berth's per-org HMAC /secrets-hash.
func TestRailpackPlanPreservesWildcardSecretsNoUnkeyedHash(t *testing.T) {
	all := []string{"BERTH", "BERTH_DEPLOYMENT_ID", "BERTH_GIT_COMMIT_SHA", "GOPRIVATE_TOKEN"}
	in := &plan.BuildPlan{
		Secrets: slices.Clone(all),
		Steps: []plan.Step{
			{Name: "packages:mise", Inputs: []plan.Layer{{Image: "ghcr.io/railwayapp/railpack-builder:latest"}}},
			{Name: "install", Inputs: []plan.Layer{{Step: "packages:mise"}}, Commands: []plan.Command{plan.NewExecCommand("go mod download")}, Secrets: []string{"*"}},
			{Name: "build", Inputs: []plan.Layer{{Step: "install"}}, Commands: []plan.Command{plan.NewExecCommand("go build .")}, Secrets: []string{"*"}},
		},
		Deploy: plan.Deploy{Base: plan.Layer{Step: "build"}, StartCmd: "./app"},
	}

	dir := t.TempDir()
	if err := writeRailpackPlan(dir, in); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, railpackPlanFile))
	if err != nil {
		t.Fatal(err)
	}
	var got plan.BuildPlan
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Steps[1].Secrets, []string{"*"}) {
		t.Fatalf("install step secrets = %v, want [*]", got.Steps[1].Secrets)
	}

	marshalLLB := func(p *plan.BuildPlan) string {
		t.Helper()
		st, _, err := railpackbk.ConvertPlanToLLB(p, railpackbk.ConvertPlanOptions{
			BuildPlatform: specs.Platform{OS: "linux", Architecture: "amd64"},
			SecretsHash:   secretsHash([]byte("0123456789abcdef0123456789abcdef"), map[string]string{"GOPRIVATE_TOKEN": "tok"}),
			CacheKey:      "org-proj",
		})
		if err != nil {
			t.Fatal(err)
		}
		def, err := st.Marshal(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, dt := range def.Def {
			b.Write(dt)
		}
		for _, meta := range def.Metadata {
			for k, v := range meta.Description {
				b.WriteString(k + "=" + v + "\n")
			}
		}
		return b.String()
	}

	llbOut := marshalLLB(&got)
	for _, forbidden := range []string{"alpine:latest", "sha256sum", "/used-secrets-hash", "hash used secrets"} {
		if strings.Contains(llbOut, forbidden) {
			t.Fatalf("railpack LLB unexpectedly contains %q", forbidden)
		}
	}
	if !strings.Contains(llbOut, "/secrets-hash") {
		t.Fatal("railpack LLB missing keyed /secrets-hash mount")
	}

	// Sanity check: narrowing install.Secrets triggers the exact Railpack bug we guard against.
	narrowed := got
	narrowed.Steps = slices.Clone(got.Steps)
	narrowed.Steps[1].Secrets = []string{"BERTH", "GOPRIVATE_TOKEN"}
	badOut := marshalLLB(&narrowed)
	if !strings.Contains(badOut, "alpine:latest") || !strings.Contains(badOut, "sha256sum") {
		t.Fatal("expected narrowed secrets to trigger Railpack's alpine:latest / sha256sum path")
	}
}
