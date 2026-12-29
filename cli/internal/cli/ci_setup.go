package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/term"

	"github.com/evumi/berth/cli/catalog"
)

const ciSetupHelp = `Set up tested deployments for the repository in the current directory:
  berth ci setup [flags]

It finds out where the repository lives (GitHub, GitLab, Gitea or Forgejo) and which service it
belongs to, and fills in the panel address and every ID. Then it writes a pipeline that runs
your tests and deploys to production, and turns off deploy-on-push for the service so one push
does not deploy twice. It shows the plan and asks before changing anything, and it never
commits or pushes. You choose from a list only when no service, or more than one, uses this
repository.

GitHub signs in without a stored token (a deploy trust). GitLab and Gitea need a machine token
in the CI variable BERTH_TOKEN; the command prints how to create it.

  --org, --service ID        Skip the search
  --branch NAME              Branch that deploys (default: the service's, else the remote's default)
  --static-dir DIR           Static site: directory to publish, from the current directory
  --test-command CMD         Replaces the detected test command
  --build-command CMD        Static site: replaces the detected build command
  --provider NAME            github, gitlab or gitea, when it cannot be recognized
  --repository PATH          Repository path, e.g. OWNER/NAME (default: the origin remote)
  --keep-auto-deploy         Leave deploy-on-push as it is
  --output FILE              Pipeline file (default: where the platform looks for it)
  --force                    Replace an existing file
  --dry-run                  Print the plan and the file, change nothing
  --yes                      Do not ask for confirmation
GitHub only:
  --github-environment NAME  Also require this GitHub environment
  --repository-id ID         Numeric ID, when neither Berth nor GitHub's public API can tell
  --use-token                Use the secret BERTH_TOKEN instead of a deploy trust
                             (required for GitHub Enterprise Server)

Run it in the project's directory: in a monorepo, the package's.
`

func ciCommand(ctx context.Context, args []string, out, errOut io.Writer) error {
	if len(args) > 0 && args[0] == "setup" {
		return ciSetupCommand(ctx, args[1:], out, errOut)
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, ciSetupHelp)
		return nil
	}
	return errors.New("usage: berth ci setup [flags]")
}

var (
	workflowBranchRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,199}$`)
	workflowPathRE   = regexp.MustCompile(`^[A-Za-z0-9._/ @-]+$`)
	workflowFileRE   = regexp.MustCompile(`^\.(github|gitea|forgejo)/workflows/[A-Za-z0-9._-]+\.ya?ml$`)
	pipelineFileRE   = regexp.MustCompile(`^[A-Za-z0-9._/-]+\.ya?ml$`)
	repositoryPathRE = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$`)
	githubRepoRE     = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)
	githubIDRE       = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	scpRemoteRE      = regexp.MustCompile(`^(?:[^@/]+@)?([A-Za-z0-9.-]+):([^/].*)$`)
	imageRE          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)
)

// Test seams.
var (
	githubAPI     = "https://api.github.com"
	stdinTerminal = func() bool {
		f, ok := stdin.(*os.File)
		return ok && term.IsTerminal(int(f.Fd()))
	}
)

type ciSetup struct {
	s      store
	panel  string
	h      *http.Client
	in     *lineReader
	out    io.Writer
	errOut io.Writer

	org, service, branch, githubEnv, staticDir    string
	test, build, repository, repositoryID, output string
	useToken, keepAuto, force, dryRun, yes        bool

	provider provider
	remote   gitRemote // origin
}

type gitConnection struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
}

// gitRemote is where a repository URL points, compared without scheme, user, port or case.
type gitRemote struct{ host, path string }

func (r gitRemote) same(o gitRemote) bool {
	return r.host != "" && strings.EqualFold(r.path, o.path) && (r.alias() || strings.EqualFold(r.host, o.host))
}

// alias reports a host without a dot: a name from the user's SSH configuration, which says
// nothing about the real host.
func (r gitRemote) alias() bool { return r.host != "" && !strings.Contains(r.host, ".") }

// gitHubEnterprise reports a GitHub server other than github.com. Its repositories have their own
// numeric IDs and its jobs their own identity issuer.
func (g *ciSetup) gitHubEnterprise() bool {
	return g.provider == providerGitHub && g.remote.host != "" && !g.remote.alias() && !strings.EqualFold(g.remote.host, "github.com")
}

// setupService is the part of a service the setup reads.
type setupService struct {
	ID               string `json:"id"`
	ProjectID        string `json:"project_id"`
	Name             string `json:"name"`
	Kind             string `json:"kind"`
	ProductionDeploy string `json:"production_deploy"`
	Source           struct {
		Type            string `json:"type"`
		RepoURL         string `json:"repo_url"`
		Branch          string `json:"branch"`
		Subdir          string `json:"subdir"`
		Image           string `json:"image"`
		GitHubRepoID    int64  `json:"github_repo_id"`
		GitConnectionID string `json:"git_connection_id"`
	} `json:"source"`
}

