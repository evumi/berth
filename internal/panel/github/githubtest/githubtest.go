// Package githubtest is a fake of the parts of the GitHub API the panel uses, for tests. It
// verifies app JWTs (RS256, issuer) and installation tokens, and enforces token scoping: a
// token minted for some repository ids only works on those repositories.
package githubtest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Repo is a repository of a fake installation.
type Repo struct {
	ID            int64
	FullName      string
	DefaultBranch string
	CloneURL      string // default https://github.com/<FullName>.git
}

// TokenRequest is one access_tokens call.
type TokenRequest struct {
	InstallationID int64
	RepositoryIDs  []int64
	Permissions    map[string]string
}

// Status is one commit status call.
type Status struct {
	Repo, SHA, State, Context, Description, TargetURL string
}

// Comment is a PR comment as the fake stores it.
type Comment struct {
	ID     int64
	Repo   string
	Number int
	Body   string
	Edits  int
}

type token struct {
	inst    int64
	repos   []int64 // empty: all repos of the installation
	perms   map[string]string
	expires time.Time
}

// Server is the fake. Fields are guarded by mu; use the accessor methods from tests.
type Server struct {
	*httptest.Server
	AppID int64
	Key   *rsa.PrivateKey
	// TokenTTL is the lifetime of minted tokens (default 1 h).
	TokenTTL time.Duration

	mu            sync.Mutex
	installs      map[int64]installation
	tokens        map[string]token
	tokenReqs     []TokenRequest
	statuses      []Status
	comments      map[int64]*Comment
	nextID        int64
	branches      map[string]string // "owner/name|branch" -> head sha
	failNext      map[string]int    // method+" "+path prefix -> number of 502 answers
	rateLimitNext int
	t             testing.TB
}

type installation struct {
	login     string
	created   time.Time
	updated   time.Time
	repos     []Repo
	suspended bool
}

// New starts a fake with a fresh app key.
func New(t testing.TB) *Server {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{AppID: 4242, Key: key, installs: map[int64]installation{}, tokens: map[string]token{},
		comments: map[int64]*Comment{}, branches: map[string]string{}, nextID: 1000, failNext: map[string]int{}, t: t}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// AddInstallation registers an installation of the app with its repositories.
func (s *Server) AddInstallation(id int64, login string, created time.Time, repos ...Repo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installs[id] = installation{login: login, created: created, updated: created, repos: repos}
}

// SetBranch sets the head commit of a branch (GET /repos/{repo}/branches/{branch}).
func (s *Server) SetBranch(fullName, branch, sha string) {
	s.mu.Lock()
	s.branches[fullName+"|"+branch] = sha
	s.mu.Unlock()
}

// SetCloneURL overrides the clone_url GitHub reports for a repository (default
// https://github.com/<full name>.git).
func (s *Server) SetCloneURL(repoID int64, cloneURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, in := range s.installs {
		for i := range in.repos {
			if in.repos[i].ID == repoID {
				in.repos[i].CloneURL = cloneURL
			}
		}
		s.installs[id] = in
	}
}

// FailNext makes the next n calls whose "METHOD /path" starts with prefix answer 502.
func (s *Server) FailNext(prefix string, n int) {
	s.mu.Lock()
	s.failNext[prefix] = n
	s.mu.Unlock()
}

// RateLimitNext makes the next n calls answer 403 with X-RateLimit-Remaining: 0.
func (s *Server) RateLimitNext(n int) {
	s.mu.Lock()
	s.rateLimitNext = n
	s.mu.Unlock()
}

func (s *Server) TokenRequests() []TokenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TokenRequest(nil), s.tokenReqs...)
}

func (s *Server) Statuses() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Status(nil), s.statuses...)
}

// Comments returns the PR comments sorted by id.
func (s *Server) Comments() []Comment {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Comment
	for id := int64(0); id <= s.nextID; id++ {
		if c, ok := s.comments[id]; ok {
			out = append(out, *c)
		}
	}
	return out
}

