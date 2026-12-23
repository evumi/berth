package previews

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/store"
)

var _ gitprovider.EventHandler = (*Manager)(nil)

// ErrState is returned when an environment is not in a state the action applies to.
var ErrState = errors.New("the environment is not in a state that allows this")

// Push queues a production deployment of every service of orgID connected to the pushed
// repository and branch (an empty service branch follows the repository's default branch).
// Replays of signed bodies are ignored: a push older than the latest one processed for the
// branch, and, per service, a commit that is already what the service runs or is deploying.
func (m *Manager) Push(ctx context.Context, orgID string, ev gitprovider.PushEvent) error {
	os := m.d.Store.Org(orgID)
	// Deliveries are processed concurrently: without this an older push that passed the check
	// below could queue its commit after a newer one, and replace it.
	unlock := m.lockPush(orgID, ev.Repo())
	defer unlock()
	if !ev.PushedAt.IsZero() {
		h, err := os.PushHead(ctx, ev.Repo(), ev.Branch)
		switch {
		case err == nil && (ev.PushedAt.Before(h.PushedAt) || (ev.PushedAt.Equal(h.PushedAt) && h.SHA == ev.SHA)):
			m.log.Info("ignoring a push older than the latest processed one", "org", orgID, "repo", ev.RepoID, "branch", ev.Branch, "sha", ev.SHA)
			return nil
		case err != nil && !errors.Is(err, core.ErrNotFound):
			return err
		}
	}
	svcs, err := os.ServicesByRepo(ctx, ev.Repo())
	if err != nil {
		return err
	}
	org, err := os.Get(ctx)
	if err != nil {
		return err
	}
	queued := false
	var routes bool
	for i := range svcs {
		svc := &svcs[i]
		branch := svc.Source.Branch
		if branch == "" {
			branch = ev.DefaultBranch
		}
		if svc.Source.Type != core.SourceGit || branch == "" || branch != ev.Branch || svc.ManualProductionDeploy() {
			continue
		}
		if svc.Paused {
			// Nothing starts a paused service. The push head is still recorded below, and
			// ServiceResumed deploys it when the service is resumed.
			m.log.Info("push not deployed: the service is paused", "org", orgID, "service", svc.ID, "sha", ev.SHA)
			continue
		}
		prod, err := productionEnv(ctx, os, svc.ProjectID)
		if err != nil {
			return err
		}
		if done, err := alreadyDeployed(ctx, os, svc.ID, prod.ID, ev.SHA); err != nil {
			return err
		} else if done {
			m.log.Info("ignoring a push of a commit the service already runs", "org", orgID, "service", svc.ID, "sha", ev.SHA)
			continue
		}
		if m.d.ReleaseFrozen != nil && m.d.ReleaseFrozen(ctx, os, svc, prod, ev.SHA) {
			m.log.Info("push not deployed: release freeze", "org", orgID, "service", svc.ID, "sha", ev.SHA)
			continue
		}
		created, err := m.ensureDomain(ctx, os, org, svc, prod)
		if err != nil {
			return err
		}
		routes = routes || created
		d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: prod.ID, Trigger: "push", CommitSHA: ev.SHA,
			CommitMessage: ev.Message, CreatedBy: pushActor(ev.ConnectionID)}
		if err := m.enqueue(ctx, os, d, "Deployment queued for a push to "+ev.Branch+" (commit "+shortSHA(ev.SHA)+")."); err != nil {
			return err
		}
		// A push releases to production with no member behind it; the audit log says so.
		if err := audit.Record(ctx, os, pushActor(ev.ConnectionID), "deployment.create", "deployment:"+d.ID,
			map[string]any{"service_id": svc.ID, "environment_id": prod.ID, "trigger": "push", "commit": ev.SHA}); err != nil {
			m.log.Warn("audit", "action", "deployment.create", "err", err)
		}
		queued = true
	}
	if !ev.PushedAt.IsZero() {
		err = os.SetPushHead(ctx, &store.PushHead{ConnectionID: ev.ConnectionID, RepoID: ev.RepoID, Branch: ev.Branch, SHA: ev.SHA, PushedAt: ev.PushedAt})
	}
	// A slow ingress node must not hold up the next push.
	unlock()
	if routes {
		m.routesChanged(ctx)
	}
	if queued {
		m.kick()
	}
	return err
}