type setupTrust struct {
	EnvironmentID     string `json:"environment_id"`
	RepositoryID      string `json:"repository_id"`
	Repository        string `json:"repository,omitempty"`
	Ref               string `json:"ref,omitempty"`
	GitHubEnvironment string `json:"github_environment,omitempty"`
}

func ciSetupCommand(ctx context.Context, args []string, out, errOut io.Writer) error {
	link := readProjectLink()
	g := &ciSetup{h: transport(), out: out, errOut: errOut}
	fs := flag.NewFlagSet("ci setup", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { fmt.Fprint(errOut, ciSetupHelp) }
	panel := fs.String("panel", os.Getenv("BERTH_PANEL"), "")
	dir := fs.String("config-dir", os.Getenv("BERTH_CONFIG_DIR"), "")
	fs.StringVar(&g.org, "org", os.Getenv("BERTH_ORG"), "")
	fs.StringVar(&g.service, "service", os.Getenv("BERTH_SERVICE"), "")
	fs.StringVar(&g.branch, "branch", "", "")
	fs.StringVar(&g.githubEnv, "github-environment", "", "")
	fs.StringVar(&g.staticDir, "static-dir", "", "")
	fs.StringVar(&g.test, "test-command", "", "")
	fs.StringVar(&g.build, "build-command", "", "")
	fs.StringVar(&g.repository, "repository", "", "")
	fs.StringVar(&g.repositoryID, "repository-id", "", "")
	fs.StringVar(&g.output, "output", "", "")
	fs.StringVar((*string)(&g.provider), "provider", "", "")
	fs.BoolVar(&g.useToken, "use-token", false, "")
	fs.BoolVar(&g.keepAuto, "keep-auto-deploy", false, "")
	fs.BoolVar(&g.force, "force", false, "")
	fs.BoolVar(&g.dryRun, "dry-run", false, "")
	fs.BoolVar(&g.yes, "yes", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments; run berth ci setup --help")
	}
	if err := g.validate(); err != nil {
		return err
	}
	var err error
	if g.s, err = configStore(*dir); err != nil {
		return err
	}
	g.s.token = strings.TrimSpace(os.Getenv("BERTH_TOKEN"))
	if g.panel, err = g.s.resolvePanel(ctx, *panel, &link, errOut); err != nil {
		return err
	}
	if err := link.fill("ci setup", fs, map[string]*string{"org": &g.org, "service": &g.service}, nil); err != nil {
		return err
	}
	g.in = &lineReader{r: bufio.NewReader(stdin)}
	return g.run(ctx)
}

func (g *ciSetup) validate() error {
	if g.output != "" {
		g.output = path.Clean(filepath.ToSlash(g.output))
	}
	switch {
	case g.branch != "" && !validBranch(g.branch):
		return errors.New("--branch must be one branch name without wildcards or special characters")
	case strings.ContainsFunc(g.githubEnv, func(r rune) bool { return r < 0x20 || r == 0x7f }) || strings.Contains(g.githubEnv, "${{") || len(g.githubEnv) > 255:
		return errors.New("--github-environment must be a plain name of at most 255 bytes")
	case g.provider != "" && g.provider != providerGitHub && g.provider != providerGitLab && g.provider != providerGitea:
		return errors.New("--provider must be github, gitlab or gitea")
	case g.repository != "" && !repositoryPathRE.MatchString(g.repository):
		return errors.New("--repository must be a path such as OWNER/NAME")
	case g.repositoryID != "" && !githubIDRE.MatchString(g.repositoryID):
		return errors.New("--repository-id is GitHub's numeric ID")
	case g.output != "" && (!pipelineFileRE.MatchString(g.output) || !filepath.IsLocal(g.output)):
		return errors.New("--output must be a .yml file inside the repository")
	case g.staticDir != "" && !validStaticDir(g.staticDir):
		return errors.New("--static-dir must be a relative directory below the current one, with plain characters")
	}
	return nil
}

func validBranch(s string) bool {
	return workflowBranchRE.MatchString(s) && !strings.Contains(s, "..") && !strings.HasPrefix(s, "refs/")
}

func validStaticDir(s string) bool {
	return workflowPathRE.MatchString(s) && filepath.IsLocal(s) && path.Clean(s) != "."
}

func (g *ciSetup) run(ctx context.Context) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	top, dir, err := repositoryRoot(ctx, cwd)
	if err != nil {
		return err
	}
	if remote, err := git(ctx, "", "remote", "get-url", "origin"); err == nil {
		g.remote = parseRemote(remote)
	}
	svc, err := g.findService(ctx, dir)
	if err != nil {
		return err
	}
	base := "/orgs/" + g.org + "/services/" + g.service
	kind, err := svc.workflowKind()
	if err != nil {
		return err
	}
	if err := g.pickRepository(svc, kind); err != nil {
		return err
	}
	if err := g.pickProvider(ctx, svc, top); err != nil {
		return err
	}
	if err := g.pickBranch(ctx, svc, kind); err != nil {
		return err
	}
	env, err := g.productionEnvironment(ctx, svc.ProjectID)
	if err != nil {
		return err
	}

	w := workflow{kind: kind, panel: g.panel, org: g.org, service: g.service, env: env, branch: g.branch,
		githubEnvironment: g.githubEnv, token: g.useToken, dir: dir, provider: g.provider, repositoryPath: g.repository}
	if w.project, err = g.projectSteps(cwd, dir); err != nil {
		return err
	}
	if err := g.kindInputs(ctx, &w, svc, cwd); err != nil {
		return err
	}
	root, err := os.OpenRoot(top)
	if err != nil {
		return err
	}
	defer root.Close()
	include, err := g.pickOutput(root)
	if err != nil {
		return err
	}
	w.ownPipeline = g.output == gitlabPipeline
	if g.provider != providerGitHub {
		if w.cli, err = pinnedCLI(ctx); err != nil {
			return fmt.Errorf("could not verify the Berth CLI release the pipeline would download: %w", err)
		}
	}
	content := w.render()
	old, err := root.ReadFile(g.output)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if exists && string(old) != content && !g.force && !g.dryRun {
		return fmt.Errorf("%s already exists and differs; use --force to replace it or --output for another file. Nothing was changed", g.output)
	}

	// Everything that can be refused is checked before the first change.
	trust, haveTrust, err := g.trust(ctx, base, env, kind, svc)
	if err != nil {
		return err
	}
	auto := (svc.Source.GitHubRepoID != 0 || svc.Source.GitConnectionID != "") && svc.ProductionDeploy != "manual"

	g.say("")
	g.say("Service:     %s (%s)", svc.Name, svc.ID)
	g.say("Panel:       %s", g.panel)
	g.say("Repository:  %s on %s, branch %s", g.repository, map[provider]string{
		providerGitHub: "GitHub", providerGitLab: "GitLab", providerGitea: "Gitea or Forgejo"}[g.provider], g.branch)
	g.say("Pipeline:    %s (%s)", g.output, map[workflowKind]string{
		workflowStatic: "publishes " + path.Join(dir, w.staticDir),
		workflowImage:  "builds and pushes " + w.image + ", deploys its digest",
		workflowSource: "Berth builds the tested commit",
	}[kind])
	noTests := false
	switch {
	case g.provider == providerGitLab && !w.ownPipeline:
		g.say("Tests:       your existing pipeline; Berth deploys last, unless a job that must pass failed")
	case w.project.test == "":
		noTests = true
		g.say("Tests:       none found; the pipeline fails until you fill in the marked step")
	default:
		g.say("Tests:       %s", w.project.test)
	}
	if kind == workflowStatic && w.project.build != "" {
		g.say("Build:       %s", w.project.build)
	}
	switch {
	case g.useToken:
		g.say("Sign-in:     machine token in the CI variable BERTH_TOKEN")
	case haveTrust:
		g.say("Sign-in:     deploy trust, already there")
	default:
		g.say("Sign-in:     new deploy trust for this repository and branch, no stored token")
	}
	switch {
	case auto && g.keepAuto:
		g.say("On push:     Berth keeps deploying every push itself, before the tests finish")
	case auto:
		g.say("On push:     production deployments become manual in Berth, so only the pipeline deploys")
	}
	if u, err := url.Parse(g.panel); err == nil && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()) {
		g.say("Warning:     CI runners usually cannot reach a panel on this computer (%s)", g.panel)
	}
	g.say("")

	if g.dryRun {
		_, err := io.WriteString(g.out, content)
		return err
	}
	if !g.yes {
		if !stdinTerminal() {
			return errors.New("nothing was changed: without a terminal to confirm on, use --yes (or --dry-run to look first)")
		}
		answer, err := g.ask(ctx, "Apply this? [y/N] ")
		if err != nil {
			return err
		}
		if a := strings.ToLower(answer); a != "y" && a != "yes" {
			return errors.New("not confirmed; nothing was changed")
		}
	}

	if exists && string(old) == content {
		fmt.Fprintf(g.out, "%s is up to date\n", g.output)
	} else if err := writeWorkflow(root, g.output, content); err != nil {
		return err
	} else {
		fmt.Fprintf(g.out, "Wrote %s\n", g.output)
	}
	if !g.useToken && !haveTrust {
		if err := g.write(ctx, http.MethodPost, base+"/deploy-trusts", trust); err != nil {
			return fmt.Errorf("the pipeline was written, but the deploy trust was not created: %w", err)
		}
		fmt.Fprintf(g.out, "Created a deploy trust for %s on %s\n", g.repository, trust.Ref)
	}
	if auto && !g.keepAuto {
		if err := g.write(ctx, http.MethodPatch, base, map[string]string{"production_deploy": "manual"}); err != nil {
			return fmt.Errorf("the pipeline is written, but Berth still deploys every push itself. An owner can run berth service update --org %s --service %s --production-deploy manual: %w", g.org, g.service, err)
		}
		fmt.Fprintln(g.out, "Set production deployments to manual")
	}

	n := 0
	next := func(format string, a ...any) {
		n++
		fmt.Fprintf(g.out, "%d. %s\n", n, sanitize(fmt.Sprintf(format, a...)))
	}
	fmt.Fprintln(g.out, "\nNext:")
	if g.useToken {
		next("Create a token (organization owners): berth org machine-token-create --org %s --project %s --name ci-deploy --role eng --scopes deploy,services:read,logs:read --expires-in-days 90", g.org, svc.ProjectID)
		next("Save it as BERTH_TOKEN%s", g.secretsPage(" (masked and protected)"))
	}
	if kind == workflowImage {
		if repo, _, _ := cutImageTag(w.image); !w.gitLabRegistry() && (g.provider != providerGitHub || !strings.HasPrefix(repo, "ghcr.io/")) {
			next("Save REGISTRY_USERNAME and REGISTRY_PASSWORD, which push the image,%s", g.secretsPage(""))
		}
		switch g.provider {
		case providerGitLab:
			next("Building the image needs a runner with privileged Docker-in-Docker; GitLab.com's shared runners have it.")
		case providerGitea:
			next("Building the image needs a runner whose jobs can use Docker.")
		}
	}
	if g.githubEnv != "" {
		next("Make sure the GitHub environment %s exists and has the protection you want.", g.githubEnv)
	}
	if g.provider == providerGitea {
		next("Avoid pushing again while a run is under way, or enable concurrency if your server supports it: an older run that finishes last deploys last.")
		next("Check that a runner has the label ubuntu-latest, or change runs-on in the file.")
	}
	if noTests {
		next("Fill in the test step in %s.", g.output)
	}
	if include {
		next("Add this to %s: include: [{ local: /%s }] (or add the entry to your include list)", gitlabPipeline, g.output)
	}
	next("Review %s, commit it and push it to %s.", g.output, g.branch)
	if auto && !g.keepAuto {
		fmt.Fprintln(g.out, "Until then, pushes do not deploy to production.")
	}
	return nil
}

