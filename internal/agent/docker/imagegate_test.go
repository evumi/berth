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
	if !ok {
		return "", nil, false, nil
	}
	return id, f.labels[id], true, nil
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

	if _, err := admitImage(ctx, f, l, priv, "orgA", auth("alice")); err != nil {
		t.Fatalf("orgA with its credentials: %v", err)
	}
	// The image is now cached. Another org without access must not get it from the cache.
	for _, a := range []*agentpb.RegistryAuth{nil, auth("bob")} {
		if _, err := admitImage(ctx, f, l, priv, "orgB", a); err == nil {
			t.Fatalf("orgB (auth %q) ran orgA's cached private image", a.GetUsername())
		}
	}
	// orgA again: no pull needed.
	n := len(f.pulls)
	if _, err := admitImage(ctx, f, l, priv, "orgA", auth("alice")); err != nil || len(f.pulls) != n {
		t.Fatalf("orgA second run: err=%v pulls %d -> %d", err, n, len(f.pulls))
	}
	// An image cached by someone else (a pre-pull, an older agent) is pulled for orgA once.
	f.local["reg.example/a/other:1"] = "sha256:bbb"
	f.registry["reg.example/a/other:1"] = fakeRepo{id: "sha256:bbb", users: map[string]bool{"alice": true}}
	if _, err := admitImage(ctx, f, l, "reg.example/a/other:1", "orgB", nil); err == nil {
		t.Fatal("orgB ran an unattributed cached private image")
	}
	if _, err := admitImage(ctx, f, l, "reg.example/a/other:1", "orgA", auth("alice")); err != nil {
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
	if _, err := admitImage(ctx, f, l, "nginx:1.27", "orgA", nil); err != nil {
		t.Fatal(err)
	}
	n := len(f.pulls)
	if _, err := admitImage(ctx, f, l, "nginx:1.27", "orgB", nil); err != nil || len(f.pulls) != n {
		t.Fatalf("anonymously pulled image: err=%v, pulls %d -> %d (want no new pull)", err, n, len(f.pulls))
	}
	// Pulled with credentials: other orgs re-pull (anonymously here, which succeeds).
	if _, err := admitImage(ctx, f, l, "redis:7", "orgA", auth("alice")); err != nil {
		t.Fatal(err)
	}
	n = len(f.pulls)
	if _, err := admitImage(ctx, f, l, "redis:7", "orgB", nil); err != nil || len(f.pulls) != n+1 {
		t.Fatalf("err=%v pulls %d -> %d (want one pull)", err, n, len(f.pulls))
	}
}

func TestAdmitImageLocalBuildsAreNeverPulled(t *testing.T) {
	ctx := context.Background()
	f := &fakeImages{local: map[string]string{"berth/svc:dep": "sha256:eee"}, registry: map[string]fakeRepo{
		"berth/svc:dep2": {id: "x", public: true},
	}}
	l := NewPullLedger("", nil)
	if _, err := admitImage(ctx, f, l, "berth/svc:dep", "orgA", nil); err != nil {
		t.Fatal(err) // label check happens in imageOrgAllowed
	}
	if _, err := admitImage(ctx, f, l, "berth/svc:dep2", "orgA", nil); err == nil || len(f.pulls) != 0 {
		t.Fatalf("missing local build: err=%v pulls=%v", err, f.pulls)
	}
}

func TestPullLedgerPersists(t *testing.T) {
	p := filepath.Join(t.TempDir(), "image-pulls.json")
	l := NewPullLedger(p, nil)
	l.record("sha256:aaa", principalFor("orgA", auth("alice")))
	l.record("sha256:bbb", principalFor("orgA", nil))
	l2 := NewPullLedger(p, nil)
	if !l2.allowed("sha256:aaa", "orgA") || l2.allowed("sha256:aaa", "orgB") || !l2.allowed("sha256:bbb", "orgB") {
		t.Fatalf("reloaded ledger: %+v", l2.m)
	}
	if l2.allowed("sha256:aaa", "") {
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
		if _, err := admitImage(context.Background(), &fakeImages{local: map[string]string{ref: "x"}}, NewPullLedger("", nil), ref, "orgA", nil); err == nil {
			t.Errorf("admitImage(%q) accepted an image id", ref)
		}
	}
	for _, ref := range []string{"nginx@sha256:" + id, "nginx:1.27@sha256:" + id, "reg:5000/a/b:" + id[:40], "library/abc123", "docker.io/library/a1b2c3"} {
		if _, err := parseImage(ref); err != nil {
			t.Errorf("parseImage(%q) = %v", ref, err)
		}
	}
}
