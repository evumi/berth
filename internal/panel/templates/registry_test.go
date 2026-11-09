package templates

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestTemplateImagesMetadata(t *testing.T) {
	body := `id: registry-test
name: Registry test
icon: box
description: {en: test, zh: test}
compose: |
  services:
    gateway:
      image: ghcr.io/acme/gateway:1
      ports: [8080]
    redis:
      image: redis:7
`
	all, err := load(fstest.MapFS{"catalog/registry.yaml": {Data: []byte(body)}})
	if err != nil {
		t.Fatal(err)
	}
	images := all[0].Images
	if len(images) != 2 || images["gateway"] != "ghcr.io/acme/gateway:1" || images["redis"] != "redis:7" {
		t.Fatalf("images: %v", images)
	}
}

func TestTemplateRegistryAutomaticMatching(t *testing.T) {
	ctx := context.Background()
	ms, org, project, _, in := setup(t)
	os := ms.Org(org)
	for _, c := range []core.RegistryCredential{{ID: "rcr_ghcr", Name: "GHCR", Server: "ghcr.io", Username: "bot"}, {ID: "rcr_hub", Name: "Docker Hub", Server: "docker.io", Username: "bot"}} {
		if err := os.CreateRegistryCredential(ctx, &c, store.SealedSecret{Cipher: []byte("not-read-by-installer"), Nonce: []byte("n")}); err != nil {
			t.Fatal(err)
		}
	}
	tpl := &Template{ID: "registry-test", Compose: `services:
  gateway:
    image: ghcr.io/acme/gateway:1
    ports: [8080]
  cache:
    image: redis:7
    ports: [6379]
  worker:
    image: acme/worker:2
    ports: [8080]
  public:
    image: quay.io/acme/public:3
    ports: [8080]
`}
	authorized := 0
	in.AuthorizeRegistryCredential = func() error { authorized++; return nil }
	dry, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if authorized != 3 {
		t.Fatalf("authorization checks: %d", authorized)
	}
	svcs, err := os.Services(ctx, project.ID)
	if err != nil || len(svcs) != 0 {
		t.Fatalf("dry run wrote services: %v", err)
	}
	want := map[string]string{"gateway": "rcr_ghcr", "cache": "rcr_hub", "worker": "rcr_hub", "public": ""}
	for _, p := range dry.Planned {
		if p.Service.Source.RegistryCredentialID != want[p.ComposeName] {
			t.Fatalf("wrong credential for %s", p.ComposeName)
		}
		if p.ComposeName == "cache" && p.Service.Source.Image != "docker.io/library/redis:7" {
			t.Fatal("Docker Hub library host not explicit")
		}
		if p.ComposeName == "worker" && p.Service.Source.Image != "docker.io/acme/worker:2" {
			t.Fatal("Docker Hub namespace not preserved")
		}
	}
	res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range res.Services {
		saved, err := os.Service(ctx, s.ID)
		if err != nil || saved.Source.RegistryCredentialID != want[s.Slug] {
			t.Fatalf("credential not persisted for %s: %v", s.Name, err)
		}
	}
}

func TestTemplateRegistryMatchesResolvedVariables(t *testing.T) {
	ctx := context.Background()
	ms, org, project, _, in := setup(t)
	if err := ms.Org(org).CreateRegistryCredential(ctx, &core.RegistryCredential{ID: "rcr_dynamic", Name: "private", Server: "ghcr.io", Username: "bot"}, store.SealedSecret{Cipher: []byte("sealed"), Nonce: []byte("n")}); err != nil {
		t.Fatal(err)
	}
	tpl := &Template{ID: "dynamic", Variables: []Variable{{Key: "REGISTRY", Required: true}}, Compose: "services: {app: {image: '${REGISTRY}/acme/app:1', ports: [8080]}}"}
	res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, map[string]string{"REGISTRY": "ghcr.io"}, true, nil)
	if err != nil || res.Planned[0].Service.Source.RegistryCredentialID != "rcr_dynamic" {
		t.Fatalf("resolved image not matched: %v", err)
	}
}

func TestTemplateRegistryRejectsGitChoices(t *testing.T) {
	_, org, project, _, in := setup(t)
	in.RegistryCredentials = map[string]string{"app": "rcr_unused"}
	_, err := in.Install(context.Background(), org, project.ID, "usr_x", &Template{ID: "git", Kind: "git"}, nil, true, nil)
	var input *InputError
	if !errors.As(err, &input) || input.Field != "registry_credentials" || !strings.Contains(input.Msg, "image") {
		t.Fatalf("git choice silently ignored: %v", err)
	}
}