// secretsPage points at the page where the platform keeps CI secrets.
func (g *ciSetup) secretsPage(gitlabNote string) string {
	host := g.remote.host
	switch g.provider {
	case providerGitHub:
		if !g.gitHubEnterprise() {
			host = "github.com"
		}
		return " at https://" + host + "/" + g.repository + "/settings/secrets/actions"
	case providerGitLab:
		if host != "" {
			return gitlabNote + " at https://" + host + "/" + g.repository + "/-/settings/ci_cd"
		}
		return gitlabNote + " in the project's CI/CD variables"
	}
	if host != "" {
		return " at https://" + host + "/" + g.repository + "/settings/actions/secrets"
	}
	return " in the repository's Actions secrets"
}

const gitlabPipeline = ".gitlab-ci.yml"

// pickOutput chooses the file and reports whether an existing GitLab pipeline must include it.
func (g *ciSetup) pickOutput(root *os.Root) (include bool, err error) {
	exists := func(name string) bool { _, err := root.Stat(name); return err == nil }
	if g.provider != providerGitLab {
		if g.output == "" {
			dir := ".github"
			if g.provider == providerGitea {
				if dir = ".gitea"; exists(".forgejo") || g.remote.host == "codeberg.org" {
					dir = ".forgejo"
				}
			}
			g.output = dir + "/workflows/berth-deploy.yml"
		}
		if !workflowFileRE.MatchString(g.output) || strings.HasPrefix(g.output, ".github/") != (g.provider == providerGitHub) {
			return false, errors.New("--output must be a .yml file in the platform's workflows directory")
		}
		return false, nil
	}
	main, err := root.ReadFile(gitlabPipeline)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if g.output == "" {
		if g.output = gitlabPipeline; err == nil && !strings.HasPrefix(string(main), berthFileHeader) {
			g.output = ".gitlab/berth-deploy.yml"
		}
	}
	return g.output != gitlabPipeline && !strings.Contains(string(main), g.output), nil
}

