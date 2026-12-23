package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// Feedback reports deployments back to GitHub: a commit status per deployment of a connected
// service, and one comment per preview pull request, edited in place. It implements
// deploy.StatusHook. Work runs in the background, coalesced per deployment and per preview
// (only the latest state is sent), so GitHub latency or outages never slow a deployment.
type Feedback struct {
	// Forge reports for services connected through GitLab and Gitea connections (the same
	// statuses and preview comment). Nil: those services get no feedback.
	Forge Forge

	app   *App
	store store.Store
	log   *slog.Logger
	// Timeout bounds one report including retries (default 3 min).
	Timeout time.Duration

	mu   sync.Mutex
	busy map[string]bool // organizations with a worker
	wg   sync.WaitGroup
}

const (
	// feedbackWorkers bounds the organizations reported for at once.
	feedbackWorkers = 8
	// maxFeedbackAttempts ends a report that can never succeed (a permission was revoked), about
	// two days in: such tasks would otherwise pile up and be tried forever.
	maxFeedbackAttempts = 200
)

// errNoApp: a GitHub task waits for the GitHub App to be configured again.
var errNoApp = errors.New("the GitHub App is not configured")

// Forge is how Feedback reaches GitLab and Gitea (gitconn.Manager): the connection's client for
// the repository's org.
type Forge interface {
	SetStatus(ctx context.Context, orgID string, repo core.RepoRef, sha string, st gitprovider.CommitStatus) error
	UpsertComment(ctx context.Context, orgID string, repo core.RepoRef, number int, commentID int64, body string) (int64, error)
}

func NewFeedback(app *App, st store.Store, log *slog.Logger) *Feedback {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Feedback{app: app, store: st, log: log}
}

// Run recovers persisted work on startup and retries it until shutdown.
func (f *Feedback) Run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		f.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (f *Feedback) enqueue(org string, t *store.GitHubTask) {
	if err := f.store.Org(org).EnqueueGitHubTask(context.Background(), t); err != nil {
		f.log.Warn("persist github feedback", "err", err)
		return
	}
	f.mu.Lock()
	f.wg.Add(1)
	f.mu.Unlock()
	go func() { defer f.wg.Done(); f.drain(context.Background()) }()
}

// drain starts a worker for every organization with a due task that has none. Organizations do
// not wait for one another: a Git server that does not answer delays only its own reports.
func (f *Feedback) drain(ctx context.Context) {
	if ctx.Err() != nil || !f.app.Configured() && f.Forge == nil {
		return
	}
	rows, err := f.store.System().DueGitHubTasks(ctx, time.Now(), 100)
	if err != nil {
		return
	}
	for _, row := range rows {
		org, key := row[0], row[1]
		if !f.begin(org) {
			continue
		}
		go func() {
			defer f.wg.Done()
			claimed := f.work(ctx, org, key)
			f.mu.Lock()
			delete(f.busy, org)
			f.mu.Unlock()
			if claimed {
				f.drain(ctx) // the organization's next task, or one that found every worker busy
			}
		}()
	}
}

// begin takes a worker for org, one per organization so its reports keep their order.
func (f *Feedback) begin(org string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busy[org] || len(f.busy) >= feedbackWorkers {
		return false
	}
	if f.busy == nil {
		f.busy = map[string]bool{}
	}
	f.busy[org] = true
	f.wg.Add(1)
	return true
}

