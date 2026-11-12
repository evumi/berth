package docker

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// fakeImages is a node image store in front of a fake registry. A registry image is pullable
// by the listed usernames, or by anyone when public.
type fakeImages struct {
	local    map[string]string // ref -> image id
	labels   map[string]map[string]string
	arch     map[string]string // image id -> architecture (default: the node's)
	registry map[string]fakeRepo
	pulls    []string // "ref as user"
}

type fakeRepo struct {
	id     string
	public bool
	users  map[string]bool
}

func (f *fakeImages) inspectImage(_ context.Context, ref string) (string, map[string]string, bool, error) {
	id, ok := f.local[ref]
	if !ok && strings.HasPrefix(ref, "sha256:") {
		// Docker also resolves an image by its id.
		for _, v := range f.local {
			if v == ref {
				id, ok = v, true
			}
		}
	}
	if !ok {
		return "", nil, false, nil
	}
	return id, f.labels[id], true, nil
}

func (f *fakeImages) imagePlatform(_ context.Context, ref string) (string, string, bool, error) {
	id, _, ok, _ := f.inspectImage(context.Background(), ref)
	if !ok {
		return "", "", false, nil
	}
	if a, set := f.arch[id]; set {
		return "linux", a, true, nil
	}
	return "linux", nodeArch, true, nil
}

func (f *fakeImages) listImages(context.Context) ([]localImage, error) {
	var out []localImage
	for ref, id := range f.local {
		li := localImage{ID: id}
		if found := strings.Contains(ref, "@"); found {
			li.RepoDigests = []string{ref}
		}
		out = append(out, li)
	}
	return out, nil
}

func (f *fakeImages) pullImage(_ context.Context, ref string, auth *agentpb.RegistryAuth) error {
	user := auth.GetUsername()
	f.pulls = append(f.pulls, ref+" as "+user)
	repo, ok := f.registry[ref]
	if !ok {
		return errors.New("manifest unknown")
	}
	if !repo.public && (user == "" || !repo.users[user] || auth.GetPassword() != "pw-"+user) {
		return errors.New("unauthorized")
	}
	f.local[ref] = repo.id
	return nil
}

func auth(user string) *agentpb.RegistryAuth {
	return &agentpb.RegistryAuth{Server: "reg.example", Username: user, Password: "pw-" + user}
}

func TestAdmitImageCachedPrivateImageNeedsOwnPull(t *testing.T) {
	ctx := context.Background()
	const priv = "reg.example/a/secret:1"
	f := &fakeImages{local: map[string]string{}, registry: map[string]fakeRepo{
		priv: {id: "sha256:aaa", users: map[string]bool{"alice": true}},
	}}
	l := NewPullLedger("", nil)

	if _, err := admitImage(ctx, f, l, priv, imageOwner{org: "orgA", project: "prj"}, auth("alice")); err != nil {
		t.Fatalf("orgA with its credentials: %v", err)
	}
	// The image is now cached. Another org without access must not get it from the cache.
	for _, a := range []*agentpb.RegistryAuth{nil, auth("bob")} {
		if _, err := admitImage(ctx, f, l, priv, imageOwner{org: "orgB", project: "prj"}, a); err == nil {
			t.Fatalf("orgB (auth %q) ran orgA's cached private image", a.GetUsername())
		}
	}
	// orgA again: no pull needed.
	n := len(f.pulls)
	if _, err := admitImage(ctx, f, l, priv, imageOwner{org: "orgA", project: "prj"}, auth("alice")); err != nil || len(f.pulls) != n {
		t.Fatalf("orgA second run: err=%v pulls %d -> %d", err, n, len(f.pulls))
	}
	// An image cached by someone else (a pre-pull, an older agent) is pulled for orgA once.
	f.local["reg.example/a/other:1"] = "sha256:bbb"
	f.registry["reg.example/a/other:1"] = fakeRepo{id: "sha256:bbb", users: map[string]bool{"alice": true}}
	if _, err := admitImage(ctx, f, l, "reg.example/a/other:1", imageOwner{org: "orgB", project: "prj"}, nil); err == nil {
		t.Fatal("orgB ran an unattributed cached private image")
	}
	if _, err := admitImage(ctx, f, l, "reg.example/a/other:1", imageOwner{org: "orgA", project: "prj"}, auth("alice")); err != nil {
		t.Fatal(err)
	}
	if got := f.pulls[len(f.pulls)-1]; got != "reg.example/a/other:1 as alice" {
		t.Fatalf("last pull %q", got)
	}
}

