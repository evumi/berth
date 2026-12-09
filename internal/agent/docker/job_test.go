package docker

import (
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/agentpb"
)

func validJob() *agentpb.RunJob {
	return &agentpb.RunJob{RunId: "crr_abc123", TimeoutSeconds: 60, Container: &agentpb.RunContainer{
		Image: "nginx:1", Network: "berth-env_x", Command: []string{"node", "x.js"},
		Env:      map[string]string{"SECRET": "s3cr3t-value", "PORT": "80"},
		Labels:   map[string]string{"berth.org": "org_a", "berth.service": "svc_a"},
		CpuMilli: 500, MemoryMb: 256, UseRunsc: true,
	}}
}

func TestValidateJob(t *testing.T) {
	if err := validateJob(validJob()); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(j *agentpb.RunJob){
		"run id":   func(j *agentpb.RunJob) { j.RunId = "../x" },
		"upper":    func(j *agentpb.RunJob) { j.RunId = "RUN" },
		"no box":   func(j *agentpb.RunJob) { j.Container = nil },
		"instance": func(j *agentpb.RunJob) { j.Container.InstanceId = "ins_a" },
		"port":     func(j *agentpb.RunJob) { j.Container.ContainerPort = 80 },
		"aliases":  func(j *agentpb.RunJob) { j.Container.NetworkAliases = []string{"web"} },
		"volumes":  func(j *agentpb.RunJob) { j.Container.Volumes = []*agentpb.VolumeMount{{Name: "v", MountPath: "/d"}} },
		"external": func(j *agentpb.RunJob) {
			j.Container.ExternalPorts = []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 15432}}
		},
		"no command": func(j *agentpb.RunJob) { j.Container.Command = nil },
		"timeout 0":  func(j *agentpb.RunJob) { j.TimeoutSeconds = 0 },
		"timeout":    func(j *agentpb.RunJob) { j.TimeoutSeconds = 86401 },
		"network":    func(j *agentpb.RunJob) { j.Container.Network = "host" },
		"env key":    func(j *agentpb.RunJob) { j.Container.Env["A=B"] = "x" },
		"label":      func(j *agentpb.RunJob) { j.Container.Labels[LabelInstance] = "ins_x" },
		"image":      func(j *agentpb.RunJob) { j.Container.Image = "" },
		"user":       func(j *agentpb.RunJob) { j.Container.User = "a;b c$(id)" },
		"entrypoint": func(j *agentpb.RunJob) { j.Container.Entrypoint = []string{""} },
		"config file": func(j *agentpb.RunJob) {
			j.Container.ConfigFiles = []*agentpb.ContainerFile{{Path: "/proc/x", Content: []byte("x")}}
		},
	} {
		j := validJob()
		mut(j)
		if err := validateJob(j); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestJobCreateOptions(t *testing.T) {
	j := validJob()
	o := jobCreateOptions(j, RuntimeGVisor, nil)
	if o.Name != "berth-job-crr_abc123" {
		t.Fatalf("name %q", o.Name)
	}
	l := o.Config.Labels
	if l[LabelJob] != "crr_abc123" || l[LabelManaged] != "1" || l["berth.org"] != "org_a" {
		t.Fatalf("labels %v", l)
	}
	if _, ok := l[LabelInstance]; ok {
		t.Fatalf("a job must not carry %s", LabelInstance)
	}
	if !strings.Contains(l[LabelRedactEnv], "SECRET") || strings.Contains(l[LabelRedactEnv], "PORT") {
		t.Fatalf("redact-env %q", l[LabelRedactEnv])
	}
	h := o.HostConfig
	if h.Privileged || len(h.Mounts) > 0 || len(h.PortBindings) > 0 || len(o.Config.ExposedPorts) > 0 || len(h.Binds) > 0 {
		t.Fatalf("host config %+v", h)
	}
	if h.RestartPolicy.Name != container.RestartPolicyDisabled || h.Runtime != RuntimeGVisor {
		t.Fatalf("restart %v runtime %q", h.RestartPolicy, h.Runtime)
	}
	if !slices.Contains(h.SecurityOpt, "no-new-privileges:true") || !slices.Contains(h.CapDrop, "NET_RAW") || h.PidsLimit == nil || *h.PidsLimit != defaultPids {
		t.Fatalf("hardening %+v", h)
	}
	if h.Memory != 256<<20 || h.NanoCPUs != 500_000_000 {
		t.Fatalf("resources %d %d", h.Memory, h.NanoCPUs)
	}
	if !slices.Equal(o.Config.Cmd, []string{"node", "x.js"}) {
		t.Fatalf("cmd %v", o.Config.Cmd)
	}
	if ep := o.NetworkingConfig.EndpointsConfig["berth-env_x"]; ep == nil || len(ep.Aliases) > 0 {
		t.Fatalf("network %+v", o.NetworkingConfig)
	}
}

// A job gets the service's user, entrypoint (the job's command becomes its arguments) and
// config files, as `docker compose run` would.
func TestJobCarriesServiceConfig(t *testing.T) {
	j := validJob()
	j.Container.User = "1000:1000"
	j.Container.Entrypoint = []string{"/entry.sh"}
	j.Container.ConfigFiles = []*agentpb.ContainerFile{{Path: "/app/config.yml", Content: []byte("a: b"), Mode: 0o444}}
	if err := validateJob(j); err != nil {
		t.Fatal(err)
	}
	o := jobCreateOptions(j, "", nil)
	if o.Config.User != "1000:1000" || !slices.Equal(o.Config.Entrypoint, []string{"/entry.sh"}) || !slices.Equal(o.Config.Cmd, []string{"node", "x.js"}) {
		t.Fatalf("user %q entrypoint %v cmd %v", o.Config.User, o.Config.Entrypoint, o.Config.Cmd)
	}
}