// workflowKind decides how the service is deployed, or why GitHub Actions cannot do it.
func (s setupService) workflowKind() (workflowKind, error) {
	src := s.Source
	switch {
	case src.Type == "database":
		return "", errors.New("this service is a database; choose an application service")
	case src.Type == "image":
		return workflowImage, nil
	case src.RepoURL != "":
		return workflowSource, nil
	case s.Kind == "static":
		return workflowStatic, nil
	case src.Type == "worker":
		return "", errors.New("this Worker's code is edited in the Berth console; use a Git Worker to deploy from a repository")
	}
	return "", fmt.Errorf("services with source %q cannot be deployed from CI", sanitize(src.Type))
}

func (g *ciSetup) pickRepository(svc setupService, kind workflowKind) error {
	explicit := g.repository != ""
	if !explicit {
		g.repository = g.remote.path
	}
	if kind == workflowSource {
		source := parseRemote(svc.Source.RepoURL)
		if explicit && strings.EqualFold(g.repository, source.path) || g.remote.same(source) {
			g.remote = source // origin may be an SSH alias or a mirror
		} else {
			return fmt.Errorf("service %s builds from %s/%s, and this directory's origin is another repository; run the command in a clone of it", sanitize(svc.Name), sanitize(source.host), sanitize(source.path))
		}
	}
	if g.repository == "" {
		return errors.New("this repository has no origin remote; name it with --repository OWNER/NAME")
	}
	if !repositoryPathRE.MatchString(g.repository) {
		return errors.New("the origin remote is not a repository path this command understands; use --repository")
	}
	return nil
}

