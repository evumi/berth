package gitconn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/gitea/giteatest"
	"github.com/evumi/berth/internal/panel/gitlab/gitlabtest"
	"github.com/evumi/berth/internal/panel/gitprovider"
)

type pushCall struct {
	Org string
	Ev  gitprovider.PushEvent
}

type prCall struct {
	Org string
	Ev  gitprovider.PullRequestEvent
}

// recHandler is the fake EventHandler: it records what it is called with.
type recHandler struct {
	mu     sync.Mutex
	pushes []pushCall
	prs    []prCall
	err    error
}

func (h *recHandler) Push(_ context.Context, org string, ev gitprovider.PushEvent) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pushes = append(h.pushes, pushCall{org, ev})
	return h.err
}

func (h *recHandler) PullRequest(_ context.Context, org string, ev gitprovider.PullRequestEvent) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prs = append(h.prs, prCall{org, ev})
	return h.err
}

func (h *recHandler) counts() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.pushes), len(h.prs)
}

type whFx struct {
	*fx
	h    *recHandler
	wh   *Webhook
	conn *core.GitConnection
	sec  string
}

func newWhFx(t *testing.T, conn func(*fx) *core.GitConnection) *whFx {
	t.Helper()
	f := newFx(t)
	h := &recHandler{}
	w := &whFx{fx: f, h: h, wh: &Webhook{M: f.m, Handler: h, Timeout: 5 * time.Second}}
	w.conn = conn(f)
	var err error
	if w.sec, err = f.m.webhookSecret(context.Background(), w.conn); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *whFx) serve(connID string, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	w.wh.Serve(rec, r, connID)
	return rec
}

func glRequest(t *testing.T, event, token, delivery string, body any) *http.Request {
	t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/git/webhook/x", bytes.NewReader(b))
	r.Header.Set("X-Gitlab-Event", event)
	r.Header.Set("X-Gitlab-Token", token)
	if delivery != "" {
		r.Header.Set("Idempotency-Key", delivery)
	}
	return r
}

func glPush(ref, after string, project int64) map[string]any {
	return map[string]any{"ref": ref, "after": after, "project_id": project,
		"project": map[string]any{"id": project, "path_with_namespace": "acme/web", "default_branch": "main"},
		"commits": []map[string]any{{"id": after, "message": "Ship it\n\nlonger body"}}}
}

func glMR(action string, iid int, source, target int64) map[string]any {
	return map[string]any{
		"project": map[string]any{"id": target, "path_with_namespace": "acme/web", "default_branch": "main"},
		"object_attributes": map[string]any{"action": action, "iid": iid, "title": "Add things", "source_branch": "feat",
			"source_project_id": source, "target_project_id": target, "oldrev": "", "last_commit": map[string]any{"id": sha2}},
	}
}

