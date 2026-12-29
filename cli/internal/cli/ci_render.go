package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
)

// deployAction is the official action the generated workflow uses.
const deployAction = "evumi/berth-deploy@v1"

type workflowKind string

const (
	workflowStatic workflowKind = "static"
	workflowImage  workflowKind = "image"
	workflowSource workflowKind = "source"
)

// provider is where the repository lives, which decides the file format.
type provider string

const (
	providerGitHub provider = "github"
	providerGitLab provider = "gitlab"
	providerGitea  provider = "gitea" // also Forgejo and Codeberg
)

// cliRelease is the signed release a GitLab or Gitea job downloads. Its checksums are verified
// once, by setup, and pinned in the file.
type cliRelease struct {
	base, tag    string
	amd64, arm64 string // SHA-256
}

// berthFileHeader marks a file this command may treat as its own.
const berthFileHeader = "# Written by berth ci setup."

// workflow is everything the generated file depends on.
type workflow struct {
	kind              workflowKind
	panel             string
	org, service, env string
	branch            string
	githubEnvironment string
	token             bool   // sign in with secrets.BERTH_TOKEN instead of OIDC
	dir               string // project directory from the repository root, "." for the root
	staticDir         string // from the project directory
	image             string // repository:tag to push
	project           projectSteps
	provider          provider
	cli               cliRelease // GitLab and Gitea
	ownPipeline       bool       // GitLab: the file is the whole pipeline, not included by one
	repositoryPath    string     // OWNER/NAME, to recognize GitLab's own registry
}

// projectSteps are the CI steps found in the project; empty commands are unknown.
type projectSteps struct {
	setup       []string // GitHub and Gitea: YAML lines at step level
	image       string   // GitLab: container image with the toolchain
	prepare     []string // GitLab: commands before install
	install     string
	test, build string
	outputGuess string // where the build usually writes
}

// yamlString quotes any value: a JSON string is also a YAML string.
func yamlString(s string) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(s)
	return strings.TrimSpace(b.String())
}

var (
	makeTestRE = regexp.MustCompile(`(?m)^test:`)
	nodeRE     = regexp.MustCompile(`^v?([0-9]{1,3})(\.[0-9.]*)?$`)
)

// detectProject reads the project's own files to draft its CI steps. dir is the path from the
// repository root, which setup actions need.
func detectProject(root *os.Root, dir string) projectSteps {
	read := func(name string) (string, bool) {
		f, err := root.Open(name)
		if err != nil {
			return "", false
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 1<<20))
		return string(b), err == nil
	}
	has := func(name string) bool { fi, err := root.Stat(name); return err == nil && fi.Mode().IsRegular() }
	at := func(name string) string { return yamlString(path.Join(dir, name)) }

	if raw, ok := read("package.json"); ok {
		var pkg struct {
			PackageManager  string            `json:"packageManager"`
			Scripts         map[string]string `json:"scripts"`
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
		}
		if json.Unmarshal([]byte(raw), &pkg) != nil {
			return projectSteps{}
		}
		p := projectSteps{outputGuess: "dist", image: "node:24"}
		if v, _ := read(".nvmrc"); v != "" {
			if m := nodeRE.FindStringSubmatch(strings.TrimSpace(v)); m != nil {
				p.image = "node:" + m[1]
			}
		}
		if pkg.Dependencies["react-scripts"] != "" || pkg.DevDependencies["react-scripts"] != "" {
			p.outputGuess = "build"
		}
		node := func(cache, lock string) []string {
			version := "node-version: 24"
			if has(".nvmrc") {
				version = "node-version-file: " + at(".nvmrc")
			}
			lines := []string{"- uses: actions/setup-node@v4", "  with:", "    " + version}
			if cache != "" {
				lines = append(lines, "    cache: "+cache, "    cache-dependency-path: "+at(lock))
			}
			return lines
		}
		run := ""
		switch {
		case has("pnpm-lock.yaml"):
			run = "pnpm run "
			p.setup = []string{"- uses: pnpm/action-setup@v4", "  with:"}
			if strings.HasPrefix(pkg.PackageManager, "pnpm@") {
				p.setup = append(p.setup, "    package_json_file: "+at("package.json"))
				p.prepare = []string{"npm install -g --force corepack", "corepack enable pnpm"}
			} else {
				p.setup = append(p.setup, "    version: 10")
				p.prepare = []string{"npm install -g pnpm@10"}
			}
			p.setup = append(p.setup, node("pnpm", "pnpm-lock.yaml")...)
			p.install = "pnpm install --frozen-lockfile"
		case has("bun.lock"), has("bun.lockb"):
			run = "bun run "
			p.setup, p.prepare = []string{"- uses: oven-sh/setup-bun@v2"}, []string{"npm install -g bun"}
			p.install = "bun install --frozen-lockfile"
		case has("yarn.lock"):
			// Yarn 2+ needs Corepack and a version the repository chooses; leave that to its owner.
			if lock, _ := read("yarn.lock"); !strings.Contains(lock, "yarn lockfile v1") {
				return projectSteps{outputGuess: p.outputGuess}
			}
			run = "yarn run "
			p.setup, p.install = node("yarn", "yarn.lock"), "yarn install --frozen-lockfile"
		case has("package-lock.json"):
			run = "npm run "
			p.setup, p.install = node("npm", "package-lock.json"), "npm ci"
		case dir == ".":
			run = "npm run "
			p.setup, p.install = node("", ""), "npm install"
		default:
			// A workspace package whose lock file is elsewhere.
			return projectSteps{outputGuess: p.outputGuess}
		}
		if s := pkg.Scripts["test"]; s != "" && !strings.Contains(s, "no test specified") {
			p.test = run + "test"
		}
		if pkg.Scripts["build"] != "" {
			p.build = run + "build"
		}
		return p
	}
	if has("go.mod") {
		return projectSteps{test: "go test ./...", image: "golang:latest", setup: []string{"- uses: actions/setup-go@v5", "  with:",
			"    go-version-file: " + at("go.mod"), "    cache-dependency-path: " + at("go.sum")}}
	}
	if mk, ok := read("Makefile"); ok && makeTestRE.MatchString(mk) {
		return projectSteps{test: "make test", image: "buildpack-deps:stable"}
	}
	return projectSteps{}
}

