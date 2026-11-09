package docker

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// A pinned platform image already on the node is used without the registry: under its own
// reference, pulled through a mirror (same repo digest, another name), or loaded with docker
// load (no repo digest; its content id). Only content that is provably the pinned digest and
// built for the node's platform counts. A tenant image always goes to the registry.
func TestAdmitPinnedPlatformImageWithoutRegistry(t *testing.T) {
	ctx := context.Background()
	defer func(a string) { nodeArch = a }(nodeArch)
	nodeArch = "amd64"
	_, dg, _ := cutDigest(core.HAProxyImage)
	amd := core.PinnedImageIDs(core.HAProxyImage, "amd64")
	arm := core.PinnedImageIDs(core.HAProxyImage, "arm64")
	pgAmd := core.PinnedImageIDs(core.PgBouncerImage, "amd64")
	cases := []struct {
		name    string
		image   string
		local   map[string]string
		arch    map[string]string
		wantRef string // "" = not taken from the store: the registry is asked
	}{
		{"own reference", core.HAProxyImage, map[string]string{core.HAProxyImage: "sha256:aaa"}, nil, core.HAProxyImage},
		{"mirror name", core.HAProxyImage, map[string]string{"mirror.example/library/haproxy@" + dg: "sha256:bbb"}, nil, "sha256:bbb"},
		{"docker load, classic store (config digest)", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": amd[1]}, nil, amd[1]},
		{"docker load, containerd store (platform manifest)", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": amd[0]}, nil, amd[0]},
		{"docker load, containerd store (index digest)", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": dg}, nil, dg},
		{"PgBouncer docker load, classic store", core.PgBouncerImage, map[string]string{"edoburu/pgbouncer:v1.26.1-p0": pgAmd[1]}, nil, pgAmd[1]},
		// Never: the same tag with other content, another platform's copy, or the right
		// digest built for another platform (pulled with --platform, a partial index).
		{"tag only, other content", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": "sha256:not-the-pinned-one"}, nil, ""},
		{"arm64 config on an amd64 node", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": arm[1]}, map[string]string{arm[1]: "arm64"}, ""},
		{"arm64 config id claiming amd64", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": arm[1]}, nil, ""},
		{"own reference, arm64 copy", core.HAProxyImage, map[string]string{core.HAProxyImage: "sha256:aaa"}, map[string]string{"sha256:aaa": "arm64"}, ""},
		{"index digest, arm64 copy", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": dg}, map[string]string{dg: "arm64"}, ""},
		{"mirror name, arm64 copy", core.HAProxyImage, map[string]string{"mirror.example/library/haproxy@" + dg: "sha256:bbb"}, map[string]string{"sha256:bbb": "arm64"}, ""},
		{"another pinned image's id", core.HAProxyImage, map[string]string{"haproxy:3.4.7-alpine": pgAmd[1]}, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeImages{local: tc.local, arch: tc.arch, registry: map[string]fakeRepo{}}
			ref, _, err := admit(ctx, f, NewPullLedger("", nil), tc.image, imageOwner{org: "o", project: "p"}, nil)
			if tc.wantRef == "" {
				if err == nil || len(f.pulls) != 1 {
					t.Fatalf("taken from the store: ref %q err %v pulls %v", ref, err, f.pulls)
				}
				return
			}
			if err != nil || ref != tc.wantRef || len(f.pulls) != 0 {
				t.Fatalf("ref %q err %v pulls %v", ref, err, f.pulls)
			}
		})
	}
	// A tenant image with the same shape is never taken from the store under another name.
	const tenant = "reg.example/a/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	f := &fakeImages{local: map[string]string{"reg.example/b/copy@sha256:1111111111111111111111111111111111111111111111111111111111111111": "sha256:ccc"},
		registry: map[string]fakeRepo{tenant: {id: "sha256:ccc", public: true}}}
	if ref, _, err := admit(ctx, f, NewPullLedger("", nil), tenant, imageOwner{org: "o", project: "p"}, nil); err != nil || ref != tenant || len(f.pulls) != 1 {
		t.Fatalf("tenant image: ref %q err %v pulls %v", ref, err, f.pulls)
	}
}

// Node cleanup keeps every local copy of a pinned image (any platform, any name), since an
// offline node got it by docker load or through a mirror and cannot pull it back.
func TestPinnedLocalKeptByCleanup(t *testing.T) {
	_, dg, _ := cutDigest(core.ProxySQLImage)
	for _, tc := range []struct {
		name string
		im   localImage
		want bool
	}{
		{"loaded PgBouncer (config id)", localImage{ID: core.PinnedImageIDs(core.PgBouncerImage, "amd64")[1]}, true},
		{"loaded HAProxy arm64 (manifest id)", localImage{ID: core.PinnedImageIDs(core.HAProxyImage, "arm64")[0]}, true},
		{"ProxySQL index id", localImage{ID: dg}, true},
		{"ProxySQL through a mirror", localImage{ID: "sha256:eee", RepoDigests: []string{"mirror.example/proxysql/proxysql@" + dg}}, true},
		{"a tenant image", localImage{ID: "sha256:fff", RepoDigests: []string{"reg.example/a/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"}}, false},
	} {
		if got := pinnedLocal(tc.im); got != tc.want {
			t.Fatalf("%s: %v", tc.name, got)
		}
	}
}

func cutDigest(ref string) (string, string, bool) {
	for i := len(ref) - 1; i >= 0; i-- {
		if ref[i] == '@' {
			return ref[:i], ref[i+1:], true
		}
	}
	return ref, "", false
}