func TestWebhookGitLab(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })

	t.Run("method and unknown connection", func(t *testing.T) {
		rec := w.serve(w.conn.ID, httptest.NewRequest(http.MethodGet, "/x", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET: %d", rec.Code)
		}
		for _, id := range []string{"", "gcn_aaaaaaaaaaaaaaaaaaaa", strings.Repeat("x", 65)} {
			rec := w.serve(id, glRequest(t, "Push Hook", w.sec, "d0", glPush("refs/heads/main", sha1, 55)))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("connection %q: %d %s", id, rec.Code, rec.Body)
			}
		}
	})

	t.Run("bad token", func(t *testing.T) {
		for _, tok := range []string{"", "wrong", w.sec + "x", strings.ToUpper(w.sec)} {
			rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", tok, "bad-"+tok, glPush("refs/heads/main", sha1, 55)))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("token %q: %d %s", tok, rec.Code, rec.Body)
			}
		}
		w.wh.Wait()
		if p, pr := w.h.counts(); p+pr != 0 {
			t.Fatalf("handler called on a bad token: %d %d", p, pr)
		}
	})

	t.Run("another connection's secret", func(t *testing.T) {
		other := w.fx.glConn()
		osec, _ := w.m.webhookSecret(context.Background(), other)
		if osec == w.sec {
			t.Fatal("two connections share a webhook secret")
		}
		rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", osec, "x1", glPush("refs/heads/main", sha1, 55)))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("secret of another connection: %d", rec.Code)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		r := glRequest(t, "Push Hook", w.sec, "m1", glPush("refs/heads/main", "not-a-sha", 55))
		if rec := w.serve(w.conn.ID, r); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad sha: %d", rec.Code)
		}
		r = glRequest(t, "Push Hook", w.sec, "", glPush("refs/heads/main", sha1, 55))
		if rec := w.serve(w.conn.ID, r); rec.Code != http.StatusBadRequest {
			t.Fatalf("no delivery id: %d", rec.Code)
		}
		r = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader("{not json"))
		r.Header.Set("X-Gitlab-Event", "Push Hook")
		r.Header.Set("X-Gitlab-Token", w.sec)
		r.Header.Set("Idempotency-Key", "m3")
		if rec := w.serve(w.conn.ID, r); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad json: %d", rec.Code)
		}
	})

	t.Run("ignored events", func(t *testing.T) {
		for name, r := range map[string]*http.Request{
			"tag push":      glRequest(t, "Push Hook", w.sec, "i1", glPush("refs/tags/v1", sha1, 55)),
			"branch delete": glRequest(t, "Push Hook", w.sec, "i2", glPush("refs/heads/main", strings.Repeat("0", 40), 55)),
			"tag hook":      glRequest(t, "Tag Push Hook", w.sec, "i3", glPush("refs/tags/v1", sha1, 55)),
			"note":          glRequest(t, "Note Hook", w.sec, "i4", map[string]any{"x": 1}),
			"mr title edit": glRequest(t, "Merge Request Hook", w.sec, "i5", glMR("update", 3, 55, 55)),
			"mr approved":   glRequest(t, "Merge Request Hook", w.sec, "i6", glMR("approved", 3, 55, 55)),
		} {
			rec := w.serve(w.conn.ID, r)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ignored") {
				t.Errorf("%s: %d %q", name, rec.Code, rec.Body)
			}
		}
		w.wh.Wait()
		if p, pr := w.h.counts(); p+pr != 0 {
			t.Fatalf("handler called for ignored events: %d %d", p, pr)
		}
	})

	t.Run("push", func(t *testing.T) {
		w.gl.SetBranch(55, "main", sha1)
		body := glPush("refs/heads/main", sha1, 55)
		body["org_id"] = "org_evil" // nothing in the payload names the org
		body["project"].(map[string]any)["org_id"] = "org_evil"
		rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "push-1", body))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("push: %d %s", rec.Code, rec.Body)
		}
		w.wh.Wait()
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if len(w.h.pushes) != 1 {
			t.Fatalf("pushes %+v", w.h.pushes)
		}
		c := w.h.pushes[0]
		want := gitprovider.PushEvent{ConnectionID: w.conn.ID, RepoID: 55, RepoFullName: "acme/web", DefaultBranch: "main", Branch: "main", SHA: sha1, Message: "Ship it"}
		if c.Ev.PushedAt.IsZero() {
			t.Fatal("a push that is the branch head is not stamped")
		}
		want.PushedAt = c.Ev.PushedAt
		if c.Org != w.orgID || c.Ev != want {
			t.Fatalf("push call %+v, want org %s event %+v", c, w.orgID, want)
		}
		if got := c.Ev.Repo(); got != (core.RepoRef{Connection: w.conn.ID, ID: 55}) {
			t.Fatalf("repo ref %+v", got)
		}
	})

	t.Run("duplicate delivery", func(t *testing.T) {
		w.gl.SetBranch(55, "main", sha2)
		before, _ := w.h.counts()
		body := glPush("refs/heads/main", sha2, 55)
		rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "dup-1", body))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("first: %d %s", rec.Code, rec.Body)
		}
		w.wh.Wait()
		rec = w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "dup-1", body))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "duplicate") {
			t.Fatalf("second: %d %q", rec.Code, rec.Body)
		}
		w.wh.Wait()
		if after, _ := w.h.counts(); after != before+1 {
			t.Fatalf("handler ran %d times for one delivery", after-before)
		}
		// The same delivery id with another body is not the same delivery (replay with edits).
		rec = w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "dup-1", glPush("refs/heads/main", sha1, 55)))
		if rec.Code == http.StatusAccepted {
			w.wh.Wait()
			t.Log("a delivery id reused with a different body was processed again")
		}
	})

	t.Run("merge request from the same project", func(t *testing.T) {
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 3, SHA: sha2, SourceBranch: "feat", SourceProject: 55})
		rec := w.serve(w.conn.ID, glRequest(t, "Merge Request Hook", w.sec, "mr-1", glMR("open", 3, 55, 55)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("mr: %d %s", rec.Code, rec.Body)
		}
		w.wh.Wait()
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if len(w.h.prs) != 1 {
			t.Fatalf("prs %+v", w.h.prs)
		}
		c := w.h.prs[0]
		ev := c.Ev
		if c.Org != w.orgID || ev.Action != gitprovider.ActionOpened || ev.ConnectionID != w.conn.ID || ev.RepoID != 55 || ev.Number != 3 ||
			ev.HeadSHA != sha2 || ev.HeadRef != "feat" || ev.FromFork() {
			t.Fatalf("mr call %+v", c)
		}
	})

	t.Run("merge request from a fork", func(t *testing.T) {
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 4, SHA: sha2, SourceBranch: "feat", SourceProject: 99})
		rec := w.serve(w.conn.ID, glRequest(t, "Merge Request Hook", w.sec, "mr-fork", glMR("open", 4, 99, 55)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("fork mr: %d", rec.Code)
		}
		w.wh.Wait()
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		ev := w.h.prs[len(w.h.prs)-1].Ev
		if !ev.FromFork() || ev.RepoID != 55 || ev.HeadRepoID != 99 || ev.Number != 4 {
			t.Fatalf("fork mr event %+v", ev)
		}
	})

	t.Run("merged is a close", func(t *testing.T) {
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 3, SHA: sha2, SourceBranch: "feat", SourceProject: 55, State: "merged"})
		rec := w.serve(w.conn.ID, glRequest(t, "Merge Request Hook", w.sec, "mr-merge", glMR("merge", 3, 55, 55)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("merge: %d", rec.Code)
		}
		w.wh.Wait()
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if ev := w.h.prs[len(w.h.prs)-1].Ev; ev.Action != gitprovider.ActionClosed || !ev.Merged {
			t.Fatalf("merge event %+v", ev)
		}
	})
}

