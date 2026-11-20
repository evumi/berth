package certs

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// ErrProviderInUse is returned by DeleteDNSProvider when removing the provider would leave
// certificates without credentials to renew.
type ErrProviderInUse struct {
	// Certificates counts requests in the provider's own scope; Default says it is the
	// platform's default provider. Both are solved by naming a replacement.
	Certificates int
	Default      bool
	// Shared says organizations' certificates renew through this platform provider. A
	// replacement does not help: each organization decides what its certificates use.
	Shared bool
}

func (e ErrProviderInUse) Error() string {
	switch {
	case e.Shared:
		return "organization certificates still renew through this shared provider"
	case e.Certificates == 0:
		return "this is the default provider; choose a replacement"
	}
	return fmt.Sprintf("%d certificate(s) still renew through this provider; choose a replacement", e.Certificates)
}

// rebind points r at provider pid. A certificate that is already issued keeps serving and
// keeps its status: only its next renewal changes. A failed or pending request is queued
// again at once, which is what reports whether the caller should clear its backoff.
func (m *Manager) rebind(r *store.CertificateRequest, pid string) (requeued bool) {
	r.ProviderID = pid
	r.UpdatedAt = m.cfg.Now()
	if r.Error == sharedRevokedError {
		r.Error = "" // it described the previous provider
	}
	if r.Status != "failed" && r.Status != "pending" {
		return false
	}
	r.Status = "pending"
	r.Error = ""
	r.RetryAt = time.Time{}
	return true
}

// usableProvider checks that provider may sign name in org's scope, by the same rules as a
// new request: org's own provider, or a platform provider shared to it for a name it owns.
func (m *Manager) usableProvider(ctx context.Context, org, provider, name string) error {
	scopeOrg, _, err := m.providerFor(ctx, org, provider)
	if err != nil {
		return err
	}
	return m.checkSharedNameOwned(ctx, org, name, scopeOrg == "" && org != "")
}

// SetCertificateProvider changes which DNS provider renews one certificate request, so a zone
// that moved to another DNS host does not have to wait for a failed renewal first. An order in
// flight keeps the credentials it started with, so the request is refused while one runs.
func (m *Manager) SetCertificateProvider(ctx context.Context, org, id, provider string) error {
	if provider == "" {
		return core.ErrInvalid
	}
	m.bindMu.RLock()
	defer m.bindMu.RUnlock()
	requeued := false
	err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
		requeued = false
		for i := range c.Requests {
			r := &c.Requests[i]
			if r.ID != id {
				continue
			}
			if r.ProviderID == provider {
				return nil
			}
			if r.Status == "issuing" {
				return core.ErrConflict
			}
			if err := m.usableProvider(ctx, org, provider, r.Name); err != nil {
				return err
			}
			requeued = m.rebind(r, provider)
			return nil
		}
		return core.ErrNotFound
	})
	if err != nil {
		return err
	}
	if requeued {
		m.succeeded(id)
	}
	m.DomainsChanged()
	return nil
}

// DeleteDNSProvider removes one of org's own providers and its sealed credentials. Requests
// that still use it move to replacement in the same write (and it becomes the platform's
// default if the deleted one was); without a replacement they block the deletion. moved is
// how many requests changed provider.
func (m *Manager) DeleteDNSProvider(ctx context.Context, org, id, replacement string) (moved int, err error) {
	if replacement == id {
		return 0, fmt.Errorf("replacement is the provider being deleted: %w", core.ErrInvalid)
	}
	// Organization requests live in their own rows, so the scan below and the delete are not
	// one write. bindMu keeps every path that points a request at a provider out meanwhile.
	// Deleting an organization's provider only binds its own requests (to the replacement).
	if org == "" {
		m.bindMu.Lock()
		defer m.bindMu.Unlock()
		orgs, err := m.st.System().HTTPSOrgs(ctx)
		if err != nil {
			return 0, err
		}
		for _, o := range orgs {
			cfg, err := m.httpsConfig(ctx, o)
			if err != nil {
				return 0, err
			}
			if slices.ContainsFunc(cfg.Requests, func(r store.CertificateRequest) bool { return r.ProviderID == id }) {
				return 0, ErrProviderInUse{Shared: true}
			}
		}
	} else {
		m.bindMu.RLock()
		defer m.bindMu.RUnlock()
	}
	// A replacement shared in from the platform only signs names the organization owns; its
	// domains are loaded once for every request that moves.
	owned := func(string) error { return nil }
	if replacement != "" {
		scopeOrg, _, err := m.providerFor(ctx, org, replacement)
		if err != nil {
			return 0, fmt.Errorf("replacement provider: %w", core.ErrInvalid)
		}
		if scopeOrg == "" && org != "" {
			if owned, err = m.ownedNames(ctx, org); err != nil {
				return 0, err
			}
		}
	}
	var requeued []string
	err = m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
		moved, requeued = 0, nil
		at := slices.IndexFunc(c.Providers, func(p store.DNSProvider) bool { return p.ID == id })
		if at < 0 {
			return core.ErrNotFound
		}
		uses := 0
		for _, r := range c.Requests {
			if r.ProviderID == id {
				uses++
			}
		}
		isDefault := c.DefaultProviderID == id
		if replacement == "" && (uses > 0 || isDefault) {
			return ErrProviderInUse{Certificates: uses, Default: isDefault}
		}
		if replacement != "" {
			for i := range c.Requests {
				r := &c.Requests[i]
				if r.ProviderID != id {
					continue
				}
				if r.Status == "issuing" {
					return core.ErrConflict
				}
				if err := owned(r.Name); err != nil {
					return err
				}
				if m.rebind(r, replacement) {
					requeued = append(requeued, r.ID)
				}
				moved++
			}
			if isDefault {
				c.DefaultProviderID = replacement
			}
		}
		c.Providers = slices.Delete(c.Providers, at, at+1)
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, rid := range requeued {
		m.succeeded(rid)
	}
	m.DomainsChanged()
	return moved, nil
}
