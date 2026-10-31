package core

import (
	"strings"
	"time"
)

// UsesPlatformCertificate keeps legacy S3 endpoints in the platform's DNS scope.
func (d Domain) UsesPlatformCertificate() bool {
	return d.Generated || d.StorageEndpoint && !d.StorageCustom
}

// Generated hostnames belong to the platform, never to a tenant's DNS provider.
func SelectDomainCertificate(cs []Certificate, domain Domain, project string, now time.Time) *Certificate {
	org := domain.OrgID
	if domain.UsesPlatformCertificate() {
		org, project = "", ""
	}
	return SelectCertificate(cs, org, project, domain.Hostname, now)
}

// CertificateCovers follows TLS wildcard rules: only one label, never the apex.
func CertificateCovers(name, host string) bool {
	name = strings.ToLower(name)
	host = strings.ToLower(host)
	if name == host {
		return true
	}
	if !strings.HasPrefix(name, "*.") {
		return false
	}
	suffix := name[1:]
	return strings.HasSuffix(host, suffix) && !strings.Contains(strings.TrimSuffix(host, suffix), ".") && len(host) > len(suffix)
}

// SelectCertificate prefers a project's managed certificate, then exact names, then expiry.
// Platform certificates retain their legacy shared scope. This is configuration selection;
// Traefik terminates TLS in its shared default certificate store.
// Org isolation: org cert (OrgID!="" && ProjectID=="") only for same OrgID;
// project cert (ProjectID!="") only for same ProjectID.
// Platform cert (OrgID=="" && ProjectID=="") is filtered by SelectDomainCertificate via its UsesPlatformCertificate check.
func SelectCertificate(cs []Certificate, org, project, host string, now time.Time) *Certificate {
	var best *Certificate
	score := -1
	for i := range cs {
		c := &cs[i]
		// A purpose-specific certificate (the *.db.<base> one) never serves HTTP routes.
		if len(c.CertPEM) == 0 || !c.NotAfter.After(now) || c.Purpose != "" {
			continue
		}
		if c.ProjectID != "" {
			if c.OrgID != org || c.ProjectID != project {
				continue
			}
		} else if c.OrgID != "" {
			if c.OrgID != org {
				continue
			}
		}
		// Platform certificate (OrgID=="" && ProjectID=="") is allowed as fallback here;
		// SelectDomainCertificate enforces UsesPlatformCertificate via call-time adjustment.
		n := -1
		for _, name := range c.Domains {
			if CertificateCovers(name, host) {
				v := 0
				if name == host {
					v++
				}
				if c.DNSManaged {
					v += 2
				}
				if c.ProjectID != "" {
					v += 4
				}
				if v > n {
					n = v
				}
			}
		}
		if n >= 0 && (n > score || n == score && (best == nil || c.NotAfter.After(best.NotAfter))) {
			best = c
			score = n
		}
	}
	return best
}