// A failed event is forgotten, so the provider's redelivery processes it again.
func TestWebhookRedeliveryAfterAFailure(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })
	w.h.err = errors.New("database busy")
	w.gl.SetBranch(55, "main", sha1)
	body := glPush("refs/heads/main", sha1, 55)
	if rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "retry-1", body)); rec.Code != http.StatusAccepted {
		t.Fatalf("first: %d", rec.Code)
	}
	w.wh.Wait()
	w.h.mu.Lock()
	w.h.err = nil
	w.h.mu.Unlock()
	rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "retry-1", body))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("redelivery of a failed event: %d %s", rec.Code, rec.Body)
	}
	w.wh.Wait()
	if p, _ := w.h.counts(); p != 2 {
		t.Fatalf("handler ran %d times", p)
	}
}

// The org of an event is the connection's: two orgs with connections never see each other's events.
func TestWebhookOrgComesFromTheConnection(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })
	orgB := w.fx.db.Org(w.fx.newOrg("beta"))
	cb, err := w.m.Connect(context.Background(), orgB, ConnectRequest{Provider: core.GitProviderGitLab, BaseURL: glBase, Token: glTok}, w.userID)
	if err != nil {
		t.Fatal(err)
	}
	bsec, _ := w.m.webhookSecret(context.Background(), cb)
	w.gl.SetBranch(55, "main", sha1)
	w.gl.SetBranch(55, "dev", sha2)
	if rec := w.serve(cb.ID, glRequest(t, "Push Hook", bsec, "b1", glPush("refs/heads/main", sha1, 55))); rec.Code != http.StatusAccepted {
		t.Fatalf("org B push: %d", rec.Code)
	}
	if rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "a1", glPush("refs/heads/main", sha1, 55))); rec.Code != http.StatusAccepted {
		t.Fatalf("org A push: %d", rec.Code)
	}
	w.wh.Wait()
	w.h.mu.Lock()
	defer w.h.mu.Unlock()
	if len(w.h.pushes) != 2 {
		t.Fatalf("pushes %+v", w.h.pushes)
	}
	got := map[string]string{}
	for _, p := range w.h.pushes {
		got[p.Ev.ConnectionID] = p.Org
	}
	if got[w.conn.ID] != w.orgID || got[cb.ID] != orgB.OrgID() || w.orgID == orgB.OrgID() {
		t.Fatalf("orgs by connection %+v", got)
	}
	// Delivery ids are per instance: the same id on two connections are two deliveries (checked
	// above: both were accepted with different ids; now with the same id).
	for _, c := range []struct {
		id, sec string
	}{{w.conn.ID, w.sec}, {cb.ID, bsec}} {
		w.h.mu.Unlock()
		rec := w.serve(c.id, glRequest(t, "Push Hook", c.sec, "same-id", glPush("refs/heads/dev", sha2, 55)))
		w.wh.Wait()
		w.h.mu.Lock()
		if rec.Code != http.StatusAccepted {
			t.Fatalf("same delivery id on %s: %d %s", c.id, rec.Code, rec.Body)
		}
	}
}