// work sends one report. It returns false when the task could not be claimed.
func (f *Feedback) work(ctx context.Context, org, key string) bool {
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	os := f.store.Org(org)
	at := time.Now()
	task, err := os.ClaimGitHubTask(ctx, key, ids.New("ghc"), at, at.Add(timeout+time.Minute))
	if err != nil {
		return false
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	err = f.reportTask(call, task)
	cancel()
	if errors.Is(err, core.ErrNotFound) {
		err = nil
	}
	if errors.Is(err, errNoApp) {
		// Kept until the app is configured again, however long that takes: nothing is
		// acknowledged and lost meanwhile.
		if err := os.PostponeGitHubTask(context.Background(), task.Key, task.Claim, task.Version, time.Now().Add(time.Minute)); err != nil {
			f.log.Warn("postpone github feedback", "err", err)
		}
		return true
	}
	retry := time.Time{}
	if err != nil && task.Attempts >= maxFeedbackAttempts {
		f.log.Warn("github feedback given up", "kind", task.Kind, "attempts", task.Attempts, "err", err)
	} else if err != nil {
		delay := time.Second * time.Duration(1<<min(task.Attempts, 10))
		retry = time.Now().Add(delay)
		f.log.Warn("github feedback retry", "kind", task.Kind, "err", err)
	}
	if err := os.FinishGitHubTask(context.Background(), task.Key, task.Claim, task.Version, retry); err != nil {
		f.log.Warn("ack github feedback", "err", err)
	}
	return true
}

func (f *Feedback) reportTask(ctx context.Context, t *store.GitHubTask) error {
	switch t.Kind {
	case "deployment":
		return f.reportDeployment(ctx, t.OrgID, t.TargetID)
	case "preview":
		return f.reportPreview(ctx, t.OrgID, t.TargetID)
	case "refused":
		var p refusedPayload
		if err := json.Unmarshal([]byte(t.Payload), &p); err != nil {
			return err
		}
		body := commentMarker + "\n**Berth preview not created**\n\n" + p.Message + "\n"
		if p.ConnectionID != "" {
			if f.Forge == nil {
				return nil
			}
			_, err := f.Forge.UpsertComment(ctx, t.OrgID, core.RepoRef{Connection: p.ConnectionID, ID: p.RepoID}, p.Number, 0, body)
			return err
		}
		if !f.app.Configured() {
			return errNoApp
		}
		_, err := f.app.UpsertComment(ctx, p.InstallationID, p.RepoID, p.Repo, p.Number, 0, body)
		return err
	}
	return core.ErrInvalid
}

// Wait waits for immediate workers; scheduled retries remain durable for Run.
func (f *Feedback) Wait() { f.wg.Wait() }
func (f *Feedback) DeploymentStatus(orgID, deploymentID string, _ core.DeployStatus) {
	f.enqueue(orgID, &store.GitHubTask{Key: "dep|" + deploymentID, Kind: "deployment", TargetID: deploymentID})
}
func (f *Feedback) PreviewChanged(orgID, envID string) {
	f.enqueue(orgID, &store.GitHubTask{Key: "env|" + envID, Kind: "preview", TargetID: envID})
}

type refusedPayload struct {
	ConnectionID           string `json:",omitempty"`
	InstallationID, RepoID int64
	Repo                   string
	Number                 int
	Message                string
}

func (f *Feedback) PreviewRefused(orgID string, ev gitprovider.PullRequestEvent, msg string) {
	body, _ := json.Marshal(refusedPayload{ev.ConnectionID, ev.InstallationID, ev.RepoID, ev.RepoFullName, ev.Number, msg})
	f.enqueue(orgID, &store.GitHubTask{Key: fmt.Sprintf("refused|%s|%d|%d", ev.ConnectionID, ev.RepoID, ev.Number), Kind: "refused", Payload: string(body)})
}

func statusFor(st core.DeployStatus) (state, desc string, ok bool) {
	switch st {
	case core.DeployQueued:
		return "pending", "Waiting to deploy", true
	case core.DeployDispatching, core.DeployWaitingRunner:
		return "pending", "Waiting for GitHub Actions", true
	case core.DeployArtifactReady:
		return "pending", "Image ready; waiting to deploy", true
	case core.DeployBuilding:
		return "pending", "Building", true
	case core.DeployStarting, core.DeployHealthy, core.DeploySwitching:
		return "pending", "Starting the new version", true
	case core.DeployLive:
		return "success", "Deployed", true
	case core.DeployFailed:
		return "failure", "Deployment failed; see the deployment in Berth", true
	case core.DeployRolledBack:
		return "failure", "Deployment rolled back", true
	case core.DeployCancelled:
		return "error", "Deployment cancelled", true
	}
	return "", "", false // superseded: the live status already said success
}

func (f *Feedback) reportDeployment(ctx context.Context, orgID, depID string) error {
	os := f.store.Org(orgID)
	d, err := os.Deployment(ctx, depID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		return err
	}
	if d.Trigger == core.TriggerScale {
		return nil // a scale re-runs the live commit: its statuses say nothing about the commit
	}
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		return err
	}
	if env.Kind == core.EnvPreview && env.Status == core.EnvDeleted {
		return f.deactivatePreview(ctx, os, env)
	}
	if env.Kind == core.EnvPreview {
		f.PreviewChanged(orgID, env.ID)
	}
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil
		}
		return err
	}
	if svc.Source.Repo().IsZero() || !shaRe.MatchString(d.CommitSHA) {
		return nil
	}
	state, desc, ok := statusFor(d.Status)
	if !ok && d.Status != core.DeploySuperseded {
		return nil
	}
	if svc.Source.GitConnectionID != "" {
		if f.Forge == nil || !ok {
			return nil
		}
		target := f.serviceURL(orgID, svc.ID)
		if d.Status == core.DeployLive {
			if u := f.url(ctx, os, svc.ID, env.ID); u != "" {
				target = u
			}
		}
		if d.Status == core.DeployDispatching || d.Status == core.DeployWaitingRunner {
			desc = "Waiting to build" // GitHub Actions builds are GitHub-only
		}
		return f.Forge.SetStatus(ctx, orgID, svc.Source.Repo(), d.CommitSHA, gitprovider.CommitStatus{State: state, Description: desc,
			Context: "berth/" + svc.Slug + "/" + env.Name, TargetURL: target})
	}
	if !f.app.Configured() {
		return errNoApp
	}
	instID, repoID, repo := int64(0), svc.Source.GitHubRepoID, ""
	if env.Kind == core.EnvPreview {
		if l, err := os.PreviewLink(ctx, env.ID); err == nil && l.RepoID == repoID {
			instID, repo = l.InstallationID, l.RepoFullName
		}
	}
	if instID == 0 {
		r, err := f.app.FindRepo(ctx, os, repoID)
		if err != nil {
			f.log.Warn("commit status: repository not reachable", "service", svc.ID, "err", err)
			return err
		}
		instID, repo = r.InstallationID, r.FullName
	}
	target := f.serviceURL(orgID, svc.ID)
	if d.Status == core.DeployLive {
		if u := f.url(ctx, os, svc.ID, env.ID); u != "" {
			target = u
		}
	}
	st := CommitStatus{State: state, Description: desc, Context: "berth/" + svc.Slug + "/" + env.Name, TargetURL: target}
	if ok {
		if err := f.app.SetStatus(ctx, instID, repoID, repo, d.CommitSHA, st); err != nil {
			return err
		}
	}
	err = f.reportGitHubDeployment(ctx, os, d, env, instID, repoID, repo)
	if env.Kind == core.EnvProduction && ok {
		// After the statuses so a comment failure never hides them; both retry with the task.
		err = errors.Join(err, f.reportProduction(ctx, os, env, svc, instID, repoID, repo))
	}
	return err
}

