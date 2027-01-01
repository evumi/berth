package sandboxes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestBosunTemplateStoresDigest(t *testing.T) {
	const repo = "ghcr.io/evumi/berth-sandbox-bosun-codex"
	oldRef, newRef := repo+"@sha256:"+strings.Repeat("a", 64), repo+"@sha256:"+strings.Repeat("b", 64)
	ctx := context.Background()
	f := newFixture(t)
	f.picker.node.Arch = "amd64"
	node := f.picker.node
	f.st.nodes["node_1"] = &node
	digest, failure := strings.TrimPrefix(oldRef, repo+"@"), error(nil)
	f.mgr.imageDigest = func(_ context.Context, image string) (string, error) {
		if image != repo+":latest" {
			t.Errorf("resolved %s", image)
		}
		return digest, failure
	}
	str := func(s string) *string { return &s }
	create := func(in CreateInput) *core.Sandbox {
		t.Helper()
		sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", in)
		if err != nil {
			t.Fatal(err)
		}
		return sbx
	}
	sbx := create(CreateInput{Template: "bosun-codex"})
	var sent *agentpb.CreateSandbox
	for _, call := range f.agents.calls {
		if c := call.msg.GetCreateSandbox(); c != nil {
			sent = c
		}
	}
	if sbx.Image != oldRef || sent.GetImage() != oldRef || !sent.GetNestedSandbox() {
		t.Fatalf("created with %s, agent got %s", sbx.Image, sent.GetImage())
	}
	if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatal(err)
	}
	patch := func(in UpdateInput, want string) {
		t.Helper()
		got, err := f.mgr.UpdateImage(ctx, "org_a", "usr_1", sbx.ID, in)
		if err != nil || got.Image != want || got.ID != sbx.ID || got.VolumeName != sbx.VolumeName {
			t.Fatalf("image = %+v, %v; want %s", got, err, want)
		}
	}
	tpl := UpdateInput{Template: str("bosun-codex")}
	patch(tpl, oldRef)
	digest = strings.TrimPrefix(newRef, repo+"@")
	patch(tpl, newRef)
	patch(UpdateInput{Image: str(oldRef)}, oldRef)

	// The registry does not answer, or answers nonsense: a machine must still wake.
	failure = errors.New("unreachable")
	patch(tpl, oldRef)
	failure, digest = nil, "latest"
	patch(tpl, oldRef)
	if got := create(CreateInput{Template: "bosun-codex"}); got.Image != repo+":latest" {
		t.Fatalf("created offline with %s", got.Image)
	}

	// Other templates keep the tag the warm pool is filled with.
	if got := create(CreateInput{Template: "alpine"}); got.Image != "alpine:3.21" {
		t.Fatalf("alpine became %s", got.Image)
	}
}

func TestIsTemplateImage(t *testing.T) {
	bosun, _ := LookupTemplate("bosun-codex")
	alpine, _ := LookupTemplate("alpine")
	at := "@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		tpl   core.SandboxTemplate
		image string
		want  bool
	}{
		{bosun, bosun.Image, true},
		{bosun, "ghcr.io/evumi/berth-sandbox-bosun-codex" + at, true},
		{bosun, "ghcr.io/evumi/berth-sandbox-bosun-claude-code" + at, false},
		{bosun, "ghcr.io/evumi/berth-sandbox-bosun-codex:v1", false},
		{alpine, "alpine" + at, false},
	} {
		if got := isTemplateImage(tc.tpl, tc.image); got != tc.want {
			t.Errorf("%s %s = %v", tc.tpl.Key, tc.image, got)
		}
	}
}

func TestGHCRImageDigest(t *testing.T) {
	want := "sha256:" + strings.Repeat("c", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token" && r.URL.Query().Get("scope") == "repository:evumi/x:pull":
			_, _ = w.Write([]byte(`{"token":"anon"}`))
		case r.Method == http.MethodHead && r.URL.Path == "/v2/evumi/x/manifests/latest" &&
			r.Header.Get("Authorization") == "Bearer anon" && strings.Contains(r.Header.Get("Accept"), "image.index"):
			w.Header().Set("Docker-Content-Digest", want)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	resolve := ghcrImageDigest(srv.Client(), srv.URL)
	if got, err := resolve(context.Background(), "ghcr.io/evumi/x:latest"); err != nil || got != want {
		t.Fatalf("digest = %q, %v", got, err)
	}
	for _, image := range []string{"ghcr.io/evumi/x:gone", "ghcr.io/evumi/x", "alpine:3.21"} {
		if got, err := resolve(context.Background(), image); err == nil {
			t.Errorf("%s resolved to %q", image, got)
		}
	}
}
