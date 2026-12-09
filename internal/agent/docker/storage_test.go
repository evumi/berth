package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// storageDocker is a fake Docker API: a fixed set of containers, images and volumes, and a
// record of every removal asked for.
type storageDocker struct {
	mu          sync.Mutex
	containers  []container.Summary
	images      []image.Summary
	volumes     []volume.Volume
	logPaths    map[string]string                // container id -> LogPath
	inspectIDs  map[string]string                // ref -> image ID override for ImageInspect
	deleteResps map[string][]image.DeleteResponse // ref -> custom ImageRemove response
	removed     []string                         // "image:<id>" / "volume:<name>"
}

func (f *storageDocker) runtime(t *testing.T) *Runtime {
	t.Helper()
	cli, err := client.New(client.WithHost("http://docker.invalid"), client.WithHTTPClient(&http.Client{Transport: jobRoundTrip(f.serve)}), client.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return &Runtime{cli: cli}
}

func (f *storageDocker) serve(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := req.URL.Path
	var body any
	switch {
	case strings.HasSuffix(p, "/info"):
		body = map[string]any{"DockerRootDir": ""}
	case strings.HasSuffix(p, "/system/df"):
		var total int64
		for _, im := range f.images {
			total += im.Size
		}
		body = map[string]any{
			"ImageUsage":     map[string]any{"TotalSize": total, "Items": f.images},
			"ContainerUsage": map[string]any{"Items": f.containers},
			"VolumeUsage":    map[string]any{"Items": f.volumes},
		}
	case strings.HasSuffix(p, "/containers/json"):
		body = f.containers
	case strings.HasSuffix(p, "/images/json"):
		body = f.images
	case req.Method == http.MethodGet && strings.HasSuffix(p, "/json") && strings.Contains(p, "/containers/"):
		id := strings.TrimSuffix(p[strings.Index(p, "/containers/")+len("/containers/"):], "/json")
		body = map[string]any{"Id": id, "LogPath": f.logPaths[id]}
	case req.Method == http.MethodGet && strings.HasSuffix(p, "/json") && strings.Contains(p, "/images/"):
		ref := strings.TrimSuffix(p[strings.Index(p, "/images/")+len("/images/"):], "/json")
		if id, ok := f.inspectIDs[ref]; ok {
			if id == "" {
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"no such image"}`))}, nil
			}
			body = map[string]any{"Id": id}
		} else {
			found := ""
			for _, im := range f.images {
				if im.ID == ref || slices.Contains(im.RepoTags, ref) || slices.Contains(im.RepoDigests, ref) {
					found = im.ID
					break
				}
			}
			if found == "" {
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"no such image"}`))}, nil
			}
			body = map[string]any{"Id": found}
		}
	case req.Method == http.MethodDelete && strings.Contains(p, "/images/"):
		if req.URL.Query().Get("force") == "1" || req.URL.Query().Get("noprune") != "1" {
			return nil, fmt.Errorf("image removal must be non-forcing and non-recursive: %s", req.URL.RawQuery)
		}
		ref := p[strings.Index(p, "/images/")+len("/images/"):]
		f.removed = append(f.removed, "image:"+ref)
		if resp, ok := f.deleteResps[ref]; ok {
			body = resp
		} else {
			body = []image.DeleteResponse{{Deleted: ref}}
		}
	case req.Method == http.MethodGet && strings.Contains(p, "/volumes/"):
		name := p[strings.LastIndex(p, "/")+1:]
		i := slices.IndexFunc(f.volumes, func(v volume.Volume) bool { return v.Name == name })
		if i < 0 {
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"no such volume"}`))}, nil
		}
		v := f.volumes[i]
		v.UsageData = nil // inspect does not measure
		body = v
	case req.Method == http.MethodDelete && strings.Contains(p, "/volumes/"):
		if req.URL.Query().Get("force") == "1" {
			return nil, fmt.Errorf("volume removal must not force")
		}
		f.removed = append(f.removed, "volume:"+p[strings.LastIndex(p, "/")+1:])
		return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	default:
		return nil, fmt.Errorf("unexpected Docker request %s %s", req.Method, p)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
}

const (
	orgA     = "org_a1"
	known    = "berth-org_a1-svc_live-env_prod-"
	stopped  = "berth-org_a1-svc_live-env_prod-data"  // service exists, nothing mounts it
	mountedV = "berth-org_a1-svc_gone-env_prod-cache" // unknown prefix but a container mounts it
	orphanV  = "berth-org_a1-svc_gone-env_prod-data"  // the only orphan
	otherV   = "berth-org_b2-svc_other-env_prod-data" // an orphan of another service
	bkVol    = "berth-buildkit-org_a1-state-rootless" // build cache
	platVol  = "berth-registry-data"                  // platform
	inst     = "berth.instance"
	unknownN = "berth-org_a1-svc_gone-env_prod-missing" // not on the node
	// The project resources environment has a three-part id: attributed, never an orphan.
	resV = "berth-org_a1-svc_shared-env_resources_prj_abc-data"
)

func storageFixture(t *testing.T) *storageDocker {
	old := time.Now().Add(-48 * time.Hour).Unix()
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "c1-json.log")
	if err := os.WriteFile(logPath, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath+".1", make([]byte, 400), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(logPath+".1", stale, stale); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{LabelManaged: "1", inst: "ins_1", LabelOrg: orgA, LabelService: "svc_live"}
	return &storageDocker{
		containers: []container.Summary{
			{ID: "c1", ImageID: "img_running", State: container.StateRunning, Labels: labels, SizeRw: 10,
				Mounts: []container.MountPoint{{Type: mount.TypeVolume, Name: mountedV}}},
			{ID: "c2", ImageID: "img_stopped", State: container.StateExited, Labels: map[string]string{LabelManaged: "1", inst: "ins_2", LabelOrg: orgA, LabelService: "svc_live"}, SizeRw: 5},
		},
		images: []image.Summary{
			{ID: "img_running", Created: old, Size: 1000, SharedSize: 200, RepoTags: []string{"berth/svc_live:dep_2"}, Labels: map[string]string{LabelOrg: orgA}},
			{ID: "img_stopped", Created: old, Size: 700, RepoTags: []string{"berth/svc_live:dep_0"}, Labels: map[string]string{LabelOrg: orgA}},
			{ID: "img_rollback", Created: old, Size: 900, SharedSize: 100, RepoTags: []string{"berth/svc_live:dep_1"}, Labels: map[string]string{LabelOrg: orgA}},
			{ID: "img_old", Created: old, Size: 500, RepoTags: []string{"berth/svc_live:dep_old"}, Labels: map[string]string{LabelOrg: orgA}},
			{ID: "img_other", Created: old, Size: 300, RepoTags: []string{"berth/svc_other:dep_9"}, Labels: map[string]string{LabelOrg: "org_b2"}},
			{ID: "img_dangling", Created: old, Size: 50, RepoTags: []string{"<none>:<none>"}},
			{ID: "img_recent", Created: time.Now().Unix(), Size: 80, RepoTags: []string{"berth/svc_live:dep_3"}, Labels: map[string]string{LabelOrg: orgA}},
		},
		volumes: []volume.Volume{
			{Name: stopped, UsageData: &volume.UsageData{Size: 2000}},
			{Name: mountedV, UsageData: &volume.UsageData{Size: 300}},
			{Name: orphanV, UsageData: &volume.UsageData{Size: 4000}},
			{Name: otherV, UsageData: &volume.UsageData{Size: 600}},
			{Name: bkVol, Labels: map[string]string{labelBuildkit: "1", LabelOrg: orgA}, UsageData: &volume.UsageData{Size: 7000}},
			{Name: platVol, UsageData: &volume.UsageData{Size: 90}},
			{Name: resV, UsageData: &volume.UsageData{Size: 800}},
		},
		logPaths: map[string]string{"c1": logPath},
	}
}

func category(cs []*agentpb.StorageCategory, kind string) *agentpb.StorageCategory {
	for _, c := range cs {
		if c.GetKind() == kind {
			return c
		}
	}
	return &agentpb.StorageCategory{}
}

func TestStorageUsageBreakdown(t *testing.T) {
	f := storageFixture(t)
	r := f.runtime(t)
	u, err := r.StorageUsage(context.Background(), &agentpb.StorageReport{
		KeepImages: []string{"berth/svc_live:dep_1"}, KnownVolumePrefixes: []string{known}, LogMaxAgeSeconds: 30 * 24 * 3600,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.removed) != 0 {
		t.Fatalf("a report removed %v", f.removed)
	}
	// Unused images: rollback (keep list), old, other, recent; in use: the rest of the total.
	unused := category(u.Categories, KindImagesUnused)
	if unused.Count != 4 || unused.Bytes != 800+500+300+80 || unused.ReclaimableBytes != 500+300 {
		t.Errorf("unused images %+v", unused)
	}
	if d := category(u.Categories, KindImagesDangling); d.Count != 1 || d.ReclaimableBytes != 50 {
		t.Errorf("dangling %+v", d)
	}
	if in := category(u.Categories, KindImagesInUse); in.Count != 2 || in.ReclaimableBytes != 0 || in.Bytes != 3530-1730 {
		t.Errorf("in use %+v", in)
	}
	if c := category(u.Categories, KindContainers); c.Bytes != 15 || c.Count != 2 {
		t.Errorf("containers %+v", c)
	}
	if l := category(u.Categories, KindContainerLogs); l.Bytes != 500 || l.ReclaimableBytes != 400 {
		t.Errorf("logs %+v", l)
	}
	if v := category(u.Categories, KindVolumesService); v.Count != 3 || v.Bytes != 3100 || v.ReclaimableBytes != 0 {
		t.Errorf("service volumes %+v", v)
	}
	if v := category(u.Categories, KindVolumesOrphaned); v.Count != 2 || v.Bytes != 4600 {
		t.Errorf("orphans %+v", v)
	}
	if v := category(u.Categories, KindVolumesPlatform); v.Bytes != 90 {
		t.Errorf("platform volumes %+v", v)
	}
	if len(u.BuildkitVolumes) != 1 || u.BuildkitVolumes[0].Bytes != 7000 || u.BuildkitVolumes[0].Org != orgA {
		t.Errorf("buildkit %+v", u.BuildkitVolumes)
	}
	var orphans []string
	for _, o := range u.Orphans {
		orphans = append(orphans, o.GetName())
	}
	if !slices.Equal(orphans, []string{orphanV, otherV}) {
		t.Errorf("orphans %v", orphans)
	}
	byID := map[string]*agentpb.ServiceStorage{}
	for _, s := range u.Services {
		byID[s.GetOrgId()+"/"+s.GetServiceId()] = s
	}
	live := byID[orgA+"/svc_live"]
	if live == nil || live.ImageBytes != 800+700+800+500+80 || live.ContainerBytes != 15 || live.LogBytes != 500 || live.VolumeBytes != 2000 || live.ReclaimableBytes != 500+400 {
		t.Errorf("svc_live %+v", live)
	}
	if shared := byID[orgA+"/svc_shared"]; shared == nil || shared.VolumeBytes != 800 || shared.OrphanVolumeBytes != 0 {
		t.Errorf("resources environment volume %+v", shared)
	}
	if gone := byID[orgA+"/svc_gone"]; gone == nil || gone.VolumeBytes != 4300 || gone.OrphanVolumeBytes != 4000 {
		t.Errorf("svc_gone %+v", gone)
	}
}

// The rules the issue asks for: images of running containers, stopped containers, kept
// (rollback) deployments and recent builds are never removed; a dry run removes nothing; a
// service scope touches only that service.
func TestStorageCleanupImageProtection(t *testing.T) {
	keep := []string{"berth/svc_live:dep_1"}
	f := storageFixture(t)
	r := f.runtime(t)
	ctx := context.Background()
	dry := r.StorageCleanup(ctx, &agentpb.StorageCleanup{DryRun: true, Images: true, KeepImages: keep}, nil)
	if len(f.removed) != 0 || dry.Images != 3 || dry.ImageBytes != 500+300+50 || len(dry.Warnings) != 0 {
		t.Fatalf("dry run %+v removed %v", dry, f.removed)
	}
	scoped := r.StorageCleanup(ctx, &agentpb.StorageCleanup{DryRun: true, Images: true, KeepImages: keep, OrgId: orgA, ServiceId: "svc_live"}, nil)
	if scoped.Images != 1 || scoped.ImageBytes != 500 {
		t.Fatalf("scoped dry run %+v", scoped)
	}
	// Same service id in another org: nothing.
	if s := r.StorageCleanup(ctx, &agentpb.StorageCleanup{DryRun: true, Images: true, OrgId: "org_b2", ServiceId: "svc_live"}, nil); s.Images != 0 {
		t.Fatalf("cross-org scope %+v", s)
	}
	res := r.StorageCleanup(ctx, &agentpb.StorageCleanup{Images: true, KeepImages: keep, OrgId: orgA, ServiceId: "svc_live"}, nil)
	if res.Images != 1 || !slices.Equal(f.removed, []string{"image:img_old"}) {
		t.Fatalf("scoped removal count=%d removed=%v", res.Images, f.removed)
	}
	f.removed = nil
	res = r.StorageCleanup(ctx, &agentpb.StorageCleanup{Images: true, KeepImages: keep}, nil)
	slices.Sort(f.removed)
	if res.Images != 3 || !slices.Equal(f.removed, []string{"image:img_dangling", "image:img_old", "image:img_other"}) {
		t.Fatalf("removed count=%d %v", res.Images, f.removed)
	}
	if s := r.StorageCleanup(ctx, &agentpb.StorageCleanup{Images: true, OrgId: "Org-A", ServiceId: "x"}, nil); len(s.Warnings) == 0 {
		t.Fatal("an invalid scope was accepted")
	}
}

func TestStorageCleanupVolumeProtection(t *testing.T) {
	for _, tc := range []struct {
		name, volume string
		scope        ServiceScope
		ok           bool
	}{
		{"orphan", orphanV, ServiceScope{}, true},
		{"orphan in its service scope", orphanV, ServiceScope{orgA, "svc_gone"}, true},
		{"orphan of another service", orphanV, ServiceScope{orgA, "svc_live"}, false},
		{"stopped service's volume", stopped, ServiceScope{}, false},
		{"mounted volume", mountedV, ServiceScope{}, false},
		{"buildkit volume", bkVol, ServiceScope{}, false},
		{"platform volume", platVol, ServiceScope{}, false},
		{"not on the node", unknownN, ServiceScope{}, false},
		{"resources environment volume", resV, ServiceScope{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storageFixture(t)
			r := f.runtime(t)
			ctx := context.Background()
			req := &agentpb.StorageCleanup{DryRun: true, Volume: tc.volume, KnownVolumePrefixes: []string{known}, OrgId: tc.scope.Org, ServiceId: tc.scope.Service}
			dry := r.StorageCleanup(ctx, req, nil)
			if (dry.VolumeRemoved != "") != tc.ok || len(f.removed) != 0 {
				t.Fatalf("dry run %+v removed %v", dry, f.removed)
			}
			req.DryRun = false
			res := r.StorageCleanup(ctx, req, nil)
			if tc.ok != slices.Equal(f.removed, []string{"volume:" + tc.volume}) || (res.VolumeRemoved != "") != tc.ok {
				t.Fatalf("removal %+v removed %v", res, f.removed)
			}
			if tc.ok && res.VolumeBytes != -1 {
				t.Fatalf("bytes %d (inspect does not measure)", res.VolumeBytes)
			}
			if !tc.ok && !res.VolumeRefused {
				t.Fatalf("refusal not flagged: %+v", res)
			}
		})
	}
}

func TestStorageCleanupLogs(t *testing.T) {
	f := storageFixture(t)
	r := f.runtime(t)
	ctx := context.Background()
	req := &agentpb.StorageCleanup{DryRun: true, LogMaxAgeSeconds: 30 * 24 * 3600}
	if dry := r.StorageCleanup(ctx, req, nil); dry.LogFiles != 1 || dry.LogBytes != 400 {
		t.Fatalf("dry run %+v", dry)
	}
	if _, err := os.Stat(f.logPaths["c1"] + ".1"); err != nil {
		t.Fatal("a dry run deleted a log file")
	}
	req.OrgId, req.ServiceId, req.DryRun = orgA, "svc_other", false
	if res := r.StorageCleanup(ctx, req, nil); res.LogFiles != 0 {
		t.Fatalf("out of scope %+v", res)
	}
	req.ServiceId = "svc_live"
	if res := r.StorageCleanup(ctx, req, nil); res.LogFiles != 1 || res.LogBytes != 400 {
		t.Fatalf("cleanup %+v", res)
	}
	if _, err := os.Stat(f.logPaths["c1"] + ".1"); err == nil {
		t.Fatal("the rotated log is still there")
	}
}

func TestLocalServicesAndOwner(t *testing.T) {
	if got := localServices([]string{"berth/svc_a:dep_1", "docker.io/berth/svc_b:dep_2", "nginx:1", "berth/Bad:x", "berth/svc_a:dep_3"}); !slices.Equal(got, []string{"svc_a", "svc_b"}) {
		t.Errorf("services %v", got)
	}
	if org, svc, ok := volumeOwner("berth-org_a1-svc_b2_c3-env_d4-data-x"); !ok || org != "org_a1" || svc != "svc_b2_c3" {
		t.Errorf("owner %s %s %v", org, svc, ok)
	}
	if _, _, ok := volumeOwner(bkVol); ok {
		t.Error("buildkit volume has an owner")
	}
	if !(ServiceScope{}).volume(orphanV) || (ServiceScope{orgA, "svc_g"}).volume(orphanV) {
		t.Error("volume scope must match whole ids")
	}
}

func TestImageRemovalRefsFiltering(t *testing.T) {
	for _, tc := range []struct {
		name string
		im   image.Summary
		want []string
	}{
		{"single tag removes by immutable ID", image.Summary{ID: "sha256:1", RepoTags: []string{"app:v1"}}, []string{"sha256:1"}},
		{"single real tag plus none placeholder removes by ID", image.Summary{ID: "sha256:1", RepoTags: []string{"app:v1", "<none>:<none>"}}, []string{"sha256:1"}},
		{"multi-tag removes by tags", image.Summary{ID: "sha256:2", RepoTags: []string{"app:v1", "app:v2"}}, []string{"app:v1", "app:v2"}},
		{"no tags and single real digest plus <none>@<none> removes by ID", image.Summary{ID: "sha256:3", RepoDigests: []string{"", "<none>@<none>", "repo@sha256:aaa"}}, []string{"sha256:3"}},
		{"no tags and multiple real digests removes by digests", image.Summary{ID: "sha256:4", RepoDigests: []string{"<none>@<none>", "r1@sha256:aaa", "r2@sha256:aaa"}}, []string{"r1@sha256:aaa", "r2@sha256:aaa"}},
		{"dangling removes by ID", image.Summary{ID: "sha256:5", RepoTags: []string{"<none>:<none>"}, RepoDigests: []string{"<none>@<none>"}}, []string{"sha256:5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := imageRemovalRefs(tc.im); !slices.Equal(got, tc.want) {
				t.Fatalf("imageRemovalRefs = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRemoveImageMultiTagScopedReverifyAndDeletedCount(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour).Unix()
	ctx := context.Background()

	// 1. Scoped cleanup on a multi-tag image shared with a sibling service only untags the scoped
	// service's tag, leaves the sibling untouched, and does not count Untagged-only as Deleted.
	f := &storageDocker{
		images: []image.Summary{{
			ID: "sha256:shared", Created: old, Size: 500,
			RepoTags: []string{"berth/svc_live:dep_1", "berth/svc_sibling:dep_2"},
			Labels:   map[string]string{LabelOrg: orgA},
		}},
		deleteResps: map[string][]image.DeleteResponse{
			"berth/svc_live:dep_1": {{Untagged: "berth/svc_live:dep_1"}},
		},
	}
	r := f.runtime(t)
	r.pulls = NewPullLedger("", nil)
	res := r.StorageCleanup(ctx, &agentpb.StorageCleanup{Images: true, OrgId: orgA, ServiceId: "svc_live"}, nil)
	if !slices.Equal(f.removed, []string{"image:berth/svc_live:dep_1"}) {
		t.Fatalf("scoped multi-tag removed %v, want only svc_live tag", f.removed)
	}
	if res.Images != 0 {
		t.Fatalf("untag-only counted as deleted: images=%d", res.Images)
	}

	// 2. Whole-node cleanup on a multi-tag image skips any tag whose ImageInspect now points at
	// a different image ID (concurrent pull/re-tag), and counts gone=true only when Deleted is returned.
	f2 := &storageDocker{
		images: []image.Summary{{
			ID: "sha256:oldmulti", Created: old, Size: 500,
			RepoTags: []string{"app:moved", "app:stale"},
		}},
		inspectIDs: map[string]string{
			"app:moved": "sha256:brandnew",
			"app:stale": "sha256:oldmulti",
		},
		deleteResps: map[string][]image.DeleteResponse{
			"app:stale": {{Untagged: "app:stale"}, {Deleted: "sha256:oldmulti"}},
		},
	}
	r2 := f2.runtime(t)
	r2.pulls = NewPullLedger("", nil)
	res2 := r2.StorageCleanup(ctx, &agentpb.StorageCleanup{Images: true}, nil)
	if !slices.Equal(f2.removed, []string{"image:app:stale"}) {
		t.Fatalf("moved tag was not skipped: removed=%v", f2.removed)
	}
	if res2.Images != 1 {
		t.Fatalf("deleted image not counted: images=%d", res2.Images)
	}
}
