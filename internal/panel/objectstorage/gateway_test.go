package objectstorage

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type recordPusher struct {
	mu   sync.Mutex
	envs []string
}

func (p *recordPusher) EnvChanged(org, env string) {
	p.mu.Lock()
	p.envs = append(p.envs, org+"/"+env)
	p.mu.Unlock()
}

func (p *recordPusher) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.envs)
}

type captureAgents struct {
	mu   sync.Mutex
	runs map[string]*agentpb.RunContainer // node -> the container it was sent
}

func (c *captureAgents) Send(_ context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs == nil {
		c.runs = map[string]*agentpb.RunContainer{}
	}
	if r := cmd.GetRun(); r != nil {
		c.runs[node] = r
	}
	if j := cmd.GetRunJob(); j != nil {
		c.runs[node+"/job"] = j.GetContainer()
	}
	return &agentpb.CommandResult{Ok: true}, nil
}
func (c *captureAgents) Subscribe(string) (<-chan *agentpb.LogChunk, func()) { return nil, func() {} }
func (c *captureAgents) Connected(string) bool                               { return true }

func TestEnvStorageMembersAndInternalEndpoint(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	push := &recordPusher{}
	f.m.Push = push
	f.m.S3Gateway = func(node string) bool { return node == "node1" }
	v := f.live(t)
	os := f.st.Org("org1")
	must(t, f.st.System().SetNodeRegion(ctx, "node1", "nrt"))
	app := &core.Service{ID: "app", ProjectID: "project", Name: "App", Source: core.Source{Type: core.SourceImage, Image: "whoami"}}
	must(t, os.CreateService(ctx, app))
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)

	// No binding: no gateway for the environment.
	if ms, bound, err := f.m.EnvStorageMembers(ctx, "org1", "project", f.prod.ID); err != nil || bound || len(ms) != 0 {
		t.Fatalf("unbound: %v %v %v", ms, bound, err)
	}
	binding, err := f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: "app", Bucket: b.ID, Permission: "write"}, "user")
	must(t, err)
	if !slices.Contains(push.got(), "org1/"+f.prod.ID) {
		t.Fatalf("binding did not push the environment: %v", push.got())
	}
	ms, bound, err := f.m.EnvStorageMembers(ctx, "org1", "project", f.prod.ID)
	if err != nil || !bound || len(ms) != 1 || ms[0].GetAddr() != "100.64.0.1:31900" || ms[0].GetNodeId() != "node1" || ms[0].GetRegion() != "nrt" {
		t.Fatalf("members: %v %v %v", ms, bound, err)
	}
	// Only environments with their own binding: the preview has none.
	if _, bound, err := f.m.EnvStorageMembers(ctx, "org1", "project", f.preview.ID); err != nil || bound {
		t.Fatalf("preview: %v %v", bound, err)
	}
	// Rule 2: another organization's (or project's) IDs are simply not found.
	if _, _, err := f.m.EnvStorageMembers(ctx, "other-org", "project", f.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org: %v", err)
	}
	if _, _, err := f.m.EnvStorageMembers(ctx, "org1", "other", f.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-project: %v", err)
	}
	// A member that is not healthy, or whose node is offline, is not listed; the gateway waits.
	insts, err := os.ServiceInstances(ctx, v.ServiceID, f.prod.ID)
	must(t, err)
	inst := insts[0]
	inst.State = core.InstanceFailed
	must(t, os.UpdateInstance(ctx, &inst))
	if ms, bound, _ := f.m.EnvStorageMembers(ctx, "org1", "project", f.prod.ID); !bound || len(ms) != 0 {
		t.Fatalf("an unhealthy member is listed: %v", ms)
	}
	inst.State = core.InstanceHealthy
	must(t, os.UpdateInstance(ctx, &inst))
	must(t, f.st.System().UpsertNode(ctx, &core.Node{ID: "node1", BackendIP: "100.64.0.1", Worker: true, Status: core.NodeOffline}))
	if ms, _, _ := f.m.EnvStorageMembers(ctx, "org1", "project", f.prod.ID); len(ms) != 0 {
		t.Fatalf("a member on an offline node is listed: %v", ms)
	}
	must(t, f.st.System().UpsertNode(ctx, &core.Node{ID: "node1", BackendIP: "100.64.0.1", Worker: true, Status: core.NodeOnline}))
	// A spoofed backend address (not the node's own) is never forwarded to.
	inst.BackendAddr = "10.9.9.9:31900"
	must(t, os.UpdateInstance(ctx, &inst))
	if ms, _, _ := f.m.EnvStorageMembers(ctx, "org1", "project", f.prod.ID); len(ms) != 0 {
		t.Fatalf("a foreign address is listed: %v", ms)
	}
	inst.BackendAddr = "100.64.0.1:31900"
	must(t, os.UpdateInstance(ctx, &inst))

	// The variable: only on nodes whose agent runs the gateway; the public endpoint is untouched.
	inner := &captureAgents{}
	agents := Agents{Inner: inner, Manager: f.m}
	run := func(node string) *agentpb.RunContainer {
		t.Helper()
		msg := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
			Labels: map[string]string{"berth.org": "org1", "berth.service": "app", "berth.env": f.prod.ID, "berth.project": "project"},
			Env:    map[string]string{"BERTH_S3_BINDING_ID": binding.ID}}}}
		if _, err := agents.Send(ctx, node, msg); err != nil {
			t.Fatal(err)
		}
		return inner.runs[node]
	}
	withGW, without := run("node1"), run("node2")
	if got := withGW.Env["BERTH_S3_INTERNAL_ENDPOINT"]; got != "http://s3.berth.invalid:7305" {
		t.Fatalf("internal endpoint %q", got)
	}
	if withGW.Env["BERTH_S3_ENDPOINT"] != "https://s3-shop-production.acme.example.com" {
		t.Fatalf("public endpoint changed: %q", withGW.Env["BERTH_S3_ENDPOINT"])
	}
	if _, ok := without.Env["BERTH_S3_INTERNAL_ENDPOINT"]; ok || without.Env["BERTH_S3_ENDPOINT"] == "" {
		t.Fatalf("an agent without the gateway got the internal endpoint: %v", without.Env)
	}
	// The storage service itself never gets it.
	src := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
		Labels: map[string]string{"berth.org": "org1", "berth.service": v.ServiceID, "berth.env": f.prod.ID, "berth.project": "project"}}}}
	if _, err := agents.Send(ctx, "node1", src); err != nil {
		t.Fatal(err)
	}
	if _, ok := inner.runs["node1"].Env["BERTH_S3_INTERNAL_ENDPOINT"]; ok {
		t.Fatal("the storage source got the internal endpoint")
	}

	// Unbinding pushes again (the environment loses its gateway).
	before := len(push.got())
	must(t, f.m.Unbind(ctx, "org1", "project", "", binding.ID))
	if len(push.got()) != before+1 {
		t.Fatalf("unbind did not push: %v", push.got())
	}
}

