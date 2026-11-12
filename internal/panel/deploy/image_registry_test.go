package deploy

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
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

// A database on a custom image pulls it with the org's registry credential exactly like an
// image service, and its members mount only their named data volumes.
func TestCustomDatabaseImagePullsWithRegistryCredential(t *testing.T) {
	e := newSQLiteEnv(t)
	os := e.st.Org(e.org)
	cred := &core.RegistryCredential{ID: "rcr_db", Name: "pull", Server: "ghcr.io", Username: "bot"}
	box := e.secrets.(*secrets.Box)
	cipher, nonce, err := box.SealOrgSecret(t.Context(), e.org, "registry-credential", cred.ID, []byte("db-pull-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.CreateRegistryCredential(t.Context(), cred, store.SealedSecret{Cipher: cipher, Nonce: nonce}); err != nil {
		t.Fatal(err)
	}
	e.service("svc_kvdb", func(s *core.Service) {
		s.Port, s.Public, s.Stateful = 6379, false, true
		s.Replicas, s.Strategy = 1, core.StrategyRolling
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", DatabaseVersion: "valkey-9", DatabaseCustomImage: true,
			Image: "ghcr.io/acme/valkey:9-custom", RegistryCredentialID: cred.ID}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data", SizeGB: 5}}
	})
	e.wait(e.queue("svc_kvdb", nil).ID, core.DeployLive)
	e.settle()
	pulled := false
	for _, p := range e.agents.cmds("pull") {
		pull := p.msg.GetPull()
		if pull.GetImage() == "ghcr.io/acme/valkey:9-custom" {
			pulled = true
			if pull.GetAuth().GetPassword() != "db-pull-secret" {
				t.Fatal("custom image pulled without its credential")
			}
		} else if pull.GetAuth().GetPassword() != "" {
			t.Fatalf("credential sent with %s", pull.GetImage()) // proxies come from their own registry
		}
	}
	if !pulled {
		t.Fatal("custom image not pulled")
	}
	var members int
	for _, c := range e.agents.cmds("run") {
		run := c.msg.GetRun()
		if run.GetImage() != "ghcr.io/acme/valkey:9-custom" {
			if run.GetRegistryAuth().GetPassword() != "" {
				t.Fatalf("credential sent with %s", run.GetImage())
			}
			continue // the HAProxy proxy runs Berth's pinned image
		}
		members++
		if run.GetRegistryAuth().GetPassword() != "db-pull-secret" {
			t.Fatal("member missed the credential")
		}
		if strings.Join(run.GetCommand(), " ") != strings.Join(databases.MemberCommandFor(&core.Service{Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", DatabaseVersion: "valkey-9"}}), " ") {
			t.Fatalf("member command %v", run.GetCommand())
		}
		if vs := run.GetVolumes(); len(vs) != 1 || vs[0].GetMountPath() != "/data" || !strings.HasPrefix(vs[0].GetName(), "berth-") || !strings.HasSuffix(vs[0].GetName(), "-data") {
			t.Fatalf("volumes %v", vs)
		}
		for k, v := range run.GetEnv() {
			if strings.Contains(v, "db-pull-secret") {
				t.Fatalf("pull secret in env %s", k)
			}
		}
	}
	if members != 1 {
		t.Fatalf("%d members", members)
	}
}

// A credential saved for a single-label host ("acme", from before the API refused one) never
// travels with "acme/app": Docker pulls that from Docker Hub's acme namespace.
func TestSingleLabelRegistryCredentialIsNotSentToDockerHub(t *testing.T) {
	e := newSQLiteEnv(t)
	os := e.st.Org(e.org)
	cred := &core.RegistryCredential{ID: "rcr_acme", Name: "pull", Server: "acme", Username: "bot"}
	box := e.secrets.(*secrets.Box)
	cipher, nonce, err := box.SealOrgSecret(t.Context(), e.org, "registry-credential", cred.ID, []byte("acme-pull-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.CreateRegistryCredential(t.Context(), cred, store.SealedSecret{Cipher: cipher, Nonce: nonce}); err != nil {
		t.Fatal(err)
	}
	e.service("svc_hub", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceImage, Image: "acme/app:1", RegistryCredentialID: cred.ID}
	})
	e.wait(e.queue("svc_hub", nil).ID, core.DeployFailed)
	e.settle()
	for _, c := range append(e.agents.cmds("pull"), e.agents.cmds("run")...) {
		if c.msg.GetPull().GetAuth() != nil || c.msg.GetRun().GetRegistryAuth() != nil {
			t.Fatal("credential sent with a Docker Hub image")
		}
	}
}