func TestAdmitImagePublicImages(t *testing.T) {
	ctx := context.Background()
	f := &fakeImages{local: map[string]string{}, registry: map[string]fakeRepo{
		"nginx:1.27": {id: "sha256:ccc", public: true},
		"redis:7":    {id: "sha256:ddd", public: true},
	}}
	l := NewPullLedger("", nil)
	if _, err := admitImage(ctx, f, l, "nginx:1.27", imageOwner{org: "orgA", project: "prj"}, nil); err != nil {
		t.Fatal(err)
	}
	n := len(f.pulls)
	if _, err := admitImage(ctx, f, l, "nginx:1.27", imageOwner{org: "orgB", project: "prj"}, nil); err != nil || len(f.pulls) != n {
		t.Fatalf("anonymously pulled image: err=%v, pulls %d -> %d (want no new pull)", err, n, len(f.pulls))
	}
	// Pulled with credentials: other orgs re-pull (anonymously here, which succeeds).
	if _, err := admitImage(ctx, f, l, "redis:7", imageOwner{org: "orgA", project: "prj"}, auth("alice")); err != nil {
		t.Fatal(err)
	}
	n = len(f.pulls)
	if _, err := admitImage(ctx, f, l, "redis:7", imageOwner{org: "orgB", project: "prj"}, nil); err != nil || len(f.pulls) != n+1 {
		t.Fatalf("err=%v pulls %d -> %d (want one pull)", err, n, len(f.pulls))
	}
}

func TestAdmitImageLocalBuildsAreNeverPulled(t *testing.T) {
	ctx := context.Background()
	f := &fakeImages{local: map[string]string{"berth/svc:dep": "sha256:eee"}, registry: map[string]fakeRepo{
		"berth/svc:dep2": {id: "x", public: true},
	}}
	l := NewPullLedger("", nil)
	if _, err := admitImage(ctx, f, l, "berth/svc:dep", imageOwner{org: "orgA", project: "prj"}, nil); err != nil {
		t.Fatal(err) // label check happens in imageOrgAllowed
	}
	if _, err := admitImage(ctx, f, l, "berth/svc:dep2", imageOwner{org: "orgA", project: "prj"}, nil); err == nil || len(f.pulls) != 0 {
		t.Fatalf("missing local build: err=%v pulls=%v", err, f.pulls)
	}
}

func TestPullLedgerPersists(t *testing.T) {
	p := filepath.Join(t.TempDir(), "image-pulls.json")
	l := NewPullLedger(p, nil)
	l.record("sha256:aaa", principalFor(imageOwner{org: "orgA", project: "prj"}, auth("alice")))
	l.record("sha256:bbb", principalFor(imageOwner{org: "orgA", project: "prj"}, nil))
	l2 := NewPullLedger(p, nil)
	if !l2.allowed("sha256:aaa", imageOwner{org: "orgA", project: "prj"}) || l2.allowed("sha256:aaa", imageOwner{org: "orgB", project: "prj"}) || !l2.allowed("sha256:bbb", imageOwner{org: "orgB", project: "prj"}) {
		t.Fatalf("reloaded ledger: %+v", l2.m)
	}
	if l2.allowed("sha256:aaa", imageOwner{}) {
		t.Fatal("empty org allowed")
	}
}

