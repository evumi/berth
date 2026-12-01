// Package apitokens is the panel side of project API tokens (docs/API.md "API tokens"): the
// secret format and the Resolver that lets a token reach its environment's queues through the
// Cloudflare-compatible API (internal/queues/cfcompat) at <panel>/client/v4.
//
// A token is "bat_" + 43 base64url characters (256 random bits). Only its SHA-256 is stored;
// the lookup is by that hash (store.System().APITokenByHash), and everything after it goes
// through Org(token.OrgID), so a token never reaches another org, project or environment.
package apitokens

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

// SecretPrefix starts every token, so secret scanners and people can tell what it is.
const SecretPrefix = "bat_"

// PrefixLen is how much of the secret the API shows (SecretPrefix and 8 characters).
const PrefixLen = len(SecretPrefix) + 8

const secretLen = len(SecretPrefix) + 43

// New returns a new secret, its hash and its visible prefix.
func New() (secret string, hash []byte, prefix string) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("apitokens: crypto/rand failed: " + err.Error())
	}
	secret = SecretPrefix + base64.RawURLEncoding.EncodeToString(b)
	return secret, Hash(secret), secret[:PrefixLen]
}

// Hash is the stored form of a secret.
func Hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// WellFormed reports whether s can be a token (before any lookup).
func WellFormed(s string) bool {
	if len(s) != secretLen || !strings.HasPrefix(s, SecretPrefix) {
		return false
	}
	for _, c := range s[len(SecretPrefix):] {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// Queues finds a queue of an environment for the compatibility layer (*capabilities.Manager).
type Queues interface {
	CFQueue(ctx context.Context, orgID, projectID, envID, name string) (*cfcompat.Queue, error)
}

// Resolver authenticates panel requests to /client/v4 with a project API token.
type Resolver struct {
	Store  store.Store
	Queues Queues
	// Limiter bounds requests per token (default 50/s, burst 100); Failed bounds failed
	// authentications per client address (default 5/s, burst 20).
	Limiter  *configdoc.Limiter
	Failed   *configdoc.Limiter
	ClientIP func(*http.Request) string
	Now      func() time.Time
	Log      *slog.Logger

	mu      sync.Mutex
	touched map[string]time.Time // token id -> last stored last_used_at
}

func (r *Resolver) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// Handler is the compatibility API for the panel's mux (mount at cfcompat.Prefix+"/").
func Handler(r *Resolver) http.Handler {
	if r.Limiter == nil {
		r.Limiter = &configdoc.Limiter{Rate: 50, Burst: 100, Now: r.Now}
	}
	if r.Failed == nil {
		r.Failed = &configdoc.Limiter{Rate: 5, Burst: 20, Now: r.Now}
	}
	return &cfcompat.Handler{Resolver: r, Now: r.Now, Log: r.Log}
}

func bearer(req *http.Request) (string, bool) {
	h := req.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	return strings.TrimSpace(h[7:]), true
}

func (r *Resolver) clientKey(req *http.Request) string {
	if r.ClientIP != nil {
		return "fail|" + r.ClientIP(req)
	}
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		host = req.RemoteAddr
	}
	return "fail|" + host
}

// Resolve implements cfcompat.Resolver.
func (r *Resolver) Resolve(req *http.Request, accountID, queueID string, perm cfcompat.Perm) (*cfcompat.Queue, error) {
	tok, ok := bearer(req)
	if !ok || tok == "" {
		return nil, cfcompat.ErrNoToken
	}
	ctx := req.Context()
	t, err := r.lookup(ctx, tok)
	if err != nil {
		// Only failures spend the client's budget: a client that keeps trying bad tokens is
		// slowed down without affecting valid tokens.
		if errors.Is(err, cfcompat.ErrBadToken) && r.Failed != nil && !r.Failed.Allow(r.clientKey(req)) {
			return nil, cfcompat.ErrRateLimited
		}
		return nil, err
	}
	if r.Limiter != nil && !r.Limiter.Allow(t.ID) {
		return nil, cfcompat.ErrRateLimited
	}
	if !slices.Contains(t.Permissions, string(perm)) {
		return nil, cfcompat.NoPerm(perm)
	}
	if err := cfcompat.CheckAccount(accountID, t.ProjectID); err != nil {
		return nil, err
	}
	r.touch(ctx, t)
	if r.Queues == nil {
		return nil, cfcompat.ErrUnavailable
	}
	return r.Queues.CFQueue(ctx, t.OrgID, t.ProjectID, t.EnvironmentID, queueID)
}

func (r *Resolver) lookup(ctx context.Context, tok string) (*store.APIToken, error) {
	if !WellFormed(tok) {
		return nil, cfcompat.ErrBadToken
	}
	t, err := r.Store.System().APITokenByHash(ctx, Hash(tok))
	if errors.Is(err, core.ErrNotFound) {
		return nil, cfcompat.ErrBadToken
	}
	if err != nil {
		return nil, err
	}
	if !t.Usable(r.now()) {
		return nil, cfcompat.ErrBadToken
	}
	return t, nil
}

// touch records last_used_at at most once a minute per token.
func (r *Resolver) touch(ctx context.Context, t *store.APIToken) {
	now := r.now()
	r.mu.Lock()
	if r.touched == nil {
		r.touched = map[string]time.Time{}
	}
	last, seen := r.touched[t.ID]
	if !seen {
		last = t.LastUsedAt
	}
	if now.Sub(last) < time.Minute {
		r.mu.Unlock()
		return
	}
	r.touched[t.ID] = now
	if len(r.touched) > 10000 {
		clear(r.touched)
	}
	r.mu.Unlock()
	if err := r.Store.Org(t.OrgID).TouchAPIToken(ctx, t.ID, now); err != nil && r.Log != nil {
		r.Log.Warn("api token last used", "token", t.ID, "err", err)
	}
}