func TestWebhookDraining(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })
	if !w.wh.Drain(context.Background()) {
		t.Fatal("drain with nothing in flight did not finish")
	}
	rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "late", glPush("refs/heads/main", sha1, 55)))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("while draining: %d %v", rec.Code, rec.Header())
	}
	if p, _ := w.h.counts(); p != 0 {
		t.Fatal("handler ran while draining")
	}
}

func TestWebhookGitea(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection {
		f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "main"})
		return f.gtConn()
	})
	post := func(event, delivery, secret string, body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(b))
		r.Header.Set("X-Gitea-Event", event)
		r.Header.Set("X-Gitea-Delivery", delivery)
		r.Header.Set("X-Gitea-Signature", giteatest.Sign(secret, b))
		return w.serve(w.conn.ID, r)
	}
	repo := map[string]any{"id": 7, "full_name": "acme/api", "default_branch": "main"}
	push := map[string]any{"ref": "refs/heads/main", "after": sha1, "head_commit": map[string]any{"message": "Gitea push\nmore"}, "repository": repo}
	w.gt.SetBranch("acme/api", "main", sha1)

	if rec := post("push", "g0", "wrong-secret", push); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature: %d", rec.Code)
	}
	if rec := post("push", "g1", w.sec, push); rec.Code != http.StatusAccepted {
		t.Fatalf("push: %d %s", rec.Code, rec.Body)
	}
	w.wh.Wait()
	if rec := post("push", "g1", w.sec, push); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "duplicate") {
		t.Fatalf("duplicate: %d %q", rec.Code, rec.Body)
	}
	if rec := post("create", "g2", w.sec, map[string]any{"ref": "v1"}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ignored") {
		t.Fatalf("create event: %d %q", rec.Code, rec.Body)
	}
	w.gt.SetPull("acme/api", giteatest.Pull{Number: 5, HeadSHA: sha2, HeadRef: "topic", HeadRepoID: 8})
	pr := map[string]any{"action": "opened", "number": 5, "pull_request": map[string]any{
		"number": 5, "title": "T",
		"head": map[string]any{"ref": "topic", "sha": sha2, "repo": map[string]any{"id": 8, "full_name": "forker/api"}},
		"base": map[string]any{"ref": "main", "repo": repo}}}
	if rec := post("pull_request", "g3", w.sec, pr); rec.Code != http.StatusAccepted {
		t.Fatalf("pull request: %d %s", rec.Code, rec.Body)
	}
	w.wh.Wait()
	w.h.mu.Lock()
	defer w.h.mu.Unlock()
	if len(w.h.pushes) != 1 || len(w.h.prs) != 1 {
		t.Fatalf("calls %+v %+v", w.h.pushes, w.h.prs)
	}
	if p := w.h.pushes[0]; p.Org != w.orgID || p.Ev.ConnectionID != w.conn.ID || p.Ev.RepoID != 7 || p.Ev.Branch != "main" || p.Ev.SHA != sha1 || p.Ev.Message != "Gitea push" {
		t.Fatalf("push %+v", p)
	}
	if p := w.h.prs[0]; p.Org != w.orgID || p.Ev.ConnectionID != w.conn.ID || p.Ev.RepoID != 7 || p.Ev.Number != 5 || !p.Ev.FromFork() {
		t.Fatalf("pr %+v", p)
	}
}

