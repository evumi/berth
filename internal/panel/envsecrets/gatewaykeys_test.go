package envsecrets

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// A gateway key opens to what was told once, and no container of the service ever gets it.
func TestGatewayKeyStaysOutOfContainers(t *testing.T) {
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
	k, value, err := NewGatewayKey(ctx, box{}, os, prod.ID, "svc1", "u")
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenGatewayKey(ctx, box{}, *k)
	if err != nil || got.ID+"."+got.Secret != value || len(got.Secret) != 64 {
		t.Fatalf("%+v %v", got, err)
	}
	c := Inject(ctx, st, box{}, nil, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.env": prod.ID, "berth.service": "svc1"}})
	for name, v := range c.GetEnv() {
		if strings.Contains(v, got.Secret) {
			t.Fatalf("the container got it as %s", name)
		}
	}
}