// A standby holds its own key for every binding and lags its primary, so it is never a member
// an application's requests are forwarded to; a cluster's replicated keys will list its members
// here.
func TestMemberServicesAreThePrimaryOnly(t *testing.T) {
	d := &document{ServiceID: "primary", Standbys: []standbyRecord{{ServiceID: "standby1"}, {ServiceID: "standby2"}}}
	if got := d.memberServiceIDs(); !slices.Equal(got, []string{"primary"}) {
		t.Fatalf("members %v", got)
	}
	if got := (&document{}).memberServiceIDs(); len(got) != 0 {
		t.Fatalf("members of nothing: %v", got)
	}
}

// A cluster's keys are replicated, so the gateway forwards to the head and every joined member;
// a member still joining (or never joined) holds no keys and is left out.
func TestMemberServicesIncludeJoinedClusterMembers(t *testing.T) {
	d := &document{ServiceID: "svc_head", Cluster: &clusterRecord{Members: []memberRecord{
		{ServiceID: "svc_head", Joined: true}, {ServiceID: "svc_m2", Joined: true}, {ServiceID: "svc_m3"},
	}}}
	if got := d.memberServiceIDs(); len(got) != 2 || got[0] != "svc_head" || got[1] != "svc_m2" {
		t.Fatalf("members %v", got)
	}
}