// pickProvider recognizes the platform by the host, the organization's Git connections, or the
// CI files already there.
func (g *ciSetup) pickProvider(ctx context.Context, svc setupService, top string) error {
	if g.provider == "" {
		g.provider = g.detectProvider(ctx, svc, top)
	}
	if g.provider == "" && stdinTerminal() {
		answer, err := g.ask(ctx, "Is "+g.remote.host+" running github, gitlab or gitea? ")
		if err != nil {
			return err
		}
		g.provider = provider(strings.ToLower(answer))
	}
	switch g.provider {
	case providerGitHub:
		if !githubRepoRE.MatchString(g.repository) {
			return errors.New("a GitHub repository is OWNER/NAME; set --repository")
		}
		// The same name or number on github.com is somebody else's repository, and a trust for it
		// would let them deploy.
		if g.gitHubEnterprise() && !g.useToken {
			return fmt.Errorf("sign-in without a token works only for repositories on github.com, not on %s; add --use-token", sanitize(g.remote.host))
		}
		return nil
	case providerGitLab, providerGitea:
		if g.githubEnv != "" || g.repositoryID != "" {
			return errors.New("--github-environment and --repository-id are for GitHub repositories")
		}
		// The panel's keyless sign-in accepts only GitHub's identity tokens.
		g.useToken = true
		return nil
	}
	return fmt.Errorf("could not tell which platform %s is; set --provider github, gitlab or gitea", sanitize(g.remote.host))
}

func (g *ciSetup) detectProvider(ctx context.Context, svc setupService, top string) provider {
	host := strings.ToLower(g.remote.host)
	switch host {
	case "github.com":
		return providerGitHub
	case "gitlab.com":
		return providerGitLab
	case "gitea.com", "codeberg.org":
		return providerGitea
	}
	var list struct {
		Connections []gitConnection `json:"connections"`
	}
	// Without the right to list connections, the other signs still work.
	if g.get(ctx, "/orgs/"+g.org+"/git/connections", &list) == nil {
		for _, c := range list.Connections {
			p := provider(c.Provider)
			if p != providerGitLab && p != providerGitea {
				continue
			}
			u, err := url.Parse(c.BaseURL)
			if c.ID == svc.Source.GitConnectionID || err == nil && host != "" && strings.EqualFold(u.Hostname(), host) {
				return p
			}
		}
	}
	for _, sign := range []struct {
		text string
		p    provider
	}{{"gitlab", providerGitLab}, {"gitea", providerGitea}, {"forgejo", providerGitea}} {
		if strings.Contains(host, sign.text) {
			return sign.p
		}
	}
	for _, sign := range []struct {
		file string
		p    provider
	}{{gitlabPipeline, providerGitLab}, {".gitea", providerGitea}, {".forgejo", providerGitea}} {
		if _, err := os.Lstat(filepath.Join(top, sign.file)); err == nil {
			return sign.p
		}
	}
	return ""
}

func (g *ciSetup) pickBranch(ctx context.Context, svc setupService, kind workflowKind) error {
	if g.branch == "" && kind == workflowSource {
		g.branch = svc.Source.Branch
	}
	if g.branch == "" {
		if ref, err := git(ctx, "", "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
			g.branch = strings.TrimPrefix(ref, "origin/")
		}
	}
	if g.branch == "" && stdinTerminal() {
		// The current branch may be a feature branch, so it is only a suggestion.
		current, _ := git(ctx, "", "symbolic-ref", "--short", "HEAD")
		var err error
		if g.branch, err = g.askDefault(ctx, "Branch that deploys to production", current); err != nil {
			return err
		}
	}
	if g.branch == "" {
		return errors.New("could not tell which branch deploys; set --branch")
	}
	if !validBranch(g.branch) {
		return fmt.Errorf("branch %q has characters this command does not write into a workflow; set --branch", g.branch)
	}
	return nil
}