// A GitLab connection never accepts a Gitea-signed delivery and vice versa.
func TestWebhookProviderMismatch(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { return f.glConn() })
	b, _ := json.Marshal(glPush("refs/heads/main", sha1, 55))
	r := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(b))
	r.Header.Set("X-Gitea-Event", "push")
	r.Header.Set("X-Gitea-Delivery", "pm")
	r.Header.Set("X-Gitea-Signature", giteatest.Sign(w.sec, b))
	if rec := w.serve(w.conn.ID, r); rec.Code != http.StatusUnauthorized {
		t.Fatalf("gitea signature on a gitlab connection: %d", rec.Code)
	}
}

func TestWebhookPayloadLimit(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { return f.glConn() })
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(strings.Repeat("a", gitprovider.MaxPayload+1)))
	r.Header.Set("X-Gitlab-Token", w.sec)
	r.Header.Set("X-Gitlab-Event", "Push Hook")
	r.Header.Set("Idempotency-Key", "big")
	if rec := w.serve(w.conn.ID, r); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", rec.Code)
	}
}

// GitLab and Gitea pushes carry no push time: a delivery whose commit is no longer the branch
// head (retried after a newer push, or replayed) must not roll production back.
func TestWebhookPushNotHeadIgnored(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })
	w.gl.SetBranch(55, "main", sha2) // sha1 was pushed, then sha2
	if rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "old-1", glPush("refs/heads/main", sha1, 55))); rec.Code != http.StatusAccepted {
		t.Fatalf("old push: %d %s", rec.Code, rec.Body)
	}
	w.wh.Wait()
	if p, _ := w.h.counts(); p != 0 {
		t.Fatal("a push that is no longer the branch head was handed on")
	}
	// The branch was deleted since: nothing to deploy, and nothing to retry.
	if rec := w.serve(w.conn.ID, glRequest(t, "Push Hook", w.sec, "gone-1", glPush("refs/heads/gone", sha1, 55))); rec.Code != http.StatusAccepted {
		t.Fatalf("push to a deleted branch: %d", rec.Code)
	}
	w.wh.Wait()
	if p, _ := w.h.counts(); p != 0 {
		t.Fatal("a push to a deleted branch was handed on")
	}
}

