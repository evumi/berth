package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

type hookRec struct {
	mu  sync.Mutex
	got map[string][]core.DeployStatus
}

func (h *hookRec) DeploymentStatus(orgID, depID string, st core.DeployStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got[orgID+"/"+depID] = append(h.got[orgID+"/"+depID], st)
}

func (h *hookRec) of(k string) []core.DeployStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]core.DeployStatus(nil), h.got[k]...)
}

func TestPreviewEnvironmentStopAndHook(t *testing.T) {
	e := newTestEnv(t, 1)
	hook := &hookRec{got: map[string][]core.DeployStatus{}}
	e.o.SetStatusHook(hook)
	ctx := context.Background()
	os := e.st.Org(e.org)
	prev := &core.Environment{ID: "env_pr1", ProjectID: e.proj, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, prev); err != nil {
		t.Fatal(err)
	}
	e.service("svc_web", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.Stateful = true
	})
	if err := os.CreateDomain(ctx, &core.Domain{ID: "dom_prev", ServiceID: "svc_web", EnvironmentID: prev.ID, Hostname: "web-pr-1.acme.preview.example.org", Generated: true}); err != nil {
		t.Fatal(err)
	}
	prod := e.queue("svc_web", nil)
	e.wait(prod.ID, core.DeployLive)
	pd := e.queue("svc_web", func(d *core.Deployment) { d.EnvironmentID = prev.ID })
	e.wait(pd.ID, core.DeployLive)
	e.settle()

	// Preview containers get their own volumes and the preview system variables.
	runs := e.agents.cmds("run")
	var prodVol, prevVol string
	for _, r := range runs {
		rc := r.msg.GetRun()
		v := rc.GetVolumes()[0].GetName()
		if rc.GetEnv()["BERTH_ENVIRONMENT"] == "pr-1" {
			prevVol = v
			if rc.GetEnv()["PR_NUMBER"] != "1" || rc.GetEnv()["PREVIEW_URL"] != "https://web-pr-1.acme.preview.example.org" || rc.GetEnv()["BERTH_PUBLIC_URL"] != "https://web-pr-1.acme.preview.example.org" {
				t.Fatalf("preview system variables: %v", rc.GetEnv())
			}
		} else {
			prodVol = v
			// Each environment gets its own address, never the other's.
			if u := rc.GetEnv()["BERTH_PUBLIC_URL"]; u != "https://web.example.org" {
				t.Fatalf("production BERTH_PUBLIC_URL %q", u)
			}
		}
	}
	if prodVol != dockerVolumeName(e.org, "svc_web", e.env, "data") || prevVol == prodVol || prevVol != dockerVolumeName(e.org, "svc_web", "env_pr1", "data") {
		t.Fatalf("volumes: production %q, preview %q", prodVol, prevVol)
	}
	if st := hook.of(e.org + "/" + pd.ID); len(st) == 0 || st[len(st)-1] != core.DeployLive {
		t.Fatalf("status hook got %v", st)
	}

	// Another org cannot stop it.
	if err := e.o.StopEnvironment(ctx, "org_other", prev.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org stop: %v", err)
	}
	// Asleep: the instances go, the deployment row stays live, the hostname goes to the panel.
	prev.Status = core.EnvSleeping
	if err := os.UpdateEnvironment(ctx, prev); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	if err := e.o.StopEnvironment(ctx, e.org, prev.ID); err != nil {
		t.Fatal(err)
	}
	for _, i := range e.instances(pd.ID) {
		if i.State != core.InstanceStopped {
			t.Fatalf("preview instance %+v", i)
		}
	}
	for _, i := range e.instances(prod.ID) {
		if i.State != core.InstanceHealthy {
			t.Fatalf("production instance touched: %+v", i)
		}
	}
	if e.dep(pd.ID).Status != core.DeployLive {
		t.Fatal("deployment row changed")
	}
	y := string(e.agents.cmds("routes")[0].msg.GetRoutes().TraefikYaml)
	if !strings.Contains(y, "wake-dom_prev") || !strings.Contains(y, "web-pr-1.acme.preview.example.org") {
		t.Fatalf("no wake route for the sleeping preview:\n%s", y)
	}
}
