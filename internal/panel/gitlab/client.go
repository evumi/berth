// Package gitlab is the gitprovider.Client for GitLab (gitlab.com and self-managed, API v4)
// and the parser of its webhook deliveries.
package gitlab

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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

const (
	maxBody        = 10 << 20
	pageSize       = 100
	maxRepos       = 1000
	maxDescription = 255
	// developerAccess is GitLab's Developer role: the lowest that can push and read CI results.
	developerAccess  = 30
	maintainerAccess = 40
)

// requiredScopes: "api" covers repository reads, hooks, commit statuses and notes.
var requiredScopes = []string{"api"}

var sha40 = regexp.MustCompile(`^[0-9a-f]{40}$`)

type client struct {
	base  string // <instance>/api/v4
	token string
	hc    *http.Client
}

// New returns a client for the instance at baseURL. hc is the caller's (it enforces the address
// policy); the token travels only in the PRIVATE-TOKEN header.
func New(baseURL, token string, hc *http.Client) gitprovider.Client {
	return &client{base: strings.TrimRight(baseURL, "/") + "/api/v4", token: token, hc: hc}
}

// statusError is a non-2xx answer that has no dedicated mapping.
type statusError struct {
	Status int
	Body   string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("gitlab: unexpected status %d: %s", e.Status, e.Body)
}

// do sends one request; in (if non-nil) is the JSON body, out (if non-nil) receives the answer.
func (c *client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("gitlab: encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return fmt.Errorf("gitlab: build request: %w", err)
	}
	req.Header.Set("PRIVATE-TOKEN", c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// url.Error carries the URL, which holds no secret; the token is only in a header.
		return fmt.Errorf("gitlab: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("gitlab: read %s %s: %w", method, path, err)
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("gitlab: %s %s: %w", method, path, core.ErrNotFound)
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("gitlab: %s %s: %w", method, path, gitprovider.ErrUnauthorized)
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("gitlab: %s %s: %w", method, path, gitprovider.ErrForbidden)
	default:
		b := data
		if len(b) > 200 {
			b = b[:200]
		}
		return fmt.Errorf("gitlab: %s %s: %w", method, path, &statusError{Status: resp.StatusCode, Body: string(b)})
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("gitlab: decode %s %s: %w", method, path, err)
	}
	return nil
}

func projectPath(id int64) string { return "/projects/" + strconv.FormatInt(id, 10) }

type access struct {
	AccessLevel int `json:"access_level"`
}

type project struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
	HTTPURLToRepo     string `json:"http_url_to_repo"`
	WebURL            string `json:"web_url"`
	DefaultBranch     string `json:"default_branch"`
	Visibility        string `json:"visibility"`
	Permissions       struct {
		ProjectAccess *access `json:"project_access"`
		GroupAccess   *access `json:"group_access"`
	} `json:"permissions"`
}

func (p project) repo() gitprovider.Repo {
	admin := (p.Permissions.ProjectAccess != nil && p.Permissions.ProjectAccess.AccessLevel >= maintainerAccess) ||
		(p.Permissions.GroupAccess != nil && p.Permissions.GroupAccess.AccessLevel >= maintainerAccess)
	return gitprovider.Repo{
		ID: p.ID, FullName: p.PathWithNamespace, CloneURL: p.HTTPURLToRepo, WebURL: p.WebURL,
		DefaultBranch: p.DefaultBranch, Private: p.Visibility != "public", CanAdmin: admin,
	}
}

