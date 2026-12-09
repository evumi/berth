package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// fileSecrets decrypts nothing: the store holds the plain content in Ciphertext.
type fileSecrets struct{ fakeSecrets }

func (fileSecrets) ResolveServiceFiles(ctx context.Context, os store.OrgStore, envID, serviceID string) ([]core.ServiceFileContent, error) {
	files, err := os.ServiceFiles(ctx, envID, serviceID)
	if err != nil {
		return nil, err
	}
	var out []core.ServiceFileContent
	for _, f := range files {
		out = append(out, core.ServiceFileContent{File: f, Content: f.Ciphertext})
	}
	return out, nil
}

func addFile(t *testing.T, e *tenv, svc, path, content string) {
	t.Helper()
	f := &core.ServiceFile{EnvironmentID: e.env, ServiceID: svc, Path: path, Mode: 0o444, UID: 65534, Size: len(content),
		Ciphertext: []byte(content), Nonce: []byte("n")}
	if err := e.st.Org(e.org).SetServiceFile(context.Background(), f); err != nil {
		t.Fatal(err)
	}
}

// A service's files and entrypoint reach the agent in its start command; a service without
// either sends neither, so old agents see the old command.
func TestStartCommandCarriesConfigFilesAndEntrypoint(t *testing.T) {
	e := newTestEnv(t, 1)
	e.secrets = fileSecrets{}
	e.stop()
	e.start()
	defer e.stop()
	plain := e.service("svc_plain", nil)
	d := e.queue(plain.ID, nil)
	e.wait(d.ID, core.DeployLive)
	for _, s := range e.agents.cmds("run") {
		if r := s.msg.GetRun(); len(r.GetConfigFiles()) != 0 || len(r.GetEntrypoint()) != 0 {
			t.Fatalf("plain service sends files %v entrypoint %v", r.GetConfigFiles(), r.GetEntrypoint())
		}
	}
	e.agents.reset()

	svc := e.service("svc_gatus", func(s *core.Service) {
		s.Entrypoint = []string{"/gatus"}
		s.Command = []string{"--config", "/config/config.yaml"}
	})
	addFile(t, e, svc.ID, "/config/config.yaml", "endpoints: []\n")
	d = e.queue(svc.ID, nil)
	e.wait(d.ID, core.DeployLive)
	var got bool
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		if !strings.Contains(r.GetName(), "gatus") {
			continue
		}
		got = true
		if len(r.GetConfigFiles()) != 1 || r.GetConfigFiles()[0].GetPath() != "/config/config.yaml" || string(r.GetConfigFiles()[0].GetContent()) != "endpoints: []\n" ||
			r.GetConfigFiles()[0].GetMode() != 0o444 || r.GetConfigFiles()[0].GetUid() != 65534 {
			t.Fatalf("config files %v", r.GetConfigFiles())
		}
		if strings.Join(r.GetEntrypoint(), " ") != "/gatus" || strings.Join(r.GetCommand(), " ") != "--config /config/config.yaml" || len(r.GetFiles()) != 0 || r.GetExecCommand() {
			t.Fatalf("entrypoint %v command %v files %v exec %v", r.GetEntrypoint(), r.GetCommand(), r.GetFiles(), r.GetExecCommand())
		}
	}
	if !got {
		t.Fatal("no run command for the service")
	}
	if ev := e.events(d.ID); strings.Contains(ev, "endpoints") {
		t.Fatal("deployment events hold file content")
	}
}

// A resolver that cannot decrypt files fails the deployment instead of starting without them.
func TestStartRefusedWhenFilesCannotBeDecrypted(t *testing.T) {
	e := newTestEnv(t, 1) // fakeSecrets has no ResolveServiceFiles
	defer e.stop()
	svc := e.service("svc_cfg", nil)
	addFile(t, e, svc.ID, "/etc/app.yml", "secret: hunter2")
	d := e.queue(svc.ID, nil)
	got := e.wait(d.ID, core.DeployFailed)
	if got.Status != core.DeployFailed || strings.Contains(e.events(d.ID), "hunter2") {
		t.Fatalf("status %s", got.Status)
	}
	if n := len(e.agents.cmds("run")); n != 0 {
		t.Fatalf("%d containers started without their files", n)
	}
}

// Predeploy and command jobs run like `docker compose run`: the service's entrypoint with the
// job's command as arguments, its user and its config files.
func TestJobsCarryConfigFilesEntrypointAndUser(t *testing.T) {
	e := newTestEnv(t, 1)
	e.secrets = fileSecrets{}
	e.stop()
	e.start()
	defer e.stop()
	jobGitService(e, func(s *core.Service) {
		s.Entrypoint = []string{"/entry.sh"}
		s.User = "1000:1000"
	})
	addFile(t, e, "svc_app", "/app/config.yml", "key: v\n")
	var pre *agentpb.RunJob
	buildWith(e, `{"predeploy":["./migrate"]}`, func(j *agentpb.RunJob, req string) *agentpb.CommandResult {
		pre = j
		e.agents.emit(req, &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_JOB, Eof: true})
		return &agentpb.CommandResult{RequestId: req, Ok: true, Result: &agentpb.CommandResult_RunJob{RunJob: &agentpb.RunJobResult{}}}
	})
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	check := func(what string, c *agentpb.RunContainer) {
		t.Helper()
		if c == nil || len(c.GetConfigFiles()) != 1 || c.GetConfigFiles()[0].GetPath() != "/app/config.yml" || string(c.GetConfigFiles()[0].GetContent()) != "key: v\n" ||
			strings.Join(c.GetEntrypoint(), " ") != "/entry.sh" || c.GetUser() != "1000:1000" {
			t.Fatalf("%s container: %+v", what, c)
		}
	}
	check("predeploy", pre.GetContainer())
	if strings.Join(pre.GetContainer().GetCommand(), " ") != "./migrate" {
		t.Fatalf("predeploy command %v", pre.GetContainer().GetCommand())
	}
	log, _ := e.st.Org(e.org).BuildLog(context.Background(), d.ID)
	n := strings.Count(string(log), "Writing 1 config files")
	tgt, err := e.o.JobContainer(context.Background(), e.org, "svc_app", e.env, []string{"./cleanup"})
	if err != nil {
		t.Fatal(err)
	}
	check("cron", tgt.Container)
	log, _ = e.st.Org(e.org).BuildLog(context.Background(), d.ID)
	if strings.Count(string(log), "Writing 1 config files") != n || strings.Contains(string(log), "key: v") {
		t.Fatal("a command job wrote to the deployment log")
	}
}
