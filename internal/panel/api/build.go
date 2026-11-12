package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

var (
	runnerLabelRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	// A repository path only: no tag, no digest (deployments pin @sha256 themselves).
	imageRepoRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::[0-9]{1,5})?(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)+$`)
)

const (
	defaultBuildWorkflow   = ".github/workflows/berth-build.yml"
	defaultBuildTimeoutMin = 60
)

// normalizeBuild validates the build executor and the production deploy mode (after the source
// was normalized). Only Git services connected through the GitHub App may build on Actions:
// dispatch and the OIDC binding both need the repository id.
func normalizeBuild(s *core.Service) error {
	switch s.ProductionDeploy {
	case "", core.ProductionDeployAuto:
		s.ProductionDeploy = core.ProductionDeployAuto
	case core.ProductionDeployManual:
	default:
		return invalid("production_deploy", "production_deploy must be auto or manual")
	}
	switch s.Build.Executor {
	case "", core.BuildExecutorBerth:
		s.Build = core.Build{}
		return nil
	case core.BuildExecutorActions:
	default:
		return invalid("build.executor", "build.executor must be berth or github_actions")
	}
	if s.Source.Type != core.SourceGit || s.Source.GitHubRepoID == 0 {
		return invalid("build.executor", "GitHub Actions builds need a Git service connected through the GitHub App")
	}
	a := s.Build.Actions
	if a == nil {
		a = &core.ActionsBuild{}
	}
	c := *a
	c.RunsOn.Labels = append([]string(nil), a.RunsOn.Labels...)
	switch c.Trigger {
	case "", core.ActionsTriggerDispatch:
		c.Trigger = core.ActionsTriggerDispatch
	case core.ActionsTriggerExternal:
		return invalid("build.actions.trigger", "the external trigger is not available yet; use dispatch")
	default:
		return invalid("build.actions.trigger", "build.actions.trigger must be dispatch")
	}
	if c.Workflow == "" {
		c.Workflow = defaultBuildWorkflow
	}
	if !validRelPath(c.Workflow) || path.Dir(c.Workflow) != ".github/workflows" ||
		!(strings.HasSuffix(c.Workflow, ".yml") || strings.HasSuffix(c.Workflow, ".yaml")) {
		return invalid("build.actions.workflow", "workflow must be a .yml file in .github/workflows")
	}
	if len(c.RunsOn.Labels) == 0 && c.RunsOn.Group == "" {
		c.RunsOn.Labels = []string{"ubuntu-latest"}
	}
	if len(c.RunsOn.Labels) > 10 {
		return invalid("build.actions.runs_on", "at most 10 runner labels")
	}
	for _, l := range c.RunsOn.Labels {
		if !runnerLabelRe.MatchString(l) {
			return invalid("build.actions.runs_on", "runner labels are letters, digits, '.', '_' or '-' (at most 64)")
		}
	}
	if c.RunsOn.Group != "" && !runnerLabelRe.MatchString(c.RunsOn.Group) {
		return invalid("build.actions.runs_on", "the runner group name is letters, digits, '.', '_' or '-' (at most 64)")
	}
	if c.ImageRepository == "" {
		c.ImageRepository = defaultImageRepo(s.Source.RepoURL, s.Slug)
	}
	if len(c.ImageRepository) > 255 || !imageRepoRe.MatchString(c.ImageRepository) || !strings.HasPrefix(c.ImageRepository, "ghcr.io/") {
		return invalid("build.actions.image_repository", "image_repository must be a lowercase ghcr.io repository path without tag or digest (v1 publishes to GHCR)")
	}
	if c.TimeoutMinutes == 0 {
		c.TimeoutMinutes = defaultBuildTimeoutMin
	}
	if c.TimeoutMinutes < 5 || c.TimeoutMinutes > 360 {
		return invalid("build.actions.timeout_minutes", "timeout_minutes must be between 5 and 360")
	}
	if c.AllowForkOnSelfHosted && c.RunsOn.KnownHosted() {
		c.AllowForkOnSelfHosted = false // only meaningful on self-hosted runners
	}
	s.Build = core.Build{Executor: core.BuildExecutorActions, Actions: &c}
	return nil
}

// defaultImageRepo is ghcr.io/<owner>/<repo>/<service slug>, lowercase (GHCR's rule), or ""
// when the repository URL is not a GitHub one.
func defaultImageRepo(repoURL, slug string) string {
	u, err := url.Parse(repoURL)
	if err != nil || !strings.EqualFold(u.Host, "github.com") {
		return ""
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(parts) != 2 || slug == "" {
		return ""
	}
	return strings.ToLower("ghcr.io/" + parts[0] + "/" + parts[1] + "/" + slug)
}

// checkBuildChange enforces what normalizeBuild cannot see: the registry credential belongs to
// the org, and only owners choose where builds run (a runner selection decides whose machine
// runs repository code).
func (s *server) checkBuildChange(ctx context.Context, os store.OrgStore, cur, next *core.Service, role core.Role) error {
	credentialChanged := next.Source.RegistryCredentialID != ""
	if cur != nil {
		credentialChanged = cur.Source.RegistryCredentialID != next.Source.RegistryCredentialID
	}
	if credentialChanged && role != core.RoleOwner {
		return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change image pull credentials", Field: "source.registry_credential_id"}
	}
	if next.Source.RegistryCredentialID != "" {
		cred, err := os.RegistryCredential(ctx, next.Source.RegistryCredentialID)
		if err != nil {
			return err
		}
		host, ok := core.ImageRegistryHost(next.Source.Image) // Docker Hub when the first part is no host
		if !ok || !strings.EqualFold(host, cred.Server) {
			return invalid("source.registry_credential_id", "the image registry does not match the pull credential")
		}
	}
	if cur != nil && sameBuild(cur.Build, next.Build) {
		return nil
	}
	if cur == nil && !next.Build.Remote() {
		return nil
	}
	if role != core.RoleOwner {
		return &Error{Status: http.StatusForbidden, Code: codeForbidden, Message: "only owners can change where a service is built", Field: "build"}
	}
	if next.Build.Remote() && next.Build.Actions.RegistryCredentialID != "" {
		if _, err := os.RegistryCredential(ctx, next.Build.Actions.RegistryCredentialID); err != nil {
			return invalid("build.actions.registry_credential_id", "unknown registry credential")
		}
	}
	return nil
}

func sameBuild(a, b core.Build) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