func TestTemplateImageRegistry(t *testing.T) {
	for _, tc := range []struct {
		image    string
		host     string
		explicit string
	}{
		{image: "redis:7", host: "docker.io", explicit: "docker.io/library/redis:7"},
		{image: "acme/worker:2", host: "docker.io", explicit: "docker.io/acme/worker:2"},
		{image: "docker.io/library/redis:7", host: "docker.io", explicit: "docker.io/library/redis:7"},
		{image: "ghcr.io/acme/app:1", host: "ghcr.io", explicit: "ghcr.io/acme/app:1"},
		{image: "registry:5000/app:1", host: "registry:5000", explicit: "registry:5000/app:1"},
		{image: "localhost/app:1", host: "localhost", explicit: "localhost/app:1"},
		{image: "MYREGISTRY/app:1", host: "myregistry", explicit: "MYREGISTRY/app:1"},
		{image: "GHCR.IO/acme/app:1", host: "ghcr.io", explicit: "GHCR.IO/acme/app:1"},
	} {
		t.Run(tc.image, func(t *testing.T) {
			host, explicit := imageRegistry(tc.image)
			if host != tc.host || explicit != tc.explicit {
				t.Fatalf("image registry = %q, %q; want %q, %q", host, explicit, tc.host, tc.explicit)
			}
		})
	}
}

func TestCanonicalRegistryAliases(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"docker.io", "docker.io"},
		{"index.docker.io", "docker.io"},
		{"registry-1.docker.io", "docker.io"},
		{"Registry.Hub.Docker.com", "docker.io"},
		{"docker.io:443", "docker.io"},
		{"ghcr.io:443", "ghcr.io"},
		{"registry.example.com:5000", "registry.example.com:5000"},
		{"localhost", "localhost"},
	} {
		if got := canonicalRegistry(tc.in); got != tc.want {
			t.Errorf("canonicalRegistry(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTemplateRegistryAliasMatching(t *testing.T) {
	for _, tc := range []struct {
		name, server, image, wantImage string
	}{
		{"hub credential, short image", "index.docker.io", "redis:7", "index.docker.io/library/redis:7"},
		{"registry-1 credential, namespaced image", "registry-1.docker.io", "acme/worker:2", "registry-1.docker.io/acme/worker:2"},
		{"docker.io credential, index image", "docker.io", "index.docker.io/acme/worker:2", "docker.io/acme/worker:2"},
		{"default port credential", "ghcr.io:443", "ghcr.io/acme/app:1", "ghcr.io:443/acme/app:1"},
		{"default port image", "ghcr.io", "ghcr.io:443/acme/app:1", "ghcr.io/acme/app:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ms, org, project, _, in := setup(t)
			if err := ms.Org(org).CreateRegistryCredential(ctx, &core.RegistryCredential{ID: "rcr_alias", Name: "alias", Server: tc.server, Username: "bot"}, store.SealedSecret{Cipher: []byte("sealed"), Nonce: []byte("n")}); err != nil {
				t.Fatal(err)
			}
			tpl := &Template{ID: "alias", Compose: "services: {app: {image: '" + tc.image + "', ports: [8080]}}"}
			res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			src := res.Planned[0].Service.Source
			// Deployment compares the image's first segment with the credential verbatim.
			if src.RegistryCredentialID != "rcr_alias" || src.Image != tc.wantImage {
				t.Fatalf("source %+v", src)
			}
		})
	}
}

func TestTemplateRegistryMemberAutomaticMatchIsAnonymous(t *testing.T) {
	ctx := context.Background()
	ms, org, project, _, in := setup(t)
	if err := ms.Org(org).CreateRegistryCredential(ctx, &core.RegistryCredential{ID: "rcr_member", Name: "hub", Server: "docker.io", Username: "bot"}, store.SealedSecret{Cipher: []byte("sealed"), Nonce: []byte("n")}); err != nil {
		t.Fatal(err)
	}
	in.AuthorizeRegistryCredential = func() error { return errors.New("only owners can change image pull credentials") }
	tpl := &Template{ID: "member", Compose: "services: {app: {image: 'redis:7', ports: [6379]}}"}
	res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, true, nil)
	if err != nil {
		t.Fatalf("member install refused: %v", err)
	}
	if src := res.Planned[0].Service.Source; src.RegistryCredentialID != "" || src.Image != "redis:7" {
		t.Fatalf("member attached a credential: %+v", src)
	}
	warned := false
	for _, w := range res.Warnings {
		warned = warned || w.Key == "registry_credentials" && w.Service == "app"
	}
	if !warned {
		t.Fatalf("no warning: %+v", res.Warnings)
	}
	// An explicit choice is still an owner action.
	in.RegistryCredentials = map[string]string{"app": "rcr_member"}
	if _, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, true, nil); err == nil {
		t.Fatal("member explicit choice accepted")
	}
}
