package build

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/staticbundle"
)

func initLocalGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	r, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(rel); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wt.Commit("initial static site", &git.CommitOptions{
		Author: &object.Signature{Name: "Test", Email: "test@example.com", When: time.Now()},
	}); err != nil {
		t.Fatal(err)
	}
	return "file://" + dir
}

func TestPureStaticRepoBuildZeroBuildKit(t *testing.T) {
	repoURL := initLocalGitRepo(t, map[string]string{
		"index.html": "<!doctype html><html><body>Hello Static!</body></html>",
		"app.js":     strings.Repeat("console.log('hello');\n", 100),
		"_redirects": "/old /new 301\n/* /index.html 200\n",
		"_headers":   "/*\n  X-Frame-Options: DENY\n",
		"berth.json": `{"static":{"output_dir":".","redirects":[{"from":"/vip","to":"/special","status":302}]}}`,
	})

	svcCfgBytes, _ := json.Marshal(core.StaticConfig{
		OutputDir: ".",
		Redirects: []core.StaticRedirect{{From: "/svc-rule", To: "/landing", Status: 301}},
	})

	var uploadedPath, uploadedSHA string
	b, err := New(Config{
		AllowLocalGit: true,
		UploadStaticBundle: func(_ context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha string) error {
			if target.GetTransferId() != "tr_1" || target.GetToken() != "tok_secret_123456" {
				t.Fatalf("unexpected upload target: %+v", target)
			}
			// Copy bundle so we can inspect after Build removes temp dir.
			dst := filepath.Join(t.TempDir(), "uploaded.site")
			data, err := os.ReadFile(bundlePath)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return err
			}
			uploadedPath = dst
			uploadedSHA = sha
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	var logs strings.Builder
	res, err := b.Build(context.Background(), &agentpb.Build{
		OrgId:        "org_1",
		ProjectId:    "prj_1",
		ServiceId:    "svc_1",
		RepoUrl:      repoURL,
		StaticSite:   true,
		BuildSecrets: map[string]string{"API_KEY": "super-secret-value-xyz"},
		StaticUpload: &agentpb.StaticBundleTarget{
			TransferId:       "tr_1",
			Token:            "tok_secret_123456",
			StaticConfigJson: svcCfgBytes,
		},
	}, func(chunk []byte) {
		logs.Write(chunk)
	})
	if err != nil {
		t.Fatalf("Build static failed: %v\nlogs:\n%s", err, logs.String())
	}
	if res.GetBuilder() != KindStatic {
		t.Fatalf("builder = %q, want %q", res.GetBuilder(), KindStatic)
	}
	if res.GetStaticBundleSha256() == "" || res.GetStaticBundleSha256() != uploadedSHA {
		t.Fatalf("sha mismatch: res=%q uploaded=%q", res.GetStaticBundleSha256(), uploadedSHA)
	}
	if res.GetStaticFileCount() != 2 {
		t.Fatalf("file count = %d, want 2 (index.html + app.js)", res.GetStaticFileCount())
	}
	if strings.Contains(logs.String(), "tok_secret_123456") || strings.Contains(logs.String(), "super-secret-value-xyz") {
		t.Fatalf("secrets leaked into build logs: %s", logs.String())
	}

	// Open uploaded .site packfile and verify rule precedence: service > berth.json > _redirects.
	bundle, err := staticbundle.Open(uploadedPath)
	if err != nil {
		t.Fatalf("open uploaded .site: %v", err)
	}
	defer bundle.Close()
	m := bundle.Manifest()
	if len(m.Redirects) != 4 {
		t.Fatalf("expected 4 redirects, got %d: %+v", len(m.Redirects), m.Redirects)
	}
	if m.Redirects[0].From != "/svc-rule" || m.Redirects[1].From != "/vip" || m.Redirects[2].From != "/old" {
		t.Fatalf("unexpected redirect precedence: %+v", m.Redirects)
	}
}

func TestStaticRejectsPredeploy(t *testing.T) {
	repoURL := initLocalGitRepo(t, map[string]string{
		"index.html": "<h1>hi</h1>",
		"berth.json": `{"predeploy":{"command":["migrate"]}}`,
	})
	b, err := New(Config{AllowLocalGit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	_, err = b.Build(context.Background(), &agentpb.Build{
		OrgId:      "org_1",
		ProjectId:  "prj_1",
		ServiceId:  "svc_1",
		RepoUrl:    repoURL,
		StaticSite: true,
	}, func([]byte) {})
	if err == nil || !strings.Contains(err.Error(), "predeploy") {
		t.Fatalf("expected predeploy rejection, got %v", err)
	}
}

func TestGenerateStaticCommandDockerfileExecFormAndSecretMounts(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	df, err := generateStaticCommandDockerfile(dir, []string{"pnpm", "run", "build"}, []string{"API_TOKEN", "VITE_KEY"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(df, "sh -c") {
		t.Fatalf("Dockerfile must never use sh -c:\n%s", df)
	}
	for _, line := range strings.Split(df, "\n") {
		if strings.HasPrefix(line, "ARG ") && line != "ARG BERTH_SECRETS_HASH" && line != "ARG BERTH_INSTALL_HASH" {
			t.Fatalf("Dockerfile must never use ARG for secrets (got %q):\n%s", line, df)
		}
	}
	if !strings.Contains(df, "ARG BERTH_SECRETS_HASH\n") {
		t.Fatalf("missing BERTH_SECRETS_HASH cache invalidation ARG:\n%s", df)
	}
	if !strings.Contains(df, `--mount=type=secret,id=API_TOKEN,env=API_TOKEN`) {
		t.Fatalf("missing BuildKit secret mount:\n%s", df)
	}
	if !strings.Contains(df, `["pnpm","run","build"]`) {
		t.Fatalf("missing exec-form build command:\n%s", df)
	}

	// Without secrets, no BERTH_SECRETS_HASH ARG is needed; manifest-first COPY caches installs.
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"site"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dfNoSec, err := generateStaticCommandDockerfile(dir, []string{"pnpm", "run", "build"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dfNoSec, "ARG ") {
		t.Fatalf("unexpected ARG without secrets:\n%s", dfNoSec)
	}
	copyManifestIdx := strings.Index(dfNoSec, "COPY package.json pnpm-lock.yaml ./\n")
	installIdx := strings.Index(dfNoSec, `["pnpm","install","--frozen-lockfile"]`)
	copyAllIdx := strings.Index(dfNoSec, "COPY . .\n")
	if copyManifestIdx < 0 || installIdx < copyManifestIdx || copyAllIdx < installIdx {
		t.Fatalf("expected manifest COPY before install and COPY . . after:\n%s", dfNoSec)
	}

	// Invalid secret env key rejected (P2-24).
	if _, err := generateStaticCommandDockerfile(dir, []string{"pnpm", "run", "build"}, []string{"BAD,KEY=1"}); err == nil {
		t.Fatal("expected error for invalid secret key")
	}
}

func TestGenerateStaticCommandDockerfileManifestCopySafetyAndSecretsOrder(t *testing.T) {
	t.Run("each hash precedes the step it invalidates", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"site"}`), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o644)
		df, err := generateStaticCommandDockerfile(dir, []string{"pnpm", "run", "build"}, []string{"NPM_TOKEN"})
		if err != nil {
			t.Fatal(err)
		}
		copyManifestIdx := strings.Index(df, "COPY package.json pnpm-lock.yaml ./\n")
		argIdx := strings.Index(df, "ARG BERTH_INSTALL_HASH\n")
		installIdx := strings.Index(df, `["pnpm","install","--frozen-lockfile"]`)
		copyAllIdx := strings.Index(df, "COPY . .\n")
		buildArgIdx := strings.Index(df, "ARG BERTH_SECRETS_HASH\n")
		buildIdx := strings.Index(df, `["pnpm","run","build"]`)
		if copyManifestIdx < 0 || argIdx < copyManifestIdx || installIdx < argIdx || copyAllIdx < installIdx || buildArgIdx < copyAllIdx || buildIdx < buildArgIdx {
			t.Fatalf("expected COPY manifests -> install hash -> RUN install -> COPY . . -> secrets hash -> RUN build:\n%s", df)
		}
	})

	for _, tc := range []struct {
		name      string
		files     map[string]string
		mkdirs    []string
		buildCmd  []string
		wantFirst string // COPY . . must come before install
	}{
		{
			name: "pnpm-workspace.yaml falls back to COPY . .",
			files: map[string]string{
				"package.json":        `{"name":"mono"}`,
				"pnpm-lock.yaml":      "lockfileVersion: '9.0'\n",
				"pnpm-workspace.yaml": "packages:\n  - 'packages/*'\n",
			},
			buildCmd:  []string{"pnpm", "run", "build"},
			wantFirst: `["pnpm","install","--frozen-lockfile"]`,
		},
		{
			name: ".npmrc falls back to COPY . .",
			files: map[string]string{
				"package.json":      `{"name":"site"}`,
				"package-lock.json": `{}`,
				".npmrc":            "@myorg:registry=https://npm.example.com/\n",
			},
			buildCmd:  []string{"npm", "run", "build"},
			wantFirst: `["npm","ci"]`,
		},
		{
			name: "bunfig.toml falls back to COPY . .",
			files: map[string]string{
				"package.json": `{"name":"site"}`,
				"bun.lock":     `{}`,
				"bunfig.toml":  "[install]\nregistry = \"https://npm.example.com\"\n",
			},
			buildCmd:  []string{"bun", "run", "build"},
			wantFirst: `["bun","install","--frozen-lockfile"]`,
		},
		{
			name: ".yarnrc.yml falls back to COPY . .",
			files: map[string]string{
				"package.json": `{"name":"site"}`,
				"yarn.lock":    "",
				".yarnrc.yml":  "nodeLinker: node-modules\n",
			},
			buildCmd:  []string{"yarn", "build"},
			wantFirst: `["yarn","install","--frozen-lockfile"]`,
		},
		{
			name: "patches dir falls back to COPY . .",
			files: map[string]string{
				"package.json":   `{"name":"site"}`,
				"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
			},
			mkdirs:    []string{"patches"},
			buildCmd:  []string{"pnpm", "run", "build"},
			wantFirst: `["pnpm","install","--frozen-lockfile"]`,
		},
		{
			name: "pnpm.patchedDependencies in package.json falls back to COPY . .",
			files: map[string]string{
				"package.json":   `{"name":"site","pnpm":{"patchedDependencies":{"foo@1.0.0":"patches/foo@1.0.0.patch"}}}`,
				"pnpm-lock.yaml": "lockfileVersion: '9.0'\n",
			},
			buildCmd:  []string{"pnpm", "run", "build"},
			wantFirst: `["pnpm","install","--frozen-lockfile"]`,
		},
		{
			name: "requirements.txt with -r falls back to COPY . .",
			files: map[string]string{
				"requirements.txt": "# base deps\n-r requirements-base.txt\nmkdocs==1.6.0\n",
			},
			buildCmd:  []string{"mkdocs", "build"},
			wantFirst: `["pip","install","-r","requirements.txt"]`,
		},
		{
			name: "requirements.txt with --constraint falls back to COPY . .",
			files: map[string]string{
				"requirements.txt": "--constraint=constraints.txt\nmkdocs==1.6.0\n",
			},
			buildCmd:  []string{"mkdocs", "build"},
			wantFirst: `["pip","install","-r","requirements.txt"]`,
		},
		{
			name: "requirements.txt with -e local path falls back to COPY . .",
			files: map[string]string{
				"requirements.txt": "-e ./localpkg\n",
			},
			buildCmd:  []string{"mkdocs", "build"},
			wantFirst: `["pip","install","-r","requirements.txt"]`,
		},
		{
			name: "requirements.txt with file: URI falls back to COPY . .",
			files: map[string]string{
				"requirements.txt": "mypkg @ file:///app/pkg\n",
			},
			buildCmd:  []string{"mkdocs", "build"},
			wantFirst: `["pip","install","-r","requirements.txt"]`,
		},
		{
			name: "requirements.txt with relative path falls back to COPY . .",
			files: map[string]string{
				"requirements.txt": "./wheels/pkg-1.0-py3-none-any.whl\n",
			},
			buildCmd:  []string{"mkdocs", "build"},
			wantFirst: `["pip","install","-r","requirements.txt"]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range tc.mkdirs {
				if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for name, body := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			df, err := generateStaticCommandDockerfile(dir, tc.buildCmd, []string{"TOKEN"})
			if err != nil {
				t.Fatal(err)
			}
			copyAllIdx := strings.Index(df, "COPY . .\n")
			argIdx := strings.Index(df, "ARG BERTH_INSTALL_HASH\n")
			installIdx := strings.Index(df, tc.wantFirst)
			if copyAllIdx < 0 || argIdx < copyAllIdx || installIdx < argIdx || strings.Index(df, "ARG BERTH_SECRETS_HASH\n") < installIdx {
				t.Fatalf("expected COPY . . -> install hash -> RUN install -> secrets hash:\n%s", df)
			}
			if strings.Contains(df, "COPY package.json") || strings.Contains(df, "COPY requirements.txt") {
				t.Fatalf("must not use manifest-only COPY:\n%s", df)
			}
		})
	}

	t.Run("simple requirements.txt keeps manifest-first COPY with ARG before install", func(t *testing.T) {
		dir := t.TempDir()
		req := "# comments with -r and ./foo are ignored\nmkdocs==1.6.0 # inline ./ignored\nrequests>=2.31\n"
		if err := os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte(req), 0o644); err != nil {
			t.Fatal(err)
		}
		df, err := generateStaticCommandDockerfile(dir, []string{"mkdocs", "build"}, []string{"PIP_INDEX_URL"})
		if err != nil {
			t.Fatal(err)
		}
		copyReqIdx := strings.Index(df, "COPY requirements.txt ./\n")
		argIdx := strings.Index(df, "ARG BERTH_INSTALL_HASH\n")
		installIdx := strings.Index(df, `["pip","install","-r","requirements.txt"]`)
		copyAllIdx := strings.Index(df, "COPY . .\n")
		if copyReqIdx < 0 || argIdx < copyReqIdx || installIdx < argIdx || copyAllIdx < installIdx || strings.Index(df, "ARG BERTH_SECRETS_HASH\n") < copyAllIdx {
			t.Fatalf("expected manifest COPY -> install hash -> pip install -> COPY . . -> secrets hash:\n%s", df)
		}
	})
}

func TestPickPureStaticDirRejectsSymlinkAndReservedOutputDir(t *testing.T) {
	for _, bad := range []string{".git", ".git/objects", "_berth", "foo/_berth", ".__berth_br", ".__berth_gz"} {
		if _, err := cleanStaticOutputDir(bad); err == nil {
			t.Errorf("expected reserved output_dir rejection for %q", bad)
		}
	}

	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dist")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if _, err := pickPureStaticDir(root, "dist"); err == nil {
		t.Fatal("expected symlink escape rejection")
	}
	// In-repo symlink segment (stays inside root, caught by Lstat loop).
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../real", filepath.Join(root, "sub", "out")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if _, err := pickPureStaticDir(root, "sub/out"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected nested symlink rejection, got %v", err)
	}
}

func TestStaticOutputDirPrecedence(t *testing.T) {
	runBuild := func(t *testing.T, repoFiles map[string]string, svcCfg core.StaticConfig, reqOutputDir string) string {
		t.Helper()
		repoURL := initLocalGitRepo(t, repoFiles)
		svcJSON, err := json.Marshal(svcCfg)
		if err != nil {
			t.Fatal(err)
		}
		var uploadedPath string
		b, err := New(Config{
			AllowLocalGit: true,
			UploadStaticBundle: func(_ context.Context, _ *agentpb.StaticBundleTarget, bundlePath, _ string) error {
				dst := filepath.Join(t.TempDir(), "out.site")
				data, err := os.ReadFile(bundlePath)
				if err != nil {
					return err
				}
				if err := os.WriteFile(dst, data, 0o600); err != nil {
					return err
				}
				uploadedPath = dst
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()

		_, err = b.Build(context.Background(), &agentpb.Build{
			OrgId:           "org_1",
			ProjectId:       "prj_1",
			ServiceId:       "svc_1",
			RepoUrl:         repoURL,
			StaticSite:      true,
			StaticOutputDir: reqOutputDir,
			StaticUpload: &agentpb.StaticBundleTarget{
				TransferId:       "tr_1",
				Token:            "tok_1",
				StaticConfigJson: svcJSON,
			},
		}, func([]byte) {})
		if err != nil {
			t.Fatalf("Build failed: %v", err)
		}
		bundle, err := staticbundle.Open(uploadedPath)
		if err != nil {
			t.Fatal(err)
		}
		defer bundle.Close()
		entry, ok := bundle.Lookup("index.html")
		if !ok {
			t.Fatal("index.html not found in built bundle")
		}
		raw, err := io.ReadAll(entry.RawReader())
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	repoWithBerthJSON := map[string]string{
		"berth.json":        `{"static":{"output_dir":"public"}}`,
		"dist/index.html":   "<h1>from-dist</h1>",
		"public/index.html": "<h1>from-public</h1>",
		"build/index.html":  "<h1>from-build</h1>",
	}

	// 1. Unset service output_dir respects berth.json's static.output_dir ("public"), NOT "dist".
	if got := runBuild(t, repoWithBerthJSON, *core.DefaultStaticConfig(), ""); got != "<h1>from-public</h1>" {
		t.Fatalf("unset service output_dir: got %q, want <h1>from-public</h1>", got)
	}

	// 2. Explicit service output_dir ("build") overrides berth.json ("public").
	explicit := *core.DefaultStaticConfig()
	explicit.OutputDir = "build"
	if got := runBuild(t, repoWithBerthJSON, explicit, explicit.OutputDir); got != "<h1>from-build</h1>" {
		t.Fatalf("explicit service output_dir: got %q, want <h1>from-build</h1>", got)
	}

	// 3. When neither service nor berth.json sets output_dir, falls back to "dist".
	repoDefaultDist := map[string]string{
		"dist/index.html":   "<h1>from-dist</h1>",
		"public/index.html": "<h1>from-public</h1>",
	}
	if got := runBuild(t, repoDefaultDist, *core.DefaultStaticConfig(), ""); got != "<h1>from-dist</h1>" {
		t.Fatalf("both unset fallback: got %q, want <h1>from-dist</h1>", got)
	}
}

func TestStaticHeaderAndRedirectPrecedence(t *testing.T) {
	repoURL := initLocalGitRepo(t, map[string]string{
		"index.html": "<h1>hello</h1>",
		"_headers": strings.Join([]string{
			"/*",
			"  X-Frame-Options: DENY",
			"  X-File-Only: from-headers-file",
			"  X-Custom-Layer: from-file",
		}, "\n"),
		"_redirects": strings.Join([]string{
			"/docs /file-docs 301",
			"/only-file /file-target 302",
		}, "\n"),
		"berth.json": `{
			"static": {
				"output_dir": ".",
				"redirects": [
					{"from": "/docs", "to": "/berth-docs", "status": 302},
					{"from": "/only-berth", "to": "/berth-target", "status": 302}
				],
				"headers": [
					{
						"path": "/*",
						"headers": {
							"X-Frame-Options": "SAMEORIGIN",
							"X-Custom-Layer": "from-berth-json",
							"X-Policy": "from-berth-json"
						}
					}
				]
			}
		}`,
	})

	svcCfg := core.StaticConfig{
		OutputDir: ".",
		Redirects: []core.StaticRedirect{
			{From: "/docs", To: "/svc-docs", Status: 301},
		},
		Headers: []core.StaticHeader{
			{
				Path: "/*",
				Headers: map[string]string{
					"X-Frame-Options": "ALLOWALL",
					"X-Policy":        "from-service",
				},
			},
		},
	}
	svcJSON, err := json.Marshal(svcCfg)
	if err != nil {
		t.Fatal(err)
	}

	var uploadedPath string
	b, err := New(Config{
		AllowLocalGit: true,
		UploadStaticBundle: func(_ context.Context, _ *agentpb.StaticBundleTarget, bundlePath, _ string) error {
			dst := filepath.Join(t.TempDir(), "precedence.site")
			data, err := os.ReadFile(bundlePath)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return err
			}
			uploadedPath = dst
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	_, err = b.Build(context.Background(), &agentpb.Build{
		OrgId:           "org_1",
		ProjectId:       "prj_1",
		ServiceId:       "svc_1",
		RepoUrl:         repoURL,
		StaticSite:      true,
		StaticOutputDir: svcCfg.OutputDir,
		StaticUpload: &agentpb.StaticBundleTarget{
			TransferId:       "tr_1",
			Token:            "tok_1",
			StaticConfigJson: svcJSON,
		},
	}, func([]byte) {})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	bundle, err := staticbundle.Open(uploadedPath)
	if err != nil {
		t.Fatal(err)
	}
	defer bundle.Close()
	m := bundle.Manifest()

	// Headers apply sequentially via Header.Set: service > berth.json > _headers.
	gotHdr := make(http.Header)
	staticbundle.ApplyHeaders(m.Headers, "/", gotHdr)
	if gotHdr.Get("X-Frame-Options") != "ALLOWALL" {
		t.Fatalf("X-Frame-Options = %q, want ALLOWALL (service should override berth.json and _headers)", gotHdr.Get("X-Frame-Options"))
	}
	if gotHdr.Get("X-Policy") != "from-service" {
		t.Fatalf("X-Policy = %q, want from-service (service should override berth.json)", gotHdr.Get("X-Policy"))
	}
	if gotHdr.Get("X-Custom-Layer") != "from-berth-json" {
		t.Fatalf("X-Custom-Layer = %q, want from-berth-json (berth.json should override _headers)", gotHdr.Get("X-Custom-Layer"))
	}
	if gotHdr.Get("X-File-Only") != "from-headers-file" {
		t.Fatalf("X-File-Only = %q, want from-headers-file", gotHdr.Get("X-File-Only"))
	}

	// Redirects are first-match: service > berth.json > _redirects.
	rule, target, matched := staticbundle.EvaluateRedirects(m.Redirects, "/docs", false)
	if !matched || rule.Status != 301 || target != "/svc-docs" {
		t.Fatalf("/docs redirect = matched:%v status:%d target:%q, want 301 /svc-docs", matched, rule.Status, target)
	}
	rule2, target2, matched2 := staticbundle.EvaluateRedirects(m.Redirects, "/only-berth", false)
	if !matched2 || rule2.Status != 302 || target2 != "/berth-target" {
		t.Fatalf("/only-berth redirect = matched:%v status:%d target:%q, want 302 /berth-target", matched2, rule2.Status, target2)
	}
	rule3, target3, matched3 := staticbundle.EvaluateRedirects(m.Redirects, "/only-file", false)
	if !matched3 || rule3.Status != 302 || target3 != "/file-target" {
		t.Fatalf("/only-file redirect = matched:%v status:%d target:%q, want 302 /file-target", matched3, rule3.Status, target3)
	}
}