func (f *Feedback) serviceURL(orgID, serviceID string) string {
	pu := f.app.cfg.PanelURL
	if f.app.cfg.PanelURLFunc != nil {
		pu = strings.TrimRight(f.app.cfg.PanelURLFunc(), "/")
	}
	if pu == "" {
		return ""
	}
	return pu + "/o/" + orgID + "/services/" + serviceID
}

// url is the service's public URL in an environment (its generated domain first).
func (f *Feedback) url(ctx context.Context, os store.OrgStore, serviceID, envID string) string {
	ds, err := os.Domains(ctx, serviceID, envID)
	if err != nil || len(ds) == 0 {
		return ""
	}
	sort.SliceStable(ds, func(i, j int) bool { return ds[i].Generated && !ds[j].Generated })
	return "https://" + ds[0].Hostname
}

func (f *Feedback) reportPreview(ctx context.Context, orgID, envID string) error {
	os := f.store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil || env.Kind != core.EnvPreview || env.PRNumber <= 0 {
		return err
	}
	link, err := os.PreviewLink(ctx, envID)
	if err != nil {
		return err
	}
	if link.ConnectionID != "" && f.Forge == nil {
		return nil
	}
	if link.ConnectionID == "" && !f.app.Configured() {
		return errNoApp
	}
	body, err := f.commentBody(ctx, os, env)
	if err != nil {
		f.log.Warn("preview comment", "environment", envID, "err", err)
		return err
	}
	var id int64
	if link.ConnectionID != "" {
		id, err = f.Forge.UpsertComment(ctx, orgID, core.RepoRef{Connection: link.ConnectionID, ID: link.RepoID}, env.PRNumber, link.CommentID, body)
	} else {
		id, err = f.app.UpsertComment(ctx, link.InstallationID, link.RepoID, link.RepoFullName, env.PRNumber, link.CommentID, body)
	}
	if err != nil {
		f.log.Warn("preview comment", "environment", envID, "err", err)
		return err
	}
	if id == link.CommentID {
		if env.Status == core.EnvDeleted {
			return f.deactivatePreview(ctx, os, env)
		}
		return nil
	}
	err = f.store.Tx(ctx, func(st store.Store) error {
		tos := st.Org(orgID)
		cur, err := tos.PreviewLink(ctx, envID)
		if err != nil {
			return err
		}
		cur.CommentID = id
		return tos.SetPreviewLink(ctx, cur)
	})
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		f.log.Warn("store preview comment id", "environment", envID, "err", err)
	}
	// Deliver and persist the comment before optional Deployments API feedback. Its
	// failure remains retryable without hiding the closed-preview comment.
	if err != nil {
		return err
	}
	if env.Status == core.EnvDeleted {
		return f.deactivatePreview(ctx, os, env)
	}
	return nil
}

