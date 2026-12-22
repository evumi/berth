// Package gitlabtest is a small fake of the GitLab API v4 routes the panel uses: projects with
// permissions, branches, webhooks, commit statuses and merge request notes. Every call must
// carry the configured PRIVATE-TOKEN.
package gitlabtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Project is a project of the fake. Access levels are GitLab's (30 developer, 40 maintainer);
// 0 means no membership of that kind.
type Project struct {
	ID               int64
	FullName         string
	DefaultBranch    string
	Public           bool
	AccessLevel      int // project_access
	GroupAccessLevel int // group_access
}

// Hook is a webhook as created through the API.
type Hook struct {
	ID                   int64
	Project              int64
	URL, Token           string
	Push, MergeRequests  bool
	TagPush, SSLVerified bool
}

// Status is one commit status call that was accepted.
type Status struct {
	Project                                  int64
	SHA, State, Name, Description, TargetURL string
}

// Note is a merge request note.
type Note struct {
	ID      int64
	Project int64
	IID     int
	Body    string
	Edits   int
}

// Server is the fake. Exported fields may be set before the first request.
type Server struct {
	*httptest.Server
	// Token is the PRIVATE-TOKEN the fake accepts.
	Token string
	// Username is what GET /user reports.
	Username string
	// Scopes and ExpiresAt ("YYYY-MM-DD", empty: never) are what /personal_access_tokens/self
	// reports.
	Scopes    []string
	ExpiresAt string
	// NoSelfEndpoint makes /personal_access_tokens/self answer 404, as older GitLab does.
	NoSelfEndpoint bool

	mu       sync.Mutex
	projects map[int64]Project
	branches map[string]string // "<id>|<branch>" -> sha
	hooks    map[int64]Hook
	statuses []Status
	notes    map[int64]*Note
	deploy   map[int64]DeployToken
	mrs      map[string]MergeRequest // "<project>|<iid>"
	nextID   int64
	requests []string
	fail     map[string]failure // "METHOD path-prefix" -> forced answer
}

type failure struct {
	status int
	body   string
	n      int
}

// New starts a fake accepting token "glpat-test", acting as user "root", with scope api.
func New(t testing.TB) *Server {
	s := &Server{
		Token: "glpat-test", Username: "root", Scopes: []string{"api"},
		projects: map[int64]Project{}, branches: map[string]string{}, hooks: map[int64]Hook{},
		notes: map[int64]*Note{}, deploy: map[int64]DeployToken{}, mrs: map[string]MergeRequest{}, nextID: 100, fail: map[string]failure{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// MergeRequest is a merge request as GET /projects/:id/merge_requests/:iid reports it. Project
// is the target project.
type MergeRequest struct {
	Project       int64
	IID           int
	SHA           string
	SourceBranch  string
	SourceProject int64
	State         string // opened | closed | merged
	UpdatedAt     string
}

// SetMergeRequest adds or replaces a merge request.
func (s *Server) SetMergeRequest(mr MergeRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mr.State == "" {
		mr.State = "opened"
	}
	s.mrs[fmt.Sprintf("%d|%d", mr.Project, mr.IID)] = mr
}

// DeployToken is a project deploy token minted through the API.
type DeployToken struct {
	ID        int64
	Project   int64
	Name      string
	Username  string
	Token     string
	Scopes    []string
	ExpiresAt string
}

// DeployTokens lists the deploy tokens that exist (not revoked).
func (s *Server) DeployTokens() []DeployToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []DeployToken
	for _, t := range s.deploy {
		out = append(out, t)
	}
	return out
}

// AddProject registers a project.
func (s *Server) AddProject(p Project) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.DefaultBranch == "" {
		p.DefaultBranch = "main"
	}
	s.projects[p.ID] = p
}

// SetBranch sets a branch's head commit.
func (s *Server) SetBranch(project int64, branch, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.branches[fmt.Sprintf("%d|%s", project, branch)] = sha
}

// FailNext makes the next n calls whose "METHOD /path" (below /api/v4) starts with prefix
// answer status with body.
func (s *Server) FailNext(prefix string, status int, body string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail[prefix] = failure{status, body, n}
}

// Requests lists the calls received as "METHOD /path?query", oldest first.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Hooks returns the installed webhooks sorted by id.
func (s *Server) Hooks() []Hook {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Hook
	for _, h := range s.hooks {
		out = append(out, h)
	}
	slices.SortFunc(out, func(a, b Hook) int { return int(a.ID - b.ID) })
	return out
}

// Statuses returns the accepted commit statuses, oldest first.
func (s *Server) Statuses() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.statuses)
}

