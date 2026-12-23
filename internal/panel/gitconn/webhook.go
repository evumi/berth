package gitconn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitea"
	"github.com/evumi/berth/internal/panel/gitlab"
	"github.com/evumi/berth/internal/panel/gitprovider"
	"github.com/evumi/berth/internal/panel/store"
)

// Webhook serves POST /api/v1/git/webhook/{connection}. The org comes from the connection
// row, never from the payload; events then run through the same preview pipeline as GitHub's
// (stale pushes, already-deployed commits, preview limits, fork approval).
type Webhook struct {
	M       *Manager
	Handler gitprovider.EventHandler
	// Timeout bounds processing of one event (default 2 min). Events are processed after the
	// response: providers time deliveries out after about 10 s.
	Timeout time.Duration
	// Parsers overrides the providers' parsers (tests).
	Parsers map[core.GitProvider]gitprovider.WebhookParser

	wg       sync.WaitGroup
	mu       sync.Mutex
	draining bool
}

func (h *Webhook) begin() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return false
	}
	h.wg.Add(1)
	return true
}

func plain(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

func (h *Webhook) parser(p core.GitProvider) gitprovider.WebhookParser {
	if f, ok := h.Parsers[p]; ok {
		return f
	}
	switch p {
	case core.GitProviderGitLab:
		return gitlab.ParseWebhook
	case core.GitProviderGitea:
		return gitea.ParseWebhook
	}
	return nil
}

// Serve handles one delivery for connection connID.
func (h *Webhook) Serve(w http.ResponseWriter, r *http.Request, connID string) {
	if r.Method != http.MethodPost {
		plain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if connID == "" || len(connID) > 64 {
		plain(w, http.StatusNotFound, "unknown connection")
		return
	}
	ctx := r.Context()
	org, err := h.M.cfg.Store.System().GitConnectionOrg(ctx, connID)
	var conn *core.GitConnection
	if err == nil {
		conn, err = h.M.cfg.Store.Org(org).GitConnection(ctx, connID)
	}
	if errors.Is(err, core.ErrNotFound) {
		plain(w, http.StatusNotFound, "unknown connection")
		return
	}
	if err != nil {
		h.M.log.Error("load Git connection for a webhook", "err", err)
		plain(w, http.StatusInternalServerError, "internal error")
		return
	}
	parse := h.parser(conn.Provider)
	if parse == nil {
		plain(w, http.StatusNotFound, "unknown connection")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, gitprovider.MaxPayload))
	if err != nil {
		plain(w, http.StatusRequestEntityTooLarge, "payload too large")
		return
	}
	secret, err := h.M.webhookSecret(ctx, conn)
	if err != nil {
		h.M.log.Error("open Git webhook secret", "connection", conn.ID, "err", err)
		plain(w, http.StatusInternalServerError, "internal error")
		return
	}
	d, err := parse(r.Header, body, secret, conn.ID)
	if errors.Is(err, gitprovider.ErrBadSignature) {
		plain(w, http.StatusUnauthorized, "invalid signature")
		return
	}
	if err != nil {
		plain(w, http.StatusBadRequest, "malformed delivery")
		return
	}
	if d.Push == nil && d.PullRequest == nil {
		plain(w, http.StatusOK, "ignored")
		return
	}
	timeout := h.Timeout
	if timeout == 0 {
		timeout = WebhookTimeout
	}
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
	// Delivery ids are only unique per instance: prefix the connection. GitLab's token does
	// not bind the body, so the body hash check matters as much as the id.
	delivery := "git:" + conn.ID + ":" + d.ID
	sum := sha256.Sum256(append([]byte(conn.ID+"\n"), body...))
	now := time.Now()
	fresh, err := h.M.cfg.Store.System().ClaimWebhookDelivery(ctx, delivery, hex.EncodeToString(sum[:]), now, now.Add(-timeout-time.Minute))
	if errors.Is(err, store.ErrDeliveryInProgress) {
		w.Header().Set("Retry-After", "60")
		plain(w, http.StatusServiceUnavailable, "this delivery is still being processed; retry later")
		return
	}
	if err != nil {
		h.M.log.Error("record Git webhook delivery", "err", err)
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
		var err error
		switch {
		case d.Push != nil:
			var current bool
			if current, err = h.M.pushIsHead(ctx, conn, d.Push); err == nil && current {
				err = h.Handler.Push(ctx, org, *d.Push)
			} else if err == nil {
				h.M.log.Info("ignoring a push that is no longer the branch head", "connection", conn.ID, "repo", d.Push.RepoID, "branch", d.Push.Branch, "sha", d.Push.SHA)
			}
		case d.PullRequest != nil:
			var current bool
			if current, err = h.M.verifyPull(ctx, conn, d.PullRequest); err == nil && current {
				err = h.Handler.PullRequest(ctx, org, *d.PullRequest)
			} else if err == nil {
				h.M.log.Info("ignoring a pull request event the instance does not confirm", "connection", conn.ID, "repo", d.PullRequest.RepoID, "number", d.PullRequest.Number, "action", d.PullRequest.Action)
			}
		}
		if err != nil {
			h.M.log.Warn("Git webhook event failed; a redelivery will process it again", "connection", conn.ID, "event", d.Event, "err", err)
		}
		fctx, fcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer fcancel()
		if ferr := h.M.cfg.Store.System().FinishWebhookDelivery(fctx, delivery, err == nil, time.Now()); ferr != nil {
			h.M.log.Error("record Git webhook delivery", "delivery", delivery, "err", ferr)
		}
	}()
	plain(w, http.StatusAccepted, "accepted")
}

// WebhookTimeout bounds the processing of one accepted event (Webhook.Timeout's default).
const WebhookTimeout = 2 * time.Minute

// Wait blocks until every accepted event has been processed (tests).
func (h *Webhook) Wait() { h.wg.Wait() }

// Drain waits like Wait, but at most until ctx ends (shutdown).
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

// ConnectionFromPath returns the connection id of a webhook request path (chi routes pass it
// directly; this is for plain muxes).
func ConnectionFromPath(p string) string {
	id, _ := strings.CutPrefix(p, WebhookPath)
	return strings.Trim(id, "/")
}

// pushIsHead checks a push against the branch's current head on the instance. Neither GitLab
// nor Gitea says when a push happened, so a delivery retried after a newer push (or a replayed
// body) would otherwise roll production back: only the commit the branch points at now is
// deployed. A push that is the head is stamped with the time it was checked, which records the push head (resume of a
// paused service, production status) and orders it after every earlier one.
func (m *Manager) pushIsHead(ctx context.Context, conn *core.GitConnection, ev *gitprovider.PushEvent) (bool, error) {
	cl, err := m.Client(ctx, conn)
	if err != nil {
		return false, err
	}
	repo, err := cl.Repo(ctx, ev.RepoID)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The head is known to be current as of now, not of when a slow answer arrives.
	asked := time.Now().UTC()
	head, err := cl.BranchHead(ctx, repo, ev.Branch)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil // the branch was deleted since
	}
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(head, ev.SHA) {
		return false, nil
	}
	ev.PushedAt = asked
	return true, nil
}

