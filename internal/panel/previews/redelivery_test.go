package previews_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/store"
)

// A synchronize event whose deployments could not be queued (here: over quota) has already
// stored the new head. GitHub's redelivery of it must still queue the commit instead of
// being taken for a duplicate.
func TestRedeliveryAfterFailedQueueDeploys(t *testing.T) {
	w := newWorld(t)
	w.send("pull_request", pr(w.a, "opened", 4, sha1, w.a.repo))
	env := w.previewEnv(w.a, 4)
	sync := pr(w.a, "synchronize", 4, sha2, w.a.repo)
	w.quota.deny = true
	w.sendAs("pull_request", "d-sync", sync, secret)
	if e := w.previewEnv(w.a, 4); e.HeadSHA != sha2 {
		t.Fatalf("head %s", e.HeadSHA)
	}
	w.quota.deny = false
	if st := w.sendAs("pull_request", "d-sync", sync, secret); st != http.StatusAccepted {
		t.Fatalf("redelivery: %d", st)
	}
	ds := w.deployments(w.a, w.a.web, env.ID)
	if len(ds) == 0 || ds[0].CommitSHA != sha2 {
		t.Fatalf("redelivered commit not deployed: %+v", ds)
	}
	// Once queued, a further copy is a duplicate.
	n := len(ds)
	w.send("pull_request", sync)
	if got := len(w.deployments(w.a, w.a.web, env.ID)); got != n {
		t.Fatalf("duplicate queued again: %d -> %d", n, got)
	}
}

// blockingHandler holds every event until release is closed.
type blockingHandler struct {
	inner   github.EventHandler
	release chan struct{}
	started chan struct{}
	once    sync.Once
}

func (b *blockingHandler) wait() {
	b.once.Do(func() { close(b.started) })
	<-b.release
}

func (b *blockingHandler) Push(ctx context.Context, org string, ev github.PushEvent) error {
	b.wait()
	return b.inner.Push(ctx, org, ev)
}

func (b *blockingHandler) PullRequest(ctx context.Context, org string, ev github.PullRequestEvent) error {
	b.wait()
	return b.inner.PullRequest(ctx, org, ev)
}

// A redelivery that arrives while the first copy is still processing gets 503 (GitHub retries
// it) instead of a 200 that would drop it if the first copy then fails.
func TestRedeliveryWhileProcessingIsRetried(t *testing.T) {
	w := newWorld(t)
	bh := &blockingHandler{inner: w.m, release: make(chan struct{}), started: make(chan struct{})}
	wh := &github.Webhook{App: w.app, Store: w.db, Handler: bh, Now: w.clk.Now}
	srv := httptest.NewServer(wh)
	defer srv.Close()
	body, _ := json.Marshal(push(w.a, "main", sha1))
	post := func() *http.Response {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-GitHub-Delivery", "d-slow")
		m := hmac.New(sha256.New, []byte(secret))
		m.Write(body)
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(m.Sum(nil)))
		res, err := http.DefaultClient.Do(req)
		w.must(err)
		res.Body.Close()
		return res
	}
	if res := post(); res.StatusCode != http.StatusAccepted {
		t.Fatalf("first: %d", res.StatusCode)
	}
	<-bh.started
	res := post()
	if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") == "" {
		t.Fatalf("redelivery while processing: %d", res.StatusCode)
	}
	close(bh.release)
	wh.Wait()
	if res := post(); res.StatusCode != http.StatusOK {
		t.Fatalf("redelivery after processing: %d", res.StatusCode)
	}
	if n := len(w.deployments(w.a, w.a.web, w.a.prod.ID)); n != 1 {
		t.Fatalf("deployments = %d", n)
	}
}

// racyStore runs hook (once) right after an environment is read, standing in for a change
// that lands between a read and the write based on it.
type racyStore struct {
	store.Store
	mu   sync.Mutex
	hook func()
}

func (r *racyStore) Org(id string) store.OrgStore { return &racyOrg{r.Store.Org(id), r} }

func (r *racyStore) fire() {
	r.mu.Lock()
	h := r.hook
	r.hook = nil
	r.mu.Unlock()
	if h != nil {
		h()
	}
}

type racyOrg struct {
	store.OrgStore
	r *racyStore
}

func (o *racyOrg) Environment(ctx context.Context, id string) (*core.Environment, error) {
	e, err := o.OrgStore.Environment(ctx, id)
	if err == nil {
		o.r.fire()
	}
	return e, err
}

// Traffic accounting writes only last_active: a preview put to sleep between its read and
// its write stays asleep.
func TestRecordTrafficKeepsConcurrentSleep(t *testing.T) {
	w := newWorld(t)
	w.send("pull_request", pr(w.a, "opened", 6, sha1, w.a.repo))
	env := w.previewEnv(w.a, 6)
	ds, _ := w.db.Org(w.a.org.ID).Domains(w.ctx, w.a.web.ID, env.ID)
	router := "dom-" + ds[0].ID + "@file"
	rs := &racyStore{Store: w.db}
	m := previews.New(previews.Config{Now: w.clk.Now}, previews.Deps{Store: rs, Heartbeats: w.hb})
	w.hb.set(router, 1)
	m.Sweep(w.ctx) // baseline
	w.clk.Add(time.Hour)
	w.hb.set(router, 2)
	rs.hook = func() {
		cur := *w.previewEnv(w.a, 6)
		cur.Status = core.EnvSleeping
		w.must(w.db.Org(w.a.org.ID).UpdateEnvironment(w.ctx, &cur))
	}
	m.Sweep(w.ctx)
	e := w.previewEnv(w.a, 6)
	if e.Status != core.EnvSleeping {
		t.Fatalf("traffic accounting woke the preview back up: %+v", e)
	}
	if !e.LastActive.Equal(w.clk.Now()) {
		t.Fatalf("traffic not recorded: %v", e.LastActive)
	}
}

// Approve is a CAS on status and head: a fork commit pushed after the member's read is not
// approved by it.
func TestApproveRefusesConcurrentForkPush(t *testing.T) {
	w := newWorld(t)
	const forkRepo = 999
	w.send("pull_request", pr(w.a, "opened", 8, sha1, forkRepo))
	env := w.previewEnv(w.a, 8)
	rs := &racyStore{Store: w.db}
	m := previews.New(previews.Config{BaseDomain: "example.com", Now: w.clk.Now},
		previews.Deps{Store: rs, Deploys: w.orch, Stopper: w.orch, Routes: w.orch, Secrets: w.box})
	rs.hook = func() { w.send("pull_request", pr(w.a, "synchronize", 8, sha2, forkRepo)) }
	if _, err := m.Approve(w.ctx, w.a.org.ID, env.ID, "usr_x", ""); !errors.Is(err, previews.ErrState) {
		t.Fatalf("approve raced by a fork push: %v", err)
	}
	e := w.previewEnv(w.a, 8)
	if e.Status != core.EnvPending || e.HeadSHA != sha2 {
		t.Fatalf("env %+v", e)
	}
	if ds := w.deployments(w.a, w.a.web, env.ID); len(ds) != 0 {
		t.Fatalf("fork commit deployed without approval: %+v", ds)
	}
}
