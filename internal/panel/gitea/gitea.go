// Package gitea is the gitprovider.Client for Gitea and Forgejo (they share one API), plus the
// parser for their webhook deliveries.
package gitea

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

const (
	maxBody    = 10 << 20 // response cap; an instance is not trusted to stay small
	maxErrBody = 200      // how much of an error body reaches an error message
	pageSize   = 50
	maxRepos   = 1000
	maxPages   = 100 // bounds the loop when an instance caps limit below pageSize
)

type client struct {
	api   string
	token string
	hc    *http.Client
}

// New returns a client for the instance at baseURL. hc comes from the caller because it
// enforces the address policy for outbound connections.
func New(baseURL, token string, hc *http.Client) gitprovider.Client {
	return &client{api: strings.TrimRight(baseURL, "/") + "/api/v1", token: token, hc: hc}
}

var _ gitprovider.Client = (*client)(nil)

// repoName is what a full name must look like before it goes into a URL path.
var repoName = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// repoPath validates owner/name and returns the API path of the repository.
func repoPath(repo *gitprovider.Repo) (string, error) {
	if repo == nil || !repoName.MatchString(repo.FullName) {
		return "", errors.New("gitea: repository full name is not owner/name")
	}
	for _, part := range strings.Split(repo.FullName, "/") {
		if part == "." || part == ".." {
			return "", errors.New("gitea: repository full name is not owner/name")
		}
	}
	return "/repos/" + repo.FullName, nil
}

// do sends one JSON request. in and out may be nil. The token only ever travels in the header,
// so no error built here can contain it.
func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("gitea: encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, body)
	if err != nil {
		return fmt.Errorf("gitea: build request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("gitea: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusError(method, path, resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
		return fmt.Errorf("gitea: %s %s: decode response: %w", method, path, err)
	}
	return nil
}

func statusError(method, path string, resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("gitea: %s %s: %w", method, path, core.ErrNotFound)
	case http.StatusUnauthorized:
		return fmt.Errorf("gitea: %s %s: %w", method, path, gitprovider.ErrUnauthorized)
	case http.StatusForbidden:
		return fmt.Errorf("gitea: %s %s: %w", method, path, gitprovider.ErrForbidden)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBody))
	return fmt.Errorf("gitea: %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
}

func (c *client) Validate(ctx context.Context) (*gitprovider.TokenInfo, error) {
	var u struct {
		Login string `json:"login"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, &u); err != nil {
		return nil, err
	}
	// Gitea does not report a token's scopes reliably, so Missing stays empty.
	return &gitprovider.TokenInfo{Account: u.Login}, nil
}

type apiRepo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	HTMLURL       string `json:"html_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Permissions   struct {
		Admin bool `json:"admin"`
	} `json:"permissions"`
}

func (r apiRepo) repo() gitprovider.Repo {
	return gitprovider.Repo{ID: r.ID, FullName: r.FullName, CloneURL: r.CloneURL, WebURL: r.HTMLURL,
		DefaultBranch: r.DefaultBranch, Private: r.Private, CanAdmin: r.Permissions.Admin}
}

func (c *client) Repos(ctx context.Context) ([]gitprovider.Repo, error) {
	var out []gitprovider.Repo
	for page := 1; page <= maxPages && len(out) < maxRepos; page++ {
		var batch []apiRepo
		path := fmt.Sprintf("/user/repos?limit=%d&page=%d", pageSize, page)
		if err := c.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			if len(out) == maxRepos {
				break
			}
			out = append(out, r.repo())
		}
	}
	return out, nil
}

func (c *client) Repo(ctx context.Context, id int64) (*gitprovider.Repo, error) {
	var r apiRepo
	if err := c.do(ctx, http.MethodGet, "/repositories/"+strconv.FormatInt(id, 10), nil, &r); err != nil {
		return nil, err
	}
	repo := r.repo()
	return &repo, nil
}

