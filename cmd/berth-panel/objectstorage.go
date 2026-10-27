package main

import (
	"context"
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
	for _, d := range ds {
		if d.StorageEndpoint {
			return d.Hostname, nil
		}
	}
	host := api.GeneratedHostname("s3-"+p.Slug, env.Name, o.Slug, baseDomain, publicIP)
	for attempt := 0; attempt < 3; attempt++ {
		h := host
		if attempt > 0 {
			first, rest, _ := strings.Cut(host, ".")
			if len(first) > 58 {
				first = first[:58]
			}
			h = strings.TrimRight(first, "-") + "-" + ids.Random(4) + "." + rest
		}
		err = os.CreateDomain(ctx, &core.Domain{ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: h, StorageEndpoint: true})
		if errors.Is(err, core.ErrConflict) {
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