func (w workflow) render() string {
	switch w.provider {
	case providerGitLab:
		return w.renderGitLab()
	case providerGitea:
		return w.renderGitea()
	}
	return w.renderGitHub()
}

const berthFileComment = berthFileHeader + " Edit it freely; Berth does not change it."

func (w workflow) renderGitHub() string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	p(berthFileComment)
	p("name: Deploy to Berth")
	p("on:")
	p("  push:")
	p("    branches: [%s]", yamlString(w.branch))
	p("  workflow_dispatch:")
	// For the whole run, not the deploy job: a slow older run must not deploy after a newer one.
	p("concurrency: %s", yamlString("berth-"+w.service+"-${{ github.ref }}"))
	p("permissions: {}")
	p("jobs:")
	p("  test:")
	p("    runs-on: ubuntu-latest")
	p("    permissions: { contents: read }")
	if w.dir != "." {
		p("    defaults:")
		p("      run:")
		p("        working-directory: %s", yamlString(w.dir))
	}
	p("    steps:")
	p("      - uses: actions/checkout@v4")
	for _, l := range w.project.setup {
		p("      %s", l)
	}
	step := func(cmd string) {
		if cmd != "" {
			p("      - run: %s", yamlString(cmd))
		}
	}
	step(w.project.install)
	if w.project.test == "" {
		// Failing is on purpose: a passing placeholder would deploy untested commits.
		p("      # No tests were found. Put your test command here, or delete this step.")
		p("      - run: exit 1")
	}
	step(w.project.test)
	needs := "test"
	// workflow_dispatch can start from any branch.
	onBranch := func() { p("    if: github.ref == 'refs/heads/%s'", w.branch) }
	if w.kind == workflowStatic {
		step(w.project.build)
		p("      - uses: actions/upload-artifact@v4")
		p("        with:")
		p("          name: site")
		p("          path: %s", yamlString(path.Join(w.dir, w.staticDir)))
		p("          include-hidden-files: true")
		p("          if-no-files-found: error")
	}
	if w.kind == workflowImage {
		repository, _, _ := cutImageTag(w.image)
		host, _, _ := strings.Cut(repository, "/")
		needs = "image"
		p("  image:")
		p("    needs: test")
		onBranch() // the tag it pushes is the one the service runs
		p("    runs-on: ubuntu-latest")
		if host == "ghcr.io" {
			p("    permissions: { contents: read, packages: write }")
		} else {
			p("    permissions: { contents: read }")
		}
		p("    outputs:")
		p("      digest: ${{ steps.push.outputs.digest }}")
		p("    steps:")
		p("      - uses: actions/checkout@v4")
		p("      - uses: docker/setup-buildx-action@v3")
		p("      - uses: docker/login-action@v3")
		p("        with:")
		if registryHost(repository) != "" {
			p("          registry: %s", yamlString(host))
		}
		if host == "ghcr.io" {
			p("          username: ${{ github.actor }}")
			p("          password: ${{ secrets.GITHUB_TOKEN }}")
		} else {
			p("          username: ${{ secrets.REGISTRY_USERNAME }}")
			p("          password: ${{ secrets.REGISTRY_PASSWORD }}")
		}
		p("      - id: push")
		p("        uses: docker/build-push-action@v6")
		p("        with:")
		p("          context: %s", yamlString(w.dir))
		p("          push: true")
		p("          tags: %s", yamlString(w.image))
		p("          labels: org.opencontainers.image.revision=${{ github.sha }}")
	}
	p("  deploy:")
	p("    needs: %s", needs)
	onBranch()
	p("    runs-on: ubuntu-latest")
	if w.githubEnvironment != "" {
		p("    environment: %s", yamlString(w.githubEnvironment))
	}
	if w.token {
		p("    permissions: {}")
	} else {
		p("    permissions: { id-token: write }")
	}
	p("    steps:")
	if w.kind == workflowStatic {
		p("      - uses: actions/download-artifact@v4")
		p("        with: { name: site, path: site }")
	}
	p("      - uses: %s", deployAction)
	p("        with:")
	p("          panel: %s", yamlString(w.panel))
	p("          org: %s", yamlString(w.org))
	p("          service: %s", yamlString(w.service))
	p("          environment: %s", yamlString(w.env))
	if w.token {
		p("          token: ${{ secrets.BERTH_TOKEN }}")
	}
	switch w.kind {
	case workflowStatic:
		p("          static-dir: site")
	case workflowImage:
		repository, _, _ := cutImageTag(w.image)
		p("          image: %s@${{ needs.image.outputs.digest }}", repository)
		p("          verify-revision: true")
	}
	return b.String()
}

