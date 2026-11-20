package certs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/audit"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"golang.org/x/exp/slices"
	"golang.org/x/net/publicsuffix"
)

type providerKeys interface {
	SealOrgSecret(context.Context, string, string, string, []byte) ([]byte, []byte, error)
	OpenOrgSecret(context.Context, string, string, string, []byte, []byte) ([]byte, error)
}
type dnsIssuer interface {
	ObtainDNS(context.Context, []string, DNSCredentials) ([]byte, []byte, error)
}

func providerHash(kind string, creds DNSCredentials) string {
	// Normalize and hash credentials to detect duplicates
	raw, _ := json.Marshal(DNSCredentials{Kind: kind, Token: creds.Token, KeyID: creds.KeyID, KeySecret: creds.KeySecret})
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func (m *Manager) mutateHTTPS(ctx context.Context, org string, fn func(*store.HTTPSConfig) error) error {
	for range 8 {
		c, err := m.httpsConfig(ctx, org)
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
	// Baidu Cloud DNS advanced settings; 0 = default (TXT TTL 300s, propagation 120s). Sealed
	// with the keys: changing them means re-entering the key pair, and a key rotation that
	// leaves them 0 keeps the stored values (SaveDNSProvider).
	TTL                int `json:"ttl,omitempty"`
	PropagationTimeout int `json:"propagation_timeout,omitempty"` // seconds
}

func (c DNSCredentials) valid() bool {
	for _, v := range []string{c.Token, c.KeyID, c.KeySecret} {
		if len(v) > 4096 || strings.ContainsAny(v, "\r\n") {
			return false
		}
	}
	if c.Kind != "baiducloud" && (c.TTL != 0 || c.PropagationTimeout != 0) {
		return false
	}
	switch c.Kind {
	case "cloudflare":
		return c.Token != "" && c.KeyID == "" && c.KeySecret == ""
	case "alidns", "tencentcloud", "route53":
		return c.KeyID != "" && c.KeySecret != "" && c.Token == ""
	case "digitalocean", "hetzner":
		return c.Token != "" && c.KeyID == "" && c.KeySecret == ""
	case "baiducloud":
		ttlOK := c.TTL == 0 || (c.TTL >= baiduMinTTL && c.TTL <= baiduMaxTTL)
		propOK := c.PropagationTimeout == 0 || (c.PropagationTimeout >= baiduMinPropagation && c.PropagationTimeout <= baiduMaxPropagation)
		return c.KeyID != "" && c.KeySecret != "" && c.Token == "" && ttlOK && propOK
	}
	return false
}
func (m *Manager) SaveDNSProvider(ctx context.Context, org, id, name string, input DNSCredentials) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 {
		return "", core.ErrInvalid
	}
	keys, ok := m.keys.(providerKeys)
	if !ok {
		return "", errors.New("DNS provider encryption unavailable")
	}
	if _, err := m.httpsConfig(ctx, org); err != nil {
		return "", err
	}
	create := id == ""
	if create {
		id = ids.New("dns")
	}
	// Settings sealed with the keys count as a replacement, so they are never silently dropped.
	replace := input.Token != "" || input.KeyID != "" || input.KeySecret != "" || input.TTL != 0 || input.PropagationTimeout != 0
	if input.Kind == "" {
		input.Kind = "cloudflare"
	}
	if (create || replace) && !input.valid() {
		return "", core.ErrInvalid
	}
	if replace && !create && input.Kind == "baiducloud" && (input.TTL == 0 || input.PropagationTimeout == 0) {
		// Blank advanced settings on a key rotation keep the stored ones, not the defaults.
		if old, err := m.providerCredentials(ctx, org, id); err == nil && old.Kind == input.Kind {
			if input.TTL == 0 {
				input.TTL = old.TTL
			}
			if input.PropagationTimeout == 0 {
				input.PropagationTimeout = old.PropagationTimeout
			}
		}
	}
	var cipher, nonce []byte
	if replace {
		raw, err := json.Marshal(input)
		if err != nil {
			return "", err
		}
		if org == "" {
			cipher, nonce, err = m.keys.SealCertKey("dns-provider/platform/"+id, raw)
		} else {
			cipher, nonce, err = keys.SealOrgSecret(ctx, org, "dns-provider", "org/"+id, raw)
		}
		if err != nil {
			return "", err
		}
	}
	err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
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
				p.LegacyProjectID = "" // clear legacy marker when re-encrypting
			}
			p.UpdatedAt = m.cfg.Now()
			return nil
		}
		if !create {
			return core.ErrNotFound
		}
		limit := 10
		if org == "" {
			limit = 10 // platform limit is 10
		}
		if len(c.Providers) >= limit {
			return core.ErrQuotaExceeded
		}
		c.Providers = append(c.Providers, store.DNSProvider{ID: id, Name: name, Kind: input.Kind, Cipher: cipher, Nonce: nonce, UpdatedAt: m.cfg.Now()})
		return nil
	})
	if err == nil {
		m.refreshZones(ctx, org, id)
	}
	return id, err
}

