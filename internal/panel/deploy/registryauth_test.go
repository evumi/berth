package deploy

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The panel registry has one credential for every org, so it may only travel with images the
// service built itself; an image name a tenant typed never gets it.
func TestRegistryAuthOnlyForOwnBuilds(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	e.reg = &fakeRegistry{ready: true}
	e.start()

	authSent := func() bool {
		for _, p := range e.agents.cmds("pull") {
			if p.msg.GetPull().GetAuth() != nil {
				return true
			}
		}
		for _, r := range e.agents.cmds("run") {
			if r.msg.GetRun().GetRegistryAuth() != nil {
				return true
			}
		}
		return false
	}

	// A git service builds and pushes; the run and a later rollback get credentials.
	e.service("svc_app", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/app.git", Branch: "main"}
	})
	built := e.queue("svc_app", nil)
	e.wait(built.ID, core.DeployLive)
	if !authSent() {
		t.Fatal("own build pulled without credentials")
	}
	e.settle()
	e.agents.reset()
	rb := e.queue("svc_app", func(d *core.Deployment) { d.RollbackOf = built.ID })
	e.wait(rb.ID, core.DeployLive)
	if !authSent() {
		t.Fatal("rollback to an own build pulled without credentials")
	}

	for _, img := range []string{
		"100.64.0.1:5000/org2/svc_victim:dep_xyz",              // another org
		"100.64.0.1:5000/org1/svc_app:" + built.ID,             // another service's build, same org
		"100.64.0.1:5000/org1/svc_img:dep_doesnotexist",        // own namespace, never built
		"100.64.0.1:5000/org1/svc_img:" + strings.ToUpper("x"), // junk tag
	} {
		e.settle()
		e.agents.reset()
		id := "svc_img"
		if _, err := e.st.Org(e.org).Service(t.Context(), id); err != nil {
			e.service(id, nil)
		}
		svc, _ := e.st.Org(e.org).Service(t.Context(), id)
		svc.Source.Image = img
		_ = e.st.Org(e.org).UpdateService(t.Context(), svc)
		d := e.queue(id, nil)
		e.wait(d.ID, core.DeployLive)
		if authSent() {
			t.Fatalf("registry credentials sent for user image %s", img)
		}
	}

	// The local-build prefix is reserved: another service's local image cannot be run.
	e.settle()
	e.service("svc_local", func(s *core.Service) { s.Source.Image = "berth/svc_app:" + built.ID })
	f := e.wait(e.queue("svc_local", nil).ID, core.DeployFailed)
	if !strings.Contains(f.Error, "reserved") {
		t.Fatalf("error = %q", f.Error)
	}
}
