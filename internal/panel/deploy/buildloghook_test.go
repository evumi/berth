package deploy

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

type buildLogCapture struct{ got []string }

func (c *buildLogCapture) PublishBuild(orgID, depID string, data []byte) {
	c.got = append(c.got, orgID+"/"+depID+":"+string(data))
}

func TestBuildLogHookSeesStoredChunksOnly(t *testing.T) {
	o := &Orchestrator{hub: newHub()}
	c := &buildLogCapture{}
	o.SetBuildLogHook(c)
	o.hub.publish("org_a", "dep_1", core.DeployUpdate{BuildLog: []byte("step 1\n")})
	o.hub.publish("org_a", "dep_1", core.DeployUpdate{Status: core.DeployLive})
	if len(c.got) != 1 || c.got[0] != "org_a/dep_1:step 1\n" {
		t.Fatalf("hook got %q", c.got)
	}
	o.SetBuildLogHook(nil)
	o.hub.publish("org_a", "dep_1", core.DeployUpdate{BuildLog: []byte("x")})
	if len(c.got) != 1 {
		t.Fatal("removed hook still called")
	}
}
