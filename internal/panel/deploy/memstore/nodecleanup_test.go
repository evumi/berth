package memstore

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestCleanupServingSupersededCountsInHistory(t *testing.T) {
	s := New()
	now := time.Now()
	s.deployments["dep_old"] = &core.Deployment{ID: "dep_old", OrgID: "org_a", ServiceID: "svc_a", EnvironmentID: "env_a", Status: core.DeploySuperseded, Image: "old", CreatedAt: now.Add(-time.Hour)}
	s.deployments["dep_new"] = &core.Deployment{ID: "dep_new", OrgID: "org_a", ServiceID: "svc_a", EnvironmentID: "env_a", Status: core.DeploySuperseded, Image: "new", CreatedAt: now}
	s.instances["ins_a"] = &core.Instance{OrgID: "org_a", DeploymentID: "dep_new", State: core.InstanceDraining}
	got, err := s.System().RetainedImages(context.Background(), 1)
	if err != nil || !slices.Equal(got, []string{"new"}) {
		t.Fatalf("got %v err %v", got, err)
	}
}
