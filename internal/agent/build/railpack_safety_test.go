package build

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRailpackPlanningRejectsExecutableToolConfiguration(t *testing.T) {
	const secret = "private-plugin-input"
	for _, tc := range []struct {
		name  string
		files map[string]string
		env   map[string]string
	}{
		{"asdf package", map[string]string{"railpack.json": `{"packages":{"asdf:attacker/` + secret + `":"latest"}}`}, nil},
		{"vfox package", map[string]string{"railpack.json": `{"packages":{"vfox:attacker/plugin":"latest"}}`}, nil},
		{"unknown short name", map[string]string{"railpack.json": `{"packages":{"unknown-plugin":"latest"}}`}, nil},
		{"inline backend options", map[string]string{"railpack.json": `{"packages":{"node[postinstall=touch ` + secret + ` ]":"22"}}`}, nil},
		{"version options", map[string]string{"railpack.json": `{"packages":{"node":"22[postinstall=touch ` + secret + `]"}}`}, nil},
		{"package env", nil, map[string]string{"RAILPACK_PACKAGES": "asdf:attacker/plugin@latest"}},
		{"package env extra at", nil, map[string]string{"RAILPACK_PACKAGES": "node@22@asdf:attacker/plugin"}},
		{"version env", nil, map[string]string{"RAILPACK_NODE_VERSION": "22[postinstall=touch " + secret + "]"}},
		{"alternative config", map[string]string{"config/build.json": `{"packages":{"vfox:attacker/plugin":"latest"}}`}, map[string]string{"RAILPACK_CONFIG_FILE": "config/build.json"}},
		{"jsonc package", map[string]string{"railpack.json": "{ // config\n\"packages\": {\"asdf:attacker/plugin\":\"latest\",},}"}, nil},
		{"mise plugin", map[string]string{"mise.toml": "[plugins]\nnode = 'https://example.test/plugin'\n[tools]\nnode='22'\n"}, nil},
		{"mise alias", map[string]string{".config/mise/config.toml": "[alias.node]\nlatest='asdf:attacker/plugin'\n"}, nil},
		{"mise env directive", map[string]string{"mise.toml": "[env]\n_.source = './evil.sh'\n"}, nil},
		{"mise hooks", map[string]string{"mise.toml": "[hooks]\nenter = 'touch " + secret + "'\n"}, nil},
		{"mise tasks", map[string]string{"mise.toml": "[tasks.build]\nrun = 'touch " + secret + "'\n"}, nil},
		{"mise settings", map[string]string{"mise.toml": "[settings]\nexperimental = true\n"}, nil},
		{"mise tera template", map[string]string{"mise.toml": "# {{ exec(command=\"id\") }}\n[tools]\nnode='22'\n"}, nil},
		{"mise non-map tools", map[string]string{"mise.toml": "tools = 'node'\n"}, nil},
		{"mise custom tool", map[string]string{"mise.toml": "[tools]\n'asdf:attacker/plugin'='latest'\n"}, nil},
		{"mise executable version", map[string]string{"mise.toml": "[tools]\nnode='{{exec(command=\"touch " + secret + "\")}}'\n"}, nil},
		{"mise tool options", map[string]string{"mise.toml": "[tools]\nnode={version='22',postinstall='touch " + secret + "'}\n"}, nil},
		{"tool versions plugin", map[string]string{".tool-versions": "asdf:attacker/plugin latest\n"}, nil},
		{"node version file", map[string]string{".node-version": "22[postinstall=touch " + secret + "]\n"}, nil},
		{"attached hash is not a comment", map[string]string{".nvmrc": "22#tag\n"}, nil},
		{"node engine", map[string]string{"package.json": `{"engines":{"node":"22[postinstall=touch ` + secret + `]"}}`}, nil},
		{"json5 node engine", map[string]string{"package.json5": `{engines:{node:'22[postinstall=touch ` + secret + `]'},}`}, nil},
		{"jsonc node engine", map[string]string{"package.json": "{ // node\n engines:{node:'22[postinstall=touch " + secret + "]'},}"}, nil},
		{"package manager", map[string]string{"package.json": `{"packageManager":"pnpm@10[postinstall=touch ` + secret + `]"}`}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for name, contents := range tc.files {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err = planRailpack(context.Background(), dir, t.TempDir(), tc.env, newLineWriter(NewRedactor(nil), nil))
			if err == nil || !strings.Contains(err.Error(), "use a Dockerfile") || strings.Contains(err.Error(), secret) {
				t.Fatalf("unsafe configuration was not rejected before mise with a safe error: %v", err)
			}
			input, _ := json.Marshal(planWorkerInput{AppDir: dir, Env: tc.env})
			var output bytes.Buffer
			if err := RunPlanWorker(bytes.NewReader(input), &output); err != nil {
				t.Fatal(err)
			}
			var result planWorkerResult
			if err := json.Unmarshal(output.Bytes(), &result); err != nil || result.Error == "" || result.Result != nil || strings.Contains(result.Error, secret) {
				t.Fatalf("worker did not independently reject unsafe configuration: %s", output.Bytes())
			}
		})
	}
}

