package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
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
		// Created from a pinned image's local id (findPinned): the requested reference counts.
		{"kept image created from its local id", container.Summary{Labels: map[string]string{LabelManaged: "1", LabelInstance: "ins_2", LabelImageRef: "berth/svc_a:dep_live"}, State: container.StateExited, Image: "sha256:abc"}, false},
	} {
		if got := removableStopped(tc.c, keep); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestServiceVolumeForm(t *testing.T) {
	for name, want := range map[string]bool{
		"berth-org_a1-svc_b2-env_c3-data":                          true,
		"berth-org_a1-svc_abc123_def456-env_c3-data":               true,
		"berth-org_a1-svc_abc123_def456-env_resources_prj123-data": true,
		"berth-org_a1-svc_b2-env_c3-":                              false,
		"berth-buildkit-org_a1-state-rootless":                     false,
		"berth-registry-data":                                      false,
		"berth-org_a1-svc_b2-data":                                 false,
		"other-org_a1-svc_b2-env_c3-data":                          false,
	} {
		if got := serviceVolumeRE.MatchString(name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// Verify the actual Docker requests, including that neither recursive removal nor a
// catch-all prune can bypass the keep list and recent-image guard.
func TestPruneImagesHonorsProtection(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour).Unix()
	var removed []string
	transport := jobRoundTrip(func(req *http.Request) (*http.Response, error) {
		var body any
		switch {
		case strings.HasSuffix(req.URL.Path, "/system/df"):
			body = map[string]any{"LayersSize": 100}
		case strings.HasSuffix(req.URL.Path, "/containers/json"):
			body = []container.Summary{{ImageID: "used"}}
		case strings.HasSuffix(req.URL.Path, "/images/json"):
			body = []image.Summary{
				{ID: "used", Created: old},
				{ID: "kept", Created: old, RepoTags: []string{"nginx:1.27"}},
				{ID: "digest", Created: old, RepoDigests: []string{"ghcr.io/acme/api@sha256:" + hex64}},
				{ID: "recent", Created: time.Now().Unix()},
				{ID: "unused", Created: old},
			}
		case req.Method == http.MethodDelete && strings.Contains(req.URL.Path, "/images/"):
			if req.URL.Query().Get("noprune") != "1" {
				t.Error("image removal may prune protected parent images")
			}
			id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
			removed = append(removed, id)
			body = []image.DeleteResponse{{Deleted: id}}
		default:
			return nil, fmt.Errorf("unexpected Docker request %s %s", req.Method, req.URL.Path)
		}
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})
	cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithHTTPClient(&http.Client{Transport: transport}), client.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	r := &Runtime{cli: cli}
	n, _, err := r.pruneImages(context.Background(), imageKeys([]string{"nginx:1.27", "ghcr.io/acme/api:2@sha256:" + hex64}))
	if err != nil || n != 1 || !slices.Equal(removed, []string{"unused"}) {
		t.Fatalf("removed %v count %d err %v", removed, n, err)
	}
}

// Node cleanup never removes a copy of a pinned proxy image, whatever its name: an offline node
// got it by docker load (no repo digest, a plain tag) and could not pull it back.
func TestPrunableKeepsPinnedCopies(t *testing.T) {
	keep := imageKeys([]string{core.HAProxyImage})
	old := time.Now().Add(-48 * time.Hour).Unix()
	cutoff := time.Now().Add(-recentImage).Unix()
	for _, tc := range []struct {
		name string
		im   image.Summary
		want bool
	}{
		{"loaded PgBouncer under its tag", image.Summary{ID: core.PinnedImageIDs(core.PgBouncerImage, "amd64")[1], RepoTags: []string{"edoburu/pgbouncer:v1.26.1-p0"}, Created: old}, false},
		{"loaded HAProxy under another name", image.Summary{ID: core.PinnedImageIDs(core.HAProxyImage, "amd64")[1], RepoTags: []string{"local/haproxy:x"}, Created: old}, false},
		{"unused tenant image", image.Summary{ID: "sha256:fff", RepoTags: []string{"berth/svc_a:dep_old"}, Created: old}, true},
	} {
		if got := prunable(tc.im, map[string]bool{}, cutoff, keep); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRemoveOrphanVolumeAnonymousGuards(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	anonOld := strings.Repeat("aa", 32)
	anonYoung := strings.Repeat("bb", 32)
	anonBuildkit := strings.Repeat("cc", 32)
	anonMissing := strings.Repeat("dd", 32)

	f := &storageDocker{
		volumes: []volume.Volume{
			{Name: anonOld, CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339Nano)},
			{Name: anonYoung, CreatedAt: now.Add(-10 * time.Minute).Format(time.RFC3339Nano)},
			{Name: anonBuildkit, CreatedAt: now.Add(-2 * time.Hour).Format(time.RFC3339Nano), Labels: map[string]string{labelBuildkit: "1"}},
		},
	}
	r := f.runtime(t)
	r.nowFn = func() time.Time { return now }
	ctx := context.Background()

	if err := r.RemoveOrphanVolume(ctx, anonYoung); !errors.Is(err, ErrInvalid) {
		t.Fatalf("young anonymous volume err = %v, want ErrInvalid", err)
	}
	if err := r.RemoveOrphanVolume(ctx, anonBuildkit); !errors.Is(err, ErrInvalid) {
		t.Fatalf("buildkit anonymous volume err = %v, want ErrInvalid", err)
	}
	if err := r.RemoveOrphanVolume(ctx, anonMissing); err != nil {
		t.Fatalf("missing anonymous volume err = %v, want nil", err)
	}
	if len(f.removed) != 0 {
		t.Fatalf("unexpected removals: %v", f.removed)
	}
	if err := r.RemoveOrphanVolume(ctx, anonOld); err != nil {
		t.Fatalf("old unmounted anonymous volume err = %v", err)
	}
	if !slices.Equal(f.removed, []string{"volume:" + anonOld}) {
		t.Fatalf("removed = %v, want [%s]", f.removed, "volume:"+anonOld)
	}
}
