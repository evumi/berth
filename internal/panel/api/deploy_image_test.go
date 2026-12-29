package api

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestDigestImage(t *testing.T) {
	dg := "sha256:" + strings.Repeat("ab", 32)
	sha := strings.Repeat("c", 40)
	image := func(ref string) *core.Service {
		return &core.Service{Source: core.Source{Type: core.SourceImage, Image: ref}}
	}
	git := &core.Service{Source: core.Source{Type: core.SourceGit}, Build: core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{ImageRepository: "ghcr.io/acme/web"}}}
	prod := &core.Environment{Kind: core.EnvProduction}
	cases := []struct {
		name  string
		svc   *core.Service
		env   *core.Environment
		image string
		ref   string
		want  string // "" is a refusal
	}{
		{"tagged service", image("ghcr.io/acme/web:latest"), prod, "ghcr.io/acme/web@" + dg, "", "ghcr.io/acme/web@" + dg},
		{"pinned service", image("ghcr.io/acme/web:v1@sha256:" + strings.Repeat("0", 64)), prod, "ghcr.io/acme/web@" + dg, sha, "ghcr.io/acme/web@" + dg},
		{"registry port", image("reg.example.com:5000/web:v1"), prod, "reg.example.com:5000/web@" + dg, "", "reg.example.com:5000/web@" + dg},
		{"Docker Hub spelled in full", image("nginx:1"), prod, "docker.io/library/nginx@" + dg, "", "nginx@" + dg},
		{"Docker Hub spelled short", image("index.docker.io/acme/web"), prod, "acme/web@" + dg, "", "index.docker.io/acme/web@" + dg},
		{"Git service built by Actions", git, prod, "ghcr.io/acme/web@" + dg, sha, "ghcr.io/acme/web@" + dg},

		{"another repository", image("ghcr.io/acme/web"), prod, "ghcr.io/evil/web@" + dg, "", ""},
		{"longer repository", image("ghcr.io/acme/web"), prod, "ghcr.io/acme/web/x@" + dg, "", ""},
		{"another host", image("ghcr.io/acme/web"), prod, "evil.example.com/acme/web@" + dg, "", ""},
		{"Docker Hub instead of the host", image("ghcr.io/acme/web"), prod, "acme/web@" + dg, "", ""},
		{"tag only", image("ghcr.io/acme/web"), prod, "ghcr.io/acme/web:latest", "", ""},
		{"tag and digest", image("ghcr.io/acme/web"), prod, "ghcr.io/acme/web:v1@" + dg, "", ""},
		{"bare digest", image("ghcr.io/acme/web"), prod, dg, "", ""},
		{"nothing", image("ghcr.io/acme/web"), prod, "", "", ""},
		{"short commit", image("ghcr.io/acme/web"), prod, "ghcr.io/acme/web@" + dg, "ccccccc", ""},
		{"Git service without the commit", git, prod, "ghcr.io/acme/web@" + dg, "", ""},
		{"Git service built by Berth", &core.Service{Source: core.Source{Type: core.SourceGit}}, prod, "ghcr.io/acme/web@" + dg, sha, ""},
		{"static site", &core.Service{Kind: core.ServiceKindStatic, Source: core.Source{Type: core.SourceStatic}}, prod, "ghcr.io/acme/web@" + dg, "", ""},
		{"database", &core.Service{Source: core.Source{Type: core.SourceDatabase, Image: "postgres:17"}}, prod, "postgres@" + dg, "", ""},
		{"pull request preview", image("ghcr.io/acme/web"), &core.Environment{Kind: core.EnvPreview, PRNumber: 3}, "ghcr.io/acme/web@" + dg, "", ""},
		{"Berth's own images", image("berth/x"), prod, "berth/x@" + dg, "", ""},
		{"panel registry", image("registry.example.com/x"), prod, "registry.example.com/x@" + dg, "", ""},
	}
	s := &server{d: Deps{RegistryAddr: func() string { return "registry.example.com" }}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.digestImage(tc.svc, tc.env, createDeploymentReq{Image: tc.image, Ref: tc.ref})
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestCreateDeploymentImageMode(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	var svc core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{
		"name": "site", "source": map[string]any{"type": "image", "image": "ghcr.io/acme/site:latest"}, "port": 80}, &svc)
	path := "/orgs/" + w.orgA + "/services/" + svc.ID
	image, sha := "ghcr.io/acme/site@sha256:"+strings.Repeat("ab", 32), strings.Repeat("c", 40)

	// Without the mode the image would be silently ignored, and something else deployed.
	w.owner.must(422, "POST", path+"/deployments", map[string]any{"environment_id": w.prod, "image": image}, nil)
	w.owner.must(422, "POST", path+"/deployments", map[string]any{"environment_id": w.prod, "mode": "redeploy", "image": image}, nil)
	var d core.Deployment
	w.owner.must(201, "POST", path+"/deployments", map[string]any{"environment_id": w.prod, "mode": "image", "image": image, "ref": sha}, &d)
	if d.Image != image || d.CommitSHA != sha || d.Trigger != "manual" || !d.IsRelease() {
		t.Fatalf("deployment %+v", d)
	}
	var after core.Service
	w.owner.must(200, "GET", path, nil, &after)
	if after.Source.Image != "ghcr.io/acme/site:latest" {
		t.Fatalf("the configured image changed to %q", after.Source.Image)
	}
}
