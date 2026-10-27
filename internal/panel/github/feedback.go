package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Feedback reports deployments back to GitHub: a commit status per deployment of a connected
// service, and one comment per preview pull request, edited in place. It implements
// deploy.StatusHook. Work runs in the background, coalesced per deployment and per preview
// (only the latest state is sent), so GitHub latency or outages never slow a deployment.
type Feedback struct {
	app   *App
	store store.Store
	log   *slog.Logger
	// Timeout bounds one report including retries (default 3 min).
	Timeout time.Duration

	mu      sync.Mutex
	running map[string]bool
	pending map[string]func(context.Context)
	wg      sync.WaitGroup
}

// NewFeedback returns a Feedback. A nil or unconfigured app makes every call a no-op.
func NewFeedback(app *App, st store.Store, log *slog.Logger) *Feedback {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Feedback{app: app, store: st, log: log, running: map[string]bool{}, pending: map[string]func(context.Context){}}
}

// submit runs fn for key in the background; while one runs, later submissions for the same key
// collapse into one run after it.
func (f *Feedback) submit(key string, fn func(context.Context)) {
	if !f.app.Configured() {
		return
	}
	f.mu.Lock()
	if f.running[key] {
		f.pending[key] = fn
		f.mu.Unlock()
		return
	}
	f.running[key] = true
	f.wg.Add(1)
	f.mu.Unlock()
	go func() {
		defer f.wg.Done()
		for fn != nil {
			timeout := f.Timeout
			if timeout == 0 {
				timeout = 3 * time.Minute
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			fn(ctx)
			cancel()
			f.mu.Lock()
			fn = f.pending[key]
			delete(f.pending, key)
			if fn == nil {
				delete(f.running, key)
			}
			f.mu.Unlock()
		}
	}()
}

// Wait blocks until queued reports are sent (tests, shutdown).
func (f *Feedback) Wait() { f.wg.Wait() }

// DeploymentStatus implements deploy.StatusHook.
func (f *Feedback) DeploymentStatus(orgID, deploymentID string, _ core.DeployStatus) {
	f.submit("dep|"+orgID+"|"+deploymentID, func(ctx context.Context) { f.reportDeployment(ctx, orgID, deploymentID) })
}

// PreviewChanged refreshes the pull request comment of a preview environment.
func (f *Feedback) PreviewChanged(orgID, envID string) {
	f.submit("env|"+orgID+"|"+envID, func(ctx context.Context) { f.reportPreview(ctx, orgID, envID) })
}

// PreviewRefused posts one comment on a pull request whose preview was not created (the org's
// preview limit). msg is plain text written by Berth.
func (f *Feedback) PreviewRefused(orgID string, installationID, repoID int64, repo string, number int, msg string) {
	key := fmt.Sprintf("refused|%s|%d|%d", orgID, repoID, number)
	f.submit(key, func(ctx context.Context) {
		body := commentMarker + "\n**Berth preview not created**\n\n" + msg + "\n"
		if _, err := f.app.UpsertComment(ctx, installationID, repoID, repo, number, 0, body); err != nil {
			f.log.Warn("preview refused comment", "repo", repo, "pr", number, "err", err)
		}
	})
}

func statusFor(st core.DeployStatus) (state, desc string, ok bool) {
	switch st {
	case core.DeployQueued:
		return "pending", "Waiting to deploy", true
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

func (f *Feedback) reportDeployment(ctx context.Context, orgID, depID string) {
	os := f.store.Org(orgID)
	d, err := os.Deployment(ctx, depID)
	if err != nil {
		return
	}
	env, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return
	}
	if env.Kind == core.EnvPreview {
		f.PreviewChanged(orgID, env.ID)
	}
	svc, err := os.Service(ctx, d.ServiceID)
	if err != nil || svc.Source.GitHubRepoID == 0 || !shaRe.MatchString(d.CommitSHA) {
		return
	}
	state, desc, ok := statusFor(d.Status)
	if !ok {
		return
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
			return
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
	if err := f.app.SetStatus(ctx, instID, repoID, repo, d.CommitSHA, st); err != nil {
		f.log.Warn("commit status", "deployment", depID, "err", err)
	}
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

func (f *Feedback) reportPreview(ctx context.Context, orgID, envID string) {
	os := f.store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil || env.Kind != core.EnvPreview || env.PRNumber <= 0 {
		return
	}
	link, err := os.PreviewLink(ctx, envID)
	if err != nil {
		return
	}
	body, err := f.commentBody(ctx, os, env)
	if err != nil {
		f.log.Warn("preview comment", "environment", envID, "err", err)
		return
	}
	id, err := f.app.UpsertComment(ctx, link.InstallationID, link.RepoID, link.RepoFullName, env.PRNumber, link.CommentID, body)
	if err != nil {
		f.log.Warn("preview comment", "environment", envID, "err", err)
		return
	}
	if id == link.CommentID {
		return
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
}

// commentMarker identifies Berth's comment for humans reading the raw markdown.
const commentMarker = "<!-- berth:preview -->"

func plainStatus(st core.DeployStatus) string {
	switch st {
	case "":
		return "Not deployed yet"
	case core.DeployQueued:
		return "Waiting to deploy"
	case core.DeployBuilding:
		return "Building"
	case core.DeployStarting, core.DeployHealthy, core.DeploySwitching:
		return "Starting"
	case core.DeployLive, core.DeploySuperseded:
		return "Ready"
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
	b.WriteString("| Service | Status | Preview |\n|---|---|---|\n")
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
		status := plainStatus(st)
		if env.Status == core.EnvSleeping && len(ds) > 0 {
			status = "Asleep"
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", mdCell(s.Name), status, u)
		rows++
	}
	if rows == 0 {
		b.WriteString("| - | No services in this project | - |\n")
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
