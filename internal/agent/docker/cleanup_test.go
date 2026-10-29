package docker

import (
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestKeptRef(t *testing.T) {
	keep := imageKeys([]string{"berth/svc_a:dep_1", "nginx:1.27", "ghcr.io/acme/api:2@sha256:" + hex64, "redis"})
	for _, tc := range []struct {
		ref  string
		kept bool
	}{
		{"berth/svc_a:dep_1", true},
		{"docker.io/berth/svc_a:dep_1", true},
		{"berth/svc_a:dep_2", false},
		{"docker.io/library/nginx:1.27", true},
		{"nginx", false},
		{"ghcr.io/acme/api@sha256:" + hex64, true}, // RepoDigests form
		{"redis:latest", true},
		{"<none>:<none>", false},
		{"", false},
	} {
		if got := keptRef(keep, tc.ref); got != tc.kept {
			t.Errorf("%q: kept %v, want %v", tc.ref, got, tc.kept)
		}
	}
}

const hex64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestRemovableStopped(t *testing.T) {
	keep := imageKeys([]string{"berth/svc_a:dep_live"})
	inst := map[string]string{LabelManaged: "1", LabelInstance: "ins_1"}
	for _, tc := range []struct {
		name string
		c    container.Summary
		want bool
	}{
		{"old deployment", container.Summary{Labels: inst, State: container.StateExited, Image: "berth/svc_a:dep_old"}, true},
		{"dead", container.Summary{Labels: inst, State: container.StateDead, Image: "berth/svc_a:dep_old"}, true},
		{"sleeping preview of a kept image", container.Summary{Labels: inst, State: container.StateExited, Image: "berth/svc_a:dep_live"}, false},
		{"running", container.Summary{Labels: inst, State: container.StateRunning, Image: "berth/svc_a:dep_old"}, false},
		{"created, about to start", container.Summary{Labels: inst, State: container.StateCreated, Image: "berth/svc_a:dep_old"}, false},
		{"job", container.Summary{Labels: map[string]string{LabelManaged: "1", LabelJob: "run_1"}, State: container.StateExited, Image: "x:1"}, false},
		{"buildkitd", container.Summary{Labels: map[string]string{LabelManaged: "1", LabelInstance: "i", "berth.buildkit": "1"}, State: container.StateExited, Image: "x:1"}, false},
		{"not berth", container.Summary{Labels: map[string]string{LabelInstance: "i"}, State: container.StateExited, Image: "x:1"}, false},
	} {
		if got := removableStopped(tc.c, keep); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestServiceVolumeForm(t *testing.T) {
	for name, want := range map[string]bool{
		"berth-org_a1-svc_b2-env_c3-data":      true,
		"berth-org_a1-svc_b2-env_c3-":          false,
		"berth-buildkit-org_a1-state-rootless": false,
		"berth-registry-data":                  false,
		"berth-org_a1-svc_b2-data":             false,
		"other-org_a1-svc_b2-env_c3-data":      false,
	} {
		if got := serviceVolumeRE.MatchString(name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}