// cutImageTag splits repository:tag; a port in the registry host is not a tag.
func cutImageTag(image string) (repository, tag string, ok bool) {
	i := strings.LastIndexByte(image, ':')
	if i < 0 || strings.Contains(image[i:], "/") {
		return image, "", false
	}
	return image[:i], image[i+1:], true
}

// registryHost is the registry of a repository, or "" for Docker Hub.
func registryHost(repository string) string {
	host, _, ok := strings.Cut(repository, "/")
	if !ok || (!strings.ContainsAny(host, ".:") && host != "localhost") || host == "docker.io" {
		return ""
	}
	return host
}

// installCLI downloads the pinned CLI with fetch, a command that takes an output file and a URL.
func (w workflow) installCLI(fetch string) []string {
	return []string{
		`case "$(uname -m)" in aarch64|arm64) arch=arm64 sum=` + w.cli.arm64 + ` ;; *) arch=amd64 sum=` + w.cli.amd64 + ` ;; esac`,
		fetch + ` /tmp/berth "` + w.cli.base + "/" + w.cli.tag + `/berth-linux-$arch"`,
		`echo "$sum  /tmp/berth" | sha256sum -c -`,
		`chmod +x /tmp/berth`,
	}
}

// pushImage builds and pushes the image, leaving repository@digest in $image.
func (w workflow) pushImage(sha, dir, user, password string) []string {
	repository, _, _ := cutImageTag(w.image)
	local := strings.TrimPrefix(repository, "docker.io/") // as Docker prints it
	login := `echo "$` + password + `" | docker login -u "$` + user + `" --password-stdin`
	if host := registryHost(repository); host != "" {
		login += " " + host
	}
	return []string{
		login,
		`docker build --label "org.opencontainers.image.revision=$` + sha + `" -t ` + w.image + ` "` + dir + `"`,
		`docker push ` + w.image,
		// The image may also have digests of other repositories. On its own line: finding none
		// must stop the job.
		`image="$(docker inspect --format '{{join .RepoDigests "\n"}}' ` + w.image + ` | grep -m1 '^` + regexp.QuoteMeta(local) + `@')"`,
	}
}

func (w workflow) deployCommand(sha, dir string) string {
	cmd := "/tmp/berth deploy --org " + w.org + " --service " + w.service + " --env " + w.env + " --wait"
	switch w.kind {
	case workflowStatic:
		return cmd + ` --dir "` + dir + `" --message "Commit $` + sha + `"`
	case workflowImage:
		cmd += ` --image "$image"`
	}
	return cmd + ` --ref "$` + sha + `"`
}

const noTestsComment = "# No tests were found. Put your test command here, or delete this "

