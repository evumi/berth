package api

import (
	"crypto/x509"
	"encoding/pem"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Public metadata only. Never serialize the stored certificate row (it contains sealed keys),
// or unrelated SANs on a multi-name certificate belonging to another tenant.
type domainCertificate struct {
	Scope     string    `json:"scope"`
	ID        string    `json:"id"`
	Issuer    string    `json:"issuer"`
	Names     []string  `json:"names"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
	UpdatedAt time.Time `json:"updated_at"`
	Wildcard  bool      `json:"wildcard"`
}

type domainView struct {
	core.Domain
	Certificate *domainCertificate `json:"certificate,omitempty"`
	RetryAt     *time.Time         `json:"retry_at,omitempty"`
	// State: pending_dns | verifying | invalid_configuration | issuing_certificate |
	// certificate_active | error (domainState).
	State string `json:"state"`
	// Routing is where a generated hostname resolves, for generated domains only.
	Routing *generatedRouting `json:"routing,omitempty"`
}

func domainViews(ds []core.Domain, certs []core.Certificate, project string, now time.Time) []domainView {
	out := make([]domainView, 0, len(ds))
	for _, d := range ds {
		v := domainView{Domain: d}
		selected := core.SelectDomainCertificate(certs, d, project, now)
		for _, c := range certs {
			if selected == nil || c.ID != selected.ID {
				continue
			}
			block, _ := pem.Decode(c.CertPEM)
			if block == nil {
				break
			}
			leaf, err := x509.ParseCertificate(block.Bytes)
			if err != nil || leaf.VerifyHostname(d.Hostname) != nil {
				break
			}
			if v.Certificate != nil && !leaf.NotAfter.After(v.Certificate.NotAfter) {
				break
			}
			info := &domainCertificate{ID: c.ID, Issuer: leaf.Issuer.CommonName, NotBefore: leaf.NotBefore, NotAfter: leaf.NotAfter, UpdatedAt: c.UpdatedAt, Names: []string{}}
			if len(leaf.Issuer.Organization) > 0 {
				info.Issuer = strings.Join(leaf.Issuer.Organization, ", ") + " / " + info.Issuer
			}
			for _, name := range leaf.DNSNames {
				one := &x509.Certificate{DNSNames: []string{name}}
				if one.VerifyHostname(d.Hostname) == nil {
					info.Names = append(info.Names, name)
					info.Wildcard = info.Wildcard || strings.HasPrefix(name, "*.")
				}
			}
			info.Scope = "project"
			if d.UsesPlatformCertificate() {
				info.Scope = "platform"
			}
			v.Certificate = info
		}
		if v.DNS != nil {
			dns := *v.DNS
			if dns.Expected == nil {
				dns.Expected = []core.DomainDNSRecord{}
			}
			if dns.Found == nil {
				dns.Found = []core.DomainDNSRecord{}
			}
			v.DNS = &dns
		}
		v.State = domainState(v.Domain)
		out = append(out, v)
	}
	return out
}
