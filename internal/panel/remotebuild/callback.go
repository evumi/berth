package remotebuild

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ghoidc"
	"github.com/evumi/berth/internal/panel/store"
)

type Report struct {
	BuildID    string `json:"build_id"`
	RunID      int64  `json:"run_id"`
	RunAttempt int    `json:"run_attempt"`
	Status     string `json:"status"`
	Image      string `json:"image"`
	Digest     string `json:"digest"`
	BuiltSHA   string `json:"built_sha"`
	Error      string `json:"error,omitempty"`
}

// A bounded conservative rate limiter: bucket collisions can only reduce access.
// RemoteAddr is used directly; forwarded headers are not trusted authentication data.
type callbackLimiter struct {
	mu      sync.Mutex
	buckets [1024]struct {
		start time.Time
		count int
	}
}

func (l *callbackLimiter) allow(key string, now time.Time) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	l.mu.Lock()
	defer l.mu.Unlock()
	b := &l.buckets[h.Sum32()%1024]
	if now.Sub(b.start) >= time.Minute {
		b.start = now
		b.count = 0
	}
	b.count++
	return b.count <= 60
}

// Handler must be mounted publicly at POST /api/v1/builds/callback. Session cookies are
// irrelevant: only the configured OIDC verifier can authenticate this endpoint.
func (m *Manager) Handler() http.Handler {
	limiter := &callbackLimiter{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			callbackError(w, http.StatusMethodNotAllowed)
			return
		}
		var ip string
		if m.cfg.ClientIP != nil {
			ip = m.cfg.ClientIP(r)
		} else {
			var e error
			ip, _, e = net.SplitHostPort(r.RemoteAddr)
			if e != nil {
				ip = r.RemoteAddr
			}
		}
		if !limiter.allow("ip:"+ip, m.cfg.Now()) {
			callbackError(w, http.StatusTooManyRequests)
			return
		}
		media, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if e != nil || media != "application/json" {
			callbackError(w, http.StatusUnsupportedMediaType)
			return
		}
		auth := strings.Fields(r.Header.Get("Authorization"))
		if len(auth) != 2 || !strings.EqualFold(auth[0], "Bearer") {
			callbackError(w, http.StatusUnauthorized)
			return
		}
		raw, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if e != nil {
			callbackError(w, http.StatusRequestEntityTooLarge)
			return
		}
		var report Report
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if e = dec.Decode(&report); e != nil || dec.Decode(new(any)) != io.EOF || report.BuildID == "" || len(report.BuildID) > 128 {
			callbackError(w, http.StatusBadRequest)
			return
		}
		if !limiter.allow("build:"+report.BuildID, m.cfg.Now()) {
			callbackError(w, http.StatusTooManyRequests)
			return
		}
		claims, e := m.cfg.Verifier.Verify(r.Context(), auth[1], m.cfg.Audience)
		if e != nil || claims == nil {
			callbackError(w, http.StatusUnauthorized)
			return
		}
		e = m.accept(r.Context(), claims, report)
		if e != nil {
			code := http.StatusInternalServerError
			switch {
			case errors.Is(e, core.ErrNotFound):
				code = http.StatusNotFound
			case errors.Is(e, core.ErrConflict):
				code = http.StatusConflict
			case errors.Is(e, core.ErrInvalid):
				code = http.StatusUnprocessableEntity
			}
			callbackError(w, code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}
func callbackError(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": http.StatusText(status), "message": http.StatusText(status)}})
}

func (m *Manager) accept(ctx context.Context, c *ghoidc.Claims, r Report) error {
	// This is the only unscoped tenant lookup. Every subsequent access uses this org.
	org, e := m.cfg.Store.System().RemoteBuildOrg(ctx, r.BuildID)
	if e != nil {
		return e
	}
	os := m.cfg.Store.Org(org)
	b, e := os.RemoteBuild(ctx, r.BuildID)
	if e != nil {
		return e
	}
	if c.RepositoryID != strconv.FormatInt(b.RepoID, 10) || c.RepositoryOwnerID != strconv.FormatInt(b.OwnerID, 10) {
		return core.ErrNotFound
	}
	// A callback may beat persistence of the dispatch response. Search by the trusted
	// run-name, never associate a run merely because the callback claims its ID.
	if b.RunID == 0 && b.Status.Waiting() {
		if _, e = m.Poll(ctx, os, b.ID); e != nil {
			return e
		}
	}
	unlock := m.lock(b.ID)
	defer unlock()
	e = m.cfg.Store.Tx(ctx, func(tx store.Store) error {
		tos := tx.Org(org)
		b, e := tos.RemoteBuild(ctx, r.BuildID)
		if e != nil {
			return e
		}
		if e = m.bind(c, r, b); e != nil {
			return e
		}
		if c.RunnerEnvironment != "github-hosted" {
			return core.ErrConflict
		}
		if e = m.allowed(ctx, tos, b); e != nil {
			return e
		}
		if b.Status == core.RemoteReady || b.Status == core.RemoteConsumed {
			if r.Status == "succeeded" && r.Digest == b.ImageDigest && r.RunAttempt == b.RunAttempt {
				return nil
			}
			return core.ErrConflict
		}
		if !b.Status.Waiting() || b.RunID == 0 || !m.cfg.Now().Before(b.DeadlineAt) {
			return core.ErrConflict
		}
		// Retain jti throughout the verifier's allowed clock skew, not only until exp.
		if c.ID == "" || c.Expiry == nil {
			return core.ErrInvalid
		}
		if e = tx.System().UseBuildToken(ctx, c.ID, c.Expiry.Time().Add(time.Minute), m.cfg.Now()); e != nil {
			return e
		}
		from := b.Status
		b.RunAttempt = r.RunAttempt
		b.RunnerEnv = c.RunnerEnvironment
		b.BuiltSHA = r.BuiltSHA
		if r.Status == "succeeded" {
			b.Status = core.RemoteReady
			b.ImageDigest = r.Digest
		} else {
			b.Status = core.RemoteFailed
			b.Error = "GitHub build reported failure"
		}
		// Untrusted error text is deliberately not copied into logs or deployment events.
		return tos.UpdateRemoteBuild(ctx, b, from)
	})
	if e == nil {
		m.wake()
	}
	return e
}
func (m *Manager) bind(c *ghoidc.Claims, r Report, b *core.RemoteBuild) error {
	if c.RepositoryID != strconv.FormatInt(b.RepoID, 10) || c.RepositoryOwnerID != strconv.FormatInt(b.OwnerID, 10) {
		return core.ErrNotFound
	}
	if b.Trigger != core.ActionsTriggerDispatch || c.EventName != "workflow_dispatch" || c.Ref != "refs/heads/"+b.DispatchRef || c.WorkflowRef != b.Repo+"/"+b.WorkflowPath+"@refs/heads/"+b.DispatchRef || !m.trusted[c.JobWorkflowRef] {
		return core.ErrConflict
	}
	if c.RunID != strconv.FormatInt(b.RunID, 10) || r.RunID != b.RunID || b.RunID <= 0 || c.RunAttempt != strconv.Itoa(r.RunAttempt) || r.RunAttempt < 1 || r.RunAttempt < b.RunAttempt {
		return core.ErrConflict
	}
	if c.RunnerEnvironment != "github-hosted" {
		return core.ErrConflict
	}
	if r.Image != b.ImageRepo || r.BuiltSHA != b.SourceSHA {
		return core.ErrConflict
	}
	if r.Status != "succeeded" && r.Status != "failed" {
		return core.ErrInvalid
	}
	if r.Status == "succeeded" && !digestRE.MatchString(r.Digest) {
		return core.ErrInvalid
	}
	return nil
}