// zoneRefreshConcurrency bounds how many refreshZonesNow calls run at once (zoneRefreshSem).
const zoneRefreshConcurrency = 3

// refreshZones schedules id's current zone list to be fetched and saved (Zones/ZonesAt) in the
// background. SaveDNSProvider and TestDNSProvider only ever save or test; a zone listing API
// (paginated, up to maxZones) can take a while, and the caller's HTTP request should not block
// on it. The work itself runs in refreshZonesNow, detached from ctx: by the time a slow fetch
// finishes, the request that triggered it is typically long gone, and both the fetch and the
// save need their own budget that does not depend on that request's deadline, so neither
// silently fails (nor silently loses the result) just because that request already returned.
func (m *Manager) refreshZones(ctx context.Context, org, id string) {
	if m.zones == nil {
		return
	}
	go m.refreshZonesNow(context.WithoutCancel(ctx), org, id)
}

// refreshZonesNow is refreshZones' body, run on its own goroutine. zoneRefreshSem bounds how
// many of these run at once (queueMissingZoneRefreshes can schedule many in a row). Best
// effort: a credentials or network failure never overwrites the existing list - only logged.
func (m *Manager) refreshZonesNow(ctx context.Context, org, id string) {
	select {
	case m.zoneRefreshSem <- struct{}{}:
		defer func() { <-m.zoneRefreshSem }()
	case <-ctx.Done():
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	creds, err := m.providerCredentials(ctx, org, id)
	if err != nil {
		m.log.Warn("DNS provider zones: load credentials", "provider", id, "err", err)
		return
	}
	zones, err := m.zones(ctx, creds)
	if err != nil {
		m.log.Warn("DNS provider zones: fetch failed", "provider", id, "err", err)
		return
	}
	if len(zones) >= maxZones {
		m.log.Warn("DNS provider has more zones than the cap; list truncated", "provider", id, "cap", maxZones)
	}
	now := m.cfg.Now()
	if err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
		for i := range c.Providers {
			if c.Providers[i].ID == id {
				c.Providers[i].Zones = zones
				c.Providers[i].ZonesAt = now
				return nil
			}
		}
		return core.ErrNotFound
	}); err != nil {
		m.log.Warn("DNS provider zones: save failed", "provider", id, "err", err)
	}
}
func (m *Manager) providerCredentials(ctx context.Context, org, id string) (DNSCredentials, error) {
	scopeOrg, p, err := m.providerFor(ctx, org, id)
	if err != nil {
		return DNSCredentials{}, err
	}
	keys, ok := m.keys.(providerKeys)
	if !ok {
		return DNSCredentials{}, errors.New("DNS provider encryption unavailable")
	}

	var raw []byte
	if scopeOrg == "" {
		raw, err = m.keys.OpenCertKey("dns-provider/platform/"+id, p.Cipher, p.Nonce)
	} else {
		// Org provider: try new AAD first, fall back to legacy
		raw, err = keys.OpenOrgSecret(ctx, scopeOrg, "dns-provider", "org/"+id, p.Cipher, p.Nonce)
		if err != nil && p.LegacyProjectID != "" {
			raw, err = keys.OpenOrgSecret(ctx, scopeOrg, "dns-provider", p.LegacyProjectID+"/"+id, p.Cipher, p.Nonce)
		}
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

// sharedRevokedError marks store.CertificateRequest.Error when a renewal fell back to using
// a platform provider's credentials directly after the org's access to it was revoked (see
// providerCredentialsForRequest). It is a sentinel the frontend recognizes, not a human
// message, so it is never passed through errText or logged as a failure.
const sharedRevokedError = "shared_revoked"

// providerCredentialsForRequest resolves the DNS credentials for an org-scoped certificate
// request, honoring §3.2's revoke-sharing exception: renewal reports whether a certificate
// already exists for this request's plan (possibly expired) - i.e. this is a renewal or an
// automatic retry of one, not a first issuance.
//
// A first issuance (renewal == false) always follows the normal rules: the provider must
// resolve in org's scope (its own, or a platform provider currently shared to it) exactly
// like RequestCertificatesWithProject and RetryCertificate require.
//
// A renewal of an already-issued certificate whose provider no longer resolves that way (the
// org was removed from the platform provider's SharedOrgIDs) keeps using that platform
// provider's own credentials directly, so the certificate is never silently left to expire
// just because an admin unchecked sharing; sharedRevoked reports this happened so the caller
// marks the request (sharedRevokedError). If the provider is gone entirely (not just
// unshared - deleted, or never a platform provider), the original error is returned.
func (m *Manager) providerCredentialsForRequest(ctx context.Context, org string, r *store.CertificateRequest, renewal bool) (creds DNSCredentials, sharedRevoked bool, err error) {
	creds, err = m.providerCredentials(ctx, org, r.ProviderID)
	if err == nil || !renewal || org == "" || !errors.Is(err, core.ErrNotFound) {
		return creds, false, err
	}
	platCreds, platErr := m.providerCredentials(ctx, "", r.ProviderID)
	if platErr != nil {
		return DNSCredentials{}, false, err // report the original (scope/sharing) error
	}
	return platCreds, true, nil
}

// TestDNSProvider verifies token and zone read access. DNS edit rights are proved only by
// issuance. Never echo Cloudflare's response, request headers, or credential-bearing errors.
func (m *Manager) TestDNSProvider(ctx context.Context, org, id string) error {
	creds, err := m.providerCredentials(ctx, org, id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if creds.Kind != "cloudflare" {
		if err := testCloudDNS(ctx, creds); err != nil {
			return err
		}
		m.refreshZones(ctx, org, id)
		return nil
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
	m.refreshZones(ctx, org, id)
	return nil
}
func NormalizeCertificateName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), "."))
	base := strings.TrimPrefix(name, "*.")
	if len(name) > 253 || !hostRE.MatchString(base) {
		return "", core.ErrInvalid
	}
	for part := range strings.SplitSeq(base, ".") {
		if len(part) > 63 {
			return "", core.ErrInvalid
		}
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(base); err != nil {
		return "", fmt.Errorf("certificate name must be under a registrable domain: %w", core.ErrInvalid)
	}
	return name, nil
}

// ErrSharedNameNotOwned is returned when an org tries to request a certificate
// for a name using a shared platform provider without owning that domain.
type ErrSharedNameNotOwned struct {
	Name string
}

func (e ErrSharedNameNotOwned) Error() string {
	return "organization does not own domain " + e.Name + " required for shared provider"
}

// ErrNoProviderForZone is returned when no provider manages the DNS zone for a name.
type ErrNoProviderForZone struct {
	Name string
}

func (e ErrNoProviderForZone) Error() string {
	return "no DNS provider manages zone for " + e.Name
}

// ErrAmbiguousProvider is returned when multiple providers manage overlapping zones.
type ErrAmbiguousProvider struct {
	Name       string
	Candidates []string
}

func (e ErrAmbiguousProvider) Error() string {
	return "multiple DNS providers match " + e.Name + "; candidates: " + strings.Join(e.Candidates, ", ")
}

// providerFor returns the provider, the scope org (provider.OrgID or ""), and any error.
// Searches in org's own config first, then in platform config if shared to org.
func (m *Manager) providerFor(ctx context.Context, org, id string) (scopeOrg string, p *store.DNSProvider, err error) {
	c, err := m.httpsConfig(ctx, org)
	if err == nil {
		for i := range c.Providers {
			if c.Providers[i].ID == id {
				return org, &c.Providers[i], nil
			}
		}
	}
	if org != "" {
		plat, err := m.httpsConfig(ctx, "")
		if err == nil {
			for i := range plat.Providers {
				if plat.Providers[i].ID == id {
					p := &plat.Providers[i]
					if slices.Contains(p.SharedOrgIDs, org) {
						return "", p, nil
					}
				}
			}
		}
	}
	return "", nil, core.ErrNotFound
}

// SharedProviders returns platform providers shared to this org (no credentials).
func (m *Manager) SharedProviders(ctx context.Context, org string) ([]store.DNSProvider, error) {
	plat, err := m.httpsConfig(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []store.DNSProvider
	for i := range plat.Providers {
		if slices.Contains(plat.Providers[i].SharedOrgIDs, org) {
			p := plat.Providers[i]
			p.Cipher, p.Nonce = nil, nil // Remove credentials
			out = append(out, p)
		}
	}
	return out, nil
}

// SetProviderShares updates which orgs get access to a platform provider.
func (m *Manager) SetProviderShares(ctx context.Context, id string, orgIDs []string) error {
	// Verify all orgs exist
	for _, orgID := range orgIDs {
		if _, err := m.httpsConfig(ctx, orgID); err != nil {
			return fmt.Errorf("org %s: %w", orgID, err)
		}
	}
	err := m.mutateHTTPS(ctx, "", func(c *store.HTTPSConfig) error {
		for i := range c.Providers {
			if c.Providers[i].ID == id {
				c.Providers[i].SharedOrgIDs = orgIDs
				return nil
			}
		}
		return core.ErrNotFound
	})
	if err != nil {
		return err
	}
	// Re-sharing clears shared_revoked eagerly (a renewal would clear it too, the next time
	// one happens to run, but that could be months away). Best effort: a failure here does
	// not undo the sharing change that already succeeded.
	for _, orgID := range orgIDs {
		if cerr := m.clearSharedRevoked(ctx, orgID, id); cerr != nil {
			m.log.Warn("clear shared_revoked", "org", orgID, "provider", id, "err", cerr)
		}
	}
	return nil
}

// clearSharedRevoked removes the shared_revoked marker from org's requests on provider id.
func (m *Manager) clearSharedRevoked(ctx context.Context, org, providerID string) error {
	return m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
		for i := range c.Requests {
			r := &c.Requests[i]
			if r.ProviderID == providerID && r.Error == sharedRevokedError {
				r.Error = ""
				r.UpdatedAt = m.cfg.Now()
			}
		}
		return nil
	})
}