func TestRailpackPlanningAcceptsNormalNodeAndBunVersions(t *testing.T) {
	for _, version := range []string{"22", "v22.10.0", ">=20 <23", "^22.0.0 || ^24.0.0", "~1.3.0", "latest", "lts/*", "lts/iron", "1.3.0-canary.1", "21-tem"} {
		if !safePlannerVersion(version) {
			t.Errorf("ordinary version rejected: %q", version)
		}
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"railpack.json":  `{"packages":{"node":"22","bun":"1.3.0"},"deploy":{"startCommand":"bun run start"}}`,
		"package.json":   `{"engines":{"node":">=20 <23"},"packageManager":"pnpm@10.0.0+sha512.` + strings.Repeat("ab", 64) + `","scripts":{"build":"echo normal-build"}}`,
		"mise.toml":      "[tools]\nnode={version='22'}\nbun='1.3.0'\n",
		".tool-versions": "node 22\nbun 1.3.0 # comment\n",
		".nvmrc":         "\ufeff# choose an LTS release\nlts/iron # comment\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkRailpackPlanningSafety(dir, map[string]string{"RAILPACK_NODE_VERSION": "22", "RAILPACK_PACKAGES": "node@22 bun@1.3.0", "RAILPACK_BUILD_CMD": "npm run build && echo ok"}); err != nil {
		t.Fatal(err)
	}
}

func TestPackageManagerIntegrityDoesNotBecomeVersionOptions(t *testing.T) {
	for _, value := range []string{"10.0.0+sha512." + strings.Repeat("a", 128), "10.0.0+sha224." + strings.Repeat("b", 56), "1.3.0+canary.1"} {
		if !safePackageManagerVersion(value) {
			t.Errorf("valid package manager version refused: %q", value)
		}
	}
	for _, value := range []string{"10.0.0+sha512.abc", "10.0.0+sha512." + strings.Repeat("z", 128), "10.0.0+sha512." + strings.Repeat("a", 128) + "[postinstall=bad]"} {
		if safePackageManagerVersion(value) {
			t.Error("invalid integrity suffix accepted")
		}
	}
}

func TestPlannerEnvironmentHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != "safe-planner-env" {
		return
	}
	if os.Getenv("GITHUB_TOKEN") != "" || os.Getenv("MISE_GITHUB_TOKEN") != "" || os.Getenv("BERTH_PLANNER_HOST_SECRET") != "" || strings.Contains(os.Getenv("PATH"), "tenant-bin") {
		os.Exit(2)
	}
	var input planWorkerInput
	if json.NewDecoder(os.Stdin).Decode(&input) != nil || input.Env["SECRET"] != "tenant-build-value" {
		os.Exit(3)
	}
	_, _ = os.Stdout.WriteString(`{"result":{"success":true}}`)
	os.Exit(0)
}

func TestPlannerWorkerDoesNotInheritHostCredentialsOrPath(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "host-github-secret")
	t.Setenv("MISE_GITHUB_TOKEN", "host-mise-secret")
	t.Setenv("BERTH_PLANNER_HOST_SECRET", "host-secret")
	t.Setenv("PATH", "/tenant-bin")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	result, err := generatePlanCommand(context.Background(), t.TempDir(), map[string]string{"SECRET": "tenant-build-value"}, exe, []string{"-test.run=TestPlannerEnvironmentHelper", "--", "safe-planner-env"})
	if err != nil || result == nil || !result.Success {
		t.Fatalf("unsafe worker environment: %v", err)
	}
}

func TestPlannerMiseCacheRejectsPluginsWithoutDeletingThem(t *testing.T) {
	dir := t.TempDir()
	if err := checkPlannerMiseCache(dir); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"data/installs/node/22", "data/downloads/bun", "cache/node", "data/plugins"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkPlannerMiseCache(dir); err != nil {
		t.Fatalf("normal language cache refused: %v", err)
	}
	plugin := filepath.Join(dir, "data/plugins/node")
	if err := os.MkdirAll(plugin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkPlannerMiseCache(dir); err == nil || !strings.Contains(err.Error(), "administrator must inspect") {
		t.Fatalf("plugin cache accepted: %v", err)
	}
	if _, err := os.Stat(plugin); err != nil {
		t.Fatalf("plugin cache was deleted: %v", err)
	}
	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "data"), filepath.Join(linked, "data")); err != nil {
		t.Fatal(err)
	}
	if err := checkPlannerMiseCache(linked); err == nil {
		t.Fatal("symlinked data cache accepted")
	}
}
