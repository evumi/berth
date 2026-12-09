package api

import (
	"context"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Platform-managed services (core.Service.Platform: the project's Valkey behind kv, queues and
// alarms) belong to the capabilities, not to the service API: the API sees the store through
// userStore, where they, their deployments, instances and variables do not exist. Only
// .../capabilities shows (and turns on and off) the Valkey; the orchestrator, the teardown and
// the capabilities manager use the real store.

type userStore struct{ store.Store }

func (s userStore) Org(orgID string) store.OrgStore { return userOrg{s.Store.Org(orgID)} }

func (s userStore) Tx(ctx context.Context, fn func(store.Store) error) error {
	return s.Store.Tx(ctx, func(t store.Store) error { return fn(userStore{t}) })
}

type userOrg struct{ store.OrgStore }

func hidden(id string) error { return fmt.Errorf("service %s: %w", id, core.ErrNotFound) }

func (o userOrg) platform(ctx context.Context, serviceID string) bool {
	svc, err := o.OrgStore.Service(ctx, serviceID)
	return err == nil && svc.Platform != "" && svc.Platform != core.PlatformD2
}

func (o userOrg) Service(ctx context.Context, id string) (*core.Service, error) {
	svc, err := o.OrgStore.Service(ctx, id)
	if err == nil && svc.Platform != "" && svc.Platform != core.PlatformD2 {
		return nil, hidden(id)
	}
	return svc, err
}

func visible(svcs []core.Service) []core.Service {
	out := svcs[:0]
	for _, s := range svcs {
		if s.Platform == "" || s.Platform == core.PlatformD2 {
			out = append(out, s)
		}
	}
	return out
}

func (o userOrg) Services(ctx context.Context, projectID string) ([]core.Service, error) {
	svcs, err := o.OrgStore.Services(ctx, projectID)
	return visible(svcs), err
}

func (o userOrg) ServicesByRepo(ctx context.Context, repo core.RepoRef) ([]core.Service, error) {
	svcs, err := o.OrgStore.ServicesByRepo(ctx, repo)
	return visible(svcs), err
}

func (o userOrg) ServicesByConnection(ctx context.Context, connectionID string) ([]core.Service, error) {
	svcs, err := o.OrgStore.ServicesByConnection(ctx, connectionID)
	return visible(svcs), err
}

func (o userOrg) CountServices(ctx context.Context) (int, error) {
	n, err := o.OrgStore.CountServices(ctx)
	if err != nil {
		return n, err
	}
	ps, err := o.OrgStore.Projects(ctx)
	if err != nil {
		return n, err
	}
	for _, p := range ps {
		all, err := o.OrgStore.Services(ctx, p.ID)
		if err != nil {
			return n, err
		}
		for _, svc := range all {
			if svc.Platform == core.PlatformValkey {
				n--
			}
		}
	}
	return n, nil
}

// Variables leaves out the variables of platform services (their credentials).
func (o userOrg) Variables(ctx context.Context, envID string) ([]core.Variable, error) {
	vs, err := o.OrgStore.Variables(ctx, envID)
	if err != nil {
		return nil, err
	}
	out := vs[:0]
	known := map[string]bool{}
	for _, v := range vs {
		if v.ServiceID != "" {
			p, ok := known[v.ServiceID]
			if !ok {
				p = o.platform(ctx, v.ServiceID)
				known[v.ServiceID] = p
			}
			if p {
				continue
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (o userOrg) Variable(ctx context.Context, id string) (*core.Variable, error) {
	v, err := o.OrgStore.Variable(ctx, id)
	if err == nil && v.ServiceID != "" && o.platform(ctx, v.ServiceID) {
		return nil, fmt.Errorf("variable %s: %w", id, core.ErrNotFound)
	}
	return v, err
}

func (o userOrg) Deployment(ctx context.Context, id string) (*core.Deployment, error) {
	d, err := o.OrgStore.Deployment(ctx, id)
	if err == nil && o.platform(ctx, d.ServiceID) {
		return nil, fmt.Errorf("deployment %s: %w", id, core.ErrNotFound)
	}
	return d, err
}

func (o userOrg) BuildLog(ctx context.Context, deploymentID string) ([]byte, error) {
	if _, err := o.Deployment(ctx, deploymentID); err != nil {
		return nil, err
	}
	return o.OrgStore.BuildLog(ctx, deploymentID)
}

func (o userOrg) DeployEvents(ctx context.Context, deploymentID string) ([]core.DeployEvent, error) {
	if _, err := o.Deployment(ctx, deploymentID); err != nil {
		return nil, err
	}
	return o.OrgStore.DeployEvents(ctx, deploymentID)
}

func (o userOrg) Instance(ctx context.Context, id string) (*core.Instance, error) {
	i, err := o.OrgStore.Instance(ctx, id)
	if err == nil && o.platform(ctx, i.ServiceID) {
		return nil, fmt.Errorf("instance %s: %w", id, core.ErrNotFound)
	}
	return i, err
}

// QuotaServices includes dedicated storage while keeping it hidden from service APIs.
func (o userOrg) QuotaServices(ctx context.Context, projectID string) ([]core.Service, error) {
	return o.OrgStore.Services(ctx, projectID)
}

// Domains hides domains of platform-managed services from user-facing APIs.
func (o userOrg) Domains(ctx context.Context, serviceID, envID string) ([]core.Domain, error) {
	if serviceID != "" && o.platform(ctx, serviceID) {
		return nil, hidden(serviceID)
	}
	ds, err := o.OrgStore.Domains(ctx, serviceID, envID)
	if err != nil || serviceID != "" {
		return ds, err
	}
	return o.visibleDomains(ctx, ds), nil
}

func (o userOrg) ProjectDomains(ctx context.Context, projectID string) ([]core.Domain, error) {
	ds, err := o.OrgStore.ProjectDomains(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return o.visibleDomains(ctx, ds), nil
}

func (o userOrg) visibleDomains(ctx context.Context, ds []core.Domain) []core.Domain {
	out := ds[:0]
	known := map[string]bool{}
	for _, d := range ds {
		p, ok := known[d.ServiceID]
		if !ok {
			p = o.platform(ctx, d.ServiceID)
			known[d.ServiceID] = p
		}
		if !p {
			out = append(out, d)
		}
	}
	return out
}

// Storage domains are managed through the bucket-scoped API, which also protects the
// generated endpoint from removal. In particular an attached service is otherwise visible.
func (o userOrg) DeleteDomain(ctx context.Context, id string) error {
	ps, err := o.OrgStore.Projects(ctx)
	if err != nil {
		return err
	}
	for _, p := range ps {
		svcs, err := o.OrgStore.Services(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, svc := range svcs {
			ds, err := o.OrgStore.Domains(ctx, svc.ID, "")
			if err != nil {
				return err
			}
			for _, d := range ds {
				if d.ID == id && isStorageDomain(d) {
					return hidden(id)
				}
			}
		}
	}
	return o.OrgStore.DeleteDomain(ctx, id)
}

// DeleteVariable keeps hidden platform services' variables unreachable through user APIs.
func (o userOrg) DeleteVariable(ctx context.Context, id string) error {
	ps, err := o.OrgStore.Projects(ctx)
	if err != nil {
		return err
	}
	for _, p := range ps {
		envs, err := o.OrgStore.Environments(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, e := range envs {
			vars, err := o.OrgStore.Variables(ctx, e.ID)
			if err != nil {
				return err
			}
			for _, v := range vars {
				if v.ID == id && v.ServiceID != "" && o.platform(ctx, v.ServiceID) {
					return hidden(id)
				}
			}
		}
	}
	return o.OrgStore.DeleteVariable(ctx, id)
}

func (o userOrg) ServicePublicPorts(ctx context.Context, serviceID string) ([]core.ServicePublicPort, error) {
	if o.platform(ctx, serviceID) {
		return nil, hidden(serviceID)
	}
	return o.OrgStore.ServicePublicPorts(ctx, serviceID)
}

func (o userOrg) SetServicePublicPorts(ctx context.Context, serviceID string, ports []core.ServicePublicPort) error {
	if o.platform(ctx, serviceID) {
		return hidden(serviceID)
	}
	return o.OrgStore.SetServicePublicPorts(ctx, serviceID, ports)
}

func (o userOrg) PublicPortHolds(ctx context.Context, serviceID string) ([]core.PublicPortHold, error) {
	if o.platform(ctx, serviceID) {
		return nil, hidden(serviceID)
	}
	return o.OrgStore.PublicPortHolds(ctx, serviceID)
}

func (o userOrg) ServiceFile(ctx context.Context, id string) (*core.ServiceFile, error) {
	f, err := o.OrgStore.ServiceFile(ctx, id)
	if err == nil && o.platform(ctx, f.ServiceID) {
		return nil, fmt.Errorf("service file %s: %w", id, core.ErrNotFound)
	}
	return f, err
}

func (o userOrg) ServiceFiles(ctx context.Context, environmentID, serviceID string) ([]core.ServiceFile, error) {
	if o.platform(ctx, serviceID) {
		return nil, hidden(serviceID)
	}
	return o.OrgStore.ServiceFiles(ctx, environmentID, serviceID)
}

func (o userOrg) SetServiceFile(ctx context.Context, f *core.ServiceFile) error {
	if o.platform(ctx, f.ServiceID) {
		return hidden(f.ServiceID)
	}
	return o.OrgStore.SetServiceFile(ctx, f)
}

func (o userOrg) DeleteServiceFile(ctx context.Context, id string) error {
	f, err := o.OrgStore.ServiceFile(ctx, id)
	if err == nil && o.platform(ctx, f.ServiceID) {
		return fmt.Errorf("service file %s: %w", id, core.ErrNotFound)
	}
	return o.OrgStore.DeleteServiceFile(ctx, id)
}
