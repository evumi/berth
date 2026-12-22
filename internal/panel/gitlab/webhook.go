package gitlab

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/panel/gitprovider"
)

const (
	maxDeliveryID = 128
	maxMessage    = 200
	zeroSHA       = "0000000000000000000000000000000000000000"
)

var _ gitprovider.WebhookParser = ParseWebhook

type hookProject struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
	DefaultBranch     string `json:"default_branch"`
}

type pushPayload struct {
	Ref       string      `json:"ref"`
	After     string      `json:"after"`
	ProjectID int64       `json:"project_id"`
	Project   hookProject `json:"project"`
	Commits   []struct {
		ID      string `json:"id"`
		Message string `json:"message"`
	} `json:"commits"`
}

type mrPayload struct {
	Project          hookProject `json:"project"`
	ObjectAttributes struct {
		Action          string `json:"action"`
		OldRev          string `json:"oldrev"`
		IID             int    `json:"iid"`
		Title           string `json:"title"`
		SourceBranch    string `json:"source_branch"`
		SourceProjectID int64  `json:"source_project_id"`
		TargetProjectID int64  `json:"target_project_id"`
		UpdatedAt       string `json:"updated_at"`
		LastCommit      struct {
			ID string `json:"id"`
		} `json:"last_commit"`
	} `json:"object_attributes"`
}

// ParseWebhook checks the shared secret GitLab echoes in X-Gitlab-Token (GitLab does not sign
// bodies) and parses a push or merge request delivery. Everything else is an ignored delivery.
func ParseWebhook(h http.Header, body []byte, secret, connectionID string) (*gitprovider.Delivery, error) {
	got := h.Get("X-Gitlab-Token")
	if secret == "" || subtle.ConstantTimeCompare([]byte(got), []byte(secret)) != 1 {
		return nil, gitprovider.ErrBadSignature
	}
	// Idempotency-Key is stable across retries of one delivery; the event UUID is not.
	id := h.Get("Idempotency-Key")
	if id == "" {
		id = h.Get("X-Gitlab-Event-UUID")
	}
	if id == "" || len(id) > maxDeliveryID {
		return nil, fmt.Errorf("gitlab webhook: missing or oversized delivery id")
	}
	d := &gitprovider.Delivery{ID: id, Event: h.Get("X-Gitlab-Event")}
	switch d.Event {
	case "Push Hook":
		ev, err := parsePush(body, connectionID)
		if err != nil {
			return nil, err
		}
		d.Push = ev
	case "Merge Request Hook":
		ev, err := parseMergeRequest(body, connectionID)
		if err != nil {
			return nil, err
		}
		d.PullRequest = ev
	}
	return d, nil
}

func parsePush(body []byte, connectionID string) (*gitprovider.PushEvent, error) {
	var p pushPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("gitlab webhook: push payload: %w", err)
	}
	branch, ok := strings.CutPrefix(p.Ref, "refs/heads/")
	if !ok || branch == "" || p.After == zeroSHA {
		return nil, nil // tag push or branch deletion
	}
	if !sha40.MatchString(p.After) {
		return nil, fmt.Errorf("gitlab webhook: malformed head sha")
	}
	repoID := p.ProjectID
	if repoID == 0 {
		repoID = p.Project.ID
	}
	msg := ""
	if n := len(p.Commits); n > 0 {
		msg = p.Commits[n-1].Message
	}
	for _, c := range p.Commits {
		if c.ID == p.After {
			msg = c.Message
			break
		}
	}
	return &gitprovider.PushEvent{
		ConnectionID: connectionID, RepoID: repoID, RepoFullName: p.Project.PathWithNamespace,
		DefaultBranch: p.Project.DefaultBranch, Branch: branch, SHA: p.After, Message: firstLine(msg),
	}, nil
}

func parseMergeRequest(body []byte, connectionID string) (*gitprovider.PullRequestEvent, error) {
	var p mrPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, fmt.Errorf("gitlab webhook: merge request payload: %w", err)
	}
	oa := p.ObjectAttributes
	var action string
	merged := false
	switch oa.Action {
	case "open":
		action = gitprovider.ActionOpened
	case "reopen":
		action = gitprovider.ActionReopened
	case "update":
		// Title or label edits also arrive as "update"; only new commits carry an oldrev.
		if oa.OldRev == "" {
			return nil, nil
		}
		action = gitprovider.ActionSynchronize
	case "close":
		action = gitprovider.ActionClosed
	case "merge":
		action, merged = gitprovider.ActionClosed, true
	default:
		return nil, nil
	}
	if !sha40.MatchString(oa.LastCommit.ID) {
		return nil, fmt.Errorf("gitlab webhook: malformed head sha")
	}
	return &gitprovider.PullRequestEvent{
		Action: action, ConnectionID: connectionID, RepoID: oa.TargetProjectID,
		RepoFullName: p.Project.PathWithNamespace, Number: oa.IID, Title: oa.Title,
		HeadSHA: oa.LastCommit.ID, HeadRef: oa.SourceBranch, HeadRepoID: oa.SourceProjectID, Merged: merged,
		UpdatedAt: parseTime(oa.UpdatedAt),
	}, nil
}

// parseTime reads the time formats of GitLab's webhooks: "2026-01-15 12:00:00 UTC" and, in newer
// versions, RFC 3339. Zero for anything else.
func parseTime(s string) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// firstLine is the commit subject, capped at maxMessage bytes on a rune boundary.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if len(s) > maxMessage {
		s = s[:maxMessage]
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}