// alreadyDeployed reports whether the newest deployment of the service in env that did not
// fail or get cancelled is of sha (it is live or on its way).
func alreadyDeployed(ctx context.Context, os store.OrgStore, serviceID, envID, sha string) (bool, error) {
	ds, err := os.Deployments(ctx, serviceID, envID, 20)
	if err != nil {
		return false, err
	}
	for _, d := range ds {
		switch d.Status {
		case core.DeployFailed, core.DeployCancelled, core.DeployRolledBack:
			continue
		}
		return d.CommitSHA == sha, nil
	}
	return false, nil
}

func productionEnv(ctx context.Context, os store.OrgStore, projectID string) (*core.Environment, error) {
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range envs {
		if envs[i].Kind == core.EnvProduction {
			return &envs[i], nil
		}
	}
	return nil, fmt.Errorf("production environment of project %s: %w", projectID, core.ErrNotFound)
}

// connectedProjects are the org's projects with previews enabled (or any, with disabled) and at
// least one service connected to repo.
func connectedProjects(ctx context.Context, os store.OrgStore, repo core.RepoRef, disabled bool) ([]core.Project, error) {
	svcs, err := os.ServicesByRepo(ctx, repo)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []core.Project
	for _, s := range svcs {
		if seen[s.ProjectID] {
			continue
		}
		seen[s.ProjectID] = true
		p, err := os.Project(ctx, s.ProjectID)
		if err != nil {
			return nil, err
		}
		if (p.PreviewsEnabled || disabled) && !p.Deleting {
			out = append(out, *p)
		}
	}
	return out, nil
}

// PullRequest creates, updates or tears down the preview environment of each connected
// project. Fork pull requests wait for approval and are never deployed here (rule 7).
func (m *Manager) PullRequest(ctx context.Context, orgID string, ev gitprovider.PullRequestEvent) error {
	os := m.d.Store.Org(orgID)
	// A close also reaches projects that turned previews off since: their preview of this pull
	// request (if one is left) is torn down rather than kept forever.
	projects, err := connectedProjects(ctx, os, ev.Repo(), ev.Action == "closed")
	if err != nil {
		return err
	}
	var errs []error
	for i := range projects {
		var err error
		if ev.Action == "closed" {
			err = m.closePreview(ctx, os, &projects[i], ev)
		} else {
			err = m.upsertPreview(ctx, os, &projects[i], ev)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", projects[i].ID, err))
		}
	}
	return errors.Join(errs...)
}

// outdated records the event as processed and reports whether a newer one of the pull request was
// before it. Providers neither deliver in order nor only once: a late "synchronize" would bring
// an older commit back, or the preview of a pull request that was closed since. When a close and
// an earlier opened/synchronize share the same timestamp (1 s webhook resolution), the close wins.
// The caller holds the project's lifecycle lock.
func (m *Manager) outdated(ctx context.Context, os store.OrgStore, ev gitprovider.PullRequestEvent) (bool, error) {
	if ev.UpdatedAt.IsZero() {
		return false, nil
	}
	// Kept next to the pushes of the repository's branches. No branch has a space in its name.
	branch := "pull request " + strconv.Itoa(ev.Number)
	isStale := func(latest *store.PushHead) bool {
		if latest.PushedAt.After(ev.UpdatedAt) {
			return true
		}
		return latest.PushedAt.Equal(ev.UpdatedAt) &&
			(ev.Action == gitprovider.ActionOpened || ev.Action == gitprovider.ActionSynchronize) &&
			strings.HasPrefix(latest.SHA, gitprovider.ActionClosed+":")
	}
	stale := false
	err := m.d.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(os.OrgID())
		if cur, err := tos.PushHead(ctx, ev.Repo(), branch); err == nil {
			if isStale(cur) {
				stale = true
				return nil
			}
		} else if !errors.Is(err, core.ErrNotFound) {
			return err
		}
		head := &store.PushHead{ConnectionID: ev.ConnectionID, RepoID: ev.RepoID, Branch: branch, SHA: ev.Action + ":" + ev.HeadSHA, PushedAt: ev.UpdatedAt}
		if err := tos.SetPushHead(ctx, head); err != nil { // never moves back
			return err
		}
		latest, err := tos.PushHead(ctx, ev.Repo(), branch)
		if err != nil {
			return err
		}
		stale = isStale(latest)
		return nil
	})
	if err != nil || !stale {
		return false, err
	}
	m.log.Info("ignoring a pull request event older than the latest processed one", "org", os.OrgID(), "repo", ev.RepoID, "pr", ev.Number, "action", ev.Action, "sha", ev.HeadSHA)
	return true, nil
}