// The hook secret is shared by every repository of the connection, so a payload that claims a
// same-project merge request cannot decide that the code is not from a fork: the instance does.
func TestWebhookGitLabMergeRequestIsVerified(t *testing.T) {
	const evil = "9999999999999999999999999999999999999999"
	w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })
	send := func(delivery, action string, iid int, source, target int64) {
		t.Helper()
		body := glMR(action, iid, source, target)
		body["object_attributes"].(map[string]any)["last_commit"] = map[string]any{"id": evil}
		if rec := w.serve(w.conn.ID, glRequest(t, "Merge Request Hook", w.sec, delivery, body)); rec.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", delivery, rec.Code, rec.Body)
		}
		w.wh.Wait()
	}

	t.Run("a forged same-project payload for a fork", func(t *testing.T) {
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 1, SHA: sha1, SourceBranch: "real-branch", SourceProject: 99})
		send("v1", "open", 1, 55, 55)
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if len(w.h.prs) != 1 {
			t.Fatalf("prs %+v", w.h.prs)
		}
		ev := w.h.prs[0].Ev
		if !ev.FromFork() || ev.HeadRepoID != 99 || ev.HeadSHA != sha1 || ev.HeadRef != "real-branch" || ev.RepoID != 55 {
			t.Fatalf("event %+v: the payload's head fields were trusted", ev)
		}
	})

	t.Run("a deleted source project is a fork", func(t *testing.T) {
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 2, SHA: sha1, SourceBranch: "b", SourceProject: 0})
		send("v2", "open", 2, 55, 55)
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if ev := w.h.prs[len(w.h.prs)-1].Ev; ev.Number != 2 || !ev.FromFork() {
			t.Fatalf("event %+v", ev)
		}
	})

	t.Run("contradicting or unknown events are ignored", func(t *testing.T) {
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 10, SHA: sha1, SourceBranch: "b", SourceProject: 55})                  // open
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 11, SHA: sha1, SourceBranch: "b", SourceProject: 55, State: "closed"}) // closed
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 12, SHA: sha1, SourceBranch: "b", SourceProject: 55, State: "merged"}) // merged
		before := func() int { _, n := w.h.counts(); return n }
		for i, tc := range []struct {
			name, action string
			iid          int
			target       int64
		}{
			{"close of an open merge request", "close", 10, 55},
			{"merge of an open merge request", "merge", 10, 55},
			{"open of a closed merge request", "open", 11, 55},
			{"reopen of a merged merge request", "reopen", 12, 55},
			{"open of an unknown merge request", "open", 99, 55},
		} {
			n := before()
			send("x"+string(rune('a'+i)), tc.action, tc.iid, 55, tc.target)
			if before() != n {
				t.Errorf("%s: handed on", tc.name)
			}
		}
	})

	t.Run("matching events pass", func(t *testing.T) {
		n := func() int { _, n := w.h.counts(); return n }
		before := n()
		send("ok1", "open", 10, 55, 55)
		send("ok2", "close", 11, 55, 55)
		if n() != before+2 {
			t.Fatalf("handed on %d of 2 matching events", n()-before)
		}
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if ev := w.h.prs[len(w.h.prs)-1].Ev; ev.Action != gitprovider.ActionClosed || ev.Merged || ev.HeadSHA != sha1 {
			t.Fatalf("close event %+v", ev)
		}
	})
}

func TestWebhookGiteaPullRequestIsVerified(t *testing.T) {
	const evil = "9999999999999999999999999999999999999999"
	w := newWhFx(t, func(f *fx) *core.GitConnection {
		f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "main"})
		f.gt.AddRepo(giteatest.Repo{ID: 8, FullName: "acme/other", DefaultBranch: "main"})
		return f.gtConn()
	})
	n := 0
	post := func(action string, number int, headRepo int64) {
		t.Helper()
		n++
		repo := map[string]any{"id": 7, "full_name": "acme/api", "default_branch": "main"}
		b, _ := json.Marshal(map[string]any{"action": action, "number": number, "pull_request": map[string]any{
			"number": number, "title": "T",
			"head": map[string]any{"ref": "forged", "sha": evil, "repo": map[string]any{"id": headRepo, "full_name": "acme/api"}},
			"base": map[string]any{"ref": "main", "repo": repo}}})
		r := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(b))
		r.Header.Set("X-Gitea-Event", "pull_request")
		r.Header.Set("X-Gitea-Delivery", "gv"+strings.Repeat("x", n))
		r.Header.Set("X-Gitea-Signature", giteatest.Sign(w.sec, b))
		if rec := w.serve(w.conn.ID, r); rec.Code != http.StatusAccepted {
			t.Fatalf("%s #%d: %d %s", action, number, rec.Code, rec.Body)
		}
		w.wh.Wait()
	}
	prs := func() int { _, c := w.h.counts(); return c }

	// The payload says the head is the base repository; the instance says it is a fork.
	w.gt.SetPull("acme/api", giteatest.Pull{Number: 1, HeadSHA: sha1, HeadRef: "topic", HeadRepoID: 99})
	post("opened", 1, 7)
	w.h.mu.Lock()
	if len(w.h.prs) != 1 {
		w.h.mu.Unlock()
		t.Fatalf("prs %+v", w.h.prs)
	}
	ev := w.h.prs[0].Ev
	w.h.mu.Unlock()
	if !ev.FromFork() || ev.HeadRepoID != 99 || ev.HeadSHA != sha1 || ev.HeadRef != "topic" || ev.RepoID != 7 {
		t.Fatalf("event %+v: the payload's head fields were trusted", ev)
	}

	// A deleted head repository (null repo) is a fork too.
	w.gt.SetPull("acme/api", giteatest.Pull{Number: 2, HeadSHA: sha1, HeadRef: "topic"})
	post("opened", 2, 7)
	w.h.mu.Lock()
	ev = w.h.prs[len(w.h.prs)-1].Ev
	w.h.mu.Unlock()
	if ev.Number != 2 || !ev.FromFork() {
		t.Fatalf("event %+v", ev)
	}

	// Contradicting or unknown events are ignored.
	w.gt.SetPull("acme/api", giteatest.Pull{Number: 3, HeadSHA: sha1, HeadRef: "t", HeadRepoID: 7})
	w.gt.SetPull("acme/api", giteatest.Pull{Number: 4, HeadSHA: sha1, HeadRef: "t", HeadRepoID: 7, State: "closed", Merged: true})
	before := prs()
	post("closed", 3, 7)       // still open
	post("synchronized", 4, 7) // already merged
	post("opened", 77, 7)      // unknown
	if prs() != before {
		t.Fatalf("%d contradicting events handed on", prs()-before)
	}
	// A matching close carries the instance's merged flag.
	post("closed", 4, 7)
	w.h.mu.Lock()
	defer w.h.mu.Unlock()
	if ev := w.h.prs[len(w.h.prs)-1].Ev; ev.Number != 4 || ev.Action != gitprovider.ActionClosed || !ev.Merged {
		t.Fatalf("close event %+v", ev)
	}
}

