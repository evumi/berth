package previews_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/store"
)

// hookStore runs before() the first time an org store's UpdateEnvironment(If) is called, to
// interleave a concurrent webhook event between upsertPreview's read and its write.
type hookStore struct {
	store.Store
	once   sync.Once
	before func()
	// afterServices runs after the first ServicesByRepo.
	afterServices func()
	servicesOnce  sync.Once
}

func (h *hookStore) Org(id string) store.OrgStore { return &hookOrg{OrgStore: h.Store.Org(id), h: h} }

type hookOrg struct {
	store.OrgStore
	h *hookStore
}

func (o *hookOrg) ServicesByRepo(ctx context.Context, repo core.RepoRef) ([]core.Service, error) {
	svcs, err := o.OrgStore.ServicesByRepo(ctx, repo)
	if o.h.afterServices != nil {
		first := false
		o.h.servicesOnce.Do(func() { first = true })
		if first {
			o.h.afterServices()
		}
	}
	return svcs, err
}

func (o *hookOrg) UpdateEnvironment(ctx context.Context, e *core.Environment) error {
	o.h.once.Do(o.h.before)
	return o.OrgStore.UpdateEnvironment(ctx, e)
}

func (o *hookOrg) UpdateEnvironmentIf(ctx context.Context, e *core.Environment, status core.EnvStatus, head string) error {
	o.h.once.Do(o.h.before)
	return o.OrgStore.UpdateEnvironmentIf(ctx, e, status, head)
}

func (w *world) managerWith(st store.Store, q previews.Quota) *previews.Manager {
	return previews.New(previews.Config{BaseDomain: "example.com", Now: w.clk.Now,
		ProductionHostname: func(s, e, o string) string { return s + "-" + e + "." + o + ".example.com" }},
		previews.Deps{Store: st, Deploys: w.orch, Stopper: w.orch, Routes: w.orch, Certs: w.orch, Secrets: w.box, Notifier: w.fb, Heartbeats: w.hb, Quota: q,
			Branches: &github.GitTokens{App: w.app, Store: w.db}})
}

func prEv(f orgFix, action string, n int, sha string) github.PullRequestEvent {
	return github.PullRequestEvent{Action: action, InstallationID: f.inst, RepoID: f.repo, RepoFullName: f.repoName,
		Number: n, HeadSHA: sha, HeadRef: "feature", HeadRepoID: f.repo}
}

// Webhook events are processed concurrently (one goroutine each, no per-PR ordering). A
// "synchronize" that read the environment before a "closed" tore it down must not write the
// row back as active (CAS on what it read) nor queue a deployment: the closed PR's preview
// stays closed.
func TestCloseRacingSynchronizeKeepsPreviewClosed(t *testing.T) {
	w := newWorld(t)
	w.send("pull_request", pr(w.a, "opened", 7, sha1, w.a.repo))
	env := w.previewEnv(w.a, 7)
	if env.Status != core.EnvActive {
		t.Fatalf("setup: %s", env.Status)
	}
	hs := &hookStore{Store: w.db}
	hs.before = func() {
		// the "closed" event runs to completion between the read and the write
		if err := w.m.PullRequest(w.ctx, w.a.org.ID, prEv(w.a, "closed", 7, sha1)); err != nil {
			t.Errorf("close: %v", err)
		}
		if e := w.previewEnv(w.a, 7); e.Status != core.EnvDeleted {
			t.Errorf("close did not delete: %s", e.Status)
		}
	}
	m2 := w.managerWith(hs, w.quota)
	if err := m2.PullRequest(w.ctx, w.a.org.ID, prEv(w.a, "synchronize", 7, sha2)); err != nil {
		t.Logf("synchronize: %v", err)
	}
	got := w.previewEnv(w.a, 7)
	ds := w.deployments(w.a, w.a.web, env.ID)
	if got.Status != core.EnvDeleted {
		t.Errorf("closed pull request's preview is %s again (lost update of the teardown); newest deployment %s %s",
			got.Status, ds[0].CommitSHA, ds[0].Status)
	}
}

// gateQuota holds each CheckPreview until n callers are inside it (or 300 ms pass), like two
// webhook goroutines checking the limit before either created its environment. When checks
// and creations are serialized, the second caller never arrives while the first waits.
type gateQuota struct {
	fakeQuota
	mu      sync.Mutex
	n       int
	arrived chan struct{}
}

func (q *gateQuota) CheckPreview(ctx context.Context, os store.OrgStore) error {
	err := quota.Checker{Defaults: core.Org{MaxPreviews: 1}}.CheckPreview(ctx, os)
	q.mu.Lock()
	q.n--
	if q.n == 0 {
		close(q.arrived)
	}
	q.mu.Unlock()
	select {
	case <-q.arrived:
	case <-time.After(300 * time.Millisecond):
	}
	return err
}

// Two pull requests opened at once never both get a preview over a limit of one: the limit
// check and the creation it allows are serialized per org.
func TestPreviewLimitHoldsUnderConcurrentEvents(t *testing.T) {
	w := newWorld(t)
	q := &gateQuota{n: 2, arrived: make(chan struct{})}
	m2 := w.managerWith(w.db, q)
	var wg sync.WaitGroup
	for _, n := range []int{21, 22} {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_ = m2.PullRequest(w.ctx, w.a.org.ID, prEv(w.a, "opened", n, sha1))
		}(n)
	}
	wg.Wait()
	envs, err := w.db.Org(w.a.org.ID).Environments(w.ctx, w.a.project.ID)
	w.must(err)
	n := 0
	for _, e := range envs {
		if e.Kind == core.EnvPreview && e.Status != core.EnvDeleted {
			n++
		}
	}
	if n > 1 {
		t.Errorf("%d previews exist with a limit of 1", n)
	}
}

// Once the webhook handler drains (shutdown), a late delivery is refused before it is claimed,
// instead of adding to the WaitGroup Drain waits on.
func TestWebhookRefusesDeliveriesWhileDraining(t *testing.T) {
	w := newWorld(t)
	if !w.wh.Drain(w.ctx) {
		t.Fatal("drain")
	}
	if code := w.send("pull_request", pr(w.a, "opened", 9, sha1, w.a.repo)); code != 503 {
		t.Fatalf("status %d", code)
	}
	if _, err := w.db.Org(w.a.org.ID).EnvironmentForPR(w.ctx, w.a.project.ID, core.RepoRef{ID: w.a.repo}, 9); err == nil {
		t.Fatal("a delivery accepted after the drain created a preview")
	}
}