func (m *Manager) upsertPreview(ctx context.Context, os store.OrgStore, p *core.Project, ev gitprovider.PullRequestEvent) error {
	unlock := m.lockLifecycle(p.ID)
	defer unlock()
	if old, err := m.outdated(ctx, os, ev); err != nil || old {
		return err
	}
	fork := ev.FromFork()
	status := core.EnvActive
	if fork {
		status = core.EnvPending
	}
	env, done, err := m.storePreview(ctx, os, p, ev, status)
	if err != nil || done {
		return err
	}
	if err := m.setLink(ctx, os, env.ID, ev); err != nil {
		return err
	}
	if fork {
		// Nothing of the project reaches a fork preview, copied variables included, until a
		// member approves it; deployments queued for the approved commit stop here too.
		if err := m.cancelActive(ctx, os, env, "a new commit of the fork is waiting for approval"); err != nil {
			return err
		}
		m.notify(os.OrgID(), env.ID)
		return nil
	}
	if err := m.copyVariables(ctx, os, env); err != nil {
		return fmt.Errorf("copy preview variables: %w", err)
	}
	if _, err := m.deployPreview(ctx, os, env, ev.Repo(), true, pushActor(ev.ConnectionID)); err != nil {
		return err
	}
	m.notify(os.OrgID(), env.ID)
	return nil
}

// storePreview creates the pull request's preview or records its new head. Webhook events run
// concurrently, so the row is written with a CAS from what was read (re-read and re-decided on
// a conflict: a close that won is never undone), and the preview limit is checked and the
// preview created or revived under the org's preview lock (two pull requests opened at once
// cannot both take the last slot). done: nothing more to do for this event.
func (m *Manager) storePreview(ctx context.Context, os store.OrgStore, p *core.Project, ev gitprovider.PullRequestEvent, status core.EnvStatus) (*core.Environment, bool, error) {
	fork := ev.FromFork()
	closedMeanwhile := false // a conflict showed a close that won the race with this event
	for attempt := 0; ; attempt++ {
		env, err := os.EnvironmentForPR(ctx, p.ID, ev.Repo(), ev.Number)
		switch {
		case errors.Is(err, core.ErrNotFound):
			env, err := m.createPreview(ctx, os, p, ev, status)
			if errors.Is(err, errRetry) && attempt < 3 {
				continue // created by a concurrent event meanwhile
			}
			return env, env == nil && err == nil, err
		case err != nil:
			return nil, false, err
		}
		if env.Status == core.EnvDeleted && closedMeanwhile {
			// The pull request was closed while this event was processed: the close stands.
			m.log.Info("ignoring a pull request event whose preview was closed meanwhile", "org", os.OrgID(), "repo", ev.RepoID, "pr", ev.Number)
			return nil, true, nil
		}
		if ev.Action == "synchronize" && env.HeadSHA == ev.HeadSHA && !env.Status.RemovesData() {
			// The head is stored before the deployments are queued, so a redelivery of an
			// event whose processing failed half way finds it already set: it is a duplicate
			// only when the commit was queued (or it waits for approval).
			done, err := headQueued(ctx, os, env, ev.Repo(), ev.HeadSHA)
			if err != nil || done {
				return nil, done, err
			}
		}
		readStatus, readHead := env.Status, env.HeadSHA
		next := *env
		next.Branch, next.HeadSHA, next.FromFork, next.LastActive, next.PRRepoID, next.PRConnectionID = ev.HeadRef, ev.HeadSHA, fork, m.now(), ev.RepoID, ev.ConnectionID
		// Every new fork commit needs a new approval; instances of the approved commit keep
		// running meanwhile.
		next.Status = status
		// A push during cleanup updates the recoverable head, but cannot start containers
		// while old-node data removals are outstanding. Forks will require approval on resume.
		if readStatus == core.EnvArchiving {
			next.Status = core.EnvArchiving
		}
		err = func() error {
			if !readStatus.RemovesData() || readStatus == core.EnvArchiving {
				return os.UpdateEnvironmentIf(ctx, &next, readStatus, readHead)
			}
			unlock := m.lockPreviews(os.OrgID())
			defer unlock()
			if ok, err := m.previewFits(ctx, os, ev); !ok || err != nil {
				if err == nil {
					err = errNoRoom
				}
				return err
			}
			return os.UpdateEnvironmentIf(ctx, &next, readStatus, readHead)
		}()
		switch {
		case err == nil:
			return &next, next.Status == core.EnvArchiving, nil
		case errors.Is(err, errNoRoom):
			return nil, true, nil
		case errors.Is(err, core.ErrConflict) && attempt < 3:
			// A concurrent event changed the preview: decide again on what it wrote.
			closedMeanwhile = readStatus != core.EnvDeleted
			continue
		}
		return nil, false, err
	}
}