// When the instance cannot be asked (an expired token, an outage), a close still tears the
// preview down; an open is never acted on unverified. The repository name comes from the
// instance, not the payload.
func TestWebhookUnverifiableEvents(t *testing.T) {
	w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })
	send := func(delivery, action string) {
		t.Helper()
		body := glMR(action, 7, 55, 55)
		body["project"].(map[string]any)["path_with_namespace"] = "evil/forged"
		if rec := w.serve(w.conn.ID, glRequest(t, "Merge Request Hook", w.sec, delivery, body)); rec.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", delivery, rec.Code, rec.Body)
		}
		w.wh.Wait()
	}
	w.gl.FailNext("GET /projects/55", 502, `{"message":"bad gateway"}`, 1)
	send("u1", "open")
	if _, prs := w.h.counts(); prs != 0 {
		t.Fatal("an unverified open was acted on")
	}
	w.gl.FailNext("GET /projects/55", 502, `{"message":"bad gateway"}`, 1)
	send("u2", "close")
	if _, prs := w.h.counts(); prs != 1 {
		t.Fatal("an unverifiable close did not reach the preview pipeline")
	}
	w.gl.SetMergeRequest(gitlabtest.MergeRequest{Project: 55, IID: 7, SHA: sha1, SourceBranch: "feat", SourceProject: 55})
	send("u3", "open")
	w.h.mu.Lock()
	defer w.h.mu.Unlock()
	if len(w.h.prs) != 2 || w.h.prs[1].Ev.RepoFullName != "acme/web" {
		t.Fatalf("prs %+v: the repository name must come from the instance", w.h.prs)
	}
}

