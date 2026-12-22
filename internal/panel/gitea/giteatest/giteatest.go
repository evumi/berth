// Package giteatest is a small fake Gitea for tests: in-memory repositories, branches, hooks,
// commit statuses and comments behind the /api/v1 routes the gitea client uses.
package giteatest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Repo is a repository of the fake. Branches maps a branch name to its head SHA.
type Repo struct {
	ID            int64
	FullName      string
	DefaultBranch string
	Private       bool
	Admin         bool
	Branches      map[string]string
}

// Hook is a webhook the client created.
type Hook struct {
	ID     int64
	Repo   string
	URL    string
	Secret string
	Events []string
}

// Status is one commit status call.
type Status struct {
	Repo, SHA, State, Context, Description, TargetURL string
}

// Comment is an issue comment as the fake stores it.
type Comment struct {
	ID     int64
	Repo   string
	Number int
	Body   string
	Edits  int
}

// Server is the fake. Set ForceStatus to make every authenticated request answer that code.
type Server struct {
	URL         string
	Token       string
	Login       string
	ForceStatus int

	srv *httptest.Server

	mu       sync.Mutex
	repos    []*Repo
	hooks    []*Hook
	statuses []Status
	comments []*Comment
	pulls    map[string]Pull
	nextID   int64
}

// New starts the fake; it accepts only "Authorization: token <token>".
func New(t testing.TB, token string) *Server {
	s := &Server{Token: token, Login: "berth-bot", nextID: 100}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	t.Cleanup(s.srv.Close)
	return s
}

// Client is an http.Client that reaches the fake.
func (s *Server) Client() *http.Client { return s.srv.Client() }

// AddRepo stores a copy of r.
func (s *Server) AddRepo(r Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Branches == nil {
		r.Branches = map[string]string{}
	}
	s.repos = append(s.repos, &r)
}

// SetBranch points a branch of a repository (by full name) at sha.
func (s *Server) SetBranch(fullName, branch, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.repos {
		if r.FullName == fullName {
			r.Branches[branch] = sha
		}
	}
}

// Pull is a pull request as GET /repos/{owner}/{repo}/pulls/{n} reports it.
type Pull struct {
	Number     int
	HeadSHA    string
	HeadRef    string
	HeadRepoID int64 // 0: deleted head repository
	State      string
	Merged     bool
	UpdatedAt  string
}

// SetPull adds or replaces a pull request of a repository (by full name).
func (s *Server) SetPull(fullName string, pr Pull) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pulls == nil {
		s.pulls = map[string]Pull{}
	}
	if pr.State == "" {
		pr.State = "open"
	}
	s.pulls[fullName+"|"+strconv.Itoa(pr.Number)] = pr
}

func (s *Server) Hooks() []Hook {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Hook, len(s.hooks))
	for i, h := range s.hooks {
		out[i] = *h
	}
	return out
}

func (s *Server) Statuses() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Status(nil), s.statuses...)
}

func (s *Server) Comments() []Comment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Comment, len(s.comments))
	for i, c := range s.comments {
		out[i] = *c
	}
	return out
}

// DeleteComment removes a comment, as a person would.
func (s *Server) DeleteComment(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.comments {
		if c.ID == id {
			s.comments = append(s.comments[:i], s.comments[i+1:]...)
			return
		}
	}
}

