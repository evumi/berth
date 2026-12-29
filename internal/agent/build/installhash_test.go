package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/buildkit/solver/pb"
	"github.com/opencontainers/go-digest"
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

func TestBuildRailpackLLBSplitsInstallAndBuildSecretsHash(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")

	extractSecretHashes := func(def *pb.Definition) (map[string]string, string) {
		t.Helper()
		mkfileData := map[string]string{}
		var raw strings.Builder
		opsByDgst := map[string]*pb.Op{}
		for _, dt := range def.Def {
			raw.Write(dt)
			dgst := digest.FromBytes(dt).String()
			var op pb.Op
			if err := op.UnmarshalVT(dt); err != nil {
				t.Fatal(err)
			}
			opsByDgst[dgst] = &op
			if f := op.GetFile(); f != nil && len(f.Actions) == 1 {
				if mk := f.Actions[0].GetMkfile(); mk != nil && mk.Path == "/secrets-hash" {
					mkfileData[dgst] = string(mk.Data)
				}
			}
		}
		for _, meta := range def.Metadata {
			for k, v := range meta.Description {
				raw.WriteString(k + "=" + v + "\n")
			}
		}
		byCmd := map[string]string{}
		for _, op := range opsByDgst {
			exec := op.GetExec()
			if exec == nil {
				continue
			}
			cmdLine := strings.Join(exec.Meta.Args, " ")
			for _, mnt := range exec.Mounts {
				if mnt.Dest == "/secrets-hash" && mnt.Input >= 0 && int(mnt.Input) < len(op.Inputs) {
					if data, ok := mkfileData[op.Inputs[mnt.Input].Digest]; ok {
						byCmd[cmdLine] = data
					}
				}
			}
		}
		return byCmd, raw.String()
	}

	makePlan := func(installSecrets []string) *plan.BuildPlan {
		installCmd := plan.ExecCommand{Cmd: "go mod download", CustomName: "custom install"}
		return &plan.BuildPlan{
			Secrets: []string{"BERTH", "BERTH_DEPLOYMENT_ID", "BERTH_GIT_COMMIT_SHA", "GOPRIVATE_TOKEN"},
			Steps: []plan.Step{
				{Name: "packages:mise", Inputs: []plan.Layer{{Image: "ghcr.io/railwayapp/railpack-builder:latest"}}},
				{Name: "install", Inputs: []plan.Layer{{Step: "packages:mise"}}, Commands: []plan.Command{installCmd}, Secrets: installSecrets},
				{Name: "build", Inputs: []plan.Layer{{Step: "install"}}, Commands: []plan.Command{plan.NewExecCommand("go build .")}, Secrets: []string{"*"}},
			},
			Deploy: plan.Deploy{Base: plan.Layer{Step: "build"}, StartCmd: "./app"},
		}
	}

	buildFor := func(p *plan.BuildPlan, dep, sha, tok string) (installHash, buildHash, raw string, def *pb.Definition) {
		t.Helper()
		env := deployEnv(dep, sha)
		env["GOPRIVATE_TOKEN"] = tok
		def, imgBytes, err := buildRailpackLLB(context.Background(), p, railpackLLBOpts{
			Platform:  "linux/amd64",
			OrgKey:    key,
			Env:       env,
			CacheKey:  "org-proj",
			SessionID: "sess-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(imgBytes) == 0 {
			t.Fatal("empty image config JSON")
		}
		byCmd, rawStr := extractSecretHashes(def)
		for cmd, h := range byCmd {
			switch {
			case strings.Contains(cmd, "go mod download"):
				installHash = h
			case strings.Contains(cmd, "go build"):
				buildHash = h
			}
		}
		return installHash, buildHash, rawStr, def
	}

	for _, tc := range []struct {
		name           string
		installSecrets []string
	}{
		{"wildcard", []string{"*"}},
		{"narrowed", []string{"GOPRIVATE_TOKEN", "BERTH_DEPLOYMENT_ID"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := makePlan(tc.installSecrets)
			i1, b1, raw1, def1 := buildFor(p, "dep_1", strings.Repeat("a", 40), "tok-1")
			i2, b2, _, _ := buildFor(p, "dep_2", strings.Repeat("b", 40), "tok-1")
			i3, b3, _, _ := buildFor(p, "dep_2", strings.Repeat("b", 40), "tok-2")

			for _, forbidden := range []string{"alpine:latest", "sha256sum", "/used-secrets-hash", "hash used secrets", railpackStepTagPrefix} {
				if strings.Contains(raw1, forbidden) {
					t.Fatalf("LLB unexpectedly contains %q", forbidden)
				}
			}
			if i1 == "" || b1 == "" {
				t.Fatalf("missing secrets hashes: install=%q build=%q", i1, b1)
			}
			if i1 != i2 {
				t.Fatalf("install hash changed across deployments: %q vs %q", i1, i2)
			}
			if b1 == b2 {
				t.Fatal("build hash must change across deployments")
			}
			if i1 == b1 {
				t.Fatal("install and build hashes must differ when deploy metadata is present")
			}
			if i3 == i2 || b3 == b2 {
				t.Fatal("changing a real secret must invalidate both install and build steps")
			}
			// Verify original customname was preserved.
			foundCustom := false
			for _, meta := range def1.Metadata {
				if meta.Description["llb.customname"] == "custom install" {
					foundCustom = true
				}
			}
			if !foundCustom {
				t.Fatal("original custom install llb.customname was lost")
			}
		})
	}
}

func TestVerifyMiseBinaryCachesChecksum(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mise-test")
	payload := []byte("mise-binary-v1")
	if err := os.WriteFile(bin, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])

	var calls atomic.Int32
	orig := miseHashFile
	miseHashFile = func(p string) (string, error) {
		calls.Add(1)
		return orig(p)
	}
	t.Cleanup(func() {
		miseHashFile = orig
		miseVerifiedMu.Lock()
		miseVerified = miseVerifyKey{}
		miseVerifiedMu.Unlock()
	})

	if err := verifyMiseBinary(bin, want); err != nil {
		t.Fatal(err)
	}
	if err := verifyMiseBinary(bin, want); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 hash call with cache hit on second call, got %d", got)
	}
	// Replacing the file with tampered content must invalidate the cache and fail.
	tampered := filepath.Join(dir, "mise-tampered")
	if err := os.WriteFile(tampered, []byte("tampered-binary-v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tampered, bin); err != nil {
		t.Fatal(err)
	}
	if err := verifyMiseBinary(bin, want); err == nil {
		t.Fatal("tampered binary must fail verification")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected re-hash after inode/content change, got %d", got)
	}
}