func (g *ciSetup) productionEnvironment(ctx context.Context, project string) (string, error) {
	if catalog.ValidID(project) != nil {
		return "", errors.New("API returned an unexpected JSON shape")
	}
	var envs struct {
		Items []struct{ ID, Kind string }
	}
	if err := g.get(ctx, "/orgs/"+g.org+"/projects/"+project+"/environments", &envs); err != nil {
		return "", err
	}
	for _, e := range envs.Items {
		if e.Kind == "production" && catalog.ValidID(e.ID) == nil {
			return e.ID, nil
		}
	}
	return "", errors.New("the project has no production environment")
}

func (g *ciSetup) projectSteps(cwd, dir string) (projectSteps, error) {
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return projectSteps{}, err
	}
	defer root.Close()
	p := detectProject(root, dir)
	if g.test != "" {
		p.test = g.test
	}
	if g.build != "" {
		p.build = g.build
	}
	return p, nil
}

func (g *ciSetup) kindInputs(ctx context.Context, w *workflow, svc setupService, cwd string) error {
	switch {
	case w.kind != workflowStatic && g.staticDir != "":
		return errors.New("--static-dir is for static sites that are uploaded, and this service is not one")
	case w.kind != workflowStatic && g.build != "":
		return errors.New("--build-command is for static sites; other services are built from their Dockerfile or by Berth")
	}
	switch w.kind {
	case workflowStatic:
		w.staticDir = g.staticDir
		if w.staticDir == "" && w.project.build != "" {
			if w.staticDir = w.project.outputGuess; stdinTerminal() && !g.yes {
				var err error
				if w.staticDir, err = g.askDefault(ctx, "Directory the build writes the site to", w.staticDir); err != nil {
					return err
				}
			}
		}
		if w.staticDir == "" {
			return errors.New("set --static-dir to the directory to publish")
		}
		if !validStaticDir(w.staticDir) {
			return errors.New("the directory to publish must be a relative directory below the current one")
		}
		w.staticDir = path.Clean(w.staticDir)
	case workflowImage:
		image, _, _ := strings.Cut(svc.Source.Image, "@")
		repository, tag, ok := cutImageTag(image)
		if !imageRE.MatchString(image) {
			return errors.New("API returned an unexpected image name")
		}
		if name := strings.TrimPrefix(repository, "docker.io/"); !strings.Contains(name, "/") || strings.HasPrefix(name, "library/") {
			return fmt.Errorf("the service runs the public image %s, which your workflow cannot push. Set the service's image to a repository of yours first", image)
		}
		if !ok {
			tag = "latest"
		}
		w.image = repository + ":" + tag
		if _, err := os.Stat(filepath.Join(cwd, "Dockerfile")); err != nil {
			fmt.Fprintln(g.errOut, "Note: there is no Dockerfile in this directory; the workflow needs one to build the image.")
		}
	}
	return nil
}

// trust is the deploy trust the workflow needs, and whether the service already has it.
func (g *ciSetup) trust(ctx context.Context, base, env string, kind workflowKind, svc setupService) (setupTrust, bool, error) {
	var trusts struct{ Items []setupTrust }
	if err := g.get(ctx, base+"/deploy-trusts", &trusts); err != nil {
		if responseStatus(err) != http.StatusNotFound {
			return setupTrust{}, false, err
		}
		// Image deployments by digest arrived in the same panel release.
		if kind == workflowImage {
			return setupTrust{}, false, errors.New("this panel is too old to deploy an image by digest; upgrade it first. Nothing was changed")
		}
		if !g.useToken {
			return setupTrust{}, false, errors.New("this panel is too old for sign-in without a token; upgrade it, or use --use-token. Nothing was changed")
		}
	}
	if g.useToken {
		return setupTrust{}, false, nil
	}
	id, err := g.githubRepositoryID(ctx, svc)
	if err != nil {
		return setupTrust{}, false, err
	}
	t := setupTrust{EnvironmentID: env, RepositoryID: id, Repository: g.repository, Ref: "refs/heads/" + g.branch, GitHubEnvironment: g.githubEnv}
	for _, have := range trusts.Items {
		have.Repository = t.Repository // a label only
		if have == t {
			return t, true, nil
		}
	}
	return t, false, nil
}

