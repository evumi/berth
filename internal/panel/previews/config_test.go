package previews_test

import (
	"testing"

	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/github"
	"github.com/evumi/berth/internal/panel/previews"
)

// withConfig rebuilds the world's manager with the project config hooks.
func withConfig(w *world) *config.Service {
	svc := &config.Service{Store: w.db, Box: w.box}
	w.m = previews.New(previews.Config{BaseDomain: "example.com", Now: w.clk.Now,
		ProductionHostname: func(s, e, o string) string { return s + "-" + e + "." + o + ".example.com" }},
		previews.Deps{Store: w.db, Deploys: w.orch, Stopper: w.orch, Routes: w.orch, Certs: w.orch, Secrets: w.box, Notifier: w.fb,
			Heartbeats: w.hb, Quota: w.quota, Branches: &github.GitTokens{App: w.app, Store: w.db}, Config: svc})
	w.wh.Handler = w.m
	return svc
}

// A new preview starts with production's config; after that they change independently; closing
// the preview deletes its config; a fork preview gets it only once approved.
func TestPreviewConfigSnapshot(t *testing.T) {
	w := newWorld(t)
	svc := withConfig(w)
	org := w.a.org.ID
	if _, _, err := svc.Put(w.ctx, org, w.a.prod.ID, []byte(`{"api":"https://api.example.com","beta":false}`), 0, "usr_x"); err != nil {
		t.Fatal(err)
	}
	w.send("pull_request", pr(w.a, "opened", 7, sha1, w.a.repo))
	env := w.previewEnv(w.a, 7)
	d, err := svc.Get(w.ctx, org, env.ID)
	if err != nil || d.Version != 1 || string(d.Document) != `{"api":"https://api.example.com","beta":false}` {
		t.Fatalf("preview config: %+v %v", d, err)
	}
	// production moves on; the preview keeps its own (also across synchronize events)
	if _, _, err := svc.Put(w.ctx, org, w.a.prod.ID, []byte(`{"beta":true}`), 1, "usr_x"); err != nil {
		t.Fatal(err)
	}
	w.send("pull_request", pr(w.a, "synchronize", 7, sha2, w.a.repo))
	if d, _ := svc.Get(w.ctx, org, env.ID); d.Version != 1 || string(d.Document) != `{"api":"https://api.example.com","beta":false}` {
		t.Fatalf("preview config after synchronize: %+v", d)
	}
	// close: deleted
	w.send("pull_request", pr(w.a, "closed", 7, sha2, w.a.repo))
	if v, _ := w.db.Org(org).ConfigVersions(w.ctx, env.ID, 0, 10); len(v) != 0 {
		t.Fatalf("versions left after close: %+v", v)
	}
	if _, err := w.db.Org(org).ConfigDocument(w.ctx, env.ID); err == nil {
		t.Fatal("document left after close")
	}
	// reopened: a fresh snapshot of production as it is now
	w.send("pull_request", pr(w.a, "reopened", 7, sha2, w.a.repo))
	if d, _ := svc.Get(w.ctx, org, env.ID); d.Version != 1 || string(d.Document) != `{"beta":true}` {
		t.Fatalf("reopened preview config: %+v", d)
	}

	// fork: nothing until approved
	w.send("pull_request", pr(w.a, "opened", 9, sha1, 999))
	fork := w.previewEnv(w.a, 9)
	if d, _ := svc.Get(w.ctx, org, fork.ID); d.Version != 0 {
		t.Fatalf("fork preview got config before approval: %+v", d)
	}
	if _, err := w.m.Approve(w.ctx, org, fork.ID, "usr_x", sha1); err != nil {
		t.Fatal(err)
	}
	if d, _ := svc.Get(w.ctx, org, fork.ID); d.Version != 1 || string(d.Document) != `{"beta":true}` {
		t.Fatalf("approved fork preview config: %+v", d)
	}
	// org B's previews never see org A's config
	if _, err := svc.Get(w.ctx, w.b.org.ID, env.ID); err == nil {
		t.Fatal("org B read org A's preview config")
	}
}
