package dbcontrol

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// A ProxySQL created with one member and restarted after two more joined and member 1 became the
// primary: the monitor does not look at an OFFLINE_HARD server, so there is no writer until the
// panel learns which members are parked and resumes them.
func TestProxySQLMembersParkedByARestart(t *testing.T) {
	p := newProxySQLSim(t, 5, 1)
	ro := map[string]bool{"db--m0": true, "db--m1": false, "db--m2": true}
	p.monitor(ro)
	p.want(10, "")
	position := ""
	parked := func() string {
		t.Helper()
		o, err := plan(&agentpb.DatabaseControl{Kind: "mysql", Op: "proxy_members", Position: position, Target: "db--m1", Members: []string{"db--m0", "db--m1", "db--m2"}}, env)
		if err != nil {
			t.Fatal(err)
		}
		out, err := p.exec(context.Background(), o.steps[0])
		if err != nil {
			t.Fatal(err)
		}
		res, err := o.parse(out)
		if err != nil {
			t.Fatal(err)
		}
		if res.GetReady() != (res.GetPosition() == "") {
			t.Fatalf("inconsistent answer %+v", res)
		}
		return res.GetPosition()
	}
	if got := parked(); got != "db--m1,db--m2" {
		t.Fatalf("parked %q", got)
	}
	p.do("proxy_resume", "db--m1")
	p.monitor(ro)
	p.want(10, "m1 ONLINE")
	p.rt[simKey{10, "db--m1"}].used = 1
	p.do("proxy_resume", "db--m2")
	p.want(10, "m1 ONLINE")
	if p.broken != 0 {
		t.Fatal("resuming a replica broke the writer's connections")
	}
	if got := parked(); got != "" {
		t.Fatalf("parked %q after the resume", got)
	}
	// A pause is a switchover's, not a restart's: it is not reported.
	p.do("proxy_pause", "db--m1")
	p.monitor(ro)
	if got := parked(); got != "" {
		t.Fatalf("a paused member was reported as parked: %q", got)
	}
	// Unless the panel asks for it, which knows that no switchover is going on.
	position = "paused"
	if got := parked(); got != "db--m1" {
		t.Fatalf("parked or paused: %q", got)
	}
	p.do("proxy_resume", "db--m1")
	p.monitor(ro)
	if got := parked(); got != "" {
		t.Fatalf("parked or paused after the resume: %q", got)
	}
}