// DeleteComment simulates a user deleting Berth's comment.
func (s *Server) DeleteComment(id int64) {
	s.mu.Lock()
	delete(s.comments, id)
	s.mu.Unlock()
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func msg(w http.ResponseWriter, status int, m string) {
	write(w, status, map[string]string{"message": m})
}

var (
	reToken    = regexp.MustCompile(`^/app/installations/(\d+)/access_tokens$`)
	reInst     = regexp.MustCompile(`^/app/installations/(\d+)$`)
	reStatus   = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/statuses/([0-9a-f]{40})$`)
	reComments = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/issues/(\d+)/comments$`)
	reComment  = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/issues/comments/(\d+)$`)
	reBranch   = regexp.MustCompile(`^/repos/([^/]+/[^/]+)/branches/(.+)$`)
)

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	for prefix, n := range s.failNext {
		if n > 0 && strings.HasPrefix(r.Method+" "+r.URL.Path, prefix) {
			s.failNext[prefix] = n - 1
			s.mu.Unlock()
			msg(w, http.StatusBadGateway, "temporary failure")
			return
		}
	}
	if s.rateLimitNext > 0 {
		s.rateLimitNext--
		s.mu.Unlock()
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(2*time.Second).Unix(), 10))
		msg(w, http.StatusForbidden, "API rate limit exceeded")
		return
	}
	s.mu.Unlock()

	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && reToken.MatchString(p):
		s.mintToken(w, r, id64(reToken.FindStringSubmatch(p)[1]))
	case r.Method == http.MethodGet && reInst.MatchString(p):
		if !s.checkJWT(w, r) {
			return
		}
		id := id64(reInst.FindStringSubmatch(p)[1])
		s.mu.Lock()
		in, ok := s.installs[id]
		s.mu.Unlock()
		if !ok {
			msg(w, http.StatusNotFound, "Not Found")
			return
		}
		write(w, 200, map[string]any{"id": id, "account": map[string]string{"login": in.login},
			"created_at": in.created.UTC().Format(time.RFC3339), "updated_at": in.updated.UTC().Format(time.RFC3339)})
	case r.Method == http.MethodGet && p == "/installation/repositories":
		tok, ok := s.checkToken(w, r, 0, "metadata")
		if !ok {
			return
		}
		s.mu.Lock()
		in := s.installs[tok.inst]
		s.mu.Unlock()
		var list []map[string]any
		for _, rp := range in.repos {
			if len(tok.repos) > 0 && !contains(tok.repos, rp.ID) {
				continue
			}
			clone := rp.CloneURL
			if clone == "" {
				clone = "https://github.com/" + rp.FullName + ".git"
			}
			list = append(list, map[string]any{"id": rp.ID, "full_name": rp.FullName, "default_branch": rp.DefaultBranch,
				"clone_url": clone, "html_url": "https://github.com/" + rp.FullName, "private": true})
		}
		write(w, 200, map[string]any{"total_count": len(list), "repositories": list})
	case r.Method == http.MethodGet && reBranch.MatchString(p):
		m := reBranch.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "contents"); !ok {
			return
		}
		s.mu.Lock()
		sha, ok := s.branches[m[1]+"|"+m[2]]
		s.mu.Unlock()
		if !ok {
			msg(w, http.StatusNotFound, "Branch not found")
			return
		}
		write(w, 200, map[string]any{"name": m[2], "commit": map[string]any{"sha": sha}})
	case r.Method == http.MethodPost && reStatus.MatchString(p):
		m := reStatus.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "statuses"); !ok {
			return
		}
		var in struct {
			State, Context, Description string
			TargetURL                   string `json:"target_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		s.statuses = append(s.statuses, Status{Repo: m[1], SHA: m[2], State: in.State, Context: in.Context, Description: in.Description, TargetURL: in.TargetURL})
		s.mu.Unlock()
		write(w, 201, map[string]any{"state": in.State})
	case r.Method == http.MethodPost && reComments.MatchString(p):
		m := reComments.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "pull_requests"); !ok {
			return
		}
		var in struct{ Body string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		s.nextID++
		c := &Comment{ID: s.nextID, Repo: m[1], Number: int(id64(m[2])), Body: in.Body}
		s.comments[c.ID] = c
		s.mu.Unlock()
		write(w, 201, map[string]any{"id": c.ID})
	case r.Method == http.MethodPatch && reComment.MatchString(p):
		m := reComment.FindStringSubmatch(p)
		if _, ok := s.checkToken(w, r, s.repoID(m[1]), "pull_requests"); !ok {
			return
		}
		var in struct{ Body string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.mu.Lock()
		c, ok := s.comments[id64(m[2])]
		if ok {
			c.Body = in.Body
			c.Edits++
		}
		s.mu.Unlock()
		if !ok {
			msg(w, http.StatusNotFound, "Not Found")
			return
		}
		write(w, 200, map[string]any{"id": c.ID})
	default:
		msg(w, http.StatusNotFound, "Not Found")
	}
}