var (
	errRetry  = errors.New("preview created concurrently")
	errNoRoom = errors.New("no room for another preview")
)

// createPreview creates the preview under the org's preview lock, after the limit check. nil,
// nil: the limit refused it.
func (m *Manager) createPreview(ctx context.Context, os store.OrgStore, p *core.Project, ev gitprovider.PullRequestEvent, status core.EnvStatus) (*core.Environment, error) {
	unlock := m.lockPreviews(os.OrgID())
	defer unlock()
	if _, err := os.EnvironmentForPR(ctx, p.ID, ev.Repo(), ev.Number); err == nil {
		return nil, errRetry
	} else if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	if ok, err := m.previewFits(ctx, os, ev); !ok || err != nil {
		return nil, err
	}
	multi, err := multiRepo(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	env := &core.Environment{ProjectID: p.ID, Kind: core.EnvPreview, Name: EnvName(ev.Number, ev.RepoFullName, multi),
		PRNumber: ev.Number, PRRepoID: ev.RepoID, PRConnectionID: ev.ConnectionID, Branch: ev.HeadRef, HeadSHA: ev.HeadSHA, FromFork: ev.FromFork(), Status: status,
		LastActive: m.now(), CreatedAt: m.now()}
	err = os.CreateEnvironment(ctx, env)
	if errors.Is(err, core.ErrConflict) {
		// The name is taken (an older single-repository preview, or two repositories with
		// the same name): the repository is unique.
		env.ID, env.Name = "", fallbackEnvName(ev)
		err = os.CreateEnvironment(ctx, env)
	}
	if err != nil {
		return nil, err
	}
	return env, nil
}

// lockPreviews serializes the preview limit check with the creation (or revival) it allows,
// per org, so concurrent webhook events never exceed the limit.
func (m *Manager) lockPreviews(orgID string) (unlock func()) {
	m.mu.Lock()
	if m.previewLocks == nil {
		m.previewLocks = map[string]*sync.Mutex{}
	}
	l := m.previewLocks[orgID]
	if l == nil {
		l = &sync.Mutex{}
		m.previewLocks[orgID] = l
	}
	m.mu.Unlock()
	l.Lock()
	var once sync.Once
	return func() { once.Do(l.Unlock) }
}

// headQueued reports whether a redelivered pull request event for sha has nothing left to do:
// the preview waits for approval of it, or every service of the pull request's repository has
// a deployment of it in env.
func headQueued(ctx context.Context, os store.OrgStore, env *core.Environment, repo core.RepoRef, sha string) (bool, error) {
	if env.Status == core.EnvPending {
		return true, nil
	}
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return false, err
	}
	for i := range svcs {
		if !OfPR(&svcs[i], repo) {
			continue
		}
		ds, err := os.Deployments(ctx, svcs[i].ID, env.ID, 20)
		if err != nil {
			return false, err
		}
		found := false
		for _, d := range ds {
			if d.CommitSHA == sha {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}
	return true, nil
}

// previewFits checks the org's preview limit (pending and sleeping previews count) before a
// preview is created or a closed one comes back. Over the limit, nothing is created or put to
// sleep; the pull request gets one comment saying why (on opened/reopened, not on every push).
func (m *Manager) previewFits(ctx context.Context, os store.OrgStore, ev gitprovider.PullRequestEvent) (bool, error) {
	var err error
	if m.d.Quota != nil {
		err = m.d.Quota.CheckPreview(ctx, os)
	} else {
		err = m.checkPreviewLimit(ctx, os)
	}
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, core.ErrQuotaExceeded) {
		return false, err
	}
	m.log.Info("preview not created: the org is at its preview limit", "org", os.OrgID(), "repo", ev.RepoID, "pr", ev.Number)
	if rn, ok := m.d.Notifier.(RefusalNotifier); ok && ev.Action != "synchronize" {
		rn.PreviewRefused(os.OrgID(), ev,
			"Berth did not create a preview for this pull request: the organization already has as many preview environments as it is allowed. "+
				"Close or merge another pull request with a preview, or ask an owner to raise the preview limit, then push a new commit or reopen this pull request.")
	}
	return false, nil
}

// checkPreviewLimit is the preview count check without a quota checker.
func (m *Manager) checkPreviewLimit(ctx context.Context, os store.OrgStore) error {
	org, err := os.Get(ctx)
	if err != nil {
		return err
	}
	limit := org.MaxPreviews
	if limit <= 0 {
		limit = m.cfg.DefaultMaxPreviews
	}
	projects, err := os.Projects(ctx)
	if err != nil {
		return err
	}
	n := 0
	for _, p := range projects {
		envs, err := os.Environments(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, e := range envs {
			if e.Kind == core.EnvPreview && !e.CapabilityScope && !e.Status.RemovesData() {
				n++
			}
		}
	}
	if n+1 > limit {
		return fmt.Errorf("the org has reached its limit of %d preview environments: %w", limit, core.ErrQuotaExceeded)
	}
	return nil
}

// setLink records the pull request coordinates, keeping the comment id already stored.
func (m *Manager) setLink(ctx context.Context, os store.OrgStore, envID string, ev gitprovider.PullRequestEvent) error {
	return m.d.Store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(os.OrgID())
		l := &store.PreviewLink{EnvironmentID: envID}
		if cur, err := tos.PreviewLink(ctx, envID); err == nil {
			l = cur
		} else if !errors.Is(err, core.ErrNotFound) {
			return err
		}
		l.ConnectionID, l.InstallationID, l.RepoID, l.RepoFullName, l.HeadRepoID = ev.ConnectionID, ev.InstallationID, ev.RepoID, ev.RepoFullName, ev.HeadRepoID
		return tos.SetPreviewLink(ctx, l)
	})
}

