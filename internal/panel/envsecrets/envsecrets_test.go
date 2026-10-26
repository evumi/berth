package envsecrets

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

type box struct{}

func (box) SealOrgSecret(_ context.Context, org, purpose, id string, v []byte) ([]byte, []byte, error) {
	return append([]byte(org+"|"+purpose+"|"+id+"|"), v...), []byte("n"), nil
}

func (box) OpenOrgSecret(_ context.Context, org, purpose, id string, c, _ []byte) ([]byte, error) {
	p := org + "|" + purpose + "|" + id + "|"
	if !strings.HasPrefix(string(c), p) {
		return nil, errors.New("wrong aad")
	}
	return c[len(p):], nil
}

// One signing secret per environment for cron, queues and alarms; CRON_SECRET only with cron.
func TestInject(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	prod, err := os.CreateProject(ctx, &core.Project{ID: "prj1", Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc1", ProjectID: "prj1", Slug: "web", Name: "web", Port: 80}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	run := &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.env": prod.ID, "berth.service": "svc1"}}
	if c := Inject(ctx, st, box{}, nil, run); c != nil {
		t.Fatalf("nothing on: %+v", c)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.SetProjectCapability(ctx, "prj1", "queues", true, "", time.Time{}))
	c := Inject(ctx, st, box{}, nil, run)
	sig := c.GetEnv()[store.SecretSigning]
	if len(sig) != 64 || c.GetEnv()[store.SecretCron] != "" || c.GetRedact()[0] != sig {
		t.Fatalf("queues on: %+v", c)
	}
	must(os.SetProjectCapability(ctx, "prj1", "cron", true, "", time.Time{}))
	c = Inject(ctx, st, box{}, nil, run)
	if c.GetEnv()[store.SecretSigning] != sig || len(c.GetEnv()[store.SecretCron]) != 64 {
		t.Fatalf("cron on: %+v", c)
	}
	own := &agentpb.RunContainer{Labels: run.Labels, Env: map[string]string{store.SecretCron: "mine"}}
	if c := Inject(ctx, st, box{}, nil, own); c.GetEnv()[store.SecretCron] != "mine" {
		t.Fatal("the service's own CRON_SECRET was replaced")
	}
	k, err := Key(ctx, box{}, os, prod.ID, store.SecretQueueKey)
	if err != nil || len(k) != 32 {
		t.Fatalf("key %x %v", k, err)
	}
	if k2, _ := Key(ctx, box{}, os, prod.ID, store.SecretQueueKey); string(k2) != string(k) {
		t.Fatal("key changed")
	}
	if _, err := Get(ctx, box{}, st.Org("org2"), prod.ID, store.SecretSigning); err == nil {
		t.Fatal("another org read the secret")
	}
}