// githubRepositoryID asks, in this order: the user, the service, the panel's GitHub App, and
// GitHub's public API, which knows only public repositories.
func (g *ciSetup) githubRepositoryID(ctx context.Context, svc setupService) (string, error) {
	if g.repositoryID != "" {
		return g.repositoryID, nil
	}
	if svc.Source.GitHubRepoID > 0 {
		return strconv.FormatInt(svc.Source.GitHubRepoID, 10), nil
	}
	var repos struct {
		Items []struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		}
	}
	// No App, or no right to list its repositories, is not a failure.
	if err := g.get(ctx, "/orgs/"+g.org+"/github/repos", &repos); ctx.Err() != nil {
		return "", err
	}
	for _, r := range repos.Items {
		if strings.EqualFold(r.FullName, g.repository) && r.ID > 0 {
			return strconv.FormatInt(r.ID, 10), nil
		}
	}
	if g.remote.alias() {
		// Only the user's SSH configuration knows whether this is github.com.
		return "", fmt.Errorf("the origin remote uses the SSH alias %s, so this command cannot tell whether %s is on github.com. If it is, add --repository-id with the output of: gh api --hostname github.com repos/%s --jq .id", sanitize(g.remote.host), g.repository, g.repository)
	}
	if id := publicRepositoryID(ctx, g.repository); id > 0 {
		return strconv.FormatInt(id, 10), nil
	}
	return "", fmt.Errorf("could not find the numeric ID of %s, which is normal for a private repository. Add --repository-id with the output of: gh api repos/%s --jq .id", g.repository, g.repository)
}

