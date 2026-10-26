package mesh

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testAPIKey = "hskey-api-test-secret-0123456789"

// fakeHeadscale implements the slice of the Headscale v0.29 REST API Berth uses, with the same
// paths, JSON field names and error shape ({code, message}) as the real gateway.
type fakeHeadscale struct {
	t *testing.T

	mu       sync.Mutex
	users    []User
	keys     []PreAuthKey
	nodes    []Node
	policy   string
	nextIP   int
	puts     int
	requests []string
}

func newFakeHeadscale(t *testing.T) (*fakeHeadscale, *httptest.Server) {
	f := &fakeHeadscale{t: t, nextIP: 1}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func hsError(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg, "details": []any{}})
}

func (f *fakeHeadscale) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testAPIKey {
		// Headscale answers 401 with a plain body.
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Unauthorized"))
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	switch {
	case r.URL.Path == "/api/v1/user" && r.Method == http.MethodGet:
		var out []User
		for _, u := range f.users {
			if n := r.URL.Query().Get("name"); n == "" || n == u.Name {
				out = append(out, u)
			}
		}
		_ = enc.Encode(map[string]any{"users": out})
	case r.URL.Path == "/api/v1/user" && r.Method == http.MethodPost:
		var req struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, u := range f.users {
			if u.Name == req.Name {
				hsError(w, 500, 2, "creating user: constraint failed: UNIQUE constraint failed: users.name")
				return
			}
		}
		u := User{ID: fmt.Sprint(len(f.users) + 1), Name: req.Name}
		f.users = append(f.users, u)
		_ = enc.Encode(map[string]any{"user": u})
	case r.URL.Path == "/api/v1/preauthkey" && r.Method == http.MethodPost:
		var req struct {
			User       string    `json:"user"`
			Reusable   bool      `json:"reusable"`
			Ephemeral  bool      `json:"ephemeral"`
			Expiration time.Time `json:"expiration"`
			ACLTags    []string  `json:"aclTags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			hsError(w, 400, 3, err.Error())
			return
		}
		var owner *User
		for i := range f.users {
			if f.users[i].ID == req.User {
				owner = &f.users[i]
			}
		}
		if owner == nil {
			hsError(w, 500, 2, "user not found")
			return
		}
		for _, tag := range req.ACLTags {
			if !strings.Contains(f.policy, `"`+tag+`"`) {
				hsError(w, 500, 2, "tag "+tag+" is not defined in tagOwners")
				return
			}
		}
		k := PreAuthKey{ID: fmt.Sprint(len(f.keys) + 1), Key: fmt.Sprintf("hskey-auth-%d-secret", len(f.keys)+1),
			Reusable: req.Reusable, Ephemeral: req.Ephemeral, Expiration: req.Expiration, ACLTags: req.ACLTags, User: owner}
		f.keys = append(f.keys, k)
		_ = enc.Encode(map[string]any{"preAuthKey": k})
	case r.URL.Path == "/api/v1/node" && r.Method == http.MethodGet:
		_ = enc.Encode(map[string]any{"nodes": f.nodes})
	case strings.HasPrefix(r.URL.Path, "/api/v1/node/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/node/")
		for i, n := range f.nodes {
			if n.ID == id {
				f.nodes = append(f.nodes[:i], f.nodes[i+1:]...)
				_ = enc.Encode(map[string]any{})
				return
			}
		}
		hsError(w, 404, 5, "node not found")
	case r.URL.Path == "/api/v1/policy" && r.Method == http.MethodGet:
		if f.policy == "" {
			hsError(w, 500, 2, "loading ACL from database: acl policy not found")
			return
		}
		_ = enc.Encode(map[string]any{"policy": f.policy, "updatedAt": time.Now()})
	case r.URL.Path == "/api/v1/policy" && r.Method == http.MethodPut:
		var req struct{ Policy string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		var probe map[string]any
		if err := json.Unmarshal([]byte(req.Policy), &probe); err != nil {
			hsError(w, 500, 2, "parsing policy: "+err.Error())
			return
		}
		f.policy = req.Policy
		f.puts++
		_ = enc.Encode(map[string]any{"policy": f.policy, "updatedAt": time.Now()})
	default:
		hsError(w, 404, 5, "Not Found")
	}
}

// register simulates `tailscale up --auth-key=<key>`: the key is single-use and tags the node.
func (f *fakeHeadscale) register(key, hostname string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.keys {
		k := &f.keys[i]
		if k.Key != key {
			continue
		}
		if k.Used && !k.Reusable {
			return "", fmt.Errorf("authkey already used")
		}
		if time.Now().After(k.Expiration) {
			return "", fmt.Errorf("authkey expired")
		}
		k.Used = true
		ip := fmt.Sprintf("100.64.0.%d", f.nextIP)
		f.nextIP++
		f.nodes = append(f.nodes, Node{ID: fmt.Sprint(len(f.nodes) + 100), Name: hostname, GivenName: hostname,
			IPAddresses: []string{ip, "fd7a:115c:a1e0::" + fmt.Sprint(f.nextIP-1)}, Online: true, LastSeen: time.Now(),
			Tags: k.ACLTags, User: k.User})
		return ip, nil
	}
	return "", fmt.Errorf("invalid authkey")
}

func (f *fakeHeadscale) snapshot() (users []User, keys []PreAuthKey, nodes []Node, policy string, puts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]User(nil), f.users...), append([]PreAuthKey(nil), f.keys...), append([]Node(nil), f.nodes...), f.policy, f.puts
}
