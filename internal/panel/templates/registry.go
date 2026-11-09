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

// canonicalRegistry folds the spellings of one registry together so a saved credential
// matches however an image names it: Docker Hub's aliases and an explicit default HTTPS port.
func canonicalRegistry(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ":443")
	switch host {
	case "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		return "docker.io"
	}
	return host
}

// withRegistryHost rewrites an explicit image reference to name the registry exactly as the
// credential does, because deployment re-checks the credential against the image's first
// path segment verbatim.
func withRegistryHost(explicit, server string) string {
	_, rest, ok := strings.Cut(explicit, "/")
	if !ok {
		return explicit
	}
	return server + "/" + rest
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
			matches := 0
			for _, c := range saved {
				if canonicalRegistry(c.Server) == canonicalRegistry(host) {
					matches++
					id = c.ID
				}
			}
			if matches > 0 && in.AuthorizeRegistryCredential != nil && in.AuthorizeRegistryCredential() != nil {
				// Only owners attach credentials. A member's install keeps working as it did
				// before automatic matching: the image is pulled anonymously.
				plan.Warnings = append(plan.Warnings, compose.Warning{Service: p.ComposeName, Key: "registry_credentials",
					Message: "A saved pull credential matches this image registry, but only owners can attach it; the image is pulled anonymously. An owner can attach it in the service's source settings."})
				continue
			}
			if matches > 1 {
				return &InputError{field, "multiple pull credentials match this image registry; choose one or explicitly select anonymous access"}
			}
		}
		if id == "" {
			continue
		}
		if chosen && in.AuthorizeRegistryCredential != nil {
			if err := in.AuthorizeRegistryCredential(); err != nil {
				return err
			}
		}
		// Always re-read through the caller's organization, including IDs supplied by the client.
		cred, err := os.RegistryCredential(ctx, id)
		if err != nil {
			return err
		}
		if canonicalRegistry(cred.Server) != canonicalRegistry(host) {
			return &InputError{field, "the image registry does not match the pull credential"}
		}
		p.Service.Source.RegistryCredentialID = id
		p.Service.Source.Image = withRegistryHost(image, cred.Server)
	}
	return nil
}
