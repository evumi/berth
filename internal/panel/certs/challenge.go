// Package certs obtains and renews TLS certificates for domains with ACME (lego): HTTP-01
// answered by the panel itself, DNS-01 through Cloudflare for wildcard names under the platform
// base domain. Certificates are stored with the private key sealed by the master key and pushed
// to ingress agents by the route refresher.
package certs

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// ChallengePath is where ACME HTTP-01 requests arrive; the panel mounts ChallengeHandler there
// and every ingress routes it to the panel.
const ChallengePath = "/.well-known/acme-challenge/"

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// HTTPChallenges is lego's HTTP-01 provider and the handler that answers the CA. Tokens live in
// memory and in the store, so any panel process (and any ingress) can answer.
type HTTPChallenges struct {
	st  store.Store
	now func() time.Time

	mu  sync.Mutex
	mem map[string]string
}

// NewHTTPChallenges returns an empty challenge store.
func NewHTTPChallenges(st store.Store) *HTTPChallenges {
	return &HTTPChallenges{st: st, now: time.Now, mem: map[string]string{}}
}

// Present implements challenge.Provider.
func (h *HTTPChallenges) Present(domain, token, keyAuth string) error {
	h.mu.Lock()
	h.mem[token] = keyAuth
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.st.System().PutACMEToken(ctx, token, keyAuth, h.now().Add(time.Hour))
}

// CleanUp implements challenge.Provider. The stored row expires on its own.
func (h *HTTPChallenges) CleanUp(domain, token, keyAuth string) error {
	h.mu.Lock()
	delete(h.mem, token)
	h.mu.Unlock()
	return nil
}

// ServeHTTP answers GET <ChallengePath><token> with the key authorization.
func (h *HTTPChallenges) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, ok := strings.CutPrefix(r.URL.Path, ChallengePath)
	if !ok || !tokenRE.MatchString(token) {
		http.NotFound(w, r)
		return
	}
	h.mu.Lock()
	keyAuth, ok := h.mem[token]
	h.mu.Unlock()
	if !ok {
		var err error
		keyAuth, err = h.st.System().ACMEToken(r.Context(), token, h.now())
		if err != nil || keyAuth == "" {
			http.NotFound(w, r)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain")
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, keyAuth)
	}
}