// commentMarker identifies Berth's comment for humans reading the raw markdown.
const commentMarker = "<!-- berth:preview -->"

func plainStatus(st core.DeployStatus) string {
	switch st {
	case "":
		return "Not deployed yet"
	case core.DeployQueued:
		return "Waiting to deploy"
	case core.DeployDispatching:
		return "Dispatching build"
	case core.DeployWaitingRunner:
		return "Waiting for runner"
	case core.DeployArtifactReady:
		return "Image ready"
	case core.DeployBuilding:
		return "Building"
	case core.DeployStarting, core.DeployHealthy, core.DeploySwitching:
		return "Starting"
	case core.DeployLive:
		return "Ready"
	case core.DeploySuperseded:
		return "Superseded"
	case core.DeployFailed, core.DeployRolledBack:
		return "Failed (see the deployment in Berth)"
	case core.DeployCancelled:
		return "Cancelled"
	}
	return string(st)
}

// commentBody renders the PR comment. It contains hostnames, statuses and the commit only:
// never variable values or error text.
func (f *Feedback) commentBody(ctx context.Context, os store.OrgStore, env *core.Environment) (string, error) {
	var b strings.Builder
	b.WriteString(commentMarker + "\n")
	short := env.HeadSHA
	if len(short) > 7 {
		short = short[:7]
	}
	switch env.Status {
	case core.EnvPending:
		b.WriteString("**Berth preview: waiting for approval**\n\n")
		b.WriteString("This pull request comes from a fork, so Berth does not deploy it automatically. ")
		b.WriteString("A member of the Berth project can review the changes and approve the preview in the Berth panel.\n")
		if short != "" {
			fmt.Fprintf(&b, "\nCommit `%s` is waiting for approval.\n", short)
		}
		return b.String(), nil
	case core.EnvDeleted:
		b.WriteString("**Berth preview removed**\n\n")
		b.WriteString("The pull request was closed, so its preview environment was stopped and removed.\n")
		return b.String(), nil
	case core.EnvArchiving:
		b.WriteString("**Berth preview cleanup in progress**\n\nContainers and data are being removed. Resume is available once cleanup finishes.\n")
		return b.String(), nil
	case core.EnvArchived:
		b.WriteString("**Berth preview reclaimed**\n\nContainers and data were deleted after inactivity. A project member can recreate it in Berth; configuration is retained, old data is not recoverable.\n")
		return b.String(), nil
	case core.EnvSleeping:
		b.WriteString("**Berth preview is asleep**\n\n")
		b.WriteString("Its containers were paused. A project member can wake it explicitly in the Berth panel.\n\n")
	default:
		b.WriteString("**Berth preview**\n\n")
	}
	svcs, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return "", err
	}
	b.WriteString("| Service | Build | Status | Preview | Deployment |\n|---|---|---|---|---|\n")
	rows := 0
	for _, s := range svcs {
		if s.Platform != "" {
			continue // platform-managed (the project's Valkey)
		}
		ds, err := os.Deployments(ctx, s.ID, env.ID, 1)
		if err != nil {
			return "", err
		}
		var st core.DeployStatus
		if len(ds) > 0 {
			st = ds[0].Status
		}
		u := "-"
		if s.Public && s.Port > 0 {
			if x := f.url(ctx, os, s.ID, env.ID); x != "" {
				u = x
			}
		}
		build, detail := "Berth", "-"
		status := plainStatus(st)
		if len(ds) > 0 {
			d := ds[0]
			if d.BuildExecutor == core.BuildExecutorActions {
				build = "Actions"
				if st == core.DeployBuilding {
					status = "Building on GitHub Actions"
				}
				rb, err := os.RemoteBuildForDeployment(ctx, d.ID)
				if err != nil && !errors.Is(err, core.ErrNotFound) {
					return "", err
				}
				if err == nil {
					if u := f.safeRunURL(rb); u != "" {
						build = "[Actions](" + u + ")"
					}
				}
			}
			if target := f.deploymentURL(os.OrgID(), s.ID, d.ID); target != "" {
				detail = "[Deployment](" + target + ")"
			}
		}
		if env.Status == core.EnvSleeping && len(ds) > 0 {
			status = "Asleep"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", mdCell(s.Name), build, status, mdCell(u), detail)
		rows++
	}
	if rows == 0 {
		b.WriteString("| - | - | No services in this project | - | - |\n")
	}
	if short != "" {
		fmt.Fprintf(&b, "\nCommit `%s`.", short)
	}
	b.WriteString(" Updated " + f.app.cfg.Now().UTC().Format("2006-01-02 15:04 UTC") + ".\n")
	return b.String(), nil
}

