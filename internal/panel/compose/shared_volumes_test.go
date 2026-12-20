package compose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func shareNotices(p *Plan) []Warning {
	var out []Warning
	for _, w := range p.Warnings {
		if w.Key == "volumes" && strings.Contains(w.Message, "shared:") {
			out = append(out, w)
		}
	}
	return out
}

// Mastodon's shape: web and sidekiq mount the same named volume. The first service in creation
// order (no depends_on between them: by name) owns it; the other mounts the owner's volume.
// Anonymous volumes and volumes only one service mounts stay the service's own.
func TestSharedNamedVolumeOwnerAndFollower(t *testing.T) {
	doc := `
services:
  mastodon-sidekiq:
    image: a:1
    volumes: [system:/mastodon/public/system, '/anon']
  mastodon:
    image: a:1
    ports: [3000]
    volumes: [system:/mastodon/public/system, solo:/solo, '/anon']
  mastodon-streaming:
    image: a:1
volumes:
  system: {}
  solo: {}
`
	p := parse(t, doc, Options{})
	web, sidekiq, streaming := find(p, "mastodon"), find(p, "mastodon-sidekiq"), find(p, "mastodon-streaming")
	if len(web.sharedFrom) != 0 || len(streaming.sharedFrom) != 0 {
		t.Fatalf("owner or bystander shares: %v %v", web.sharedFrom, streaming.sharedFrom)
	}
	if len(sidekiq.sharedFrom) != 1 || sidekiq.sharedFrom["system"] != "mastodon" {
		t.Fatalf("sidekiq shares %v, want system from mastodon", sidekiq.sharedFrom)
	}
	got := shareNotices(p)
	if len(got) != 1 || got[0].Service != "mastodon" || got[0].Message != "volume system is shared: mastodon owns it and mastodon-sidekiq mounts it; they run on mastodon's node, one replica each; "+core.SharedVolumeLocks {
		t.Fatalf("notices = %+v (all: %+v)", got, p.Warnings)
	}
	for _, w := range p.Warnings {
		if strings.Contains(w.Message, "not shared") {
			t.Fatalf("old warning still produced: %+v", w)
		}
	}
	if err := checkShares(p, "prj_x"); err != nil {
		t.Fatalf("plan does not validate: %+v", err)
	}
}

// A service another one depends_on is created first, so it owns the volume even when its name
// sorts later; a group of two volumes is owned by a service that mounts both, and a volume
// only the follower mounts stays its own.
func TestSharedVolumeOwnerFollowsCreationOrder(t *testing.T) {
	doc := `
services:
  a-worker:
    image: a:1
    depends_on: [z-server]
    volumes: [media:/media, templates:/templates, certs:/certs]
  z-server:
    image: a:1
    volumes: [media:/media, templates:/templates]
volumes: {media: {}, templates: {}, certs: {}}
`
	p := parse(t, doc, Options{})
	w := find(p, "a-worker")
	if len(w.sharedFrom) != 2 || w.sharedFrom["media"] != "z-server" || w.sharedFrom["templates"] != "z-server" {
		t.Fatalf("a-worker shares %v", w.sharedFrom)
	}
	got := shareNotices(p)
	if len(got) != 1 || !strings.HasPrefix(got[0].Message, "volumes media, templates are shared: z-server owns them and a-worker mounts them") {
		t.Fatalf("notices = %+v", got)
	}
}

func TestSharedVolumeGroupWithoutFullOwnerIsRefused(t *testing.T) {
	doc := `
services:
  a: {image: 'a:1', volumes: ['v1:/v1']}
  b: {image: 'a:1', volumes: ['v1:/v1', 'v2:/v2']}
  c: {image: 'a:1', volumes: ['v2:/v2', 'v3:/v3']}
  d: {image: 'a:1', volumes: ['v3:/v3']}
volumes: {v1: {}, v2: {}, v3: {}}
`
	_, err := Parse(context.Background(), []byte(doc), Options{})
	var ce *Error
	if !errors.As(err, &ce) || !strings.Contains(err.Error(), "volumes v1, v2, v3 are shared by a, b, c, d, but none of these services mounts all of them") {
		t.Fatalf("err = %v", err)
	}
}

// Apply creates the services, then points the follower's volume at the owner's id; the owner
// keeps its own volume.
func TestApplySharesVolumeWithOwnerID(t *testing.T) {
	ctx := context.Background()
	ms := memstore.New()
	u := &core.User{Email: "a@example.com", Name: "a"}
	if err := ms.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if err := ms.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "orga1", Name: "a"}, u.ID, &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	prj := &core.Project{ID: "prj_p", Slug: "p", Name: "p"}
	if _, err := ms.Org("org_a").CreateProject(ctx, prj); err != nil {
		t.Fatal(err)
	}
	p := parse(t, `
services:
  web: {image: 'a:1', volumes: ['uploads:/app/uploads']}
  worker: {image: 'a:1', volumes: ['uploads:/srv/uploads']}
volumes: {uploads: {}}
`, Options{})
	im := &Importer{Secrets: noSecrets{}, Validate: func(*core.Service) error { return nil }}
	if err := im.Check(ctx, ms.Org("org_a"), prj.ID, p); err != nil {
		t.Fatal(err)
	}
	created, err := im.Apply(ctx, ms, "org_a", prj.ID, "usr_x", p)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, c := range created {
		ids[c.Name] = c.ID
	}
	web, err := ms.Org("org_a").Service(ctx, ids["web"])
	if err != nil || len(web.Volumes) != 1 || web.Volumes[0].FromService != "" {
		t.Fatalf("owner %+v %v", web, err)
	}
	worker, err := ms.Org("org_a").Service(ctx, ids["worker"])
	if err != nil {
		t.Fatal(err)
	}
	want := core.Volume{Name: "uploads", MountPath: "/srv/uploads", FromService: web.ID}
	if len(worker.Volumes) != 1 || worker.Volumes[0] != want {
		t.Fatalf("follower volumes %+v, want %+v", worker.Volumes, want)
	}
	if created[1].Volumes[0].FromService != web.ID && created[0].Volumes[0].FromService != web.ID {
		t.Fatalf("Apply's result does not carry the share: %+v", created)
	}
}

// Check runs the same rules as the service API: a follower the template turned into two
// replicas is refused before anything is created.
func TestCheckRefusesInvalidShare(t *testing.T) {
	p := parse(t, `
services:
  web: {image: 'a:1', volumes: ['uploads:/app/uploads']}
  worker: {image: 'a:1', volumes: ['uploads:/srv/uploads']}
volumes: {uploads: {}}
`, Options{})
	find(p, "worker").Service.Replicas, find(p, "worker").Service.VolumeOverlap = 2, true
	probs := checkShares(p, "prj_x")
	if len(probs) != 1 || probs[0].Service != "worker" || !strings.Contains(probs[0].Message, "runs 2 replicas") {
		t.Fatalf("problems = %+v", probs)
	}
}

type noSecrets struct{}

func (noSecrets) EncryptVariable(_ context.Context, v *core.Variable, value []byte) error {
	v.Ciphertext, v.Nonce = append([]byte(nil), value...), []byte("n")
	return nil
}
