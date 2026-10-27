package certs

import (
	"context"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"strings"
)

// Empty org AND project is a system scope, reached only by platform-admin APIs or
// the reconciler. It has its own store and master-key-bound provider ciphertext.
func (m *Manager) httpsConfig(ctx context.Context, org, project string) (*store.HTTPSConfig, error) {
	if org == "" && project == "" {
		return m.st.System().PlatformHTTPS(ctx)
	}
	if org == "" || project == "" {
		return nil, core.ErrNotFound
	}
	return m.st.Org(org).ProjectHTTPS(ctx, project)
}
func (m *Manager) putHTTPSConfig(ctx context.Context, c *store.HTTPSConfig) error {
	if c.OrgID == "" && c.ProjectID == "" {
		return m.st.System().PutPlatformHTTPS(ctx, c)
	}
	return m.st.Org(c.OrgID).PutProjectHTTPS(ctx, c)
}
func (m *Manager) httpsScopes(ctx context.Context) ([][2]string, error) {
	pairs, err := m.st.System().HTTPSProjects(ctx)
	if err != nil {
		return nil, err
	}
	return append(pairs, [2]string{"", ""}), nil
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
func (m *Manager) allowedCertificateName(org, project, name string) bool {
	base := strings.TrimPrefix(name, "*.")
	if org == "" && project == "" {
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
	err := m.mutateHTTPS(ctx, "", "", func(c *store.HTTPSConfig) error {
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
		c.DefaultProviderID = id
		return nil
	})
	if err == nil {
		m.DomainsChanged()
	}
	return err
}

func (m *Manager) ensurePlatformRequests(ctx context.Context, domains []core.Domain) error {
	c, err := m.httpsConfig(ctx, "", "")
	if err != nil || c.DefaultProviderID == "" || m.cfg.BaseDomain == "" {
		return err
	}
	names := []string{}
	seen := map[string]bool{}
	for _, r := range c.Requests {
		seen[r.Name] = true
	}
	for _, d := range domains {
		if (!d.Generated && !d.StorageEndpoint) || !withinDNSName(d.Hostname, m.cfg.BaseDomain) || d.Hostname == m.cfg.BaseDomain {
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
	for len(names) > 0 {
		n := min(20, len(names))
		if err := m.RequestCertificates(ctx, "", "", c.DefaultProviderID, names[:n]); err != nil {
			return err
		}
		names = names[n:]
	}
	return nil
}
