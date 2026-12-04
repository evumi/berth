package certs

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"strings"
)

// Empty org is platform scope, reached only by platform-admin APIs or the reconciler.
// org != "" is organization scope.
func (m *Manager) httpsConfig(ctx context.Context, org string) (*store.HTTPSConfig, error) {
	if org == "" {
		return m.st.System().PlatformHTTPS(ctx)
	}
	return m.st.Org(org).OrgHTTPS(ctx)
}
func (m *Manager) putHTTPSConfig(ctx context.Context, c *store.HTTPSConfig) error {
	if c.OrgID == "" {
		return m.st.System().PutPlatformHTTPS(ctx, c)
	}
	return m.st.Org(c.OrgID).PutOrgHTTPS(ctx, c)
}
func (m *Manager) httpsScopes(ctx context.Context) ([]string, error) {
	orgs, err := m.st.System().HTTPSOrgs(ctx)
	if err != nil {
		return nil, err
	}
	return append(orgs, ""), nil // platform scope at the end
}
func managedCertificate(plans []plan, id string) bool {
	for _, p := range plans {
		if p.id == id {
			return true
		}
	}
	return false
}
func withinDNSName(name, parent string) bool {
	return parent != "" && (name == parent || strings.HasSuffix(name, "."+parent))
}
func (m *Manager) allowedCertificateName(org, name string) bool {
	base := strings.TrimPrefix(name, "*.")
	if org == "" {
		// Platform DNS credentials manage the generated-domain namespace. The panel's
		// own hostname keeps its separate binding/verification workflow.
		return withinDNSName(base, m.cfg.BaseDomain)
	}
	if withinDNSName(base, m.cfg.BaseDomain) || core.CertificateCovers(name, m.cfg.BaseDomain) {
		return false
	}
	if m.cfg.BaseDomain == "" && withinDNSName(base, "sslip.io") {
		return false
	}
	for _, host := range m.extraHosts() {
		if withinDNSName(base, host) || core.CertificateCovers(name, host) {
			return false
		}
	}
	return true
}

func (m *Manager) SetPlatformDNSProvider(ctx context.Context, id string) error {
	_, err := m.SwitchPlatformDNSProvider(ctx, id, false)
	return err
}

// SwitchPlatformDNSProvider sets the default provider. With rebind, the requests that used the
// previous default move to the new one in the same write; otherwise only new requests use it.
// moved is how many requests changed provider.
func (m *Manager) SwitchPlatformDNSProvider(ctx context.Context, id string, rebind bool) (moved int, err error) {
	var requeued []string
	err = m.mutateHTTPS(ctx, "", func(c *store.HTTPSConfig) error {
		moved, requeued = 0, nil
		if id != "" {
			if m.cfg.BaseDomain == "" {
				return core.ErrInvalid
			}
			found := false
			for _, p := range c.Providers {
				found = found || p.ID == id
			}
			if !found {
				return core.ErrNotFound
			}
		}
		prev := c.DefaultProviderID
		c.DefaultProviderID = id
		if !rebind || id == "" || prev == "" || prev == id {
			return nil
		}
		for i := range c.Requests {
			r := &c.Requests[i]
			if r.ProviderID != prev {
				continue
			}
			if r.Status == "issuing" {
				return core.ErrConflict
			}
			if m.rebind(r, id) {
				requeued = append(requeued, r.ID)
			}
			moved++
		}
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

// dbCertificateName is the shared database external-access wildcard: *.db.<base>.
func dbCertificateName(base string) string { return "*.db." + base }

func (m *Manager) ensurePlatformRequests(ctx context.Context, domains []core.Domain, sandboxRoutes ...core.SandboxPreviewRoute) error {
	c, err := m.httpsConfig(ctx, "")
	if err != nil || c.DefaultProviderID == "" || m.cfg.BaseDomain == "" {
		return err
	}
	names := []string{}
	seen := map[string]bool{}
	for _, r := range c.Requests {
		seen[r.Name] = true
	}
	for _, d := range domains {
		if !d.UsesPlatformCertificate() || !withinDNSName(d.Hostname, m.cfg.BaseDomain) || d.Hostname == m.cfg.BaseDomain {
			continue
		}
		i := strings.IndexByte(d.Hostname, '.')
		if i < 0 {
			continue
		}
		name := "*." + d.Hostname[i+1:]
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	for _, rt := range sandboxRoutes {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rt.Hostname), "."))
		if !withinDNSName(host, m.cfg.BaseDomain) || host == m.cfg.BaseDomain {
			continue
		}
		i := strings.IndexByte(host, '.')
		if i < 0 {
			continue
		}
		name := "*." + host[i+1:]
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	if m.dbCertificateWanted(ctx, c) {
		name := dbCertificateName(m.cfg.BaseDomain)
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}
	for len(names) > 0 {
		n := min(20, len(names))
		if err := m.RequestCertificates(ctx, "", c.DefaultProviderID, names[:n]); err != nil {
			return err
		}
		names = names[n:]
	}
	return nil
}

// dbCertificateWanted reports whether the *.db.<BaseDomain> certificate should exist: a
// platform admin's explicit toggle, or the database external-access integration saying some
// database currently wants it. Either being true keeps the request; this never removes an
// existing one (same as every other auto-issuance toggle here).
func (m *Manager) dbCertificateWanted(ctx context.Context, c *store.HTTPSConfig) bool {
	if c.DBCertificate {
		return true
	}
	return m.cfg.DBCertificateNeeded != nil && m.cfg.DBCertificateNeeded(ctx)
}
