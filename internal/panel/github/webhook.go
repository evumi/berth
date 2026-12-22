package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/store"
)

// The event types are provider-neutral (gitprovider); GitHub events carry InstallationID and
// no ConnectionID.
type (
	PushEvent        = gitprovider.PushEvent
	PullRequestEvent = gitprovider.PullRequestEvent
	EventHandler     = gitprovider.EventHandler
)

// WorkflowJobEvent carries verified GitHub workflow_job webhook fields to internal/panel/ghrunner.
type WorkflowJobEvent struct {
	Action         string
	InstallationID int64
	RepoID         int64
	RepoFullName   string
	IsPrivate      bool
	RunID          int64
	JobID          int64
	HeadSHA        string
	Status         string
	Conclusion     string
	Labels         []string
	// RunnerName is the runner GitHub gave the job; empty until one has it.
	RunnerName string
}

// Webhook serves POST /api/v1/github/webhook.
type Webhook struct {
	WorkflowRuns interface {
		WorkflowRun(context.Context, string, int64, int64) error
	}
	WorkflowJobs interface {
		HandleWorkflowJob(context.Context, string, WorkflowJobEvent) error
	}
	App     *App
	Store   store.Store
	Handler EventHandler
	Log     *slog.Logger
	Now     func() time.Time
	// Timeout bounds processing of one event (default 2 min). Events are processed after the
	// response so GitHub's 10 s delivery timeout is never hit.
	Timeout time.Duration

	wg       sync.WaitGroup
	mu       sync.Mutex // orders begin's wg.Add before Drain's Wait
	draining bool
}

// begin counts an event in, unless Drain has started (a WaitGroup must not be added to while
// it is waited on from zero; an HTTP shutdown that timed out can leave handlers running).
func (h *Webhook) begin() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return false
	}
	h.wg.Add(1)
	return true
}

// MaxPayload is GitHub's maximum webhook payload size.
const MaxPayload = 25 << 20

// VerifySignature checks X-Hub-Signature-256 ("sha256=<hex>") over body in constant time. An
// empty secret never verifies.
func VerifySignature(secret string, body []byte, header string) bool {
	if secret == "" {
		return false
	}
	hexSig, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return false
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hmac.Equal(got, m.Sum(nil))
}

