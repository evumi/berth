package capabilities

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/apitokens"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

func TestCFQueueRefusals(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, err := f.m.CFQueue(ctx, "org1", "prj1", f.prod.ID, "jobs"); !errors.Is(err, cfcompat.ErrDisabled) {
		t.Fatalf("queues off: %v", err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.CreateQueue(ctx, "org1", "prj1", f.prod.ID, QueueInput{Name: "jobs"}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	// The Valkey is still provisioning: 503, like the management routes.
	if _, err := f.m.CFQueue(ctx, "org1", "prj1", f.prod.ID, "jobs"); !errors.Is(err, cfcompat.ErrUnavailable) {
		t.Fatalf("not ready: %v", err)
	}
	f.live(t, "nod_a")
	for _, c := range []struct {
		name, org, project, env, queue string
		want                           error
	}{
		{"unknown queue", "org1", "prj1", f.prod.ID, "nope", cfcompat.ErrNoQueue},
		{"the alarm queue", "org1", "prj1", f.prod.ID, queues.AlarmQueue, cfcompat.ErrNoQueue},
		{"the preview has no such queue", "org1", "prj1", f.prev.ID, "jobs", cfcompat.ErrNoQueue},
		{"an environment of another project", "org1", "prj2", f.prod.ID, "jobs", cfcompat.ErrBadToken},
		{"another org", "org2", "prj1", f.prod.ID, "jobs", cfcompat.ErrBadToken},
	} {
		if _, err := f.m.CFQueue(ctx, c.org, c.project, c.env, c.queue); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	q, err := f.m.CFQueue(ctx, "org1", "prj1", f.prod.ID, "jobs")
	if err != nil || q.Def.Name != "jobs" || q.Def.Mode != queues.ModePull || len(q.Key) != queues.KeySize || q.AAD("msg_x").Env != f.prod.ID {
		t.Fatalf("queue %+v %v", q, err)
	}
}

// The panel path end to end against a real Valkey: project API tokens, the resolver, the
// management Valkey path, and the same messages the management API sees.
func TestCloudflareCompatOnThePanel(t *testing.T) {
	addr := os.Getenv("BERTH_TEST_VALKEY")
	if addr == "" {
		t.Skip("BERTH_TEST_VALKEY not set")
	}
	ctx := context.Background()
	f := setup(t)
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.live(t, "nod_a")
	f.m.Agents = realAgents{addr}
	for _, env := range []string{f.prod.ID, f.prev.ID} {
		_ = queues.DeleteEnvData(ctx, adminExec{f.m, &target{}}, env)
		e := env
		t.Cleanup(func() { _ = queues.DeleteEnvData(context.Background(), adminExec{f.m, &target{}}, e) })
		if _, err := f.m.CreateQueue(ctx, "org1", "prj1", env, QueueInput{Name: "jobs"}, "usr_1"); err != nil {
			t.Fatal(err)
		}
	}
	os1 := f.st.Org("org1")
	now := time.Now().UTC()
	mk := func(env string, perms []string, mut func(*store.APIToken)) (string, *store.APIToken) {
		t.Helper()
		secret, hash, prefix := apitokens.New()
		tok := &store.APIToken{ProjectID: "prj1", EnvironmentID: env, Name: "t", Permissions: perms, Prefix: prefix, Hash: hash, CreatedAt: now}
		if mut != nil {
			mut(tok)
		}
		if err := os1.CreateAPIToken(ctx, tok, 0); err != nil {
			t.Fatal(err)
		}
		return secret, tok
	}
	both := []string{"queues:consume", "queues:send"}
	prod, prodTok := mk(f.prod.ID, both, nil)
	prev, _ := mk(f.prev.ID, both, nil)
	sendOnly, _ := mk(f.prod.ID, []string{"queues:send"}, nil)
	expired, _ := mk(f.prod.ID, both, func(t *store.APIToken) { t.ExpiresAt = now.Add(-time.Minute) })
	revoked, revTok := mk(f.prod.ID, both, nil)
	if err := os1.RevokeAPIToken(ctx, revTok.ID, now); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(apitokens.Handler(&apitokens.Resolver{Store: f.st, Queues: f.m}))
	t.Cleanup(srv.Close)
	type env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code int `json:"code"`
		} `json:"errors"`
		Result json.RawMessage `json:"result"`
	}
	do := func(tok, path, body string) (int, env) {
		t.Helper()
		req, _ := http.NewRequest("POST", srv.URL+"/client/v4/accounts/prj1/queues/"+path, strings.NewReader(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		var e env
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatalf("%s: %q", path, b)
		}
		return res.StatusCode, e
	}

	if code, e := do(prod, "jobs/messages", `{"body":{"order":42}}`); code != 200 || !e.Success {
		t.Fatalf("push: %d %+v", code, e)
	}
	if code, e := do(sendOnly, "jobs/messages/batch", `{"messages":[{"body":"b","content_type":"text"}]}`); code != 200 || !e.Success {
		t.Fatalf("batch with a send token: %d %+v", code, e)
	}
	// The management API sees both messages (same environment, same key).
	if v, err := f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "jobs"); err != nil || v.Stats == nil || v.Stats.Ready != 2 {
		t.Fatalf("stats %+v %v", v, err)
	}
	// The preview's token reaches the preview's queue of the same name, which is empty.
	if code, e := do(prev, "jobs/messages/pull", `{}`); code != 200 || !strings.Contains(string(e.Result), `"messages":[]`) {
		t.Fatalf("preview pull: %d %s", code, e.Result)
	}
	code, e := do(prod, "jobs/messages/pull", `{"batch_size":10}`)
	var pr struct {
		Messages []struct {
			LeaseID string `json:"lease_id"`
			Body    string `json:"body"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(e.Result, &pr); err != nil || code != 200 || len(pr.Messages) != 2 {
		t.Fatalf("pull: %d %s", code, e.Result)
	}
	if b, _ := base64.StdEncoding.DecodeString(pr.Messages[0].Body); string(b) != `{"order":42}` {
		t.Fatalf("body %+v", pr.Messages[0])
	}
	// The preview's token cannot settle production's leases.
	if code, e := do(prev, "jobs/messages/ack", `{"acks":[{"lease_id":"`+pr.Messages[0].LeaseID+`"}]}`); code != 200 || !strings.Contains(string(e.Result), `"ackCount":0`) {
		t.Fatalf("preview ack: %d %s", code, e.Result)
	}
	if code, e := do(prod, "jobs/messages/ack", `{"acks":[{"lease_id":"`+pr.Messages[0].LeaseID+`"}],"retries":[{"lease_id":"`+pr.Messages[1].LeaseID+`","delay_seconds":30}]}`); code != 200 ||
		string(e.Result) != `{"ackCount":1,"retryCount":1,"warnings":{}}` {
		t.Fatalf("ack: %d %s", code, e.Result)
	}
	if v, _ := f.m.Queue(ctx, "org1", "prj1", f.prod.ID, "jobs"); v.Stats.Ready != 0 || v.Stats.Delayed != 1 || v.Stats.InFlight != 0 {
		t.Fatalf("after ack %+v", v.Stats)
	}
	got, _ := os1.APIToken(ctx, prodTok.ID)
	if got.LastUsedAt.IsZero() {
		t.Fatal("last_used_at not set")
	}

	for _, c := range []struct {
		name, tok, path string
		status, code    int
	}{
		{"no token", "", "jobs/messages", 401, cfcompat.CodeAuth},
		{"unknown token", "bat_" + strings.Repeat("A", 43), "jobs/messages", 403, cfcompat.CodeAuth},
		{"a config token", "bct_whatever", "jobs/messages", 403, cfcompat.CodeAuth},
		{"expired", expired, "jobs/messages", 403, cfcompat.CodeAuth},
		{"revoked", revoked, "jobs/messages", 403, cfcompat.CodeAuth},
		{"send only pulls", sendOnly, "jobs/messages/pull", 403, cfcompat.CodeUnauthorized},
		{"unknown queue", prod, "nope/messages", 404, cfcompat.CodeQueueNotFound},
	} {
		if code, e := do(c.tok, c.path, `{"body":1}`); code != c.status || e.Success || e.Errors[0].Code != c.code {
			t.Errorf("%s: %d %+v", c.name, code, e)
		}
	}

	// Turning queues off answers like Cloudflare's "queue not found".
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", false, "shop", "usr_1"); err != nil {
		t.Fatal(err)
	}
	if code, e := do(prod, "jobs/messages", `{"body":1}`); code != 404 || e.Errors[0].Code != cfcompat.CodeQueueNotFound {
		t.Fatalf("queues off: %d %+v", code, e)
	}
}