// Sign returns the X-Gitea-Signature value for body.
func Sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Server) repoByName(name string) *Repo {
	for _, r := range s.repos {
		if r.FullName == name {
			return r
		}
	}
	return nil
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func repoJSON(r *Repo) map[string]any {
	return map[string]any{
		"id": r.ID, "full_name": r.FullName, "private": r.Private, "default_branch": r.DefaultBranch,
		"clone_url":   "https://git.example/" + r.FullName + ".git",
		"html_url":    "https://git.example/" + r.FullName,
		"permissions": map[string]bool{"admin": r.Admin},
	}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "token "+s.Token {
		reply(w, http.StatusUnauthorized, map[string]string{"message": "token is required"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ForceStatus != 0 {
		reply(w, s.ForceStatus, map[string]string{"message": "forced"})
		return
	}
	// Segments are unescaped one by one so a branch name with %2F stays a single segment.
	var seg []string
	for _, p := range strings.Split(strings.Trim(strings.TrimPrefix(r.URL.EscapedPath(), "/api/v1"), "/"), "/") {
		u, err := url.PathUnescape(p)
		if err != nil {
			reply(w, http.StatusBadRequest, nil)
			return
		}
		seg = append(seg, u)
	}
	m := r.Method
	switch {
	case m == "GET" && len(seg) == 1 && seg[0] == "user":
		reply(w, 200, map[string]string{"login": s.Login})
	case m == "GET" && len(seg) == 2 && seg[0] == "user" && seg[1] == "repos":
		s.listRepos(w, r)
	case m == "GET" && len(seg) == 2 && seg[0] == "repositories":
		id, _ := strconv.ParseInt(seg[1], 10, 64)
		for _, repo := range s.repos {
			if repo.ID == id {
				reply(w, 200, repoJSON(repo))
				return
			}
		}
		reply(w, 404, nil)
	case len(seg) >= 4 && seg[0] == "repos":
		repo := s.repoByName(seg[1] + "/" + seg[2])
		if repo == nil {
			reply(w, 404, nil)
			return
		}
		s.repoRoutes(w, r, repo, seg[3:])
	default:
		reply(w, 404, nil)
	}
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if limit < 1 || limit > 50 {
		limit = 50
	}
	if page < 1 {
		page = 1
	}
	out := []map[string]any{}
	for i := (page - 1) * limit; i < len(s.repos) && i < page*limit; i++ {
		out = append(out, repoJSON(s.repos[i]))
	}
	reply(w, 200, out)
}

func (s *Server) repoRoutes(w http.ResponseWriter, r *http.Request, repo *Repo, rest []string) {
	var in struct {
		Body        string `json:"body"`
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
		Context     string `json:"context"`
		Events      []string
		Config      struct{ URL, Secret string } `json:"config"`
	}
	if r.Method == "POST" || r.Method == "PATCH" {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			reply(w, 422, nil)
			return
		}
	}
	m := r.Method
	switch {
	case m == "GET" && len(rest) == 2 && rest[0] == "branches":
		sha, ok := repo.Branches[rest[1]]
		if !ok {
			reply(w, 404, nil)
			return
		}
		reply(w, 200, map[string]any{"name": rest[1], "commit": map[string]string{"id": sha}})
	case m == "POST" && len(rest) == 1 && rest[0] == "hooks":
		s.nextID++
		s.hooks = append(s.hooks, &Hook{ID: s.nextID, Repo: repo.FullName, URL: in.Config.URL, Secret: in.Config.Secret, Events: in.Events})
		reply(w, 201, map[string]int64{"id": s.nextID})
	case m == "DELETE" && len(rest) == 2 && rest[0] == "hooks":
		id, _ := strconv.ParseInt(rest[1], 10, 64)
		for i, h := range s.hooks {
			if h.ID == id && h.Repo == repo.FullName {
				s.hooks = append(s.hooks[:i], s.hooks[i+1:]...)
				reply(w, 204, nil)
				return
			}
		}
		reply(w, 404, nil)
	case m == "POST" && len(rest) == 2 && rest[0] == "statuses":
		s.statuses = append(s.statuses, Status{Repo: repo.FullName, SHA: rest[1], State: in.State,
			Context: in.Context, Description: in.Description, TargetURL: in.TargetURL})
		reply(w, 201, map[string]string{"status": in.State})
	case m == "GET" && len(rest) == 2 && rest[0] == "pulls":
		n, _ := strconv.Atoi(rest[1])
		pr, ok := s.pulls[repo.FullName+"|"+strconv.Itoa(n)]
		if !ok {
			reply(w, 404, nil)
			return
		}
		var head any
		if pr.HeadRepoID != 0 {
			head = map[string]any{"id": pr.HeadRepoID}
		}
		out := map[string]any{"number": n, "state": pr.State, "merged": pr.Merged,
			"head": map[string]any{"sha": pr.HeadSHA, "ref": pr.HeadRef, "repo": head},
			"base": map[string]any{"repo": map[string]any{"id": repo.ID}}}
		if pr.UpdatedAt != "" {
			out["updated_at"] = pr.UpdatedAt
		}
		reply(w, 200, out)
	case m == "POST" && len(rest) == 3 && rest[0] == "issues" && rest[2] == "comments":
		n, _ := strconv.Atoi(rest[1])
		s.nextID++
		s.comments = append(s.comments, &Comment{ID: s.nextID, Repo: repo.FullName, Number: n, Body: in.Body})
		reply(w, 201, map[string]int64{"id": s.nextID})
	case m == "PATCH" && len(rest) == 3 && rest[0] == "issues" && rest[1] == "comments":
		id, _ := strconv.ParseInt(rest[2], 10, 64)
		for _, c := range s.comments {
			if c.ID == id && c.Repo == repo.FullName {
				c.Body = in.Body
				c.Edits++
				reply(w, 200, map[string]int64{"id": id})
				return
			}
		}
		reply(w, 404, nil)
	default:
		reply(w, 404, nil)
	}
}