// Notes returns the merge request notes sorted by id.
func (s *Server) Notes() []Note {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Note
	for _, n := range s.notes {
		out = append(out, *n)
	}
	slices.SortFunc(out, func(a, b Note) int { return int(a.ID - b.ID) })
	return out
}

// DeleteNote simulates a user deleting Berth's comment.
func (s *Server) DeleteNote(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.notes, id)
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func msg(w http.ResponseWriter, status int, m string) {
	write(w, status, map[string]string{"message": m})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path, ok := strings.CutPrefix(r.URL.Path, "/api/v4")
	if !ok {
		msg(w, 404, "404 Not Found")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.Method+" "+r.URL.EscapedPath()[len("/api/v4"):]+queryOf(r))
	if r.Header.Get("PRIVATE-TOKEN") != s.Token {
		msg(w, 401, "401 Unauthorized")
		return
	}
	for prefix, f := range s.fail {
		if f.n > 0 && strings.HasPrefix(r.Method+" "+path, prefix) {
			f.n--
			s.fail[prefix] = f
			msg(w, f.status, f.body)
			return
		}
	}
	// Split the escaped path so a branch name holding %2F stays one segment.
	var segs []string
	for _, seg := range strings.Split(strings.Trim(r.URL.EscapedPath()[len("/api/v4"):], "/"), "/") {
		u, err := url.PathUnescape(seg)
		if err != nil {
			msg(w, 400, "bad path")
			return
		}
		segs = append(segs, u)
	}
	switch {
	case r.Method == "GET" && path == "/user":
		write(w, 200, map[string]any{"username": s.Username})
	case r.Method == "GET" && path == "/personal_access_tokens/self":
		if s.NoSelfEndpoint {
			msg(w, 404, "404 Not Found")
			return
		}
		var exp any
		if s.ExpiresAt != "" {
			exp = s.ExpiresAt
		}
		write(w, 200, map[string]any{"scopes": s.Scopes, "expires_at": exp})
	case r.Method == "GET" && path == "/projects":
		s.listProjects(w, r)
	case len(segs) >= 2 && segs[0] == "projects":
		id, err := strconv.ParseInt(segs[1], 10, 64)
		p, found := s.projects[id]
		if err != nil || !found {
			msg(w, 404, "404 Project Not Found")
			return
		}
		s.project(w, r, p, segs[2:])
	default:
		msg(w, 404, "404 Not Found")
	}
}

func queryOf(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	perPage, _ := strconv.Atoi(q.Get("per_page"))
	page, _ := strconv.Atoi(q.Get("page"))
	minLevel, _ := strconv.Atoi(q.Get("min_access_level"))
	if perPage <= 0 || perPage > 100 {
		perPage = 20
	}
	if page <= 0 {
		page = 1
	}
	var all []Project
	for _, p := range s.projects {
		if max(p.AccessLevel, p.GroupAccessLevel) >= minLevel && max(p.AccessLevel, p.GroupAccessLevel) > 0 {
			all = append(all, p)
		}
	}
	slices.SortFunc(all, func(a, b Project) int { return int(a.ID - b.ID) })
	lo := min((page-1)*perPage, len(all))
	hi := min(lo+perPage, len(all))
	out := []map[string]any{}
	for _, p := range all[lo:hi] {
		out = append(out, projectJSON(p))
	}
	write(w, 200, out)
}

func projectJSON(p Project) map[string]any {
	level := func(l int) any {
		if l == 0 {
			return nil
		}
		return map[string]int{"access_level": l}
	}
	vis := "private"
	if p.Public {
		vis = "public"
	}
	return map[string]any{
		"id": p.ID, "path_with_namespace": p.FullName, "default_branch": p.DefaultBranch,
		"http_url_to_repo": "https://gitlab.example/" + p.FullName + ".git",
		"web_url":          "https://gitlab.example/" + p.FullName,
		"visibility":       vis,
		"permissions":      map[string]any{"project_access": level(p.AccessLevel), "group_access": level(p.GroupAccessLevel)},
	}
}

