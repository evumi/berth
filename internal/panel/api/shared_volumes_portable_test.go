package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/portable"
)

// An export names a shared volume's owner by slug (ids belong to one panel); an import creates
// the owner first and points the follower at the owner's new id, and refuses a follower whose
// owner is neither in the file nor in the target project.
func TestPortableSharedVolumes(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	ctx := context.Background()
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var owner, follower core.Service
	c.must(201, "POST", base, imageService("web", []map[string]string{{"name": "uploads", "mount_path": "/data/uploads"}}), &owner)
	c.must(201, "POST", base, imageService("worker", sharedVol(owner.ID)), &follower)

	doc, r := exportDoc(t, c, w.orgA, map[string]any{"project_ids": []string{w.project}})
	var exported []core.Volume
	for _, s := range doc.Projects[0].Services {
		if s.Slug == "worker" {
			exported = s.Volumes
		}
	}
	if len(exported) != 1 || exported[0].FromService != "web" {
		t.Fatalf("exported follower volumes %+v, want from_service web", exported)
	}

	target := newOrg(t, c, "Target")
	body := map[string]any{"document_text": string(r.body)}
	applied := importDoc(t, c, target, 200, body, false)
	if it := applied.find(t, "service", "worker"); it.Action != actionCreate {
		t.Fatalf("follower %+v", it)
	}
	ps, err := h.db.Org(target).Projects(ctx)
	must(t, err)
	svcs, err := h.db.Org(target).Services(ctx, ps[0].ID)
	must(t, err)
	ids := map[string]core.Service{}
	for _, s := range svcs {
		ids[s.Slug] = s
	}
	if got := ids["worker"].Volumes; len(got) != 1 || got[0].FromService != ids["web"].ID || got[0].FromService == owner.ID {
		t.Fatalf("imported follower volumes %+v, want from_service %s", got, ids["web"].ID)
	}
	// The same file again changes nothing (the stored id reads as the document's slug).
	if again := importDoc(t, c, target, 200, body, true); again.find(t, "service", "worker").Status != statusUnchanged {
		t.Fatalf("second import %+v", again.find(t, "service", "worker"))
	}

	// The follower alone, into an org without its owner: a conflict, nothing created.
	_, r2 := exportDoc(t, c, w.orgA, map[string]any{"service_ids": []string{follower.ID}})
	lone := newOrg(t, c, "Lone")
	plan := importDoc(t, c, lone, 200, map[string]any{"document_text": string(r2.body)}, false)
	if it := plan.find(t, "service", "worker"); it.Status != statusConflict || it.Reason != "it mounts volume uploads of web, which is neither imported nor a service of the target project" {
		t.Fatalf("follower without owner %+v", it)
	}
	if ps, _ := h.db.Org(lone).Projects(ctx); len(ps) == 1 {
		if svcs, _ := h.db.Org(lone).Services(ctx, ps[0].ID); len(svcs) != 0 {
			t.Fatalf("created %+v", svcs)
		}
	}
}

// Overwrite imports enforce checkVolumeShares and directPortExtraConflict before UpdateService.
func TestPortableOverwriteValidatesSharedVolumesAndDirectPorts(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	ctx := context.Background()
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"

	var owner, follower core.Service
	c.must(201, "POST", base, map[string]any{
		"name": "web", "volume_overlap": true,
		"source":  map[string]any{"type": "image", "image": "nginx:1.27"},
		"volumes": []map[string]string{{"name": "uploads", "mount_path": "/data/uploads"}},
	}, &owner)
	c.must(201, "POST", base, imageService("worker", sharedVol(owner.ID)), &follower)

	// Export web+worker, edit web to replicas: 2, and re-import with policy=overwrite.
	doc, _ := exportDoc(t, c, w.orgA, map[string]any{"project_ids": []string{w.project}})
	for i := range doc.Projects[0].Services {
		if doc.Projects[0].Services[i].Slug == "web" {
			doc.Projects[0].Services[i].Replicas = 2
		}
	}
	raw, err := portable.Marshal(doc, "json")
	must(t, err)
	applied := importDoc(t, c, w.orgA, 200, map[string]any{"document_text": string(raw), "conflict": "overwrite"}, false)
	if it := applied.find(t, "service", "web"); it.Status != statusConflict || it.Action != actionSkip || !strings.Contains(it.Reason, "shares its volumes") {
		t.Fatalf("overwrite owner replicas: %+v", it)
	}
	gotOwner, err := h.db.Org(w.orgA).Service(ctx, owner.ID)
	must(t, err)
	if gotOwner.Replicas != 1 {
		t.Fatalf("owner replicas mutated to %d", gotOwner.Replicas)
	}

	// Direct public port vs extra_ports conflict on overwrite import.
	var tcpSvc core.Service
	c.must(201, "POST", base, map[string]any{
		"name": "tcpapp", "port": 8080,
		"source": map[string]any{"type": "image", "image": "nginx:1.27"},
	}, &tcpSvc)
	must(t, h.db.Org(w.orgA).SetServicePublicPorts(ctx, tcpSvc.ID, []core.ServicePublicPort{{
		ID: "pp_1", OrgID: w.orgA, ServiceID: tcpSvc.ID, ContainerPort: 9000, HostPort: 30090,
		Protocol: core.PublicPortTCP, Mode: core.PublicPortDirect,
	}}))
	doc2, _ := exportDoc(t, c, w.orgA, map[string]any{"service_ids": []string{tcpSvc.ID}})
	doc2.Projects[0].Services[0].ExtraPorts = []int{9000}
	raw2, err := portable.Marshal(doc2, "json")
	must(t, err)
	applied2 := importDoc(t, c, w.orgA, 200, map[string]any{"document_text": string(raw2), "conflict": "overwrite"}, false)
	if it := applied2.find(t, "service", "tcpapp"); it.Status != statusConflict || it.Action != actionSkip || !strings.Contains(it.Reason, "9000") {
		t.Fatalf("overwrite direct/extra port clash: %+v", it)
	}
	gotTCP, err := h.db.Org(w.orgA).Service(ctx, tcpSvc.ID)
	must(t, err)
	if len(gotTCP.ExtraPorts) != 0 {
		t.Fatalf("extra_ports mutated to %v", gotTCP.ExtraPorts)
	}
}
