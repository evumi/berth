package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func sharedVol(owner string) []map[string]string {
	return []map[string]string{{"name": "uploads", "mount_path": "/srv/uploads", "from_service": owner}}
}

func imageService(name string, vols any) map[string]any {
	return map[string]any{"name": name, "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "volumes": vols}
}

// A service mounts another service's volume (from_service); the API applies the importer's
// rules (core.CheckVolumeShares) on create and patch, and an owner with followers cannot be
// deleted until they are gone.
func TestSharedVolumeAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var owner, follower core.Service
	c.must(201, "POST", base, imageService("web", []map[string]string{{"name": "uploads", "mount_path": "/data/uploads"}}), &owner)
	c.must(201, "POST", base, imageService("worker", sharedVol(owner.ID)), &follower)
	if len(follower.Volumes) != 1 || follower.Volumes[0].FromService != owner.ID || !follower.Stateful || follower.Replicas != 1 {
		t.Fatalf("follower %+v", follower)
	}
	var got core.Service
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+follower.ID, nil, &got)
	if got.Volumes[0].FromService != owner.ID {
		t.Fatalf("stored follower %+v", got.Volumes)
	}

	// Both sides carry the standing hint about file locks; a service outside the share does not.
	var solo core.Service
	c.must(201, "POST", base, imageService("solo", []map[string]string{{"name": "cache", "mount_path": "/cache"}}), &solo)
	for id, want := range map[string]bool{owner.ID: true, follower.ID: true, solo.ID: false} {
		var hints struct {
			Items []Hint `json:"items"`
		}
		c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+id+"/check", nil, &hints)
		has := slices.ContainsFunc(hints.Items, func(h Hint) bool {
			return h.Code == "shared_volume_locks" && h.Level == "warn" && strings.Contains(h.Message, core.SharedVolumeLocks)
		})
		if has != want {
			t.Fatalf("service %s: shared_volume_locks hint = %v, want %v: %+v", id, has, want, hints.Items)
		}
	}

	refused := func(name, method, path string, body any, field, msg string) {
		t.Helper()
		r := c.do(method, path, body)
		if r.status != 422 || r.errField() != field || !strings.Contains(string(r.body), msg) {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
	}
	refused("unknown owner", "POST", base, imageService("w2", sharedVol("svc_nosuchservice")), "volumes", "is not a service of this project")
	refused("malformed owner", "POST", base, imageService("w2", sharedVol("../../etc")), "volumes", "from_service must be the id")
	refused("missing owner volume", "POST", base, imageService("w2", []map[string]string{{"name": "media", "mount_path": "/m", "from_service": owner.ID}}), "volumes", "web has no volume named media")
	refused("follower of a follower", "POST", base, imageService("w2", []map[string]string{{"name": "uploads", "mount_path": "/m", "from_service": follower.ID}}), "volumes", "its own volumes cannot be shared")
	refused("follower replicas", "PATCH", "/orgs/"+w.orgA+"/services/"+follower.ID, map[string]any{"volume_overlap": true, "replicas": 2}, "volumes", "runs 2 replicas")
	refused("owner replicas", "PATCH", "/orgs/"+w.orgA+"/services/"+owner.ID, map[string]any{"volume_overlap": true, "replicas": 2}, "volumes", "web shares its volumes with worker, so it runs one replica")
	refused("owner drops the volume", "PATCH", "/orgs/"+w.orgA+"/services/"+owner.ID, map[string]any{"volumes": []any{}}, "volumes", "volume uploads is shared with worker; remove it from worker first")
	refused("owner renames the volume", "PATCH", "/orgs/"+w.orgA+"/services/"+owner.ID, map[string]any{"volumes": []map[string]string{{"name": "files", "mount_path": "/data/uploads"}}}, "volumes", "shared with worker")

	// Another project of the same org: its services are not this project's.
	var p2 struct {
		Project core.Project `json:"project"`
	}
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &p2)
	refused("cross-project owner", "POST", "/orgs/"+w.orgA+"/projects/"+p2.Project.ID+"/services", imageService("w3", sharedVol(owner.ID)), "volumes", "is not a service of this project")

	// The owner cannot go while a service mounts its volume; the follower can, and then the owner.
	r := c.do("DELETE", "/orgs/"+w.orgA+"/services/"+owner.ID, nil)
	if r.status != 409 || !strings.Contains(string(r.body), "web shares its volumes with worker") {
		t.Fatalf("delete owner: %d %s", r.status, r.body)
	}
	if r := c.do("DELETE", "/orgs/"+w.orgA+"/services/"+follower.ID, nil); r.status != 200 && r.status != 204 {
		t.Fatalf("delete follower: %d %s", r.status, r.body)
	}
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+owner.ID, nil, &got)
	if len(got.Volumes) != 1 || got.Volumes[0].Name != "uploads" {
		t.Fatalf("owner after its follower went: %+v", got.Volumes)
	}
	if r := c.do("DELETE", "/orgs/"+w.orgA+"/services/"+owner.ID, nil); r.status != 200 && r.status != 204 {
		t.Fatalf("delete owner without followers: %d %s", r.status, r.body)
	}
}

// Cross-tenant: a service id of another organization is not found as an owner (in either
// direction), so no org can mount another org's volume by naming its service.
func TestSharedVolumeCrossOrgRefused(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	b := newOrgB(t, h)
	var bOwner core.Service
	b.c.must(201, "POST", "/orgs/"+b.org+"/projects/"+b.project+"/services", imageService("b-web", []map[string]string{{"name": "uploads", "mount_path": "/data/uploads"}}), &bOwner)
	var aOwner core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", imageService("a-web", []map[string]string{{"name": "uploads", "mount_path": "/data/uploads"}}), &aOwner)

	for _, tc := range []struct {
		c      *client
		org    string
		prj    string
		target string
	}{
		{w.owner, w.orgA, w.project, bOwner.ID},
		{b.c, b.org, b.project, aOwner.ID},
	} {
		r := tc.c.do("POST", "/orgs/"+tc.org+"/projects/"+tc.prj+"/services", imageService("thief", sharedVol(tc.target)))
		if r.status != 422 || r.errField() != "volumes" || !strings.Contains(string(r.body), "is not a service of this project") {
			t.Fatalf("org %s mounting %s: %d %s", tc.org, tc.target, r.status, r.body)
		}
	}
	// A PATCH cannot sneak it in either.
	r := w.owner.do("PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"volumes": sharedVol(bOwner.ID)})
	if r.status != 422 || !strings.Contains(string(r.body), "is not a service of this project") {
		t.Fatalf("patch: %d %s", r.status, r.body)
	}
	var stored core.Service
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc, nil, &stored)
	if len(stored.Volumes) != 0 {
		t.Fatalf("refused patch stored volumes %+v", stored.Volumes)
	}
}
