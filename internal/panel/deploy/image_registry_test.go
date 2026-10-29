package deploy

import (
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"testing"
)

func TestPrivateImagePullAndRollback(t *testing.T) {
	e := newSQLiteEnv(t)
	os := e.st.Org(e.org)
	cred := &core.RegistryCredential{ID: "rcr_private", Name: "pull", Server: "ghcr.io", Username: "bot"}
	box := e.secrets.(*secrets.Box)
	cipher, nonce, err := box.SealOrgSecret(t.Context(), e.org, "registry-credential", cred.ID, []byte("private-pull-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.CreateRegistryCredential(t.Context(), cred, store.SealedSecret{Cipher: cipher, Nonce: nonce}); err != nil {
		t.Fatal(err)
	}
	e.service("svc_private", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceImage, Image: "ghcr.io/acme/private:v1", RegistryCredentialID: cred.ID}
	})
	d := e.queue("svc_private", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	for _, p := range e.agents.cmds("pull") {
		if a := p.msg.GetPull().GetAuth(); a == nil || a.Password != "private-pull-secret" {
			t.Fatal("private pull missed credential")
		}
		if p.msg.GetPull().GetAuth().Server != "" {
			t.Fatal("external registry must not request panel CA trust")
		}
	}
	for _, p := range e.agents.cmds("run") {
		if a := p.msg.GetRun().GetRegistryAuth(); a == nil || a.Password != "private-pull-secret" {
			t.Fatal("container missed credential")
		}
	}
	e.agents.reset()
	svc, err := os.Service(t.Context(), "svc_private")
	if err != nil {
		t.Fatal(err)
	}
	svc.Source.Image = "different.example/acme/private:v2"
	if err = os.UpdateService(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	e.wait(e.queue("svc_private", nil).ID, core.DeployFailed)
	e.settle()
	if len(e.agents.cmds("pull")) != 0 {
		t.Fatal("sent credential to wrong host")
	}
	e.wait(e.queue("svc_private", func(r *core.Deployment) { r.RollbackOf = d.ID }).ID, core.DeployLive)
}
