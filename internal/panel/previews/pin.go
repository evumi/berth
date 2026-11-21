package previews

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Rule 7 at queue time: every deployment of a preview environment names what it runs. Services
// of the pull request's repository build the environment's approved head commit, read when the
// deployment is queued; the orchestrator never reads the environment's head at build time (a
// fork push may have replaced it with an unapproved commit by then).

// BranchHeads resolves the head commit of a service's branch (github.GitTokens).
type BranchHeads interface {
	BranchHead(ctx context.Context, os store.OrgStore, svc *core.Service) (string, error)
}

// ErrNoApprovedCommit: a preview of the pull request's repository has no commit to deploy.
var ErrNoApprovedCommit = errors.New("the preview environment has no approved commit to deploy")

// PRRepo is the repository whose pull request env previews (zero: not known).
func PRRepo(ctx context.Context, os store.OrgStore, env *core.Environment) core.RepoRef {
	if env.PRRepoID != 0 {
		return env.PRRepo()
	}
	if l, err := os.PreviewLink(ctx, env.ID); err == nil {
		return core.RepoRef{Connection: l.ConnectionID, ID: l.RepoID}
	}
	return core.RepoRef{}
}

// OfPR reports whether svc builds from the pull request's repository. Without a known
// repository (previews not made from a GitHub pull request) every git service does.
func OfPR(svc *core.Service, prRepo core.RepoRef) bool {
	if svc.Source.Type != core.SourceGit {
		return false
	}
	return prRepo.IsZero() || svc.Source.Repo() == prRepo
}

// PinDeployment fills d.CommitSHA (or the image to reuse) for a deployment of svc in the
// preview environment env, before it is queued. It does nothing outside previews, for
// rollbacks and image deployments, and when a commit is already set. Services of other
// repositories get their branch head (through heads, may be nil), else the image of their last
// live deployment in env or production, else nothing: the orchestrator then builds their
// configured branch, which is never pull request code. It returns a note for the queue event.
func PinDeployment(ctx context.Context, os store.OrgStore, env *core.Environment, svc *core.Service, d *core.Deployment, heads BranchHeads) (string, error) {
	if env.Kind != core.EnvPreview {
		return "", nil
	}
	switch env.Status {
	case core.EnvPending:
		return "", fmt.Errorf("%w: the environment is waiting for a member to approve its newest commit", ErrState)
	case core.EnvDeleted, core.EnvArchiving, core.EnvArchived:
		return "", fmt.Errorf("%w: the environment has been deleted", ErrState)
	}
	if d.RollbackOf != "" || d.Image != "" || d.CommitSHA != "" || svc.Source.Type != core.SourceGit {
		return "", nil
	}
	if OfPR(svc, PRRepo(ctx, os, env)) {
		if env.HeadSHA == "" {
			return "", ErrNoApprovedCommit
		}
		d.CommitSHA = env.HeadSHA
		return " (commit " + shortSHA(env.HeadSHA) + ")", nil
	}
	if heads != nil && !svc.Source.Repo().IsZero() {
		if sha, err := heads.BranchHead(ctx, os, svc); err == nil && shaRe.MatchString(sha) {
			d.CommitSHA = sha
			return " (" + svc.Source.Branch + " at " + shortSHA(sha) + ")", nil
		}
	}
	src, err := lastImage(ctx, os, svc.ID, env.ID)
	if err != nil {
		return "", err
	}
	if src == nil {
		if prod, err := productionEnv(ctx, os, env.ProjectID); err == nil {
			if live, err := os.LiveDeployment(ctx, svc.ID, prod.ID); err == nil && live.Image != "" {
				src = live
			}
		}
	}
	if src != nil {
		d.RollbackOf, d.CommitSHA, d.CommitMessage = src.ID, src.CommitSHA, src.CommitMessage
		return " (the image of deployment " + src.ID + ")", nil
	}
	return " (branch " + svc.Source.Branch + ")", nil
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// cancelActive cancels every deployment of env that has not started switching, so nothing
// queued for an approved commit runs once the environment waits for a new approval. The
// orchestrator's run notices the cancellation (it polls the status until switching).
func (m *Manager) cancelActive(ctx context.Context, os store.OrgStore, env *core.Environment, why string) error {
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	n := 0
	for _, s := range svcs {
		ds, err := os.Deployments(ctx, s.ID, env.ID, 50)
		if err != nil {
			return err
		}
		for _, d := range ds {
			for _, from := range []core.DeployStatus{core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner, core.DeployArtifactReady, core.DeployBuilding, core.DeployStarting} {
				if d.Status != from {
					continue
				}
				err := os.UpdateDeploymentStatus(ctx, d.ID, from, core.DeployCancelled, why, m.now())
				if errors.Is(err, core.ErrConflict) {
					continue
				}
				if err != nil {
					return err
				}
				n++
				if err := os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, At: m.now(), Status: core.DeployCancelled, Message: "Cancelled: " + why}); err != nil {
					return err
				}
				if m.d.Notifier != nil {
					m.d.Notifier.DeploymentStatus(os.OrgID(), d.ID, core.DeployCancelled)
				}
			}
		}
	}
	if n > 0 {
		m.kick() // the orchestrator's watchers look again at once
	}
	return nil
}

// EnvName names the preview of pull request n. A project with services from more than one
// GitHub repository gets a suffix from the repository name ("pr-5-api"), since each repository
// numbers its pull requests separately.
func EnvName(n int, repoFullName string, multiRepo bool) string {
	name := "pr-" + strconv.Itoa(n)
	if !multiRepo {
		return name
	}
	_, repo, _ := strings.Cut(repoFullName, "/")
	var b strings.Builder
	for _, r := range strings.ToLower(repo) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	suffix := strings.Trim(b.String(), "-")
	if len(suffix) > 20 {
		suffix = strings.Trim(suffix[:20], "-")
	}
	if suffix == "" {
		return name + "-repo"
	}
	return name + "-" + suffix
}

// multiRepo reports whether the project's services come from more than one repository.
func multiRepo(ctx context.Context, os store.OrgStore, projectID string) (bool, error) {
	svcs, err := os.Services(ctx, projectID)
	if err != nil {
		return false, err
	}
	seen := map[core.RepoRef]bool{}
	for _, s := range svcs {
		if r := s.Source.Repo(); !r.IsZero() {
			seen[r] = true
		}
	}
	return len(seen) > 1, nil
}
