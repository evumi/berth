// Package remotebuild coordinates trusted Actions builds. A Manager must be shared by all
// callers in a panel process; the store currently has a status CAS, not a revision CAS.
package remotebuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploymentvars"
	"github.com/evumi/berth/internal/panel/ghoidc"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

type GitHub interface {
	FindRepo(context.Context, store.OrgStore, int64) (*github.Repo, error)
	GetRepository(context.Context, int64, int64) (*github.ActionsRepository, error)
	DispatchWorkflow(context.Context, int64, int64, string, string, map[string]string) (*github.WorkflowDispatchResult, error)
	GetWorkflowRun(context.Context, int64, int64, int64) (*github.WorkflowRun, error)
	FindWorkflowRun(context.Context, int64, int64, string, string) (*github.WorkflowRun, error)
	CancelWorkflowRun(context.Context, int64, int64, int64) error
}
type BranchHeads interface {
	BranchHead(context.Context, store.OrgStore, *core.Service) (string, error)
}
type Verifier interface {
	Verify(context.Context, string, string) (*ghoidc.Claims, error)
}
type Config struct {
	Store               store.Store
	GitHub              GitHub
	Branches            BranchHeads
	Verifier            Verifier
	PanelURL            string
	Audience            string
	AllowedReusableRefs []string
	// ClientIP resolves the caller address for callback rate limiting (nil: r.RemoteAddr).
	ClientIP func(*http.Request) string
	Now      func() time.Time
	// Wake asks the orchestrator to reconcile persisted state. It must not block.
	Wake         func()
	PollInterval time.Duration
}
type Manager struct {
	cfg     Config
	trusted map[string]bool
	locks   [256]sync.Mutex
	creates sync.Mutex
}

