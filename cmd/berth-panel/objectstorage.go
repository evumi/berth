package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/api"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/objectstorage"
	"github.com/evumi/berth/internal/panel/store"
)

// Keep deployment and the real S3 contract test on the same verified artifact.
const defaultStorageImage = objectstorage.Image

// A dedicated endpoint leaves an attached service's existing application domain intact.
// All environments share the source endpoint; bucket identities scope their data separately.
func ensureStorageDomain(ctx context.Context, st store.Store, org string, svc *core.Service, env *core.Environment, baseDomain, publicIP string, routes core.RouteRefresher, certs core.CertRequester) (string, error) {
	os := st.Org(org)
	p, err := os.Project(ctx, svc.ProjectID)
	if err != nil {
		return "", err
	}
	if env.ProjectID != p.ID {
		return "", core.ErrNotFound
	}
	o, err := os.Get(ctx)
	if err != nil {
		return "", err
	}
	ds, err := os.Domains(ctx, svc.ID, env.ID)
	if err != nil {
		return "", err
	}
	short := "s3." + o.Slug + "." + strings.ToLower(baseDomain)
	if baseDomain == "" {
		short = "s3-" + o.Slug + "." + publicIP + ".sslip.io"
	}
	legacy := api.GeneratedHostname("s3-"+p.Slug, env.Name, o.Slug, baseDomain, publicIP)
	first, rest, _ := strings.Cut(legacy, ".")
	if len(first) > 52 {
		first = first[:52]
	}
	hash := sha256.Sum256([]byte(p.ID + "/" + env.ID))
	fallback := strings.TrimRight(first, "-") + "-" + hex.EncodeToString(hash[:5]) + "." + rest
	// The global unique hostname constraint chooses one source for the short org name.
	// Every other project gets a deterministic fallback; no request can share its route.
	for _, h := range []string{short, legacy, fallback} {
		for _, d := range ds {
			if d.StorageEndpoint && !d.StorageCustom && d.Hostname == h {
				return h, nil
			}
		}
		err = os.CreateDomain(ctx, &core.Domain{ID: ids.New(ids.Domain), ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: h, StorageEndpoint: true})
		if errors.Is(err, core.ErrConflict) {
			// Another request for this same source may have inserted it concurrently.
			current, readErr := os.Domains(ctx, svc.ID, env.ID)
			if readErr != nil {
				return "", readErr
			}
			for _, d := range current {
				if d.StorageEndpoint && !d.StorageCustom && d.Hostname == h {
					return h, nil
				}
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if certs != nil {
			certs.DomainsChanged()
		}
		if routes != nil {
			_ = routes.RefreshRoutes(ctx)
		}
		return h, nil
	}
	return "", err
}
