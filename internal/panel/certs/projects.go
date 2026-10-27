package certs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"golang.org/x/net/publicsuffix"
)

type providerKeys interface {
	SealOrgSecret(context.Context, string, string, string, []byte) ([]byte, []byte, error)
	OpenOrgSecret(context.Context, string, string, string, []byte, []byte) ([]byte, error)
}
type dnsIssuer interface {
	ObtainDNS(context.Context, []string, DNSCredentials) ([]byte, []byte, error)
}

func (m *Manager) mutateHTTPS(ctx context.Context, org, project string, fn func(*store.HTTPSConfig) error) error {
	for i := 0; i < 8; i++ {
		c, err := m.httpsConfig(ctx, org, project)
		if err != nil {
			return err
		}
		if err = fn(c); err != nil {
			return err
		}
		err = m.putHTTPSConfig(ctx, c)
		if !errors.Is(err, core.ErrConflict) {
			return err
		}
	}
	return core.ErrConflict
}

// DNSCredentials are encrypted as a single payload and never returned by read APIs.
type DNSCredentials struct {
	Kind      string `json:"kind"`
	Token     string `json:"token,omitempty"`
	KeyID     string `json:"key_id,omitempty"`
	KeySecret string `json:"key_secret,omitempty"`
}

func (c DNSCredentials) valid() bool {
	for _, v := range []string{c.Token, c.KeyID, c.KeySecret} {
		if len(v) > 4096 || strings.ContainsAny(v, "\r\n") {
			return false
		}
	}
	switch c.Kind {
	case "cloudflare":
		return c.Token != "" && c.KeyID == "" && c.KeySecret == ""
	case "alidns", "tencentcloud":
		return c.KeyID != "" && c.KeySecret != "" && c.Token == ""
	}
	return false
}
func (m *Manager) SaveDNSProvider(ctx context.Context, org, project, id, name string, input DNSCredentials) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 {
		return "", core.ErrInvalid
	}
	keys, ok := m.keys.(providerKeys)
	if !ok {
		return "", errors.New("DNS provider encryption unavailable")
	}
	if _, err := m.httpsConfig(ctx, org, project); err != nil {
		return "", err
	}
	create := id == ""
	if create {
		id = ids.New("dns")
	}
	replace := input.Token != "" || input.KeyID != "" || input.KeySecret != ""
	if input.Kind == "" {
		input.Kind = "cloudflare"
	}
	if (create || replace) && !input.valid() {
		return "", core.ErrInvalid
	}
	var cipher, nonce []byte
	if replace {
		raw, err := json.Marshal(input)
		if err != nil {
			return "", err
		}
		if org == "" && project == "" {
			cipher, nonce, err = m.keys.SealCertKey("dns-provider/platform/"+id, raw)
		} else {
			cipher, nonce, err = keys.SealOrgSecret(ctx, org, "dns-provider", project+"/"+id, raw)
		}
		if err != nil {
			return "", err
		}
	}
	err := m.mutateHTTPS(ctx, org, project, func(c *store.HTTPSConfig) error {
		for i := range c.Providers {
			p := &c.Providers[i]
			if p.ID != id {
				continue
			}
			if p.Kind != input.Kind {
				return core.ErrInvalid
			}
			p.Name = name
			if replace {
				p.Cipher, p.Nonce = cipher, nonce
			}
			p.UpdatedAt = m.cfg.Now()
			return nil
		}
		if !create {
			return core.ErrNotFound
		}
		if len(c.Providers) >= 10 {
			return core.ErrQuotaExceeded
		}
		c.Providers = append(c.Providers, store.DNSProvider{ID: id, Name: name, Kind: input.Kind, Cipher: cipher, Nonce: nonce, UpdatedAt: m.cfg.Now()})
		return nil
	})
	return id, err
}
func (m *Manager) providerCredentials(ctx context.Context, org, project, id string) (DNSCredentials, error) {
	c, err := m.httpsConfig(ctx, org, project)
	if err != nil {
		return DNSCredentials{}, err
	}
	keys, ok := m.keys.(providerKeys)
	if !ok {
		return DNSCredentials{}, errors.New("DNS provider encryption unavailable")
	}
	for _, p := range c.Providers {
		if p.ID == id {
			var raw []byte
			var err error
			if org == "" && project == "" {
				raw, err = m.keys.OpenCertKey("dns-provider/platform/"+id, p.Cipher, p.Nonce)
			} else {
				raw, err = keys.OpenOrgSecret(ctx, org, "dns-provider", project+"/"+id, p.Cipher, p.Nonce)
			}
			if err != nil {
				return DNSCredentials{}, err
			}
			var out DNSCredentials
			if err = json.Unmarshal(raw, &out); err != nil && p.Kind == "cloudflare" {
				out = DNSCredentials{Kind: "cloudflare", Token: string(raw)}
			}
			if out.Kind != p.Kind || !out.valid() {
				return DNSCredentials{}, core.ErrInvalid
			}
			return out, nil
		}
	}
	return DNSCredentials{}, core.ErrNotFound
}

