package gitea

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/gitprovider"
)

var _ gitprovider.WebhookParser = ParseWebhook

// header returns the Gitea header, or the Forgejo one when only that is set.
func header(h http.Header, name string) string {
	if v := h.Get("X-Gitea-" + name); v != "" {
		return v
	}
	return h.Get("X-Forgejo-" + name)
}

func verify(h http.Header, body []byte, secret string) bool {
	if secret == "" {
		return false
	}
	got, err := hex.DecodeString(header(h, "Signature"))
	if err != nil || len(got) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), got)
}

type repoPayload struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

type commitPayload struct {
	Message string `json:"message"`
}

type pushPayload struct {
	Ref        string          `json:"ref"`
	After      string          `json:"after"`
	HeadCommit *commitPayload  `json:"head_commit"`
	Commits    []commitPayload `json:"commits"`
	Repository repoPayload     `json:"repository"`
}

type prSide struct {
	Ref  string       `json:"ref"`
	SHA  string       `json:"sha"`
	Repo *repoPayload `json:"repo"`
}

type prPayload struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Number    int    `json:"number"`
		Title     string `json:"title"`
		Merged    bool   `json:"merged"`
		UpdatedAt string `json:"updated_at"`
		Head      prSide `json:"head"`
		Base      prSide `json:"base"`
	} `json:"pull_request"`
}

// ParseWebhook verifies one Gitea or Forgejo delivery and maps push and pull request events.
func ParseWebhook(h http.Header, body []byte, secret, connectionID string) (*gitprovider.Delivery, error) {
	if !verify(h, body, secret) {
		return nil, gitprovider.ErrBadSignature
	}
	id := header(h, "Delivery")
	if id == "" || len(id) > 128 {
		return nil, errors.New("gitea webhook: missing or oversized delivery id")
	}
	event := header(h, "Event")
	d := &gitprovider.Delivery{ID: id, Event: event}

	switch event {
	case "push":
		return parsePush(d, body, connectionID)
	case "pull_request", "pull_request_sync":
		return parsePullRequest(d, header(h, "Event-Type"), body, connectionID)
	}
	return d, nil
}

func parsePush(d *gitprovider.Delivery, body []byte, connectionID string) (*gitprovider.Delivery, error) {
	var p pushPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("gitea webhook: decode push: %w", err)
	}
	branch, ok := strings.CutPrefix(p.Ref, "refs/heads/")
	if !ok || branch == "" {
		return d, nil // tags and other refs
	}
	if strings.Trim(p.After, "0") == "" {
		return d, nil // branch deleted
	}
	if !isSHA(p.After) {
		return nil, errors.New("gitea webhook: push has no valid after SHA")
	}
	if p.Repository.ID == 0 {
		return nil, errors.New("gitea webhook: push has no repository id")
	}
	msg := ""
	switch {
	case p.HeadCommit != nil:
		msg = p.HeadCommit.Message
	case len(p.Commits) > 0:
		msg = p.Commits[len(p.Commits)-1].Message
	}
	msg, _, _ = strings.Cut(msg, "\n")
	d.Push = &gitprovider.PushEvent{
		ConnectionID:  connectionID,
		RepoID:        p.Repository.ID,
		RepoFullName:  p.Repository.FullName,
		DefaultBranch: p.Repository.DefaultBranch,
		Branch:        branch,
		SHA:           p.After,
		Message:       truncate(strings.TrimSpace(msg), 200),
	}
	return d, nil
}

func parsePullRequest(d *gitprovider.Delivery, eventType string, body []byte, connectionID string) (*gitprovider.Delivery, error) {
	var p prPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("gitea webhook: decode pull request: %w", err)
	}
	action := ""
	switch p.Action {
	case "opened":
		action = gitprovider.ActionOpened
	case "reopened":
		action = gitprovider.ActionReopened
	case "synchronized", "synchronize":
		action = gitprovider.ActionSynchronize
	case "closed":
		action = gitprovider.ActionClosed
	case "":
		if eventType == "pull_request_sync" || d.Event == "pull_request_sync" {
			action = gitprovider.ActionSynchronize
		}
	}
	if action == "" {
		return d, nil // labeled, edited, assigned, ...
	}
	pr := p.PullRequest
	if p.Number > 0 {
		pr.Number = p.Number
	}
	if pr.Number <= 0 {
		return nil, errors.New("gitea webhook: pull request has no number")
	}
	if !isSHA(pr.Head.SHA) {
		return nil, errors.New("gitea webhook: pull request head has no valid SHA")
	}
	if pr.Base.Repo == nil || pr.Base.Repo.ID == 0 {
		return nil, errors.New("gitea webhook: pull request has no base repository")
	}
	ev := &gitprovider.PullRequestEvent{
		Action:       action,
		ConnectionID: connectionID,
		RepoID:       pr.Base.Repo.ID,
		RepoFullName: pr.Base.Repo.FullName,
		Number:       pr.Number,
		Title:        pr.Title,
		HeadSHA:      pr.Head.SHA,
		HeadRef:      pr.Head.Ref,
		Merged:       pr.Merged,
	}
	if pr.Head.Repo != nil {
		ev.HeadRepoID = pr.Head.Repo.ID
	}
	if t, err := time.Parse(time.RFC3339, pr.UpdatedAt); err == nil {
		ev.UpdatedAt = t.UTC()
	}
	d.PullRequest = ev
	return d, nil
}