// verifyPull replaces the event's head and fork fields with what the instance reports for the
// pull/merge request. The hook secret is shared by every repository of the connection and
// visible to their admins, so a signed payload alone must not decide whether code comes from
// a fork (rule 7). An event whose action contradicts the request's state (a "close" of an open
// one, an "open" of a closed one) is a stale or forged delivery and is ignored.
func (m *Manager) verifyPull(ctx context.Context, conn *core.GitConnection, ev *gitprovider.PullRequestEvent) (bool, error) {
	info, repo, err := m.pullFromInstance(ctx, conn, ev)
	if err != nil {
		// Closing only ever removes a preview: when the instance cannot be asked (expired token,
		// outage), a close still tears it down rather than leave the branch's code running.
		// Nothing is ever deployed on an unverified event, and its unverified timestamp must
		// never be recorded in git_push_heads.
		if ev.Action == gitprovider.ActionClosed {
			ev.UpdatedAt = time.Time{}
			m.log.Warn("closing a preview on an unverified close event: the instance could not be asked", "connection", conn.ID, "repo", ev.RepoID, "number", ev.Number, "err", err)
			return true, nil
		}
		return false, err
	}
	if info == nil || info.BaseRepoID != ev.RepoID {
		return false, nil
	}
	if (ev.Action == gitprovider.ActionClosed) == info.Open {
		return false, nil
	}
	ev.HeadSHA, ev.HeadRef, ev.HeadRepoID, ev.Merged = strings.ToLower(info.HeadSHA), info.HeadRef, info.HeadRepoID, info.Merged
	ev.RepoFullName = repo.FullName
	ev.UpdatedAt = info.UpdatedAt
	return true, nil
}

// pullFromInstance reads the pull/merge request; nil info (and nil error) when the instance
// does not know the repository or the request.
func (m *Manager) pullFromInstance(ctx context.Context, conn *core.GitConnection, ev *gitprovider.PullRequestEvent) (*gitprovider.PullRequestInfo, *gitprovider.Repo, error) {
	cl, err := m.Client(ctx, conn)
	if err != nil {
		return nil, nil, err
	}
	repo, err := cl.Repo(ctx, ev.RepoID)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := cl.PullRequest(ctx, repo, ev.Number)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return info, repo, nil
}