func (c *client) BranchHead(ctx context.Context, repo *gitprovider.Repo, branch string) (string, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return "", err
	}
	var b struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := c.do(ctx, http.MethodGet, rp+"/branches/"+url.PathEscape(branch), nil, &b); err != nil {
		return "", err
	}
	if !isSHA(b.Commit.ID) {
		return "", errors.New("gitea: branch head is not a commit SHA")
	}
	return b.Commit.ID, nil
}

func (c *client) CreateHook(ctx context.Context, repo *gitprovider.Repo, hookURL, secret string) (int64, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return 0, err
	}
	in := map[string]any{
		"type":   "gitea",
		"active": true,
		"events": []string{"push", "pull_request"},
		"config": map[string]string{"url": hookURL, "content_type": "json", "secret": secret},
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, rp+"/hooks", in, &out); err != nil {
		return 0, err
	}
	return out.ID, nil
}

func (c *client) DeleteHook(ctx context.Context, repo *gitprovider.Repo, hookID int64) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	err = c.do(ctx, http.MethodDelete, rp+"/hooks/"+strconv.FormatInt(hookID, 10), nil, nil)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	return err
}

func (c *client) SetStatus(ctx context.Context, repo *gitprovider.Repo, sha string, st gitprovider.CommitStatus) error {
	rp, err := repoPath(repo)
	if err != nil {
		return err
	}
	if !isSHA(sha) {
		return errors.New("gitea: status needs a full commit SHA")
	}
	switch st.State {
	case "pending", "success", "failure", "error": // Gitea uses the same words
	default:
		return fmt.Errorf("gitea: unknown commit status state %q", st.State)
	}
	in := map[string]string{
		"state":       st.State,
		"target_url":  st.TargetURL,
		"description": truncate(st.Description, 140),
		"context":     st.Context,
	}
	return c.do(ctx, http.MethodPost, rp+"/statuses/"+sha, in, nil)
}

func (c *client) UpsertComment(ctx context.Context, repo *gitprovider.Repo, number int, commentID int64, body string) (int64, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return 0, err
	}
	in := map[string]string{"body": body}
	var out struct {
		ID int64 `json:"id"`
	}
	if commentID > 0 {
		err := c.do(ctx, http.MethodPatch, rp+"/issues/comments/"+strconv.FormatInt(commentID, 10), in, &out)
		if err == nil {
			return commentID, nil
		}
		if !errors.Is(err, core.ErrNotFound) {
			return 0, err
		}
		// The comment was deleted by a person: post a fresh one.
	}
	if err := c.do(ctx, http.MethodPost, rp+"/issues/"+strconv.Itoa(number)+"/comments", in, &out); err != nil {
		return 0, err
	}
	return out.ID, nil
}

func (c *client) PullHeadRef(number int) string { return "refs/pull/" + strconv.Itoa(number) + "/head" }

func isSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

// truncate cuts s to at most n runes.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func (c *client) PullRequest(ctx context.Context, repo *gitprovider.Repo, number int) (*gitprovider.PullRequestInfo, error) {
	rp, err := repoPath(repo)
	if err != nil {
		return nil, err
	}
	var pr struct {
		State     string `json:"state"` // open | closed
		Merged    bool   `json:"merged"`
		UpdatedAt string `json:"updated_at"`
		Head      struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo *struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Repo struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"base"`
	}
	if err := c.do(ctx, http.MethodGet, rp+"/pulls/"+strconv.Itoa(number), nil, &pr); err != nil {
		return nil, err
	}
	if !isSHA(pr.Head.SHA) {
		return nil, fmt.Errorf("gitea: pull request %d: malformed head sha", number)
	}
	info := &gitprovider.PullRequestInfo{HeadSHA: strings.ToLower(pr.Head.SHA), HeadRef: pr.Head.Ref, BaseRepoID: pr.Base.Repo.ID,
		Open: pr.State == "open", Merged: pr.Merged}
	if pr.Head.Repo != nil {
		info.HeadRepoID = pr.Head.Repo.ID
	}
	if t, err := time.Parse(time.RFC3339, pr.UpdatedAt); err == nil {
		info.UpdatedAt = t.UTC()
	}
	return info, nil
}
