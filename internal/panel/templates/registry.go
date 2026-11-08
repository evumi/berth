package templates

import (
	"context"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/store"
)

// imageRegistry follows Docker's registry-versus-namespace rule. Make Docker Hub
// explicit only when attaching credentials, so deployment's host check stays exact.
func imageRegistry(image string) (host, explicit string) {
	first, _, slash := strings.Cut(image, "/")
	if slash && (strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost") || first != strings.ToLower(first)) {
		return strings.ToLower(first), image
	}
	if slash {
		return "docker.io", "docker.io/" + image
	}
	return "docker.io", "docker.io/library/" + image
}

func (in *Installer) applyRegistryCredentials(ctx context.Context, os store.OrgStore, plan *compose.Plan) error {
	byName := make(map[string]*compose.Planned, len(plan.Services))
	for _, p := range plan.Services {
		byName[p.ComposeName] = p
	}
	for name := range in.RegistryCredentials {
		p, ok := byName[name]
		if !ok {
			return &InputError{"registry_credentials." + name, "the template has no service with this Compose name"}
		}
		if p.Service.Source.Type != core.SourceImage {
			return &InputError{"registry_credentials." + name, "pull credentials require an image service"}
		}
	}
	var saved []core.RegistryCredential
	loaded := false
	for _, p := range plan.Services {
		if p.Service.Source.Type != core.SourceImage {
			continue
		}
		field := "registry_credentials." + p.ComposeName
		host, image := imageRegistry(p.Service.Source.Image)
		id, chosen := in.RegistryCredentials[p.ComposeName]
		if !chosen {
			if !loaded {
				var err error
				saved, err = os.RegistryCredentials(ctx)
				if err != nil {
					return err
				}
				loaded = true
			}
			for _, c := range saved {
				if !strings.EqualFold(c.Server, host) {
					continue
				}
				if id != "" {
					return &InputError{field, "multiple pull credentials match this image registry; choose one or explicitly select anonymous access"}
				}
				id = c.ID
			}
		}
		if id == "" {
			continue
		}
		if in.AuthorizeRegistryCredential != nil {
			if err := in.AuthorizeRegistryCredential(); err != nil {
				return err
			}
		}
		// Always re-read through the caller's organization, including IDs supplied by the client.
		cred, err := os.RegistryCredential(ctx, id)
		if err != nil {
			return err
		}
		if !strings.EqualFold(cred.Server, host) {
			return &InputError{field, "the image registry does not match the pull credential"}
		}
		p.Service.Source.RegistryCredentialID = id
		p.Service.Source.Image = image
	}
	return nil
}