// checkSharedNameOwned verifies org owns the domain for shared provider usage.
func (m *Manager) checkSharedNameOwned(ctx context.Context, org, name string, shared bool) error {
	if !shared {
		return nil // org's own provider, no restrictions
	}
	owned, err := m.ownedNames(ctx, org)
	if err != nil {
		return err
	}
	return owned(name)
}

// ownedNames loads org's custom domains once and returns the check a shared provider needs:
// the name is one of them, or a wildcard covering one. Callers with several names reuse it.
func (m *Manager) ownedNames(ctx context.Context, org string) (func(name string) error, error) {
	// OrgStore.Domains(ctx, serviceID, environmentID) requires a service id and filters
	// service_id = serviceID; it has no "all services" mode, so it cannot list every domain
	// the org owns. Go through the system-wide listing instead and filter by OrgID here
	// (same pattern as Manager.Sync, which also needs every domain regardless of service).
	all, err := m.st.System().AllDomains(ctx)
	if err != nil {
		return nil, err
	}
	var hosts []string
	for _, d := range all {
		if d.OrgID == org && !d.Generated {
			hosts = append(hosts, d.Hostname)
		}
	}
	return func(name string) error {
		for _, h := range hosts {
			if name == h || core.CertificateCovers(name, h) {
				return nil
			}
		}
		return ErrSharedNameNotOwned{Name: name}
	}, nil
}

