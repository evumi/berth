package envsecrets

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// A container gets its own environment's newest key, without any capability being on, and the
// key is redacted from its logs.
func TestInjectEventKey(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	prod, err := os.CreateProject(ctx, &core.Project{ID: "prj1", Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateEnvironment(ctx, &core.Environment{ID: "env_pr", ProjectID: "prj1", Kind: core.EnvPreview, Name: "pr-1"}); err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc1", ProjectID: "prj1", Slug: "web", Name: "web", Port: 80}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	inject := func(env string) *agentpb.RunContainer {
		return Inject(ctx, st, box{}, nil, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.env": env, "berth.service": "svc1"}})
	}
	if _, _, err := NewEventKey(ctx, box{}, os, prod.ID, "u"); err != nil {
		t.Fatal(err)
	}
	k, value, err := NewEventKey(ctx, box{}, os, prod.ID, "u")
	if err != nil {
		t.Fatal(err)
	}
	c := inject(prod.ID)
	_, secret, _ := strings.Cut(value, ".")
	if c.GetEnv()[core.WAFEventsKeyVar] != value || c.GetEnv()[store.SecretSigning] != "" || !slices.Contains(c.GetRedact(), secret) || !slices.Contains(c.GetRedact(), value) {
		t.Fatalf("%+v", c)
	}
	if c := inject("env_pr"); c != nil {
		t.Fatalf("the preview got production's key: %+v", c.GetEnv())
	}
	got, err := OpenEventKey(ctx, box{}, *k)
	if err != nil || got.ID+"."+got.Secret != value || len(got.Secret) != 64 {
		t.Fatalf("%+v %v", got, err)
	}
}
