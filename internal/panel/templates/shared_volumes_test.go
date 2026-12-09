package templates

import (
	"context"
	"testing"
)

// A template installs through compose, so two of its services that mount one named volume share
// it: the follower's volume names the owner (record item 40: web and worker sharing uploads).
func TestTemplateSharesNamedVolume(t *testing.T) {
	ctx := context.Background()
	ms, org, project, _, in := setup(t)
	tpl := &Template{ID: "shared-like", Compose: `services:
  web:
    image: nginx:1.27
    ports: [80]
    volumes: [uploads:/data/uploads]
  worker:
    image: nginx:1.27
    volumes: [uploads:/srv/uploads]
volumes:
  uploads: {}
`}
	res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, s := range res.Services {
		ids[s.Name] = s.ID
	}
	worker, err := ms.Org(org).Service(ctx, ids["worker"])
	if err != nil {
		t.Fatal(err)
	}
	if len(worker.Volumes) != 1 || worker.Volumes[0].FromService != ids["web"] || worker.Volumes[0].MountPath != "/srv/uploads" {
		t.Fatalf("worker volumes %+v, want uploads from %s", worker.Volumes, ids["web"])
	}
	web, err := ms.Org(org).Service(ctx, ids["web"])
	if err != nil || len(web.Volumes) != 1 || web.Volumes[0].FromService != "" {
		t.Fatalf("web volumes %+v %v", web, err)
	}
}
