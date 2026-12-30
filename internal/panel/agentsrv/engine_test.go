package agentsrv

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestHelloEngine(t *testing.T) {
	for _, tc := range []struct {
		name            string
		hello           *agentpb.Hello
		engine, version string
	}{
		{"old agent", &agentpb.Hello{DockerVersion: "29.5.2"}, core.EngineDocker, "29.5.2"},
		{"old agent without docker info", &agentpb.Hello{}, core.EngineDocker, ""},
		{"docker", &agentpb.Hello{DockerVersion: "29.5.2", ContainerEngine: "docker", EngineVersion: "29.5.2"}, core.EngineDocker, "29.5.2"},
		{"podman", &agentpb.Hello{DockerVersion: "6.1.3", ContainerEngine: "podman", EngineVersion: "6.1.3"}, core.EnginePodman, "6.1.3"},
		{"engine version wins", &agentpb.Hello{DockerVersion: "1", ContainerEngine: "podman", EngineVersion: "2"}, core.EnginePodman, "2"},
		{"version falls back", &agentpb.Hello{DockerVersion: "6.1.3", ContainerEngine: " Podman "}, core.EnginePodman, "6.1.3"},
		{"bounded", &agentpb.Hello{ContainerEngine: strings.Repeat("e", 100), EngineVersion: strings.Repeat("9", 100)},
			strings.Repeat("e", maxEngineLen), strings.Repeat("9", maxEngineVersionLen)},
		{"distribution version", &agentpb.Hello{ContainerEngine: "podman", EngineVersion: "6.2.0-rc1+fc44~1"}, core.EnginePodman, "6.2.0-rc1+fc44~1"},
		{"another engine", &agentpb.Hello{ContainerEngine: "containerd", EngineVersion: "2.1"}, "containerd", "2.1"},
		{"not a name", &agentpb.Hello{ContainerEngine: "<b>podman</b>", EngineVersion: "6.2.0\nINFO forged"}, engineUnknown, ""},
		{"not ascii", &agentpb.Hello{ContainerEngine: "p\u043edman", EngineVersion: "6.2.0\u200b"}, engineUnknown, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, version := helloEngine(tc.hello)
			if engine != tc.engine || version != tc.version {
				t.Fatalf("got %q %q, want %q %q", engine, version, tc.engine, tc.version)
			}
		})
	}
}

// A node keeps the engine of its agent's last Hello: an old agent is a Docker node, and a
// node moved to Podman (or back) follows the next Hello.
func TestHelloRecordsContainerEngine(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "u")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		hello           *agentpb.Hello
		engine, version string
	}{
		{"old agent", &agentpb.Hello{Version: "old", DockerVersion: "29.5.2"}, core.EngineDocker, "29.5.2"},
		{"podman", &agentpb.Hello{Version: "new", DockerVersion: "6.1.3", ContainerEngine: "podman", EngineVersion: "6.1.3"}, core.EnginePodman, "6.1.3"},
		{"docker", &agentpb.Hello{Version: "new2", DockerVersion: "29.5.2", ContainerEngine: "docker", EngineVersion: "29.5.2"}, core.EngineDocker, "29.5.2"},
	} {
		a, err := h.connect(e, tc.hello)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		waitFor(t, tc.name, func() bool {
			n, err := h.st.System().Node(ctx, e.id)
			return err == nil && n.Version == tc.hello.GetVersion() && h.srv.Registry().Connected(e.id)
		})
		n, err := h.st.System().Node(ctx, e.id)
		if err != nil {
			t.Fatal(err)
		}
		if n.ContainerEngine != tc.engine || n.EngineVersion != tc.version {
			t.Fatalf("%s: engine %q %q, want %q %q", tc.name, n.ContainerEngine, n.EngineVersion, tc.engine, tc.version)
		}
		a.cancel()
		waitFor(t, tc.name+" disconnect", func() bool { return !h.srv.Registry().Connected(e.id) })
	}
}

func TestEngineWarnings(t *testing.T) {
	for _, tc := range []struct {
		kind, version string
		warn          bool
	}{
		{core.EngineDocker, "28.5.2", false},
		{core.EngineDocker, "29.0.0", true},
		{core.EngineDocker, "29.9.3", true},
		{core.EngineDocker, "29.5.2+dfsg1", true},
		{core.EngineDocker, "29.10.0", false},
		{core.EngineDocker, "30.0.0", false},
		{core.EngineDocker, "", false},
		{core.EnginePodman, "29.1.0", false},
	} {
		if got := len(EngineWarnings(tc.kind, tc.version)) > 0; got != tc.warn {
			t.Errorf("%s %q: warned %v, want %v", tc.kind, tc.version, got, tc.warn)
		}
	}
}