func (m *Manager) closePreview(ctx context.Context, os store.OrgStore, p *core.Project, ev gitprovider.PullRequestEvent) error {
	unlock := m.lockLifecycle(p.ID)
	defer unlock()
	env, err := os.EnvironmentForPR(ctx, p.ID, ev.Repo(), ev.Number)
	none := errors.Is(err, core.ErrNotFound)
	if err != nil && !none {
		return err
	}
	if none && !p.PreviewsEnabled {
		return nil
	}
	// Recorded without a preview as well: an "opened" that comes later must not create one.
	if old, err := m.outdated(ctx, os, ev); err != nil || old {
		return err
	}
	if none || env.Status == core.EnvDeleted {
		return nil
	}
	return m.teardownLocked(ctx, os, env)
}

// teardown marks the environment deleted, stops its containers, removes its volumes and network
// on every node (the orchestrator's TeardownEnvironment), its domains, and revokes its share
// links. The row (with its variables and deployment history) stays; a reopened pull request
// reuses it and starts on new, empty volumes.
func (m *Manager) teardown(ctx context.Context, os store.OrgStore, env *core.Environment) error {
	unlock := m.lockLifecycle(env.ProjectID)
	defer unlock()
	return m.teardownLocked(ctx, os, env)
}

func (m *Manager) teardownLocked(ctx context.Context, os store.OrgStore, env *core.Environment) error {
	setDeleted := func(ctx context.Context) error {
		return m.setStatus(ctx, os, env, core.EnvDeleted, func(core.EnvStatus) bool { return true })
	}
	if m.d.Stopper == nil {
		if err := setDeleted(ctx); err != nil {
			return err
		}
	} else if err := m.d.Stopper.TeardownEnvironment(ctx, os.OrgID(), env.ID, setDeleted); err != nil {
		if e, gerr := os.Environment(ctx, env.ID); gerr != nil || e.Status != core.EnvDeleted {
			return err // not closed (the status did not change)
		}
		m.log.Warn("tear down preview environment", "environment", env.ID, "err", err)
	}
	m.hosts.invalidate()
	// A reopened pull request must not bring old share links back to life.
	if links, err := os.ShareLinks(ctx, env.ID, m.now()); err == nil {
		for _, l := range links {
			if l.RevokedAt == nil {
				if err := os.RevokeShareLink(ctx, l.ID, m.now()); err != nil && !errors.Is(err, core.ErrNotFound) {
					m.log.Warn("revoke a share link of a closed preview", "environment", env.ID, "err", err)
				}
			}
		}
	}
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	for _, s := range svcs {
		ds, err := os.Domains(ctx, s.ID, env.ID)
		if err != nil {
			return err
		}
		for _, d := range ds {
			if err := os.DeleteDomain(ctx, d.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
		}
	}
	m.dropConfig(ctx, os, env)
	m.routesChanged(ctx)
	m.notify(os.OrgID(), env.ID)
	return nil
}

// CloseAll tears down every preview of the project that is not closed yet (previews turned
// off for the project: GitHub events no longer reach them, so they would run forever). It
// returns how many it closed.
func (m *Manager) CloseAll(ctx context.Context, orgID, projectID string) (int, error) {
	os := m.d.Store.Org(orgID)
	envs, err := os.Environments(ctx, projectID)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for i := range envs {
		e := &envs[i]
		if e.Kind != core.EnvPreview || e.Status == core.EnvDeleted {
			continue
		}
		if err := m.teardown(ctx, os, e); err != nil {
			errs = append(errs, fmt.Errorf("environment %s: %w", e.ID, err))
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// CloseConnection tears down every open preview of a GitLab or Gitea connection's merge or pull
// requests. Its webhooks are being removed, so no close event will ever arrive for them.
func (m *Manager) CloseConnection(ctx context.Context, orgID, connectionID string) (int, error) {
	if connectionID == "" {
		return 0, nil
	}
	os := m.d.Store.Org(orgID)
	projects, err := os.Projects(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, p := range projects {
		envs, err := os.Environments(ctx, p.ID)
		if err != nil {
			return n, err
		}
		for i := range envs {
			e := &envs[i]
			if e.Kind != core.EnvPreview || e.PRConnectionID != connectionID || e.Status == core.EnvDeleted {
				continue
			}
			if err := m.teardown(ctx, os, e); err != nil {
				errs = append(errs, fmt.Errorf("environment %s: %w", e.ID, err))
				continue
			}
			n++
		}
	}
	return n, errors.Join(errs...)
}

// setStatus moves env to `to` with a CAS from the status it was read with, re-reading it when
// a concurrent change won (a few times). allowed tells which current statuses may move.
func (m *Manager) setStatus(ctx context.Context, os store.OrgStore, env *core.Environment, to core.EnvStatus, allowed func(core.EnvStatus) bool) error {
	for attempt := 0; ; attempt++ {
		if !allowed(env.Status) {
			return fmt.Errorf("%w: the environment is %s", ErrState, env.Status)
		}
		err := os.UpdateEnvironmentStatus(ctx, env.ID, env.Status, to, "", time.Time{})
		if err == nil {
			env.Status = to
			return nil
		}
		if !errors.Is(err, core.ErrConflict) || attempt >= 3 {
			return err
		}
		cur, gerr := os.Environment(ctx, env.ID)
		if gerr != nil {
			return gerr
		}
		*env = *cur
	}
}

func (m *Manager) previewEnv(ctx context.Context, os store.OrgStore, envID string) (*core.Environment, error) {
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if env.Kind != core.EnvPreview || env.CapabilityScope {
		return nil, fmt.Errorf("%w: only preview environments can be approved, woken or put to sleep", ErrState)
	}
	return env, nil
}

// Approve releases a fork preview waiting for approval and deploys its head commit. When
// headSHA is set it must match the commit waiting for approval, so a member never approves a
// commit pushed after they reviewed.
func (m *Manager) Approve(ctx context.Context, orgID, envID, userID, headSHA string) (*core.Environment, error) {
	os := m.d.Store.Org(orgID)
	env, err := m.previewEnv(ctx, os, envID)
	if err != nil {
		return nil, err
	}
	readHead := env.HeadSHA
	unlockLifecycle := m.lockLifecycle(env.ProjectID)
	defer unlockLifecycle()
	env, err = m.previewEnv(ctx, os, envID)
	if err != nil {
		return nil, err
	}
	if env.Status != core.EnvPending {
		return nil, fmt.Errorf("%w: the environment is not waiting for approval", ErrState)
	}
	if readHead != env.HeadSHA || headSHA != "" && headSHA != env.HeadSHA {
		return nil, fmt.Errorf("%w: the pull request has a newer commit (%s) than the one approved", ErrState, shortSHA(env.HeadSHA))
	}
	// CAS on status and head: a fork push since the member looked moves the head (and keeps
	// the status pending), and that commit is not what they approved.
	now := m.now()
	if err := os.UpdateEnvironmentStatus(ctx, env.ID, core.EnvPending, core.EnvActive, env.HeadSHA, now); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return nil, fmt.Errorf("%w: the environment changed while it was being approved; reload and try again", ErrState)
		}
		return nil, err
	}
	env.Status, env.LastActive = core.EnvActive, now
	repo := PRRepo(ctx, os, env)
	if err := m.copyVariables(ctx, os, env); err != nil {
		return nil, fmt.Errorf("copy preview variables: %w", err)
	}
	if _, err := m.deployPreview(ctx, os, env, repo, true, userID); err != nil {
		return nil, err
	}
	m.notify(orgID, env.ID)
	unlockLifecycle()
	if err := m.enforceMaxPreviews(ctx, os, env.ID); err != nil {
		m.log.Warn("enforce max previews", "org", orgID, "err", err)
	}
	return env, nil
}

// Wake starts a sleeping preview again from the images of its last live deployments (no
// rebuild). An active preview is returned unchanged.
func (m *Manager) Wake(ctx context.Context, orgID, envID string) (*core.Environment, error) {
	os := m.d.Store.Org(orgID)
	env, err := m.previewEnv(ctx, os, envID)
	if err != nil {
		return nil, err
	}
	unlockLifecycle := m.lockLifecycle(env.ProjectID)
	defer unlockLifecycle()
	env, err = m.previewEnv(ctx, os, envID)
	if err != nil {
		return nil, err
	}
	switch env.Status {
	case core.EnvActive:
		if err := m.copyVariables(ctx, os, env); err != nil {
			return nil, err
		}
		_, err := m.deployPreview(ctx, os, env, PRRepo(ctx, os, env), false, "wake")
		return env, err
	case core.EnvSleeping, core.EnvArchived:
	default:
		return nil, fmt.Errorf("%w: only a sleeping or reclaimed preview can be resumed", ErrState)
	}
	wasArchived := env.Status == core.EnvArchived
	unlock := m.lockPreviews(orgID)
	defer unlock()
	if wasArchived {
		if m.d.Quota != nil {
			err = m.d.Quota.CheckPreview(ctx, os)
		} else {
			err = m.checkPreviewLimit(ctx, os)
		}
		if err != nil {
			return nil, err
		}
	}
	now := m.now()
	next := core.EnvActive
	if wasArchived && env.FromFork {
		next = core.EnvPending
	}
	if err := os.UpdateEnvironmentStatus(ctx, env.ID, env.Status, next, env.HeadSHA, now); err != nil {
		if !errors.Is(err, core.ErrConflict) {
			return nil, err
		}
		// Changed meanwhile: a concurrent wake already did the work.
		cur, gerr := m.previewEnv(ctx, os, envID)
		if gerr == nil && cur.Status == core.EnvActive {
			return cur, nil
		}
		return nil, fmt.Errorf("%w: only a sleeping or reclaimed preview can be resumed", ErrState)
	}
	env.Status, env.LastActive = next, now
	if next == core.EnvPending {
		m.routesChanged(ctx)
		m.notify(orgID, env.ID)
		return env, nil
	}
	if wasArchived {
		if err := m.copyVariables(ctx, os, env); err != nil {
			return nil, err
		}
	}
	repo := PRRepo(ctx, os, env)
	if _, err := m.deployPreview(ctx, os, env, repo, false, "wake"); err != nil {
		return nil, err
	}
	m.routesChanged(ctx)
	m.notify(orgID, env.ID)
	unlock()
	unlockLifecycle()
	if err := m.enforceMaxPreviews(ctx, os, env.ID); err != nil {
		m.log.Warn("enforce max previews", "org", orgID, "err", err)
	}
	return env, nil
}

// Sleep stops a preview's containers and routes its hostnames to the wake page. The status
// changes first so the route refresh inside StopEnvironment already renders the wake routes.
func (m *Manager) Sleep(ctx context.Context, orgID, envID string) error {
	os := m.d.Store.Org(orgID)
	env, err := m.previewEnv(ctx, os, envID)
	if err != nil {
		return err
	}
	unlockLifecycle := m.lockLifecycle(env.ProjectID)
	defer unlockLifecycle()
	env, err = m.previewEnv(ctx, os, envID)
	if err != nil {
		return err
	}
	if env.Status != core.EnvActive {
		return fmt.Errorf("%w: only an active preview can be put to sleep", ErrState)
	}
	if err := os.UpdateEnvironmentStatus(ctx, env.ID, core.EnvActive, core.EnvSleeping, "", time.Time{}); err != nil {
		if errors.Is(err, core.ErrConflict) {
			return fmt.Errorf("%w: only an active preview can be put to sleep", ErrState)
		}
		return err
	}
	env.Status = core.EnvSleeping
	m.hosts.invalidate()
	if m.d.Stopper != nil {
		if err := m.d.Stopper.StopEnvironment(ctx, orgID, env.ID); err != nil {
			m.log.Warn("stop sleeping preview", "environment", env.ID, "err", err)
		}
	} else {
		m.routesChanged(ctx)
	}
	m.log.Info("preview put to sleep", "org", orgID, "environment", env.ID)
	m.notify(orgID, env.ID)
	return nil
}

// enforceMaxPreviews puts the least recently active previews of the org to sleep while more
// than the org's limit are awake. keep is never chosen (the preview just created or woken).
func (m *Manager) enforceMaxPreviews(ctx context.Context, os store.OrgStore, keep string) error {
	org, err := os.Get(ctx)
	if err != nil {
		return err
	}
	limit := org.MaxPreviews
	if limit <= 0 {
		limit = m.cfg.DefaultMaxPreviews
	}
	projects, err := os.Projects(ctx)
	if err != nil {
		return err
	}
	var awake []core.Environment
	for _, p := range projects {
		envs, err := os.Environments(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, e := range envs {
			// Pending previews hold their approved commit's instances, so they count as awake.
			if e.Kind == core.EnvPreview && !e.CapabilityScope && (e.Status == core.EnvActive || e.Status == core.EnvPending) {
				awake = append(awake, e)
			}
		}
	}
	for len(awake) > limit {
		oldest := -1
		for i, e := range awake {
			if e.ID == keep || e.Status != core.EnvActive {
				continue
			}
			if oldest < 0 || e.LastActive.Before(awake[oldest].LastActive) {
				oldest = i
			}
		}
		if oldest < 0 {
			return nil
		}
		m.log.Info("too many awake previews; putting the least recently used one to sleep", "org", os.OrgID(), "environment", awake[oldest].ID, "limit", limit)
		if err := m.Sleep(ctx, os.OrgID(), awake[oldest].ID); err != nil && !errors.Is(err, ErrState) {
			return err
		}
		awake = append(awake[:oldest], awake[oldest+1:]...)
	}
	return nil
}

// fallbackEnvName names a preview by its repository when the readable name is taken. GitHub
// repository ids are global; a GitLab or Gitea id is unique only within its connection, so the
// connection's id (its random tail) is part of the name too.
func fallbackEnvName(ev gitprovider.PullRequestEvent) string {
	name := "pr-" + strconv.Itoa(ev.Number) + "-r" + strconv.FormatInt(ev.RepoID, 10)
	if ev.ConnectionID != "" {
		tail := strings.ToLower(ev.ConnectionID)
		if i := strings.LastIndexByte(tail, '_'); i >= 0 {
			tail = tail[i+1:]
		}
		if len(tail) > 8 {
			tail = tail[len(tail)-8:]
		}
		name += "-" + tail
	}
	return name
}