func mdCell(s string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ", "\r", " ", "<", "&lt;", ">", "&gt;").Replace(s)
}

// Derive the URL from verified repository/run identity instead of trusting an arbitrary
// stored RunURL that could contain Markdown or point outside the configured GitHub host.
func (f *Feedback) safeRunURL(b *core.RemoteBuild) string {
	if b.RunID <= 0 || !ValidRepoName(b.Repo) {
		return ""
	}
	web, err := url.Parse(f.app.WebURL())
	if err != nil || web.Scheme != "https" || web.Host == "" || web.User != nil || web.RawQuery != "" || web.Fragment != "" {
		return ""
	}
	return strings.TrimRight(web.String(), "/") + "/" + b.Repo + "/actions/runs/" + strconv.FormatInt(b.RunID, 10)
}

// Closing a preview must also retire previously successful deployments, even when the
// corresponding local deployment status stayed live during environment cleanup.
func (f *Feedback) deactivatePreview(ctx context.Context, os store.OrgStore, env *core.Environment) error {
	services, err := os.Services(ctx, env.ProjectID)
	if err != nil {
		return err
	}
	for _, svc := range services {
		// This store API has no offset; request all retained history rather than its default 50.
		deployments, err := os.Deployments(ctx, svc.ID, env.ID, int(^uint(0)>>1))
		if err != nil {
			return err
		}
		for _, d := range deployments {
			mapping, err := os.GitHubDeployment(ctx, d.ID)
			if errors.Is(err, core.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !f.app.Configured() {
				return errNoApp
			}
			if mapping.GitHubID < 0 {
				d.Status = core.DeploySuperseded
				if err := f.reportGitHubDeployment(ctx, os, &d, env, mapping.InstallationID, mapping.RepoID, mapping.Repo); err != nil {
					return err
				}
				continue
			}
			if !ValidRepoName(mapping.Repo) {
				return errors.New("github: invalid deployment repository")
			}
			tok, err := f.app.InstallationToken(ctx, mapping.InstallationID, []int64{mapping.RepoID}, map[string]string{"deployments": "write"})
			if err != nil {
				return err
			}
			body := map[string]any{"state": "inactive", "auto_inactive": false, "environment_url": ""}
			if err := f.app.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/deployments/%d/statuses", mapping.Repo, mapping.GitHubID), "token "+tok, body, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Feedback) deploymentURL(orgID, serviceID, deploymentID string) string {
	base := f.serviceURL(orgID, serviceID)
	if base == "" {
		return ""
	}
	return base + "/deployments/" + url.PathEscape(deploymentID)
}
