package deploy

import (
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// Only a storage cluster member publishes the Raft port next to its S3 port (east-west forwards it
// under the member's alias); a single-node source, a standby and any application do not.
func TestAppSpecStorageClusterExtraPorts(t *testing.T) {
	cluster := []string{"sh", "-c", "script", core.StorageClusterArg}
	for name, tc := range map[string]struct {
		platform string
		command  []string
		want     []int32
	}{
		"cluster member":  {core.PlatformStorage, cluster, []int32{core.StorageRaftPort}},
		"single source":   {core.PlatformStorage, nil, nil},
		"standby":         {core.PlatformStorage, []string{"sh", "-c", "script"}, nil},
		"application":     {"", cluster, nil},
		"another service": {core.PlatformValkey, cluster, nil},
	} {
		r := &run{
			svc:   &core.Service{ID: "svc", Slug: "berth-s3-x", Port: 9000, Platform: tc.platform, Command: tc.command, Volumes: []core.Volume{{Name: "data", MountPath: "/data"}}},
			dep:   &core.Deployment{OrgID: "org"},
			env:   &core.Environment{ID: "env"},
			image: "img",
		}
		if got := r.appSpec().extraPorts; !slices.Equal(got, tc.want) {
			t.Errorf("%s: extra ports %v, want %v", name, got, tc.want)
		}
	}
}
