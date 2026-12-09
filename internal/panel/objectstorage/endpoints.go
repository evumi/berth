package objectstorage

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// endpointHost preserves the previous address during automatic hostname migration. A new
// address is selected only once the certificate manager has confirmed ingress deployment.
func (m *Manager) endpointHost(ctx context.Context, os store.OrgStore, d *document) (string, error) {
	current := d.PrimaryDomain
	if current == "" {
		current = d.DefaultDomain
	}
	if d.PrimaryExplicit || current == d.DefaultDomain || d.DefaultDomain == "" {
		return current, nil
	}
	domains, err := os.Domains(ctx, d.ServiceID, d.SourceEnvironmentID)
	if err != nil {
		return "", err
	}
	for _, domain := range domains {
		if domain.StorageEndpoint && domain.Hostname == d.DefaultDomain {
			ready, err := m.endpointReady(ctx, os, domain)
			if err != nil {
				return "", err
			}
			if ready {
				return domain.Hostname, nil
			}
		}
	}
	return current, nil
}

func (m *Manager) endpointReady(ctx context.Context, os store.OrgStore, domain core.Domain) (bool, error) {
	if domain.CertStatus != "issued" {
		return false, nil
	}
	svc, err := os.Service(ctx, domain.ServiceID)
	if err != nil {
		return false, err
	}
	certificates, err := m.Store.System().Certificates(ctx)
	if err != nil {
		return false, err
	}
	return core.SelectDomainCertificate(certificates, domain, svc.ProjectID, m.now()) != nil, nil
}

// AddEndpoint is called after the HTTP boundary validates a custom hostname against the
// platform namespace. It binds that host only to this project's verified source environment.
func (m *Manager) AddEndpoint(ctx context.Context, org, project, env, hostname string) (*core.Domain, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, _, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	exists, err := m.Store.System().StatusPageCustomDomainExists(ctx, hostname)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, &Error{http.StatusConflict, "conflict", "this hostname is already in use", "hostname"}
	}
	domain := &core.Domain{ID: ids.New(ids.Domain), OrgID: org, ServiceID: d.ServiceID,
		EnvironmentID: d.SourceEnvironmentID, Hostname: hostname, StorageEndpoint: true,
		StorageCustom: true, CertStatus: "pending", CreatedAt: m.now()}
	if err = os.CreateDomain(ctx, domain); err != nil {
		return nil, err
	}
	return domain, nil
}

func (m *Manager) SetPrimaryEndpoint(ctx context.Context, org, project, env, id string) (*View, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	domains, err := os.Domains(ctx, d.ServiceID, d.SourceEnvironmentID)
	if err != nil {
		return nil, err
	}
	for _, domain := range domains {
		if domain.ID != id || !domain.StorageEndpoint {
			continue
		}
		ready, err := m.endpointReady(ctx, os, domain)
		if err != nil {
			return nil, err
		}
		if !ready {
			return nil, &Error{http.StatusConflict, "not_ready", "Wait for the endpoint certificate to be issued and deployed before selecting it.", "domain_id"}
		}
		d.PrimaryDomain = domain.Hostname
		d.PrimaryExplicit = domain.Hostname != d.DefaultDomain
		if err = m.save(ctx, os, p.ID, d); err != nil {
			return nil, err
		}
		return m.view(ctx, os, p, e, d)
	}
	return nil, core.ErrNotFound
}

func (m *Manager) DeleteEndpoint(ctx context.Context, org, project, env, id string) error {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, _, err := m.scope(ctx, org, project, env)
	if err != nil {
		return err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return err
	}
	if err = enabled(d); err != nil {
		return err
	}
	domains, err := os.Domains(ctx, d.ServiceID, d.SourceEnvironmentID)
	if err != nil {
		return err
	}
	primary, err := m.endpointHost(ctx, os, d)
	if err != nil {
		return err
	}
	for _, domain := range domains {
		if domain.ID != id || !domain.StorageEndpoint {
			continue
		}
		if !domain.StorageCustom || domain.Hostname == d.DefaultDomain || domain.Hostname == primary {
			return invalid("domain", "The default and active storage endpoints cannot be removed. Select another primary endpoint first.")
		}
		return os.DeleteDomain(ctx, id)
	}
	return core.ErrNotFound
}
