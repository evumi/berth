package docker

import (
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/agent/engine"
)

// Podman's k8s-file driver has one file and no max-file: the cap Docker splits over three
// files goes to it whole. Docker's settings are untouched.
func TestEngineLogConfig(t *testing.T) {
	docker := logConfig(30 << 20)
	hc := &container.HostConfig{LogConfig: docker}
	(&Runtime{}).engineLogConfig(hc)
	if hc.LogConfig.Type != "json-file" || hc.LogConfig.Config["max-file"] != "3" {
		t.Fatalf("docker log config changed: %+v", hc.LogConfig)
	}
	(&Runtime{engine: engine.Config{Kind: engine.Podman}}).engineLogConfig(hc)
	if hc.LogConfig.Type != "k8s-file" || hc.LogConfig.Config["max-size"] != "30720k" || len(hc.LogConfig.Config) != 1 {
		t.Fatalf("podman log config: %+v", hc.LogConfig)
	}
}

func TestIsEngineLogFile(t *testing.T) {
	for path, want := range map[string]bool{
		"/var/lib/docker/containers/abc/abc-json.log":                         true,
		"/var/lib/containers/storage/overlay-containers/abc/userdata/ctr.log": true,
		"/var/lib/containers/storage/overlay-containers/abc/userdata/config":  false,
		"/etc/ctr.log": false,
	} {
		if isEngineLogFile(path) != want {
			t.Errorf("isEngineLogFile(%q) != %v", path, want)
		}
	}
}

// Podman's Docker-compatible API creates the interface the option names but returns no
// options, so a Berth network's bridge is derived from its name there; Docker keeps br-<id>
// for a network created without the option.
func TestNetworkBridge(t *testing.T) {
	id := "c396e3238b16c857a67a9a84680923dc"
	opt := map[string]string{BridgeNameOption: "bth-custom"}
	for _, tc := range []struct {
		podman  bool
		options map[string]string
		want    string
	}{
		{false, opt, "bth-custom"},
		{true, opt, "bth-custom"},
		{false, nil, "br-c396e3238b16"},
		{true, nil, BridgeName("berth-env1")},
	} {
		if got := NetworkBridge(tc.podman, "berth-env1", id, tc.options); got != tc.want {
			t.Errorf("NetworkBridge(podman=%v, %v) = %q, want %q", tc.podman, tc.options, got, tc.want)
		}
	}
}

// Podman reports "bridge" as the network mode of a container on any bridge network.
func TestContainerNetwork(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		attached []string
		want     string
	}{
		{"berth-env1", []string{"berth-env1"}, "berth-env1"},
		{"bridge", []string{"berth-env1"}, "berth-env1"},
		{"bridge", []string{"podman", "berth-b", "berth-a"}, "berth-a"},
		{"bridge", []string{"bridge"}, ""},
		{"host", nil, ""},
	} {
		if got := ContainerNetwork(tc.mode, tc.attached); got != tc.want {
			t.Errorf("ContainerNetwork(%q, %v) = %q, want %q", tc.mode, tc.attached, got, tc.want)
		}
	}
}