func publicRepositoryID(ctx context.Context, repository string) int64 {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+"/repos/"+repository, nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "berth-cli")
	res, err := (&http.Client{Transport: sharedHTTPTransport}).Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	var repo struct {
		ID int64 `json:"id"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&repo) != nil {
		return 0
	}
	return repo.ID
}

// candidate is one service this directory could deploy.
type candidate struct {
	org, label string
	svc        setupService
}

// findService uses the given or linked service, else the one that builds from this repository.
// It asks only when that leaves none or several.
func (g *ciSetup) findService(ctx context.Context, dir string) (setupService, error) {
	if g.org != "" {
		if err := catalog.ValidID(g.org); err != nil {
			return setupService{}, fmt.Errorf("--org: %w", err)
		}
	}
	if g.service != "" {
		if err := catalog.ValidID(g.service); err != nil {
			return setupService{}, fmt.Errorf("--service: %w", err)
		}
		if g.org == "" {
			return setupService{}, errors.New("--service needs --org too")
		}
		var svc setupService
		err := g.get(ctx, "/orgs/"+g.org+"/services/"+g.service, &svc)
		return svc, err
	}
	all, err := g.services(ctx)
	if err != nil {
		return setupService{}, err
	}
	want := g.remote
	if g.repository != "" {
		want.path = g.repository
	}
	var same, inDir, manual []candidate
	for _, c := range all {
		kind, err := c.svc.workflowKind()
		switch {
		case err != nil:
		case kind != workflowSource:
			manual = append(manual, c)
		case want.same(parseRemote(c.svc.Source.RepoURL)), g.repository != "" && strings.EqualFold(want.path, parseRemote(c.svc.Source.RepoURL).path):
			same = append(same, c)
			if path.Clean("./"+strings.Trim(c.svc.Source.Subdir, "/")) == dir {
				inDir = append(inDir, c)
			}
		}
	}
	list, why := same, "Several services build from this repository:"
	switch {
	case len(same) == 1:
		return g.use(same[0]), nil
	case len(inDir) == 1:
		return g.use(inDir[0]), nil
	case len(same) == 0:
		// Uploaded sites and image services do not say which repository they belong to.
		list, why = manual, "No service builds from this repository. Which one does it belong to?"
	}
	if len(list) == 0 {
		return setupService{}, errors.New("no service belongs to this repository yet; create one in the panel first")
	}
	fmt.Fprintln(g.errOut, why)
	for i, c := range list {
		fmt.Fprintf(g.errOut, "%3d  %s (%s)\n", i+1, sanitizeCell(c.label), sanitizeCell(c.svc.ID))
	}
	if !stdinTerminal() {
		return setupService{}, errors.New("choose one with --org and --service")
	}
	for {
		answer, err := g.ask(ctx, "Number: ")
		if err != nil {
			return setupService{}, err
		}
		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(list) {
			return g.use(list[n-1]), nil
		}
	}
}

func (g *ciSetup) use(c candidate) setupService {
	g.org, g.service = c.org, c.svc.ID
	return c.svc
}

// services lists what the user can see, in every organization unless one was given.
func (g *ciSetup) services(ctx context.Context) ([]candidate, error) {
	type item struct{ ID, Name string }
	var orgs []item
	if g.org != "" {
		orgs = []item{{ID: g.org}}
	} else {
		var me struct{ Orgs []struct{ Org item } }
		if err := g.get(ctx, "/me", &me); err != nil {
			return nil, err
		}
		for _, o := range me.Orgs {
			orgs = append(orgs, o.Org)
		}
	}
	type place struct{ org, project item }
	var places []place
	for _, o := range orgs {
		if catalog.ValidID(o.ID) != nil {
			return nil, errors.New("API returned an unexpected JSON shape")
		}
		var projects struct{ Items []item }
		if err := g.get(ctx, "/orgs/"+o.ID+"/projects", &projects); err != nil {
			return nil, err
		}
		for _, p := range projects.Items {
			if catalog.ValidID(p.ID) != nil {
				return nil, errors.New("API returned an unexpected JSON shape")
			}
			places = append(places, place{o, p})
		}
	}
	found := make([][]candidate, len(places))
	eg, ectx := errgroup.WithContext(ctx)
	eg.SetLimit(6)
	for i, pl := range places {
		eg.Go(func() error {
			var list struct{ Items []setupService }
			if err := g.get(ectx, "/orgs/"+pl.org.ID+"/projects/"+pl.project.ID+"/services", &list); err != nil {
				return err
			}
			for _, svc := range list.Items {
				if catalog.ValidID(svc.ID) != nil {
					return errors.New("API returned an unexpected JSON shape")
				}
				label := pl.project.Name + " / " + svc.Name
				if len(orgs) > 1 {
					label = pl.org.Name + " / " + label
				}
				found[i] = append(found[i], candidate{org: pl.org.ID, label: label, svc: svc})
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(found...), nil
}

func (g *ciSetup) say(format string, a ...any) {
	fmt.Fprintln(g.errOut, sanitize(fmt.Sprintf(format, a...)))
}

func (g *ciSetup) ask(ctx context.Context, prompt string) (string, error) {
	fmt.Fprint(g.errOut, sanitize(prompt))
	answer, err := g.in.next(ctx)
	if err != nil && (answer == "" || ctx.Err() != nil) {
		fmt.Fprintln(g.errOut)
		return "", errors.New("no answer; nothing was changed")
	}
	return strings.TrimSpace(answer), nil
}

func (g *ciSetup) askDefault(ctx context.Context, prompt, def string) (string, error) {
	if def != "" {
		prompt += " [" + def + "]"
	}
	answer, err := g.ask(ctx, prompt+": ")
	if answer == "" {
		answer = def
	}
	return answer, err
}

func (g *ciSetup) get(ctx context.Context, path string, dst any) error {
	b, err := callRaw(ctx, g.s, g.panel, g.h, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, dst) != nil {
		return errors.New("API returned an unexpected JSON shape")
	}
	return nil
}

func (g *ciSetup) write(ctx context.Context, method, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_, err = callRaw(ctx, g.s, g.panel, g.h, method, path, b)
	return err
}

// writeWorkflow replaces name in one step. root keeps a symlinked .github inside the repository.
func writeWorkflow(root *os.Root, name, content string) error {
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	tmp := name + "." + rand.Text() + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.WriteString(content)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// git runs one read-only git command and returns its trimmed output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	b, err := cmd.Output()
	return strings.TrimSpace(string(b)), err
}

// repositoryRoot returns the top of the git repository and cwd's slash path below it.
func repositoryRoot(ctx context.Context, cwd string) (top, dir string, err error) {
	prefix, err := git(ctx, cwd, "rev-parse", "--show-prefix")
	if errors.Is(err, exec.ErrNotFound) {
		return "", "", errors.New("git is not installed or not in PATH")
	}
	if err != nil {
		return "", "", errors.New("run this in a clone of the GitHub repository")
	}
	if top, err = git(ctx, cwd, "rev-parse", "--show-toplevel"); err != nil || top == "" {
		return "", "", errors.New("run this in a clone of the GitHub repository")
	}
	if dir = path.Clean(prefix); dir != "." && !workflowPathRE.MatchString(dir) {
		return "", "", fmt.Errorf("directory %q has characters this command does not write into a workflow", dir)
	}
	return top, dir, nil
}

// parseRemote reads an https, ssh or user@host:path remote; the zero value means neither.
func parseRemote(remote string) gitRemote {
	var r gitRemote
	if u, err := url.Parse(remote); err == nil && u.Host != "" {
		r = gitRemote{u.Hostname(), u.Path}
	} else if m := scpRemoteRE.FindStringSubmatch(remote); m != nil {
		r = gitRemote{m[1], m[2]}
	}
	// The hosts for SSH over port 443.
	switch strings.ToLower(r.host) {
	case "ssh.github.com":
		r.host = "github.com"
	case "altssh.gitlab.com":
		r.host = "gitlab.com"
	}
	r.path = strings.TrimSuffix(strings.Trim(r.path, "/"), ".git")
	if r.path == "" {
		return gitRemote{}
	}
	return r
}