func (s *Server) project(w http.ResponseWriter, r *http.Request, p Project, rest []string) {
	var in map[string]any
	if r.Body != nil && (r.Method == "POST" || r.Method == "PUT") {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	str := func(k string) string { v, _ := in[k].(string); return v }
	flag := func(k string) bool { v, _ := in[k].(bool); return v }
	switch {
	case len(rest) == 0 && r.Method == "GET":
		write(w, 200, projectJSON(p))
	case len(rest) == 1 && rest[0] == "deploy_tokens" && r.Method == "POST":
		s.nextID++
		scopes, _ := in["scopes"].([]any)
		t := DeployToken{ID: s.nextID, Project: p.ID, Name: str("name"), ExpiresAt: str("expires_at"),
			Username: fmt.Sprintf("gitlab+deploy-token-%d", s.nextID), Token: fmt.Sprintf("gldt-%d", s.nextID)}
		for _, sc := range scopes {
			if v, ok := sc.(string); ok {
				t.Scopes = append(t.Scopes, v)
			}
		}
		s.deploy[t.ID] = t
		write(w, 201, map[string]any{"id": t.ID, "name": t.Name, "username": t.Username, "token": t.Token, "scopes": t.Scopes, "expires_at": t.ExpiresAt})
	case len(rest) == 2 && rest[0] == "deploy_tokens" && r.Method == "DELETE":
		id, _ := strconv.ParseInt(rest[1], 10, 64)
		t, ok := s.deploy[id]
		if !ok || t.Project != p.ID {
			msg(w, 404, "404 Not Found")
			return
		}
		delete(s.deploy, id)
		w.WriteHeader(204)
	case len(rest) == 3 && rest[0] == "repository" && rest[1] == "branches" && r.Method == "GET":
		sha, ok := s.branches[fmt.Sprintf("%d|%s", p.ID, rest[2])]
		if !ok {
			msg(w, 404, "404 Branch Not Found")
			return
		}
		write(w, 200, map[string]any{"name": rest[2], "commit": map[string]string{"id": sha}})
	case len(rest) == 1 && rest[0] == "hooks" && r.Method == "POST":
		s.nextID++
		h := Hook{ID: s.nextID, Project: p.ID, URL: str("url"), Token: str("token"), Push: flag("push_events"),
			MergeRequests: flag("merge_requests_events"), TagPush: flag("tag_push_events"), SSLVerified: flag("enable_ssl_verification")}
		s.hooks[h.ID] = h
		write(w, 201, map[string]any{"id": h.ID, "url": h.URL})
	case len(rest) == 2 && rest[0] == "hooks" && r.Method == "DELETE":
		id, _ := strconv.ParseInt(rest[1], 10, 64)
		if h, ok := s.hooks[id]; !ok || h.Project != p.ID {
			msg(w, 404, "404 Not found")
			return
		}
		delete(s.hooks, id)
		w.WriteHeader(204)
	case len(rest) == 2 && rest[0] == "statuses" && r.Method == "POST":
		st := Status{Project: p.ID, SHA: rest[1], State: str("state"), Name: str("name"), Description: str("description"), TargetURL: str("target_url")}
		if !slices.Contains([]string{"pending", "running", "success", "failed", "canceled"}, st.State) {
			msg(w, 400, "state does not have a valid value")
			return
		}
		// GitLab refuses to set the state a status of that name already has.
		for i := len(s.statuses) - 1; i >= 0; i-- {
			if o := s.statuses[i]; o.Project == p.ID && o.SHA == st.SHA && o.Name == st.Name {
				if o.State == st.State {
					msg(w, 400, "Cannot transition status via :enqueue from :"+o.State+" (Reason(s): Status cannot transition via \"enqueue\")")
					return
				}
				break
			}
		}
		s.statuses = append(s.statuses, st)
		write(w, 201, map[string]any{"status": st.State})
	case len(rest) == 2 && rest[0] == "merge_requests" && r.Method == "GET":
		mr, ok := s.mrs[fmt.Sprintf("%d|%s", p.ID, rest[1])]
		if !ok {
			msg(w, 404, "404 Not found")
			return
		}
		out := map[string]any{"iid": mr.IID, "sha": mr.SHA, "source_branch": mr.SourceBranch,
			"source_project_id": mr.SourceProject, "target_project_id": mr.Project, "state": mr.State}
		if mr.UpdatedAt != "" {
			out["updated_at"] = mr.UpdatedAt
		}
		write(w, 200, out)
	case len(rest) >= 3 && rest[0] == "merge_requests" && rest[2] == "notes":
		iid, _ := strconv.Atoi(rest[1])
		switch {
		case len(rest) == 3 && r.Method == "POST":
			s.nextID++
			s.notes[s.nextID] = &Note{ID: s.nextID, Project: p.ID, IID: iid, Body: str("body")}
			write(w, 201, map[string]any{"id": s.nextID})
		case len(rest) == 4 && r.Method == "PUT":
			id, _ := strconv.ParseInt(rest[3], 10, 64)
			n, ok := s.notes[id]
			if !ok || n.Project != p.ID || n.IID != iid {
				msg(w, 404, "404 Not found")
				return
			}
			n.Body = str("body")
			n.Edits++
			write(w, 200, map[string]any{"id": id})
		default:
			msg(w, 404, "404 Not Found")
		}
	default:
		msg(w, 404, "404 Not Found")
	}
}
