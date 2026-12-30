package certs

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// PurposeMesh is core.Certificate.Purpose of the mesh's own certificate.
const PurposeMesh = "mesh"

// meshCertID differs from the routing certificate of the same name (CertID): one purpose must
// never overwrite the other.
func meshCertID(host string) string { return CertID("mesh:" + host) }

func (m *Manager) meshPlans() []plan {
	if m.cfg.MeshHostsFunc == nil {
		return nil
	}
	var out []plan
	for _, h := range m.cfg.MeshHostsFunc() {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if !hostRE.MatchString(host) {
			continue
		}
		dns := m.issuer.DNS01() && m.cfg.BaseDomain != "" && strings.HasSuffix(host, "."+m.cfg.BaseDomain)
		out = append(out, plan{id: meshCertID(host), name: host, dns01: dns, purpose: PurposeMesh, noHostStatus: true})
	}
	return out
}

// MeshCertificate is what the manager has for a host of MeshHostsFunc.
type MeshCertificate struct {
	CertPEM, KeyPEM []byte // nil: none yet
	NotAfter        time.Time
	// Error is why the last order failed, RetryAt when the next one runs.
	Error   string
	RetryAt time.Time
}

// MeshCertificate returns the host's certificate with its private key, and the last failure.
func (m *Manager) MeshCertificate(ctx context.Context, host string) (MeshCertificate, error) {
	id := meshCertID(strings.ToLower(strings.TrimSuffix(host, ".")))
	var out MeshCertificate
	out.RetryAt, out.Error = m.retryState(id)
	cs, err := m.st.System().Certificates(ctx)
	if err != nil {
		return out, err
	}
	for _, c := range cs {
		if c.ID != id || len(c.CertPEM) == 0 {
			continue
		}
		return m.openMesh(c, out)
	}
	return out, nil
}

func (m *Manager) openMesh(c core.Certificate, out MeshCertificate) (MeshCertificate, error) {
	key, err := m.keys.OpenCertKey(c.ID, c.KeyCipher, c.KeyNonce)
	if err != nil {
		return out, fmt.Errorf("open the key of the mesh's certificate: %w", err)
	}
	out.CertPEM, out.KeyPEM, out.NotAfter = c.CertPEM, key, c.NotAfter
	return out, nil
}

// RetryMesh lets the next sync order a host's certificate although the last order failed: an
// admin asked again after fixing the cause.
func (m *Manager) RetryMesh(host string) {
	m.succeeded(meshCertID(strings.ToLower(strings.TrimSuffix(host, "."))))
	m.DomainsChanged()
}

// EnsureMeshRecord points a name under the platform domain at ip through the platform's DNS
// provider. A record that is already there is never changed: core.ErrConflict when it points
// elsewhere. core.ErrNotFound: no provider covers the name.
func (m *Manager) EnsureMeshRecord(ctx context.Context, host, ip string) error {
	hr, err := m.meshRecords(ctx, host)
	if err != nil {
		return err
	}
	recs, err := hr.api.aRecords(ctx, hr.zone, strings.ToLower(host))
	if err != nil {
		return err
	}
	for _, r := range recs {
		if r.ip == ip {
			return nil
		}
	}
	if len(recs) > 0 {
		return fmt.Errorf("%s already has an A record that points elsewhere: %w", host, core.ErrConflict)
	}
	return hr.api.createA(ctx, hr.zone, strings.ToLower(host), ip)
}

// MeshRecordManaged reports whether EnsureMeshRecord can create the name's record.
func (m *Manager) MeshRecordManaged(ctx context.Context, host string) bool {
	_, err := m.meshRecords(ctx, host)
	return err == nil
}

func (m *Manager) meshRecords(ctx context.Context, host string) (*hostRecords, error) {
	if !strings.HasSuffix(strings.ToLower(host), "."+strings.ToLower(m.cfg.BaseDomain)) || m.cfg.BaseDomain == "" {
		return nil, core.ErrNotFound
	}
	h, err := m.PlatformHostRecords(ctx)
	if err != nil {
		return nil, err
	}
	hr, ok := h.(*hostRecords)
	if !ok {
		return nil, core.ErrNotFound
	}
	return hr, nil
}
