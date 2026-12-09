package docker

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/evumi/berth/internal/agentpb"
)

// instanceReq is a service instance as the panel starts it: identity labels and the service's
// own volume (deploy.DockerVolumeName).
func instanceReq() *agentpb.RunContainer {
	return &agentpb.RunContainer{
		InstanceId: "ins_1", Image: "nginx:alpine", Name: "berth-worker-ins_1",
		Labels:  map[string]string{LabelOrg: "org_a", LabelService: "svc_worker", "berth.env": "env_prod"},
		Volumes: []*agentpb.VolumeMount{{Name: "berth-org_a-svc_worker-env_prod-tmp", MountPath: "/tmp/x"}},
	}
}

// A container mounts its own service's volumes, and another service's volume only when the
// panel names that service in from_service, in the container's org and environment.
func TestCheckVolumeOwners(t *testing.T) {
	shared := func(name, from string) func(*agentpb.RunContainer) {
		return func(r *agentpb.RunContainer) {
			r.Volumes = append(r.Volumes, &agentpb.VolumeMount{Name: name, MountPath: "/srv/uploads", FromService: from})
		}
	}
	for _, tc := range []struct {
		name string
		mod  func(*agentpb.RunContainer)
		want string // "" accepts
	}{
		{"own volume", func(*agentpb.RunContainer) {}, ""},
		{"own volume, later generation and member", func(r *agentpb.RunContainer) { r.Volumes[0].Name += "-g2-m1" }, ""},
		{"own volume in 3-part project resources env", func(r *agentpb.RunContainer) {
			r.Labels["berth.env"] = "env_resources_prj_abc"
			r.Volumes[0].Name = "berth-org_a-svc_worker-env_resources_prj_abc-data"
		}, ""},
		{"shared from the named owner", shared("berth-org_a-svc_web-env_prod-uploads", "svc_web"), ""},
		{"owner ids may have a second part", func(r *agentpb.RunContainer) {
			shared("berth-org_a-svc_acme1_abcdef-env_prod-uploads", "svc_acme1_abcdef")(r)
		}, ""},
		{"another service's volume without from_service", shared("berth-org_a-svc_web-env_prod-uploads", ""), "belongs to another service"},
		{"foreign 3-part env_resources_prj volume without from_service", shared("berth-org_a-svc_other-env_resources_prj_abc-data", ""), "belongs to another service"},
		{"platform buildkit volume rejected for service container", shared("berth-buildkit-org_other", ""), "only mount its own service's Berth volumes"},
		{"platform registry volume rejected for service container", shared("berth-registry-data", ""), "only mount its own service's Berth volumes"},
		{"arbitrary non-berth volume rejected for service container", shared("registry-data", ""), "only mount its own service's Berth volumes"},
		{"from_service names a different service", shared("berth-org_a-svc_db-env_prod-data", "svc_web"), "belongs to another service"},
		{"owner's volume of another environment (production from a preview)", shared("berth-org_a-svc_web-env_other-uploads", "svc_web"), "belongs to another service, organization or environment"},
		{"another org's volume", shared("berth-org_b-svc_web-env_prod-uploads", "svc_web"), "belongs to another service, organization or environment"},
		{"from_service is not an id", shared("berth-org_a-svc_web-env_prod-uploads", "svc-web"), "from_service must be a service id"},
		{"from_service on a volume that is not a Berth service volume", shared("registry-data", "svc_web"), "must be that service's Berth volume"},
		{"shared without the container's labels", func(r *agentpb.RunContainer) {
			r.Labels = nil
			shared("berth-org_a-svc_web-env_prod-uploads", "svc_web")(r)
		}, "labels are needed"},
		{"no service label, no from_service: not an instance, not checked", func(r *agentpb.RunContainer) {
			r.Labels = map[string]string{LabelOrg: "org_a"}
			r.Volumes[0].Name = "berth-org_a-svc_b-env_c-data"
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := instanceReq()
			tc.mod(r)
			err := validateRun(r)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The follower's container mounts the owner's named volume (never a bind or a path), and on
// Podman the shared volume keeps plain mount semantics: its ownership is the owner's.
func TestSharedVolumeMount(t *testing.T) {
	r := instanceReq()
	r.Volumes = append(r.Volumes, &agentpb.VolumeMount{Name: "berth-org_a-svc_web-env_prod-uploads", MountPath: "/srv/uploads", FromService: "svc_web"})
	if err := validateRun(r); err != nil {
		t.Fatal(err)
	}
	opts := createOptions(r, netip.MustParseAddr("127.0.0.1"), RuntimeGVisor)
	var found bool
	for _, m := range opts.HostConfig.Mounts {
		if m.Target == "/srv/uploads" {
			found = m.Type == mount.TypeVolume && m.Source == "berth-org_a-svc_web-env_prod-uploads"
		}
	}
	if !found || len(opts.HostConfig.Binds) != 0 {
		t.Fatalf("mounts %+v binds %v", opts.HostConfig.Mounts, opts.HostConfig.Binds)
	}
	hc := &container.HostConfig{Mounts: append([]mount.Mount(nil), opts.HostConfig.Mounts...)}
	fresh := map[string]bool{
		"berth-org_a-svc_worker-env_prod-tmp":    true,
		"berth-org_a-svc_web-env_prod-uploads":   true,
	}
	podmanOwnedVolumes(hc, r, "1000", fresh, nil)
	if len(hc.Binds) != 1 || !strings.HasPrefix(hc.Binds[0], "berth-org_a-svc_worker-env_prod-tmp:") {
		t.Fatalf("Podman binds %v: only the follower's own volume takes the U option", hc.Binds)
	}
}
