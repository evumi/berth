package apitokens

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

func TestSecretFormat(t *testing.T) {
	s, h, p := New()
	if !strings.HasPrefix(s, SecretPrefix) || len(s) != secretLen || !WellFormed(s) || p != s[:PrefixLen] || string(h) != string(Hash(s)) {
		t.Fatalf("%q %q", s, p)
	}
	if s2, _, _ := New(); s2 == s {
		t.Fatal("not random")
	}
	for _, bad := range []string{"", "bat_", s[:len(s)-1], s + "x", "bct_" + s[4:], strings.Replace(s, s[10:11], "!", 1)} {
		if WellFormed(bad) {
			t.Errorf("%q is well formed", bad)
		}
	}
}

// fakeQueues records what the resolver asked for.
type fakeQueues struct{ org, project, env, name string }

func (f *fakeQueues) CFQueue(_ context.Context, org, project, env, name string) (*cfcompat.Queue, error) {
	f.org, f.project, f.env, f.name = org, project, env, name
	return &cfcompat.Queue{Def: queues.Def{Env: env, Name: name}}, nil
}

const prj = "prj_aaaaaaaaaaaaaaaaaaaa"

func fixture(t *testing.T) (*memstore.Store, *core.Environment) {
	t.Helper()
	st := memstore.New()
	env, err := st.Org("org1").CreateProject(context.Background(), &core.Project{ID: prj, Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	return st, env
}

func token(t *testing.T, st store.Store, env string, perms []string, mut func(*store.APIToken)) (string, *store.APIToken) {
	t.Helper()
	s, h, p := New()
	tok := &store.APIToken{ProjectID: prj, EnvironmentID: env, Name: "t", Permissions: perms, Prefix: p, Hash: h}
	if mut != nil {
		mut(tok)
	}
	if err := st.Org("org1").CreateAPIToken(context.Background(), tok, 0); err != nil {
		t.Fatal(err)
	}
	return s, tok
}

func TestResolve(t *testing.T) {
	st, env := fixture(t)
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fq := &fakeQueues{}
	r := &Resolver{Store: st, Queues: fq, Now: clock}
	Handler(r) // fills the limiters
	both := []string{"queues:consume", "queues:send"}
	good, gt := token(t, st, env.ID, both, nil)
	send, _ := token(t, st, env.ID, []string{"queues:send"}, nil)
	expired, _ := token(t, st, env.ID, both, func(x *store.APIToken) { x.ExpiresAt = now.Add(-time.Second) })
	later, _ := token(t, st, env.ID, both, func(x *store.APIToken) { x.ExpiresAt = now.Add(time.Hour) })

	resolve := func(tok, acct string, perm cfcompat.Perm) error {
		hr := httptest.NewRequest("POST", "/client/v4/accounts/"+acct+"/queues/jobs/messages", nil)
		if tok != "" {
			hr.Header.Set("Authorization", "Bearer "+tok)
		}
		_, err := r.Resolve(hr, acct, "jobs", perm)
		return err
	}
	if err := resolve(good, prj, cfcompat.PermConsume); err != nil || fq.org != "org1" || fq.project != prj || fq.env != env.ID || fq.name != "jobs" {
		t.Fatalf("good: %v %+v", err, fq)
	}
	if err := resolve(good, "any-cloudflare-account", cfcompat.PermSend); err != nil {
		t.Fatalf("any account id: %v", err)
	}
	if err := resolve(later, prj, cfcompat.PermSend); err != nil {
		t.Fatalf("not expired yet: %v", err)
	}
	for _, c := range []struct {
		name, tok, acct string
		perm            cfcompat.Perm
		want            int
	}{
		{"no token", "", prj, cfcompat.PermSend, cfcompat.CodeAuth},
		{"malformed", "hello", prj, cfcompat.PermSend, cfcompat.CodeAuth},
		{"unknown", "bat_" + strings.Repeat("x", 43), prj, cfcompat.PermSend, cfcompat.CodeAuth},
		{"expired", expired, prj, cfcompat.PermSend, cfcompat.CodeAuth},
		{"no permission", send, prj, cfcompat.PermConsume, cfcompat.CodeUnauthorized},
		{"another project", good, "prj_bbbbbbbbbbbbbbbbbbbb", cfcompat.PermSend, cfcompat.CodeNoRoute},
	} {
		var ce *cfcompat.Error
		if err := resolve(c.tok, c.acct, c.perm); !errors.As(err, &ce) || ce.Code != c.want {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	// last_used_at: stored on first use, then at most once a minute.
	got, _ := st.Org("org1").APIToken(context.Background(), gt.ID)
	if !got.LastUsedAt.Equal(now) {
		t.Fatalf("last used %v", got.LastUsedAt)
	}
	now = now.Add(30 * time.Second)
	_ = resolve(good, prj, cfcompat.PermSend)
	if got, _ := st.Org("org1").APIToken(context.Background(), gt.ID); !got.LastUsedAt.Equal(now.Add(-30 * time.Second)) {
		t.Fatalf("touched again within a minute: %v", got.LastUsedAt)
	}
	now = now.Add(31 * time.Second)
	_ = resolve(good, prj, cfcompat.PermSend)
	if got, _ := st.Org("org1").APIToken(context.Background(), gt.ID); !got.LastUsedAt.Equal(now) {
		t.Fatalf("not touched after a minute: %v", got.LastUsedAt)
	}

	// Revoking takes effect on the next request.
	if err := st.Org("org1").RevokeAPIToken(context.Background(), gt.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := resolve(good, prj, cfcompat.PermSend); !errors.Is(err, cfcompat.ErrBadToken) {
		t.Fatalf("revoked: %v", err)
	}
}

func TestRateLimits(t *testing.T) {
	st, env := fixture(t)
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	r := &Resolver{Store: st, Queues: &fakeQueues{}, Now: clock,
		Limiter: &configdoc.Limiter{Rate: 1, Burst: 3, Now: clock}, Failed: &configdoc.Limiter{Rate: 1, Burst: 2, Now: clock}}
	a, _ := token(t, st, env.ID, []string{"queues:send"}, nil)
	b, _ := token(t, st, env.ID, []string{"queues:send"}, nil)
	resolve := func(tok, remote string) error {
		hr := httptest.NewRequest("POST", "/client/v4/accounts/x/queues/jobs/messages", nil)
		hr.RemoteAddr = remote
		hr.Header.Set("Authorization", "Bearer "+tok)
		_, err := r.Resolve(hr, "x", "jobs", cfcompat.PermSend)
		return err
	}
	for i := 0; i < 3; i++ {
		if err := resolve(a, "10.0.0.1:1"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if err := resolve(a, "10.0.0.1:1"); !errors.Is(err, cfcompat.ErrRateLimited) {
		t.Fatalf("per token: %v", err)
	}
	if err := resolve(b, "10.0.0.1:1"); err != nil {
		t.Fatalf("another token has its own bucket: %v", err)
	}
	// Bad tokens spend the client's failure budget, then get 429; other clients are not affected.
	bad := "bat_" + strings.Repeat("y", 43)
	for i := 0; i < 2; i++ {
		if err := resolve(bad, "10.0.0.9:5"); !errors.Is(err, cfcompat.ErrBadToken) {
			t.Fatalf("bad %d: %v", i, err)
		}
	}
	if err := resolve(bad, "10.0.0.9:5"); !errors.Is(err, cfcompat.ErrRateLimited) {
		t.Fatalf("failure budget: %v", err)
	}
	if err := resolve(bad, "10.0.0.8:5"); !errors.Is(err, cfcompat.ErrBadToken) {
		t.Fatalf("another client: %v", err)
	}
	now = now.Add(2 * time.Second)
	if err := resolve(a, "10.0.0.9:5"); err != nil {
		t.Fatalf("refilled: %v", err)
	}
}