// TestDNSProvider verifies token and zone read access. DNS edit rights are proved only by
// issuance. Never echo Cloudflare's response, request headers, or credential-bearing errors.
func (m *Manager) TestDNSProvider(ctx context.Context, org, project, id string) error {
	creds, err := m.providerCredentials(ctx, org, project, id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if creds.Kind != "cloudflare" {
		return testCloudDNS(ctx, creds)
	}
	hc := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range []string{"/user/tokens/verify", "/zones?per_page=1"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.cloudflare.com/client/v4"+path, nil)
		req.Header.Set("Authorization", "Bearer "+creds.Token)
		resp, err := hc.Do(req)
		if err != nil {
			return errors.New("Cloudflare connection failed or timed out; check network access")
		}
		var body struct {
			Success bool            `json:"success"`
			Result  json.RawMessage `json:"result"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || !body.Success {
			return errors.New("Cloudflare rejected access; use an active token with Zone:Read and DNS:Edit for the required zone")
		}
		if strings.HasPrefix(path, "/user/") {
			var result struct {
				Status string `json:"status"`
			}
			if json.Unmarshal(body.Result, &result) != nil || result.Status != "active" {
				return errors.New("Cloudflare token is not active")
			}
		} else {
			var zones []json.RawMessage
			if json.Unmarshal(body.Result, &zones) != nil || len(zones) == 0 {
				return errors.New("Cloudflare token cannot read any zones")
			}
		}
	}
	return nil
}
func NormalizeCertificateName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	base := strings.TrimPrefix(name, "*.")
	if len(name) > 253 || !hostRE.MatchString(base) {
		return "", core.ErrInvalid
	}
	for _, part := range strings.Split(base, ".") {
		if len(part) > 63 {
			return "", core.ErrInvalid
		}
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(base); err != nil {
		return "", fmt.Errorf("certificate name must be under a registrable domain: %w", core.ErrInvalid)
	}
	return name, nil
}
func (m *Manager) RequestCertificates(ctx context.Context, org, project, provider string, names []string) error {
	if len(names) == 0 || len(names) > 20 {
		return core.ErrInvalid
	}
	unique := []string{}
	seen := map[string]bool{}
	for _, raw := range names {
		name, err := NormalizeCertificateName(raw)
		if err != nil {
			return err
		}
		if !m.allowedCertificateName(org, project, name) {
			return fmt.Errorf("certificate name belongs to a different HTTPS scope: %w", core.ErrInvalid)
		}
		if !seen[name] {
			unique = append(unique, name)
			seen[name] = true
		}
	}
	err := m.mutateHTTPS(ctx, org, project, func(c *store.HTTPSConfig) error {
		found := false
		for _, p := range c.Providers {
			found = found || p.ID == provider
		}
		if !found {
			return core.ErrNotFound
		}
		for _, name := range unique {
			exists := false
			for i := range c.Requests {
				r := &c.Requests[i]
				if r.Name == name {
					if r.ProviderID != provider {
						if r.Status != "failed" && r.Status != "pending" {
							return core.ErrConflict
						}
						r.ProviderID = provider
						r.Status = "pending"
						r.Error = ""
						r.RetryAt = time.Time{}
						r.UpdatedAt = m.cfg.Now()
					}
					exists = true
					break
				}
			}
			if exists {
				continue
			}
			limit := 50
			if org == "" && project == "" {
				limit = 500
			}
			if len(c.Requests) >= limit {
				return core.ErrQuotaExceeded
			}
			c.Requests = append(c.Requests, store.CertificateRequest{ID: ids.New("crtproj"), ProviderID: provider, Name: name, Status: "pending", UpdatedAt: m.cfg.Now()})
		}
		return nil
	})
	if err == nil {
		if cfg, e := m.httpsConfig(ctx, org, project); e == nil {
			for _, r := range cfg.Requests {
				if seen[r.Name] && r.Status == "pending" {
					m.succeeded(r.ID)
				}
			}
		}
		m.DomainsChanged()
	}
	return err
}
func (m *Manager) RetryCertificate(ctx context.Context, org, project, id string) error {
	err := m.mutateHTTPS(ctx, org, project, func(c *store.HTTPSConfig) error {
		for i := range c.Requests {
			r := &c.Requests[i]
			if r.ID == id {
				if r.Status != "failed" {
					return core.ErrConflict
				}
				r.Status = "pending"
				r.RetryAt = time.Time{}
				r.Error = ""
				r.UpdatedAt = m.cfg.Now()
				return nil
			}
		}
		return core.ErrNotFound
	})
	if err == nil {
		m.succeeded(id)
		m.DomainsChanged()
	}
	return err
}
func (m *Manager) requestState(ctx context.Context, org, project, id, status, msg string, retry time.Time, attempt bool, expectedProvider ...string) error {
	return m.mutateHTTPS(ctx, org, project, func(c *store.HTTPSConfig) error {
		for i := range c.Requests {
			r := &c.Requests[i]
			if r.ID == id {
				if len(expectedProvider) > 0 && r.ProviderID != expectedProvider[0] {
					return core.ErrConflict
				}
				r.Status = status
				r.Error = msg
				r.RetryAt = retry
				r.UpdatedAt = m.cfg.Now()
				if attempt {
					r.Attempts++
				}
				return nil
			}
		}
		return core.ErrNotFound
	})
}

// Project requests join the same priority/rate-limit queue as platform and HTTP orders.
func (m *Manager) projectPlans(ctx context.Context, domains []core.Domain, certificates []core.Certificate) ([]plan, []core.Domain, error) {
	pairs, err := m.httpsScopes(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := []plan{}
	for _, pair := range pairs {
		cfg, err := m.httpsConfig(ctx, pair[0], pair[1])
		if err != nil {
			return nil, nil, err
		}
		for _, r := range cfg.Requests {
			r := r
			if !m.allowedCertificateName(pair[0], pair[1], r.Name) {
				continue
			}
			out = append(out, plan{id: r.ID, name: r.Name, dns01: true, orgID: pair[0], projectID: pair[1], request: &r})
		}
	}
	remaining := []core.Domain{}
	for _, d := range domains {
		svc, err := m.st.Org(d.OrgID).Service(ctx, d.ServiceID)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return nil, nil, err
		}
		best := -1
		if svc != nil {
			selected := core.SelectDomainCertificate(certificates, d, svc.ProjectID, m.cfg.Now())
			// A new request must not stop renewal of the certificate currently serving
			// traffic. Only a valid project certificate takes over from HTTP-01.
			if selected != nil && !managedCertificate(out, selected.ID) {
				remaining = append(remaining, d)
				continue
			}
			if selected == nil {
				hadLegacy := false
				for _, legacy := range m.plans([]core.Domain{d}) {
					for _, crt := range certificates {
						hadLegacy = hadLegacy || (crt.ID == legacy.id && len(crt.CertPEM) > 0)
					}
				}
				if hadLegacy {
					remaining = append(remaining, d)
					continue
				}
			}
			for i, p := range out {
				if (((d.Generated || d.StorageEndpoint) && p.orgID == "" && p.projectID == "") || (!(d.Generated || d.StorageEndpoint) && p.orgID == d.OrgID && p.projectID == svc.ProjectID)) && core.CertificateCovers(p.name, d.Hostname) {
					if selected != nil && p.id != selected.ID {
						continue
					}
					if best < 0 || p.name == d.Hostname {
						best = i
					}
				}
			}
		}
		if best < 0 {
			remaining = append(remaining, d)
		} else {
			out[best].domains = append(out[best].domains, d)
		}
	}
	return out, remaining, nil
}

// A process restart cannot resume the previous ACME call. Keep its lease to avoid
// immediately duplicating the order, but show a truthful, recoverable state.
func (m *Manager) recoverProjectIssuance(ctx context.Context) error {
	pairs, err := m.httpsScopes(ctx)
	if err != nil {
		return err
	}
	for _, p := range pairs {
		existing, err := m.httpsConfig(ctx, p[0], p[1])
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		pending := false
		for _, r := range existing.Requests {
			pending = pending || r.Status == "issuing"
		}
		if !pending {
			continue
		}
		if err := m.mutateHTTPS(ctx, p[0], p[1], func(c *store.HTTPSConfig) error {
			for i := range c.Requests {
				if c.Requests[i].Status == "issuing" {
					c.Requests[i].Status = "failed"
					c.Requests[i].Error = "Previous issuance was interrupted by a panel restart; automatic retry is scheduled."
					c.Requests[i].UpdatedAt = m.cfg.Now()
				}
			}
			return nil
		}); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	return nil
}
func (m *Manager) activateProjectCertificates(ctx context.Context) error {
	pairs, err := m.httpsScopes(ctx)
	if err != nil {
		return err
	}
	for _, p := range pairs {
		if err := m.mutateHTTPS(ctx, p[0], p[1], func(c *store.HTTPSConfig) error {
			for i := range c.Requests {
				r := &c.Requests[i]
				if r.Status == "deploying" {
					r.Status = "issued"
					r.Error = ""
					r.UpdatedAt = m.cfg.Now()
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