func (h *Webhook) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Webhook) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func plain(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

func (h *Webhook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		plain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	secret := h.App.WebhookSecret()
	if secret == "" {
		plain(w, http.StatusServiceUnavailable, "webhooks are disabled: no webhook secret is configured")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxPayload))
	if err != nil {
		plain(w, http.StatusRequestEntityTooLarge, "payload too large")
		return
	}
	if !VerifySignature(secret, body, r.Header.Get("X-Hub-Signature-256")) {
		plain(w, http.StatusUnauthorized, "invalid signature")
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	event := r.Header.Get("X-GitHub-Event")
	if delivery == "" || len(delivery) > 128 || event == "" {
		plain(w, http.StatusBadRequest, "missing delivery id or event")
		return
	}
	timeout := h.Timeout
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	// Replays are recognised by delivery id and by the signed body itself (the delivery id is
	// not signed). A claim still processing after timeout+1 min died with a panel restart.
	if !h.begin() {
		w.Header().Set("Retry-After", "60")
		plain(w, http.StatusServiceUnavailable, "the panel is shutting down; retry later")
		return
	}
	handed := false
	defer func() {
		if !handed {
			h.wg.Done()
		}
	}()
	sum := sha256.Sum256(body)
	now := h.now()
	fresh, err := h.Store.System().ClaimWebhookDelivery(r.Context(), delivery, hex.EncodeToString(sum[:]), now, now.Add(-timeout-time.Minute))
	if errors.Is(err, store.ErrDeliveryInProgress) {
		// The first copy may still fail and be forgotten; a 2xx would make GitHub drop this one.
		w.Header().Set("Retry-After", "60")
		plain(w, http.StatusServiceUnavailable, "this delivery is still being processed; retry later")
		return
	}
	if err != nil {
		h.log().Error("record webhook delivery", "err", err)
		plain(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !fresh {
		plain(w, http.StatusOK, "duplicate delivery ignored")
		return
	}
	handed = true
	go func() {
		defer h.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		err := h.Handle(ctx, event, body)
		if err != nil {
			h.log().Warn("webhook event failed; a redelivery from GitHub will process it again", "event", event, "delivery", delivery, "err", err)
		}
		fctx, fcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer fcancel()
		if ferr := h.Store.System().FinishWebhookDelivery(fctx, delivery, err == nil, h.now()); ferr != nil {
			h.log().Error("record webhook delivery", "delivery", delivery, "err", ferr)
		}
	}()
	plain(w, http.StatusAccepted, "accepted")
}

// Wait blocks until every accepted event has been processed (tests, shutdown).
func (h *Webhook) Wait() { h.wg.Wait() }

// Drain waits like Wait, but at most until ctx ends (shutdown: the store must stay open until
// accepted events are processed and their deliveries recorded). It reports whether every
// event finished.
func (h *Webhook) Drain(ctx context.Context) bool {
	h.mu.Lock()
	h.draining = true
	h.mu.Unlock()
	done := make(chan struct{})
	go func() { h.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

type payload struct {
	WorkflowRun struct {
		ID int64 `json:"id"`
	} `json:"workflow_run"`
	WorkflowJob struct {
		ID         int64    `json:"id"`
		RunID      int64    `json:"run_id"`
		HeadSHA    string   `json:"head_sha"`
		Status     string   `json:"status"`
		Conclusion string   `json:"conclusion"`
		Labels     []string `json:"labels"`
		RunnerName string   `json:"runner_name"`
	} `json:"workflow_job"`
	Action       string `json:"action"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
	Repository struct {
		ID            int64           `json:"id"`
		FullName      string          `json:"full_name"`
		DefaultBranch string          `json:"default_branch"`
		Private       bool            `json:"private"`
		PushedAt      json.RawMessage `json:"pushed_at"` // unix seconds in push events, RFC 3339 elsewhere
	} `json:"repository"`
	// push
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Deleted    bool   `json:"deleted"`
	HeadCommit *struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	} `json:"head_commit"`
	// pull_request
	Number      int `json:"number"`
	PullRequest struct {
		Title     string          `json:"title"`
		Merged    bool            `json:"merged"`
		UpdatedAt json.RawMessage `json:"updated_at"`
		Head      struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo *struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Repo struct {
				ID       int64  `json:"id"`
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	} `json:"pull_request"`
	// installation / installation_repositories
	Repositories        []struct{ ID int64 } `json:"repositories"`
	RepositoriesRemoved []struct{ ID int64 } `json:"repositories_removed"`
}

// Handle processes one verified event.
func (h *Webhook) Handle(ctx context.Context, event string, body []byte) error {
	var p payload
	if err := json.Unmarshal(body, &p); err != nil {
		return errors.New("malformed payload")
	}
	if p.Installation.ID == 0 {
		return nil // e.g. ping, or an event not tied to an installation
	}
	inst, err := h.Store.System().InstallationByGitHubID(ctx, p.Installation.ID)
	if errors.Is(err, core.ErrNotFound) {
		return nil // an installation no org has connected (yet)
	}
	if err != nil {
		return err
	}
	org := inst.OrgID
	os := h.Store.Org(org)
	switch event {
	case "workflow_run":
		if h.WorkflowRuns == nil || p.WorkflowRun.ID <= 0 || p.Repository.ID <= 0 {
			return nil
		}
		return h.WorkflowRuns.WorkflowRun(ctx, org, p.Repository.ID, p.WorkflowRun.ID)
	case "workflow_job":
		if h.WorkflowJobs == nil || p.WorkflowJob.ID <= 0 || p.Repository.ID <= 0 {
			return nil
		}
		return h.WorkflowJobs.HandleWorkflowJob(ctx, org, WorkflowJobEvent{
			Action:         p.Action,
			InstallationID: p.Installation.ID,
			RepoID:         p.Repository.ID,
			RepoFullName:   p.Repository.FullName,
			IsPrivate:      p.Repository.Private,
			RunID:          p.WorkflowJob.RunID,
			JobID:          p.WorkflowJob.ID,
			HeadSHA:        p.WorkflowJob.HeadSHA,
			Status:         p.WorkflowJob.Status,
			Conclusion:     p.WorkflowJob.Conclusion,
			Labels:         p.WorkflowJob.Labels,
			RunnerName:     p.WorkflowJob.RunnerName,
		})
	case "installation":
		h.App.Forget(p.Installation.ID)
		if p.Action == "deleted" {
			ids := make([]int64, 0, len(p.Repositories))
			for _, r := range p.Repositories {
				ids = append(ids, r.ID)
			}
			if err := disconnectRepos(ctx, os, ids); err != nil {
				return err
			}
			if err := os.DeleteInstallation(ctx, p.Installation.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
			h.log().Info("GitHub App installation removed", "org", org, "installation", p.Installation.ID)
		}
		return nil
	case "installation_repositories":
		h.App.Forget(p.Installation.ID)
		if p.Action == "removed" {
			ids := make([]int64, 0, len(p.RepositoriesRemoved))
			for _, r := range p.RepositoriesRemoved {
				ids = append(ids, r.ID)
			}
			return disconnectRepos(ctx, os, ids)
		}
		return nil
	case "push":
		branch, ok := strings.CutPrefix(p.Ref, "refs/heads/")
		if !ok || p.Deleted || !shaRe.MatchString(p.After) || p.Repository.ID == 0 {
			return nil
		}
		ev := PushEvent{InstallationID: p.Installation.ID, RepoID: p.Repository.ID, RepoFullName: p.Repository.FullName,
			DefaultBranch: p.Repository.DefaultBranch, Branch: branch, SHA: p.After, PushedAt: parseTime(p.Repository.PushedAt)}
		if p.HeadCommit != nil {
			ev.Message = firstLine(p.HeadCommit.Message)
		}
		return h.Handler.Push(ctx, org, ev)
	case "pull_request":
		switch p.Action {
		case "opened", "reopened", "synchronize", "closed":
		default:
			return nil
		}
		pr := p.PullRequest
		if p.Number <= 0 || pr.Base.Repo.ID == 0 || !shaRe.MatchString(pr.Head.SHA) {
			return nil
		}
		ev := PullRequestEvent{Action: p.Action, InstallationID: p.Installation.ID, RepoID: pr.Base.Repo.ID,
			RepoFullName: pr.Base.Repo.FullName, Number: p.Number, Title: pr.Title, HeadSHA: pr.Head.SHA,
			HeadRef: pr.Head.Ref, Merged: pr.Merged, UpdatedAt: parseTime(pr.UpdatedAt)}
		if pr.Head.Repo != nil {
			ev.HeadRepoID = pr.Head.Repo.ID
		}
		return h.Handler.PullRequest(ctx, org, ev)
	}
	return nil
}

// disconnectRepos clears the GitHub link of the org's services for repositories the app lost
// access to. The repository URL stays, so public repositories keep deploying anonymously.
func disconnectRepos(ctx context.Context, os store.OrgStore, repoIDs []int64) error {
	for _, id := range repoIDs {
		if id == 0 {
			continue
		}
		svcs, err := os.ServicesByRepo(ctx, core.RepoRef{ID: id})
		if err != nil {
			return err
		}
		for _, s := range svcs {
			s.Source.GitHubRepoID = 0
			if err := os.UpdateService(ctx, &s); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseTime(raw json.RawMessage) time.Time {
	var n int64
	if json.Unmarshal(raw, &n) == nil && n > 0 {
		return time.Unix(n, 0).UTC()
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