var shaRE = regexp.MustCompile(`^[a-f0-9]{40}$`)
var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var imageRE = regexp.MustCompile(`^ghcr\.io/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)+$`)
var labelRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
var workflowRE = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9._-]+\.ya?ml$`)

func New(c Config) (*Manager, error) {
	u, e := url.Parse(c.PanelURL)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || c.Audience == "" || len(c.AllowedReusableRefs) == 0 || c.Store == nil || c.GitHub == nil || c.Verifier == nil {
		return nil, fmt.Errorf("remote builds require HTTPS panel URL, audience, trusted workflows, store, GitHub and OIDC verifier: %w", core.ErrInvalid)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.PollInterval <= 0 {
		c.PollInterval = time.Minute
	}
	c.PanelURL = strings.TrimRight(c.PanelURL, "/")
	m := &Manager{cfg: c, trusted: map[string]bool{}}
	for _, ref := range c.AllowedReusableRefs {
		if !strings.Contains(ref, "/.github/workflows/") || !strings.Contains(ref, "@") {
			return nil, fmt.Errorf("invalid reusable workflow ref: %w", core.ErrInvalid)
		}
		m.trusted[ref] = true
	}
	return m, nil
}

// Striped locks bound memory even when the public callback receives arbitrary IDs.
func (m *Manager) lock(id string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	l := &m.locks[h.Sum32()%uint32(len(m.locks))]
	l.Lock()
	return l.Unlock
}
func (m *Manager) wake() {
	if m.cfg.Wake != nil {
		m.cfg.Wake()
	}
}

func (m *Manager) Ensure(ctx context.Context, os store.OrgStore, dep *core.Deployment, svc *core.Service, env *core.Environment, platform string) (*core.RemoteBuild, error) {
	if dep == nil || svc == nil || env == nil {
		return nil, core.ErrInvalid
	}
	m.creates.Lock()
	defer m.creates.Unlock()
	if b, e := os.RemoteBuildForDeployment(ctx, dep.ID); e == nil {
		return m.Poll(ctx, os, b.ID)
	} else if !errors.Is(e, core.ErrNotFound) {
		return nil, e
	}
	// Reload all authority through the scoped store; caller objects are only identities.
	d, e := os.Deployment(ctx, dep.ID)
	if e != nil {
		return nil, e
	}
	s, e := os.Service(ctx, svc.ID)
	if e != nil {
		return nil, e
	}
	v, e := os.Environment(ctx, env.ID)
	if e != nil {
		return nil, e
	}
	if d.ServiceID != s.ID || d.EnvironmentID != v.ID || s.ProjectID != v.ProjectID || d.Status.Terminal() || !s.Build.Remote() || s.Source.Type != core.SourceGit || s.Source.GitHubRepoID <= 0 || d.Image != "" || d.RollbackOf != "" {
		return nil, core.ErrConflict
	}
	a := s.Build.Actions
	if a.Trigger != "" && a.Trigger != core.ActionsTriggerDispatch {
		return nil, fmt.Errorf("external builds are not supported: %w", core.ErrInvalid)
	}
	if !workflowRE.MatchString(a.Workflow) {
		return nil, core.ErrInvalid
	}
	if v.Status == core.EnvPending || v.Status.RemovesData() {
		return nil, core.ErrConflict
	}
	fork := v.Kind == core.EnvPreview && v.FromFork
	if fork && !a.AllowForkOnSelfHosted && !a.RunsOn.KnownHosted() {
		return nil, fmt.Errorf("fork_build_on_self_hosted_disabled: %w", core.ErrInvalid)
	}
	sha := d.CommitSHA
	if sha == "" && v.Kind == core.EnvPreview && (v.PRRepoID == 0 || v.PRRepoID == s.Source.GitHubRepoID) {
		sha = v.HeadSHA
		if !shaRE.MatchString(sha) {
			return nil, core.ErrConflict
		}
	}
	if sha == "" {
		if m.cfg.Branches == nil {
			return nil, fmt.Errorf("branch resolver required: %w", core.ErrInvalid)
		}
		sha, e = m.cfg.Branches.BranchHead(ctx, os, s)
		if e != nil {
			return nil, e
		}
	}
	if !shaRE.MatchString(sha) {
		return nil, core.ErrInvalid
	}
	if fork && (v.PRRepoID == 0 || v.PRRepoID == s.Source.GitHubRepoID) && sha != v.HeadSHA {
		return nil, core.ErrConflict
	}
	repo, e := m.cfg.GitHub.FindRepo(ctx, os, s.Source.GitHubRepoID)
	if e != nil {
		return nil, e
	}
	if repo == nil || repo.ID != s.Source.GitHubRepoID || repo.InstallationID <= 0 {
		return nil, core.ErrInvalid
	}
	meta, e := m.cfg.GitHub.GetRepository(ctx, repo.InstallationID, repo.ID)
	if e != nil {
		return nil, e
	}
	if meta == nil || meta.ID != repo.ID || meta.Owner.ID <= 0 || !github.ValidRepoName(meta.FullName) || meta.DefaultBranch == "" {
		return nil, core.ErrInvalid
	}
	mins := a.TimeoutMinutes
	if mins == 0 {
		mins = 60
	}
	if mins < 5 || mins > 360 {
		return nil, core.ErrInvalid
	}
	image := a.ImageRepository
	if image == "" {
		image = "ghcr.io/" + strings.ToLower(meta.FullName) + "/" + s.Slug
	}
	if !imageRE.MatchString(image) {
		return nil, core.ErrInvalid
	}
	now := m.cfg.Now()
	b := &core.RemoteBuild{ID: ids.New("rb"), OrgID: d.OrgID, DeploymentID: d.ID, ServiceID: s.ID, EnvironmentID: v.ID, Trigger: core.ActionsTriggerDispatch, RepoID: repo.ID, OwnerID: meta.Owner.ID, InstallationID: repo.InstallationID, Repo: meta.FullName, WorkflowPath: a.Workflow, DispatchRef: meta.DefaultBranch, SourceSHA: sha, PRNumber: v.PRNumber, HeadSHA: v.HeadSHA, Fork: fork, ImageRepo: image, Status: core.RemoteDispatching, DeadlineAt: now.Add(time.Duration(mins) * time.Minute), CreatedAt: now}
	// OIDC identifies the isolated publish job, not the selected build runner.
	b.RunnerEnv = "github-hosted"
	metadataDeployment := *d
	metadataDeployment.CommitSHA = sha
	buildEnv, e := deploymentvars.Resolve(ctx, os, &metadataDeployment, s, v)
	if e != nil {
		return nil, e
	}
	inputs, e := m.inputs(b, s, v, platform, buildEnv)
	if e != nil {
		return nil, e
	}
	e = m.cfg.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(d.OrgID)
		fresh, e := tos.Deployment(ctx, d.ID)
		if e != nil {
			return e
		}
		if fresh.Status.Terminal() || (fresh.CommitSHA != "" && fresh.CommitSHA != sha) {
			return core.ErrConflict
		}
		if e = m.allowed(ctx, tos, b); e != nil {
			return e
		}
		if e = tos.SetDeploymentImage(ctx, d.ID, "", sha, d.CommitMessage); e != nil {
			return e
		}
		return tos.CreateRemoteBuild(ctx, b)
	})
	if e != nil {
		return nil, e
	}
	// Only the creator may dispatch. An existing intent is ambiguous after a crash.
	result, e := m.cfg.GitHub.DispatchWorkflow(ctx, b.InstallationID, b.RepoID, b.WorkflowPath, b.DispatchRef, inputs)
	if e != nil {
		var ambiguous *github.DispatchAmbiguousError
		var api *github.APIError
		if !errors.As(e, &ambiguous) && errors.As(e, &api) && (api.Status == 403 || api.Status == 404 || api.Status == 422) {
			return m.change(ctx, os, b.ID, func(_ store.OrgStore, x *core.RemoteBuild) error {
				if x.Status.Waiting() {
					x.Status = core.RemoteFailed
					x.Error = fmt.Sprintf("workflow dispatch rejected (HTTP %d)", api.Status)
				}
				return nil
			})
		}
		return m.Poll(ctx, os, b.ID)
	}
	if result == nil || result.WorkflowRunID <= 0 {
		return m.Poll(ctx, os, b.ID)
	}
	updated, err := m.change(ctx, os, b.ID, func(_ store.OrgStore, x *core.RemoteBuild) error {
		if x.RunID == 0 {
			x.RunID = result.WorkflowRunID
			x.RunURL = result.HTMLURL
			x.RunAttempt = 1
			if x.Status.Waiting() {
				x.Status = core.RemoteQueued
			}
		}
		return nil
	})
	if err == nil && updated.Status.Terminal() && updated.Status != core.RemoteConsumed {
		_ = m.cfg.GitHub.CancelWorkflowRun(ctx, updated.InstallationID, updated.RepoID, updated.RunID)
	}
	return updated, err
}

func (m *Manager) inputs(b *core.RemoteBuild, s *core.Service, v *core.Environment, platform string, buildEnv map[string]string) (map[string]string, error) {
	r := s.Build.Actions.RunsOn
	if len(r.Labels) == 0 && r.Group == "" {
		r.Labels = []string{"ubuntu-latest"}
	}
	if len(r.Labels) > 10 {
		return nil, core.ErrInvalid
	}
	for _, l := range r.Labels {
		if !labelRE.MatchString(l) {
			return nil, core.ErrInvalid
		}
	}
	if r.Group != "" && !labelRE.MatchString(r.Group) {
		return nil, core.ErrInvalid
	}
	var runs any = r.Labels
	if r.Group != "" {
		runs = r
	} else if len(r.Labels) == 1 {
		runs = r.Labels[0]
	}

	if platform == "" {
		platform = "linux/amd64"
	}
	if platform != "linux/amd64" && platform != "linux/arm64" {
		return nil, core.ErrInvalid
	}
	cache := "write"
	if v.Kind == core.EnvPreview {
		cache = "none"
	}
	timeout := s.Build.Actions.TimeoutMinutes
	if timeout == 0 {
		timeout = 60
	}
	config, err := json.Marshal(map[string]any{"build_env": buildEnv, "timeout_minutes": timeout, "sha": b.SourceSHA, "context": s.Source.Subdir, "dockerfile": s.Source.DockerfilePath, "builder": "auto", "railpack_version": "v0.43.0", "image": b.ImageRepo, "runs_on": runs, "berth_url": m.cfg.PanelURL, "audience": m.cfg.Audience, "cache": cache, "platform": platform, "preview": v.Kind == core.EnvPreview})
	if err != nil {
		return nil, err
	}
	return map[string]string{"berth_build_id": b.ID, "config": string(config)}, nil
}

// change always rereads inside the transaction, including when status has not changed.
func (m *Manager) change(ctx context.Context, os store.OrgStore, id string, fn func(store.OrgStore, *core.RemoteBuild) error) (*core.RemoteBuild, error) {
	unlock := m.lock(id)
	defer unlock()
	old, e := os.RemoteBuild(ctx, id)
	if e != nil {
		return nil, e
	}
	var out *core.RemoteBuild
	changed := false
	e = m.cfg.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(old.OrgID)
		b, e := tos.RemoteBuild(ctx, id)
		if e != nil {
			return e
		}
		before := *b
		from := b.Status
		if e = fn(tos, b); e != nil {
			return e
		}
		changed = before != *b
		if !changed {
			out = b
			return nil
		}
		if e = tos.UpdateRemoteBuild(ctx, b, from); e != nil {
			return e
		}
		out = b
		return nil
	})
	if e == nil && changed {
		m.wake()
	}
	return out, e
}

// allowed is evaluated in the same transaction as result acceptance.
func (m *Manager) allowed(ctx context.Context, os store.OrgStore, b *core.RemoteBuild) error {
	d, e := os.Deployment(ctx, b.DeploymentID)
	if e != nil {
		return e
	}
	if d.ServiceID != b.ServiceID || d.EnvironmentID != b.EnvironmentID || d.Status == core.DeployCancelled || d.Status == core.DeploySuperseded || d.Status == core.DeployFailed || d.Status == core.DeployRolledBack {
		return core.ErrConflict
	}
	if d.CommitSHA != "" && d.CommitSHA != b.SourceSHA {
		return core.ErrConflict
	}
	latest, e := os.Deployments(ctx, b.ServiceID, b.EnvironmentID, 1)
	if e != nil {
		return e
	}
	if len(latest) > 0 && latest[0].ID != d.ID && !latest[0].CreatedAt.Before(d.CreatedAt) {
		return core.ErrConflict
	}
	v, e := os.Environment(ctx, b.EnvironmentID)
	if e != nil {
		return e
	}
	if v.Status == core.EnvPending || v.Status.RemovesData() {
		return core.ErrConflict
	}
	if v.Kind == core.EnvPreview && (v.PRRepoID == 0 || v.PRRepoID == b.RepoID) && v.HeadSHA != b.SourceSHA {
		return core.ErrConflict
	}
	if b.Fork && (!v.FromFork || ((v.PRRepoID == 0 || v.PRRepoID == b.RepoID) && v.HeadSHA != b.HeadSHA)) {
		return core.ErrConflict
	}
	return nil
}

func (m *Manager) Poll(ctx context.Context, os store.OrgStore, id string) (*core.RemoteBuild, error) {
	b, e := os.RemoteBuild(ctx, id)
	if e != nil {
		return nil, e
	}
	if b.Status.Terminal() {
		return b, nil
	}
	d, e := os.Deployment(ctx, b.DeploymentID)
	if e != nil {
		return nil, e
	}
	allowedErr := m.allowed(ctx, os, b)
	if allowedErr != nil && !errors.Is(allowedErr, core.ErrConflict) && !errors.Is(allowedErr, core.ErrNotFound) {
		return nil, allowedErr
	}
	if d.Status.Terminal() || allowedErr != nil {
		status := core.RemoteCancelled
		if d.Status == core.DeploySuperseded {
			status = core.RemoteSuperseded
		}
		if d.Status == core.DeployLive && b.Status == core.RemoteReady {
			return m.Consume(ctx, os, id)
		}
		if e = m.Cancel(ctx, os, id, status); e != nil {
			return nil, e
		}
		return os.RemoteBuild(ctx, id)
	}
	if b.Status == core.RemoteReady {
		return b, nil
	}
	if !m.cfg.Now().Before(b.DeadlineAt) {
		if e = m.Cancel(ctx, os, id, core.RemoteTimedOut); e != nil {
			return nil, e
		}
		return os.RemoteBuild(ctx, id)
	}
	var run *github.WorkflowRun
	if b.RunID == 0 {
		run, e = m.cfg.GitHub.FindWorkflowRun(ctx, b.InstallationID, b.RepoID, b.WorkflowPath, b.ID)
	} else {
		run, e = m.cfg.GitHub.GetWorkflowRun(ctx, b.InstallationID, b.RepoID, b.RunID)
	}
	if errors.Is(e, github.ErrWorkflowRunNotFound) {
		return b, nil
	}
	if e != nil {
		return nil, e
	}
	if run == nil || run.ID <= 0 || run.Repository.ID != b.RepoID || run.Event != "workflow_dispatch" || strings.Split(run.Path, "@")[0] != b.WorkflowPath || run.DisplayTitle != "berth "+b.ID || run.RunAttempt < 1 {
		return nil, fmt.Errorf("workflow run binding mismatch: %w", core.ErrConflict)
	}
	return m.change(ctx, os, id, func(_ store.OrgStore, x *core.RemoteBuild) error {
		if !x.Status.Waiting() {
			return nil
		}
		if x.RunID != 0 && x.RunID != run.ID {
			return core.ErrConflict
		}
		if run.RunAttempt < x.RunAttempt {
			return nil
		}
		x.RunID = run.ID
		x.RunAttempt = run.RunAttempt
		x.RunURL = run.HTMLURL
		switch run.Status {
		case "in_progress":
			x.Status = core.RemoteInProgress
		case "completed":
			if run.Conclusion != "success" {
				x.Status = core.RemoteFailed
				x.Error = "GitHub workflow did not succeed"
				if run.Conclusion == "cancelled" {
					x.Status = core.RemoteCancelled
				}
			}
		default:
			x.Status = core.RemoteQueued
		}
		return nil
	})
}
func (m *Manager) Cancel(ctx context.Context, os store.OrgStore, id string, status core.RemoteBuildStatus) error {
	if status != core.RemoteCancelled && status != core.RemoteSuperseded && status != core.RemoteTimedOut {
		return core.ErrInvalid
	}
	b, e := m.change(ctx, os, id, func(_ store.OrgStore, x *core.RemoteBuild) error {
		if !x.Status.Terminal() && !(status == core.RemoteTimedOut && x.Status == core.RemoteReady) {
			x.Status = status
		}
		return nil
	})
	if e != nil {
		return e
	}
	if b.RunID != 0 && b.Status != core.RemoteConsumed && b.Status != core.RemoteReady {
		_ = m.cfg.GitHub.CancelWorkflowRun(ctx, b.InstallationID, b.RepoID, b.RunID)
	}
	return nil
}

// Consume records that the orchestrator has durably handed the artifact to deployment.
func (m *Manager) Consume(ctx context.Context, os store.OrgStore, id string) (*core.RemoteBuild, error) {
	return m.change(ctx, os, id, func(tos store.OrgStore, b *core.RemoteBuild) error {
		if b.Status == core.RemoteConsumed {
			return m.allowed(ctx, tos, b)
		}
		if b.Status != core.RemoteReady {
			return core.ErrConflict
		}
		if e := m.allowed(ctx, tos, b); e != nil {
			return e
		}
		b.Status = core.RemoteConsumed
		return nil
	})
}

// Run restores open builds immediately and periodically. Errors leave persisted intent for
// the next tick; callers may also Poll when a workflow_run webhook arrives.
func (m *Manager) Run(ctx context.Context) {
	tick := time.NewTicker(m.cfg.PollInterval)
	defer tick.Stop()
	for {
		if rows, e := m.cfg.Store.System().OpenRemoteBuilds(ctx); e == nil {
			for _, row := range rows {
				if ctx.Err() != nil {
					return
				}
				_, _ = m.Poll(ctx, m.cfg.Store.Org(row[0]), row[1])
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// WorkflowRun reconciles a verified webhook using the installation-derived org.
func (m *Manager) WorkflowRun(ctx context.Context, orgID string, repoID, runID int64) error {
	os := m.cfg.Store.Org(orgID)
	b, err := os.RemoteBuildByRun(ctx, repoID, runID)
	if err != nil {
		return err
	}
	_, err = m.Poll(ctx, os, b.ID)
	return err
}