func TestImageRefsByIDRefused(t *testing.T) {
	id := strings.Repeat("0123456789abcdef", 4)
	for _, ref := range []string{"sha256:" + id, "SHA256:" + id, id, "0123456789ab", "a1b2c3", "sha256:abc"} {
		if _, err := parseImage(ref); !errors.Is(err, ErrInvalid) {
			t.Errorf("parseImage(%q) = %v, want ErrInvalid", ref, err)
		}
		req := &agentpb.RunContainer{InstanceId: "i", Name: "berth-i", Image: ref}
		if err := validateRun(req); !errors.Is(err, ErrInvalid) {
			t.Errorf("validateRun(%q) = %v, want ErrInvalid", ref, err)
		}
		if _, err := admitImage(context.Background(), &fakeImages{local: map[string]string{ref: "x"}}, NewPullLedger("", nil), ref, imageOwner{org: "orgA", project: "prj"}, nil); err == nil {
			t.Errorf("admitImage(%q) accepted an image id", ref)
		}
	}
	for _, ref := range []string{"nginx@sha256:" + id, "nginx:1.27@sha256:" + id, "reg:5000/a/b:" + id[:40], "library/abc123", "docker.io/library/a1b2c3"} {
		if _, err := parseImage(ref); err != nil {
			t.Errorf("parseImage(%q) = %v", ref, err)
		}
	}
}

// A private image one project pulled does not let another project of the same org run it;
// an org-wide entry from an older agent costs one pull with the project's own credentials.
func TestAdmitImagePerProject(t *testing.T) {
	ctx := context.Background()
	const priv = "reg.example/a/secret:1"
	f := &fakeImages{local: map[string]string{}, registry: map[string]fakeRepo{
		priv: {id: "sha256:aaa", users: map[string]bool{"alice": true}},
	}}
	l := NewPullLedger("", nil)
	a, b := imageOwner{org: "orgA", project: "prjA"}, imageOwner{org: "orgA", project: "prjB"}
	if _, err := admitImage(ctx, f, l, priv, a, auth("alice")); err != nil {
		t.Fatal(err)
	}
	for _, cred := range []*agentpb.RegistryAuth{nil, auth("mallory")} {
		if _, err := admitImage(ctx, f, l, priv, b, cred); err == nil {
			t.Fatalf("project B ran project A's private pull with %v", cred)
		}
	}
	n := len(f.pulls)
	if _, err := admitImage(ctx, f, l, priv, a, auth("alice")); err != nil || len(f.pulls) != n {
		t.Fatalf("project A re-pulled its own image: %v %v", err, f.pulls)
	}

	legacy := NewPullLedger("", nil)
	legacy.m["sha256:aaa"] = &ledgerEntry{Principals: []string{"org:orgA"}}
	n = len(f.pulls)
	if _, err := admitImage(ctx, f, legacy, priv, a, auth("alice")); err != nil || len(f.pulls) != n+1 {
		t.Fatalf("legacy org entry: err=%v pulls=%v", err, f.pulls[n:])
	}
	if !legacy.allowed("sha256:aaa", a) || legacy.allowed("sha256:aaa", b) {
		t.Fatal("re-pull not recorded for the project only")
	}
	if (imageOwner{org: "a/b", project: "c"}).principal() != "" || (imageOwner{org: "a", project: "b/c"}).principal() != "" {
		t.Fatal("ambiguous principal")
	}
}

func TestMissingProjectCannotReusePrivateLedger(t *testing.T) {
	l := NewPullLedger("", nil)
	l.record("private", "org:orgA")
	owner := ownerOf(map[string]string{LabelOrg: "orgA"})
	if l.allowed("private", owner) || principalFor(owner, auth("alice")) != "" {
		t.Fatal("missing project reused legacy org principal")
	}
	l.record("public", principalAnyone)
	if !l.allowed("public", owner) {
		t.Fatal("anonymous provenance lost")
	}
}