func (m *Manager) RequestCertificates(ctx context.Context, org, provider string, names []string) error {
	return m.RequestCertificatesWithProject(ctx, org, "", provider, names)
}

func (m *Manager) RequestCertificatesWithProject(ctx context.Context, org, projectID, provider string, names []string) error {
	if len(names) == 0 || len(names) > 20 {
		return core.ErrInvalid
	}
	m.bindMu.RLock()
	defer m.bindMu.RUnlock()
	unique := []string{}
	seen := map[string]bool{}
	for _, raw := range names {
		name, err := NormalizeCertificateName(raw)
		if err != nil {
			return err
		}
		if !m.allowedCertificateName(org, name) {
			return fmt.Errorf("certificate name belongs to a different HTTPS scope: %w", core.ErrInvalid)
		}
		if !seen[name] {
			unique = append(unique, name)
			seen[name] = true
		}
	}
	// Resolve a provider id per name. An explicit provider is used as given (and never zone
	// checked - its zone list may be stale); provider == "" matches each name to the
	// candidate (org's own providers plus, for an org, platform providers shared to it) with
	// the longest matching zone.
	byName := map[string]string{}
	if provider == "" {
		cands, err := m.matchCandidates(ctx, org)
		if err != nil {
			return err
		}
		for _, name := range unique {
			id, err := matchProvider(name, cands)
			if err != nil {
				return err
			}
			byName[name] = id
		}
	} else {
		for _, name := range unique {
			byName[name] = provider
		}
	}
	// Each resolved provider must be valid in this scope: either org's own, or (org != "") a
	// platform provider shared to it. A shared provider only signs names this org already
	// owns - its token proves platform control of the zone, not tenant control of the name.
	// (Fix: previously the "found" check only looked at the org's own Providers, so a shared
	// provider could never be used at all, and checkSharedNameOwned below was dead code -
	// defined, never called.)
	sharedByName := map[string]bool{}
	for _, name := range unique {
		scopeOrg, _, err := m.providerFor(ctx, org, byName[name])
		if err != nil {
			return err
		}
		sharedByName[name] = scopeOrg == "" && org != ""
	}
	for _, name := range unique {
		if err := m.checkSharedNameOwned(ctx, org, name, sharedByName[name]); err != nil {
			return err
		}
	}
	err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
		for _, name := range unique {
			pid := byName[name]
			exists := false
			for i := range c.Requests {
				r := &c.Requests[i]
				if r.Name == name {
					if r.ProviderID != pid {
						if r.Status != "failed" && r.Status != "pending" {
							return core.ErrConflict
						}
						r.ProviderID = pid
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
			limit := 200
			if org == "" {
				limit = 500
			}
			if len(c.Requests) >= limit {
				return core.ErrQuotaExceeded
			}
			c.Requests = append(c.Requests, store.CertificateRequest{ID: ids.New("crtproj"), ProviderID: pid, Name: name, Status: "pending", ProjectID: projectID, UpdatedAt: m.cfg.Now()})
		}
		return nil
	})
	if err == nil {
		if cfg, e := m.httpsConfig(ctx, org); e == nil {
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
func (m *Manager) RetryCertificate(ctx context.Context, org, id string) error {
	m.bindMu.RLock()
	defer m.bindMu.RUnlock()
	err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
		for i := range c.Requests {
			r := &c.Requests[i]
			if r.ID == id {
				if r.Status != "failed" {
					return core.ErrConflict
				}
				// An explicit retry follows the same provider-access rules as a brand new
				// request (unlike Sync's own automatic renewal retries, which keep using a
				// since-revoked shared provider - see providerCredentialsForRequest): the
				// provider must still resolve in this scope, and a shared provider must
				// still only sign a name this org owns.
				scopeOrg, _, perr := m.providerFor(ctx, org, r.ProviderID)
				if perr != nil {
					return perr
				}
				if serr := m.checkSharedNameOwned(ctx, org, r.Name, scopeOrg == "" && org != ""); serr != nil {
					return serr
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
func (m *Manager) requestState(ctx context.Context, org, id, status, msg string, retry time.Time, attempt bool, expectedProvider ...string) error {
	return m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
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

// Org requests join the same priority/rate-limit queue as platform and HTTP orders.
func (m *Manager) orgPlans(ctx context.Context, domains []core.Domain, certificates []core.Certificate) ([]plan, []core.Domain, error) {
	orgs, err := m.httpsScopes(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := []plan{}
	for _, org := range orgs {
		cfg, err := m.httpsConfig(ctx, org)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range cfg.Requests {
			if !m.allowedCertificateName(org, r.Name) {
				continue
			}
			purpose := ""
			if org == "" && m.cfg.BaseDomain != "" && r.Name == dbCertificateName(m.cfg.BaseDomain) {
				purpose = "db-external"
			}
			out = append(out, plan{id: r.ID, name: r.Name, dns01: true, orgID: org, request: &r, purpose: purpose})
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
			// traffic. Only a valid org certificate takes over from HTTP-01.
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
			platform := d.UsesPlatformCertificate()
			for i, p := range out {
				if ((platform && p.orgID == "") || (!platform && p.orgID == d.OrgID)) && core.CertificateCovers(p.name, d.Hostname) {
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
	orgs, err := m.httpsScopes(ctx)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		existing, err := m.httpsConfig(ctx, org)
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
		if err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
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
	orgs, err := m.httpsScopes(ctx)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
			for i := range c.Requests {
				r := &c.Requests[i]
				if r.Status == "deploying" {
					r.Status = "issued"
					// shared_revoked reports a standing condition, not this attempt's outcome,
					// so it survives this transition.
					if r.Error != sharedRevokedError {
						r.Error = ""
					}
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

// MergeLegacyProviders deduplicates providers from project-scoped to org-scoped migration.
// Only runs if LegacyProjectID is present; idempotent.
func (m *Manager) MergeLegacyProviders(ctx context.Context) error {
	orgs, err := m.httpsScopes(ctx)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if org == "" {
			continue // Skip platform scope; no legacy providers there
		}
		var merged []string // provider IDs removed by this pass, for the audit entry
		err := m.mutateHTTPS(ctx, org, func(c *store.HTTPSConfig) error {
			hasLegacy := false
			for _, p := range c.Providers {
				if p.LegacyProjectID != "" {
					hasLegacy = true
					break
				}
			}
			if !hasLegacy {
				return nil
			}
			type providerGroup struct {
				kept *store.DNSProvider
				dups []string // IDs to delete
			}
			groups := map[string]*providerGroup{}
			for i := range c.Providers {
				p := &c.Providers[i]
				creds, err := m.providerCredentials(ctx, org, p.ID)
				if err != nil {
					// Decryption failed; skip this provider. It is left untouched (including
					// its LegacyProjectID) so a later attempt can still try the legacy AAD.
					continue
				}
				hash := providerHash(p.Kind, creds)
				groupKey := p.Kind + ":" + hash
				if groups[groupKey] == nil {
					groups[groupKey] = &providerGroup{kept: p}
				} else {
					// Duplicate: keep whichever of the two has the earlier UpdatedAt (§3.1
					// "保留 UpdatedAt 最早的"), mark the other one for deletion. p is older
					// than what is currently kept, so it takes over as kept and the one it
					// displaces (the newer one) becomes the duplicate to delete.
					if p.UpdatedAt.Before(groups[groupKey].kept.UpdatedAt) {
						groups[groupKey].dups = append(groups[groupKey].dups, groups[groupKey].kept.ID)
						groups[groupKey].kept = p
					} else {
						// p is not older than what is already kept: p itself is the duplicate.
						groups[groupKey].dups = append(groups[groupKey].dups, p.ID)
					}
				}
			}
			// Redirect requests from deleted providers to the kept one
			for _, group := range groups {
				if len(group.dups) == 0 {
					continue
				}
				for _, oldID := range group.dups {
					for j := range c.Requests {
						if c.Requests[j].ProviderID == oldID {
							c.Requests[j].ProviderID = group.kept.ID
						}
					}
				}
				newProviders := []store.DNSProvider{}
				for i := range c.Providers {
					if !slices.Contains(group.dups, c.Providers[i].ID) {
						newProviders = append(newProviders, c.Providers[i])
					}
				}
				c.Providers = newProviders
				merged = append(merged, group.dups...)
			}
			// Fix: LegacyProjectID is deliberately left set on every surviving provider.
			// Previously it was cleared here unconditionally, but its ciphertext is still
			// sealed under the old AAD (project+"/"+id) - this pass never re-seals it (no
			// secrets.Box access at merge time, per the migration design). Clearing the
			// marker without re-sealing permanently orphaned the credential: the next
			// providerCredentials call would try the new AAD, fail, and no longer have a
			// LegacyProjectID to fall back to. SaveDNSProvider clears it correctly, because
			// it re-seals under the new AAD in the same call.
			return nil
		})
		if err != nil {
			return err
		}
		if len(merged) > 0 {
			sort.Strings(merged)
			if aerr := audit.Record(ctx, m.st.Org(org), "", "https.providers_merged", "dns_provider:"+org, map[string]any{"removed": merged}); aerr != nil {
				m.log.Warn("audit DNS provider merge", "org", org, "err", aerr)
			}
		}
	}
	return nil
}

// queueMissingZoneRefreshes schedules a background zone-list refresh (refreshZones) for every
// DNS provider, platform or org-scoped, that has never had one (ZonesAt.IsZero()): a provider
// saved before §3.3's zone matching existed, migrated up from project scope or not. Without
// this, such a provider can never auto-match a certificate request (matchProvider has no zones
// to compare against), so every automatic request against it fails closed with
// no_provider_for_zone until something else happens to call SaveDNSProvider or
// TestDNSProvider on it. Run once at Manager startup, alongside MergeLegacyProviders and
// recoverProjectIssuance. Throttled by the same zoneRefreshSem every refreshZones call shares,
// so a panel with many such providers does not fire all their zone-listing API calls at once; a
// failure on one provider is only logged (refreshZonesNow) and never stops the sweep.
func (m *Manager) queueMissingZoneRefreshes(ctx context.Context) error {
	orgs, err := m.httpsScopes(ctx)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		cfg, err := m.httpsConfig(ctx, org)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		for _, p := range cfg.Providers {
			if p.ZonesAt.IsZero() {
				m.refreshZones(ctx, org, p.ID)
			}
		}
	}
	return nil
}

// providerRef is a matching candidate: a provider id and its known zones.
type providerRef struct {
	id    string
	zones []string
}

// matchProvider picks the provider whose zone is the longest suffix of name (name's leading
// "*." stripped first). Zero matches: ErrNoProviderForZone. More than one distinct provider id
// tied at the longest zone length: ErrAmbiguousProvider (a shorter, unique match never counts
// as ambiguous once a longer one exists).
func matchProvider(name string, cands []providerRef) (string, error) {
	base := strings.ToLower(strings.TrimPrefix(name, "*."))
	bestLen := -1
	var candIDs []string
	seen := map[string]bool{}
	for _, c := range cands {
		zoneLen := -1
		for _, z := range c.zones {
			z = strings.ToLower(z)
			if base != z && !strings.HasSuffix(base, "."+z) {
				continue
			}
			if len(z) > zoneLen {
				zoneLen = len(z)
			}
		}
		if zoneLen < 0 {
			continue
		}
		switch {
		case zoneLen > bestLen:
			bestLen = zoneLen
			candIDs = []string{c.id}
			seen = map[string]bool{c.id: true}
		case zoneLen == bestLen && !seen[c.id]:
			candIDs = append(candIDs, c.id)
			seen[c.id] = true
		}
	}
	switch len(candIDs) {
	case 0:
		return "", ErrNoProviderForZone{Name: name}
	case 1:
		return candIDs[0], nil
	default:
		sort.Strings(candIDs)
		return "", ErrAmbiguousProvider{Name: name, Candidates: candIDs}
	}
}

// matchCandidates lists the providers eligible for automatic zone matching in scope org:
// org's own providers, plus (org != "") the platform providers shared to it.
func (m *Manager) matchCandidates(ctx context.Context, org string) ([]providerRef, error) {
	c, err := m.httpsConfig(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]providerRef, 0, len(c.Providers))
	for _, p := range c.Providers {
		out = append(out, providerRef{id: p.ID, zones: p.Zones})
	}
	if org != "" {
		shared, err := m.SharedProviders(ctx, org)
		if err != nil {
			return nil, err
		}
		for _, p := range shared {
			out = append(out, providerRef{id: p.ID, zones: p.Zones})
		}
	}
	return out, nil
}

// DBCertificate returns the current, valid *.db.<BaseDomain> certificate and its decrypted
// private key (PEM). Several certificates can carry Purpose == "db-external" only in theory
// (a renewal keeps the same deterministic CertID); pick the one that expires last and is not
// already expired. core.ErrNotFound when none has been issued, or all have expired.
func (m *Manager) DBCertificate(ctx context.Context) (*core.Certificate, []byte, error) {
	cs, err := m.st.System().Certificates(ctx)
	if err != nil {
		return nil, nil, err
	}
	now := m.cfg.Now()
	var best *core.Certificate
	for i := range cs {
		c := &cs[i]
		if c.Purpose != "db-external" || len(c.CertPEM) == 0 || !c.NotAfter.After(now) {
			continue
		}
		if best == nil || c.NotAfter.After(best.NotAfter) {
			best = c
		}
	}
	if best == nil {
		return nil, nil, core.ErrNotFound
	}
	key, err := m.keys.OpenCertKey(best.ID, best.KeyCipher, best.KeyNonce)
	if err != nil {
		return nil, nil, err
	}
	return best, key, nil
}

// SetDBCertificate enables/disables the platform admin's explicit *.db.<BaseDomain>
// certificate toggle (store.HTTPSConfig.DBCertificate; dbCertificateWanted also honors
// Config.DBCertificateNeeded independently of this flag).
func (m *Manager) SetDBCertificate(ctx context.Context, enabled bool) error {
	err := m.mutateHTTPS(ctx, "", func(c *store.HTTPSConfig) error {
		c.DBCertificate = enabled
		return nil
	})
	if err == nil {
		m.DomainsChanged()
	}
	return err
}