// renderGitLab keeps Berth's part in one job of the .post stage, which GitLab runs last,
// whatever stages the project defines. Like any stage, it does not wait for optional manual jobs
// and runs although a job with allow_failure failed.
func (w workflow) renderGitLab() string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	script := func(lines ...string) {
		for _, l := range lines {
			if l != "" {
				p("    - %s", yamlString(l))
			}
		}
	}
	enter := ""
	if w.dir != "." {
		enter = `cd "` + w.dir + `"`
	}
	p(berthFileComment)
	if w.ownPipeline {
		p("test:")
		p("  stage: test")
		if w.project.image != "" {
			p("  image: %s", w.project.image)
		}
		p("  script:")
		script(enter)
		if w.project.test == "" {
			p("    " + noTestsComment + "line and leave another command.")
			p("    - exit 1")
		} else {
			script(w.project.prepare...)
			script(w.project.install, w.project.test)
		}
		p("")
	}
	job := "berth-deploy"
	if !w.ownPipeline {
		// GitLab merges jobs of one name, and a repository can deploy several services.
		job += "-" + w.service
	}
	p("%s:", job)
	p("  stage: .post")
	switch {
	case w.kind == workflowImage:
		p("  image: docker:28-cli")
		p("  services:")
		p("    - docker:28-dind")
	case w.kind == workflowStatic && w.project.build != "" && w.project.image != "":
		p("  image: %s", w.project.image)
	default:
		p("  image: alpine:3")
	}
	p("  rules:")
	p("    - if: %s", yamlString(`$CI_COMMIT_BRANCH == "`+w.branch+`"`))
	p("  resource_group: %s", yamlString("berth-"+w.service))
	// GitLab refuses an older pipeline's deployment to an environment after a newer one.
	p("  environment: %s", yamlString("berth/"+w.service))
	p("  variables:")
	p("    BERTH_PANEL: %s", yamlString(w.panel))
	if w.kind == workflowImage {
		p(`    DOCKER_TLS_CERTDIR: "/certs"`)
	}
	p("  # BERTH_TOKEN comes from the project's CI/CD variables.")
	p("  script:")
	script(enter)
	switch w.kind {
	case workflowStatic:
		if w.project.build != "" {
			script(w.project.prepare...)
			script(w.project.install, w.project.build)
		}
	case workflowImage:
		user, password := "REGISTRY_USERNAME", "REGISTRY_PASSWORD"
		if w.gitLabRegistry() {
			user, password = "CI_REGISTRY_USER", "CI_REGISTRY_PASSWORD"
		}
		script(w.pushImage("CI_COMMIT_SHA", ".", user, password)...)
	}
	script(w.installCLI("wget -q -O")...)
	script(w.deployCommand("CI_COMMIT_SHA", w.staticDir))
	return b.String()
}

// gitLabRegistry reports whether the image lives in the project's own GitLab registry, whose
// credentials every job already has.
func (w workflow) gitLabRegistry() bool {
	repository, _, _ := cutImageTag(w.image)
	host := registryHost(repository)
	if w.provider != providerGitLab || host == "" {
		return false
	}
	name, own := strings.TrimPrefix(repository, host+"/"), strings.ToLower(w.repositoryPath)
	return name == own || strings.HasPrefix(name, own+"/")
}

// renderGitea uses one job: it needs no artifact upload, whose support varies between servers.
func (w workflow) renderGitea() string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	run := func(cmd string) {
		if cmd == "" {
			return
		}
		p("      - run: %s", yamlString(cmd))
		if w.dir != "." {
			p("        working-directory: %s", yamlString(w.dir))
		}
	}
	block := func(lines []string) {
		p("        run: |")
		for _, l := range lines {
			p("          %s", l)
		}
	}
	p(berthFileComment)
	p("name: Deploy to Berth")
	p("on:")
	p("  push:")
	p("    branches: [%s]", yamlString(w.branch))
	p("jobs:")
	p("  deploy:")
	p("    runs-on: ubuntu-latest")
	p("    steps:")
	p("      - uses: actions/checkout@v4")
	for _, l := range w.project.setup {
		p("      %s", l)
	}
	run(w.project.install)
	if w.project.test == "" {
		p("      " + noTestsComment + "step.")
		p("      - run: exit 1")
	}
	run(w.project.test)
	if w.kind == workflowStatic {
		run(w.project.build)
	}
	var lines []string
	p("      - name: Deploy")
	p("        env:")
	p("          BERTH_PANEL: %s", yamlString(w.panel))
	p("          BERTH_TOKEN: ${{ secrets.BERTH_TOKEN }}")
	if w.kind == workflowImage {
		p("          REGISTRY_USERNAME: ${{ secrets.REGISTRY_USERNAME }}")
		p("          REGISTRY_PASSWORD: ${{ secrets.REGISTRY_PASSWORD }}")
		lines = w.pushImage("GITHUB_SHA", w.dir, "REGISTRY_USERNAME", "REGISTRY_PASSWORD")
	}
	lines = append(lines, w.installCLI("curl -fsSL -o")...)
	block(append(lines, w.deployCommand("GITHUB_SHA", path.Join(w.dir, w.staticDir))))
	return b.String()
}
