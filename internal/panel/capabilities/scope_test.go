package capabilities

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestCapabilityCacheRequiresMatchingProjectAndOrganization(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, cap := range []string{core.CapabilityKV, core.CapabilityQueues} {
		if _, _, err := f.m.Set(ctx, "org1", "prj1", cap, true, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ org, project, env string }{
		{"org1", "another-project", f.prod.ID},
		{"org2", "prj1", f.prod.ID},
		{"org1", "prj1", f.other.ID},
	} {
		if got, err := f.m.EnvKV(ctx, tc.org, tc.project, tc.env); got != nil || !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("KV accepted mismatched scope: got data=%v err=%v", got != nil, err)
		}
		if got, err := f.m.EnvQueues(ctx, tc.org, tc.project, tc.env); got != nil || !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("queues accepted mismatched scope: got data=%v err=%v", got != nil, err)
		}
	}
}

func TestRunCapabilitiesRequireServiceEnvironmentProject(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	other, err := os.CreateProject(ctx, &core.Project{ID: "same-org-other", Name: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", core.CapabilityKV, true, "", ""); err != nil {
		t.Fatal(err)
	}
	pv, err := os.ProjectValkey(ctx, "prj1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "app", ProjectID: "prj1", Slug: "app", Name: "app"}); err != nil {
		t.Fatal(err)
	}
	for _, svcID := range []string{"app", pv.ServiceID} {
		for _, tc := range []struct{ org, project, env string }{
			{"org1", "same-org-other", other.ID},
			{"org1", "same-org-other", f.prod.ID},
			{"org1", "prj1", f.other.ID},
			{"org2", "prj1", f.prod.ID},
		} {
			run := &agentpb.RunContainer{Labels: map[string]string{
				"berth.org": tc.org, "berth.project": tc.project, "berth.env": tc.env, "berth.service": svcID,
			}}
			if got := f.m.prepareRun(ctx, run); got != nil {
				t.Fatal("mismatched service/environment received capabilities or platform label")
			}
		}
	}
}