func (s *Server) repoID(fullName string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range s.installs {
		for _, r := range in.repos {
			if r.FullName == fullName {
				return r.ID
			}
		}
	}
	return -1
}

func contains(l []int64, v int64) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

func id64(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }

func (s *Server) mintToken(w http.ResponseWriter, r *http.Request, inst int64) {
	if !s.checkJWT(w, r) {
		return
	}
	var in struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Permissions   map[string]string `json:"permissions"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokenReqs = append(s.tokenReqs, TokenRequest{InstallationID: inst, RepositoryIDs: in.RepositoryIDs, Permissions: in.Permissions})
	installed, ok := s.installs[inst]
	if !ok {
		msg(w, http.StatusNotFound, "Not Found")
		return
	}
	for _, id := range in.RepositoryIDs {
		found := false
		for _, rp := range installed.repos {
			found = found || rp.ID == id
		}
		if !found {
			msg(w, http.StatusUnprocessableEntity, "There is at least one repository that does not exist or is not accessible to the parent installation.")
			return
		}
	}
	ttl := s.TokenTTL
	if ttl == 0 {
		ttl = time.Hour
	}
	tok := fmt.Sprintf("ghs_fake%d", len(s.tokenReqs))
	exp := time.Now().Add(ttl)
	s.tokens[tok] = token{inst: inst, repos: in.RepositoryIDs, perms: in.Permissions, expires: exp}
	write(w, 201, map[string]any{"token": tok, "expires_at": exp.UTC().Format(time.RFC3339)})
}

// checkToken requires an installation token whose scope covers repoID (0: any) and perm.
func (s *Server) checkToken(w http.ResponseWriter, r *http.Request, repoID int64, perm string) (token, bool) {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "token ")
	s.mu.Lock()
	tok, found := s.tokens[v]
	s.mu.Unlock()
	if !ok || !found {
		msg(w, http.StatusUnauthorized, "Bad credentials")
		return token{}, false
	}
	if _, has := tok.perms[perm]; !has && perm != "metadata" {
		msg(w, http.StatusForbidden, "Resource not accessible by integration")
		return token{}, false
	}
	if repoID != 0 && len(tok.repos) > 0 && !contains(tok.repos, repoID) {
		msg(w, http.StatusNotFound, "Not Found")
		return token{}, false
	}
	return tok, true
}

func (s *Server) checkJWT(w http.ResponseWriter, r *http.Request) bool {
	v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(v, ".")
	if !ok || len(parts) != 3 {
		msg(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err != nil || rsa.VerifyPKCS1v15(&s.Key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
		msg(w, http.StatusUnauthorized, "signature does not match")
		return false
	}
	var claims struct {
		Iss string `json:"iss"`
		Exp int64  `json:"exp"`
		Iat int64  `json:"iat"`
	}
	b, _ := base64.RawURLEncoding.DecodeString(parts[1])
	_ = json.Unmarshal(b, &claims)
	if claims.Iss != strconv.FormatInt(s.AppID, 10) || claims.Exp-claims.Iat > 600 {
		msg(w, http.StatusUnauthorized, "bad claims")
		return false
	}
	return true
}