// A repo admin on a shared connection knows the webhook secret and can forge updated_at (e.g.
// 2099-01-01T00:00:00Z) in a payload. verifyPull must overwrite ev.UpdatedAt with the instance
// API's timestamp, and zero it on the API-error close fallback so git_push_heads is never
// poisoned.
func TestVerifyPullOverwritesForgedUpdatedAt(t *testing.T) {
	const forged = "2099-01-01T00:00:00Z"
	realTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("gitlab verified and fallback close", func(t *testing.T) {
		w := newWhFx(t, func(f *fx) *core.GitConnection { f.glRepo(55, "acme/web"); return f.glConn() })
		send := func(delivery, action string, iid int) {
			t.Helper()
			body := glMR(action, iid, 55, 55)
			body["object_attributes"].(map[string]any)["updated_at"] = forged
			if rec := w.serve(w.conn.ID, glRequest(t, "Merge Request Hook", w.sec, delivery, body)); rec.Code != http.StatusAccepted {
				t.Fatalf("%s: %d %s", delivery, rec.Code, rec.Body)
			}
			w.wh.Wait()
		}

		// Normal verify: instance timestamp replaces the forged 2099 timestamp.
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{
			Project: 55, IID: 1, SHA: sha1, SourceBranch: "feat", SourceProject: 55,
			UpdatedAt: realTime.Format(time.RFC3339),
		})
		send("ts-1", "open", 1)

		// Normal verify when instance omits updated_at: forged timestamp is zeroed, not preserved.
		w.gl.SetMergeRequest(gitlabtest.MergeRequest{
			Project: 55, IID: 2, SHA: sha1, SourceBranch: "feat", SourceProject: 55,
		})
		send("ts-2", "open", 2)

		// API-error close fallback: forged timestamp is explicitly zeroed.
		w.gl.FailNext("GET /projects/55", 502, `{"message":"bad gateway"}`, 1)
		send("ts-3", "close", 3)

		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if len(w.h.prs) != 3 {
			t.Fatalf("prs = %+v, want 3", w.h.prs)
		}
		if got := w.h.prs[0].Ev.UpdatedAt; !got.Equal(realTime) {
			t.Fatalf("verified UpdatedAt = %v, want %v", got, realTime)
		}
		if got := w.h.prs[1].Ev.UpdatedAt; !got.IsZero() {
			t.Fatalf("verified UpdatedAt without instance timestamp = %v, want zero", got)
		}
		if got := w.h.prs[2].Ev.UpdatedAt; !got.IsZero() {
			t.Fatalf("fallback close UpdatedAt = %v, want zero (forged timestamp leaked)", got)
		}
	})

	t.Run("gitea verified and fallback close", func(t *testing.T) {
		w := newWhFx(t, func(f *fx) *core.GitConnection {
			f.gt.AddRepo(giteatest.Repo{ID: 7, FullName: "acme/api", DefaultBranch: "main"})
			return f.gtConn()
		})
		post := func(delivery, action string, number int) {
			t.Helper()
			repo := map[string]any{"id": 7, "full_name": "acme/api", "default_branch": "main"}
			b, _ := json.Marshal(map[string]any{"action": action, "number": number, "pull_request": map[string]any{
				"number": number, "title": "T", "updated_at": forged,
				"head": map[string]any{"ref": "topic", "sha": sha1, "repo": repo},
				"base": map[string]any{"ref": "main", "repo": repo}}})
			r := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(b))
			r.Header.Set("X-Gitea-Event", "pull_request")
			r.Header.Set("X-Gitea-Delivery", delivery)
			r.Header.Set("X-Gitea-Signature", giteatest.Sign(w.sec, b))
			if rec := w.serve(w.conn.ID, r); rec.Code != http.StatusAccepted {
				t.Fatalf("%s: %d %s", delivery, rec.Code, rec.Body)
			}
			w.wh.Wait()
		}

		w.gt.SetPull("acme/api", giteatest.Pull{
			Number: 1, HeadSHA: sha1, HeadRef: "topic", HeadRepoID: 7,
			UpdatedAt: realTime.Format(time.RFC3339),
		})
		post("gts-1", "opened", 1)

		w.gt.ForceStatus = 502
		post("gts-2", "closed", 2)
		w.gt.ForceStatus = 0

		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		if len(w.h.prs) != 2 {
			t.Fatalf("prs = %+v, want 2", w.h.prs)
		}
		if got := w.h.prs[0].Ev.UpdatedAt; !got.Equal(realTime) {
			t.Fatalf("gitea verified UpdatedAt = %v, want %v", got, realTime)
		}
		if got := w.h.prs[1].Ev.UpdatedAt; !got.IsZero() {
			t.Fatalf("gitea fallback close UpdatedAt = %v, want zero", got)
		}
	})
}