func (c *client) Validate(ctx context.Context) (*gitprovider.TokenInfo, error) {
	var user struct {
		Username string `json:"username"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, nil, &user); err != nil {
		return nil, err
	}
	info := &gitprovider.TokenInfo{Account: user.Username}
	var self struct {
		Scopes    []string `json:"scopes"`
		ExpiresAt *string  `json:"expires_at"`
	}
	err := c.do(ctx, http.MethodGet, "/personal_access_tokens/self", nil, nil, &self)
	if err != nil {
		// Older GitLab has no such endpoint; the token still works, we just cannot inspect it.
		if isNotFoundOrForbidden(err) {
			return info, nil
		}
		return nil, err
	}
	for _, s := range requiredScopes {
		if !slices.Contains(self.Scopes, s) {
			info.Missing = append(info.Missing, s)
		}
	}
	if self.ExpiresAt != nil && *self.ExpiresAt != "" {
		t, err := time.Parse(time.DateOnly, *self.ExpiresAt)
		if err != nil {
			return nil, fmt.Errorf("gitlab: token expiry %q: %w", *self.ExpiresAt, err)
		}
		info.ExpiresAt = t.UTC()
	}
	return info, nil
}

func isNotFoundOrForbidden(err error) bool {
	return errors.Is(err, core.ErrNotFound) || errors.Is(err, gitprovider.ErrForbidden)
}

func (c *client) Repos(ctx context.Context) ([]gitprovider.Repo, error) {
	var out []gitprovider.Repo
	for page := 1; len(out) < maxRepos; page++ {
		q := url.Values{
			"membership": {"true"}, "per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(page)},
			"simple": {"false"}, "min_access_level": {strconv.Itoa(developerAccess)},
		}
		var ps []project
		if err := c.do(ctx, http.MethodGet, "/projects", q, nil, &ps); err != nil {
			return nil, err
		}
		for _, p := range ps {
			out = append(out, p.repo())
		}
		if len(ps) < pageSize {
			break
		}
	}
	if len(out) > maxRepos {
		out = out[:maxRepos]
	}
	return out, nil
}

func (c *client) Repo(ctx context.Context, id int64) (*gitprovider.Repo, error) {
	var p project
	if err := c.do(ctx, http.MethodGet, projectPath(id), nil, nil, &p); err != nil {
		return nil, err
	}
	r := p.repo()
	return &r, nil
}

func (c *client) BranchHead(ctx context.Context, repo *gitprovider.Repo, branch string) (string, error) {
	var b struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := c.do(ctx, http.MethodGet, projectPath(repo.ID)+"/repository/branches/"+url.PathEscape(branch), nil, nil, &b); err != nil {
		return "", err
	}
	if !sha40.MatchString(b.Commit.ID) {
		return "", fmt.Errorf("gitlab: branch %q: malformed commit id", branch)
	}
	return b.Commit.ID, nil
}

func (c *client) CreateHook(ctx context.Context, repo *gitprovider.Repo, hookURL, secret string) (int64, error) {
	in := map[string]any{
		"url": hookURL, "token": secret,
		"push_events": true, "merge_requests_events": true, "tag_push_events": false,
		"enable_ssl_verification": true,
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, projectPath(repo.ID)+"/hooks", nil, in, &out); err != nil {
		return 0, err
	}
	if out.ID == 0 {
		return 0, fmt.Errorf("gitlab: create hook: no id in answer")
	}
	return out.ID, nil
}

func (c *client) DeleteHook(ctx context.Context, repo *gitprovider.Repo, hookID int64) error {
	err := c.do(ctx, http.MethodDelete, projectPath(repo.ID)+"/hooks/"+strconv.FormatInt(hookID, 10), nil, nil, nil)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	return err
}

// gitlabState maps Berth's states to GitLab's (pending, running, success, failed, canceled).
func gitlabState(s string) string {
	switch s {
	case "success":
		return "success"
	case "failure":
		return "failed"
	case "error":
		return "canceled"
	default:
		return "pending"
	}
}

func (c *client) SetStatus(ctx context.Context, repo *gitprovider.Repo, sha string, st gitprovider.CommitStatus) error {
	if !sha40.MatchString(sha) {
		return fmt.Errorf("gitlab: set status: malformed sha")
	}
	in := map[string]string{"state": gitlabState(st.State), "name": st.Context}
	if st.TargetURL != "" {
		in["target_url"] = st.TargetURL
	}
	if st.Description != "" {
		in["description"] = truncate(st.Description, maxDescription)
	}
	err := c.do(ctx, http.MethodPost, projectPath(repo.ID)+"/statuses/"+sha, nil, in, nil)
	var se *statusError
	// GitLab refuses to set the state a status already has; for us that is the goal reached.
	if errors.As(err, &se) && se.Status == http.StatusBadRequest && strings.Contains(se.Body, "Cannot transition status") {
		return nil
	}
	return err
}

// truncate cuts s to at most n runes.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (c *client) UpsertComment(ctx context.Context, repo *gitprovider.Repo, number int, commentID int64, body string) (int64, error) {
	base := projectPath(repo.ID) + "/merge_requests/" + strconv.Itoa(number) + "/notes"
	in := map[string]string{"body": body}
	if commentID > 0 {
		var out struct {
			ID int64 `json:"id"`
		}
		err := c.do(ctx, http.MethodPut, base+"/"+strconv.FormatInt(commentID, 10), nil, in, &out)
		if err == nil {
			return commentID, nil
		}
		if !errors.Is(err, core.ErrNotFound) {
			return 0, err
		}
		// The note was deleted: fall through and post a new one.
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, base, nil, in, &out); err != nil {
		return 0, err
	}
	return out.ID, nil
}

func (c *client) PullHeadRef(number int) string {
	return "refs/merge-requests/" + strconv.Itoa(number) + "/head"
}

var _ gitprovider.DeployTokenIssuer = (*client)(nil)

// CreateDeployToken mints a project deploy token that can only read the repository (needs the
// connection token's api scope and Maintainer role on the project).
func (c *client) CreateDeployToken(ctx context.Context, repo *gitprovider.Repo, name string, expiresAt time.Time) (*gitprovider.DeployToken, error) {
	in := map[string]any{"name": name, "scopes": []string{"read_repository"}, "expires_at": expiresAt.UTC().Format(time.RFC3339)}
	var out struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Token    string `json:"token"`
	}
	if err := c.do(ctx, http.MethodPost, projectPath(repo.ID)+"/deploy_tokens", nil, in, &out); err != nil {
		return nil, err
	}
	if out.ID == 0 || out.Username == "" || out.Token == "" {
		return nil, fmt.Errorf("gitlab: create deploy token: incomplete answer")
	}
	return &gitprovider.DeployToken{ID: out.ID, Username: out.Username, Token: out.Token}, nil
}

func (c *client) RevokeDeployToken(ctx context.Context, repo *gitprovider.Repo, id int64) error {
	err := c.do(ctx, http.MethodDelete, projectPath(repo.ID)+"/deploy_tokens/"+strconv.FormatInt(id, 10), nil, nil, nil)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	return err
}

func (c *client) PullRequest(ctx context.Context, repo *gitprovider.Repo, number int) (*gitprovider.PullRequestInfo, error) {
	var mr struct {
		SHA             string `json:"sha"`
		SourceBranch    string `json:"source_branch"`
		SourceProjectID int64  `json:"source_project_id"`
		TargetProjectID int64  `json:"target_project_id"`
		State           string `json:"state"` // opened | closed | merged | locked
		UpdatedAt       string `json:"updated_at"`
	}
	if err := c.do(ctx, http.MethodGet, projectPath(repo.ID)+"/merge_requests/"+strconv.Itoa(number), nil, nil, &mr); err != nil {
		return nil, err
	}
	if !sha40.MatchString(mr.SHA) {
		return nil, fmt.Errorf("gitlab: merge request %d: malformed head sha", number)
	}
	return &gitprovider.PullRequestInfo{HeadSHA: mr.SHA, HeadRef: mr.SourceBranch, HeadRepoID: mr.SourceProjectID,
		BaseRepoID: mr.TargetProjectID, Open: mr.State == "opened", Merged: mr.State == "merged",
		UpdatedAt: parseTime(mr.UpdatedAt)}, nil
}
