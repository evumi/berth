package deploy

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestPlacementAvoidsFullNodeWithoutWarning(t *testing.T) {
	e := newTestEnv(t, 2)
	e.agents.disk = map[string][2]int{"node1": {100 << 10, 200}, "node2": {100 << 10, 60 << 10}}
	e.service("svc_app", nil)
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	if n := e.instances(d.ID)[0].NodeID; n != "node2" {
		t.Fatalf("placed on %s, want the node with room", n)
	}
	if ev := e.events(d.ID); strings.Contains(ev, "low on disk") {
		t.Fatalf("unexpected warning:\n%s", ev)
	}
}

func TestPlacementWarnsWhenEveryNodeIsLow(t *testing.T) {
	e := newTestEnv(t, 2)
	e.agents.disk = map[string][2]int{"node1": {100 << 10, 200}, "node2": {100 << 10, 300}}
	e.service("svc_app", nil)
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive) // the deployment is not refused
	if ev := e.events(d.ID); !strings.Contains(ev, "low on disk") || !strings.Contains(ev, "no space left on device") {
		t.Fatalf("no disk warning:\n%s", ev)
	}
}

func TestPlacementWarnsForPinnedNode(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_db", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	first := e.queue("svc_db", nil)
	e.wait(first.ID, core.DeployLive)
	home := e.instances(first.ID)[0].NodeID
	other := "node1"
	if home == "node1" {
		other = "node2"
	}
	e.agents.disk = map[string][2]int{home: {100 << 10, 200}, other: {100 << 10, 60 << 10}}
	second := e.queue("svc_db", nil)
	e.wait(second.ID, core.DeployLive)
	if n := e.instances(second.ID)[0].NodeID; n != home {
		t.Fatalf("a volume-pinned service moved to %s", n)
	}
	if ev := e.events(second.ID); !strings.Contains(ev, "low on disk") {
		t.Fatalf("no disk warning:\n%s", ev)
	}
}

func TestRedeployPrefersTheNodeThatRunsTheService(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_app", nil)
	e.agents.mu.Lock()
	e.agents.offline = map[string]bool{"node1": true}
	e.agents.mu.Unlock()
	first := e.queue("svc_app", nil)
	e.wait(first.ID, core.DeployLive)
	if n := e.instances(first.ID)[0].NodeID; n != "node2" {
		t.Fatalf("first deployment on %s", n)
	}
	e.settle()
	e.agents.mu.Lock()
	e.agents.offline = map[string]bool{}
	e.agents.mu.Unlock()
	second := e.queue("svc_app", nil)
	e.wait(second.ID, core.DeployLive)
	if n := e.instances(second.ID)[0].NodeID; n != "node2" {
		t.Fatalf("redeploy moved to %s; node1 only wins the id tie-break", n)
	}
}

func TestPullAndStartPhasesAreOnTheTimeline(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_app", nil)
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	ev := e.events(d.ID)
	last := -1
	for _, want := range []string{"Pulling nginx:1.27", "Pulled nginx:1.27", "Creating the container of instance", "Waiting for instance", "pass its health check"} {
		i := strings.Index(ev, want)
		if i < 0 || i < last {
			t.Fatalf("%q missing or out of order:\n%s", want, ev)
		}
		last = i
	}
}

func TestRecreatePullsBeforeStoppingTheOldInstance(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_app", func(s *core.Service) { s.Strategy = core.StrategyRecreate })
	e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	e.wait(e.queue("svc_app", nil).ID, core.DeployLive)
	pull, stop := -1, -1
	for i, k := range e.agents.kinds() {
		switch k {
		case "pull":
			if pull < 0 {
				pull = i
			}
		case "stop":
			if stop < 0 {
				stop = i
			}
		}
	}
	if pull < 0 || stop < 0 || pull > stop {
		t.Fatalf("pull at %d, stop at %d: the image must be pulled before the old instance stops (%v)", pull, stop, e.agents.kinds())
	}
}

func TestQueuedDeploymentSaysWhatItWaitsFor(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.Concurrency = 1 })
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			<-release
		}
		return nil, nil, false
	})
	e.service("svc_a", nil)
	e.service("svc_b", nil)
	a := e.queue("svc_a", nil)
	for e.dep(a.ID).Status == core.DeployQueued {
		e.o.Kick()
	}
	b := e.queue("svc_b", nil)
	for !strings.Contains(e.events(b.ID), "Waiting") {
		e.o.Kick()
	}
	if ev := e.events(b.ID); !strings.Contains(ev, "1 deployments are running and the panel runs at most 1 at once") {
		t.Fatalf("queued reason lacks the numbers:\n%s", ev)
	}
	close(release)
	e.wait(b.ID, core.DeployLive)
	if n := strings.Count(e.events(b.ID), "Waiting for a free deployment slot"); n != 1 {
		t.Fatalf("reason repeated %d times", n)
	}
}
