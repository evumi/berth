package certs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// DNSRecords manages the DNS A records of the database external-access namespace,
// *.db.<BaseDomain>. Every implementation (Cloudflare, AliDNS, DNSPod, Baidu) and scopedRecords below
// refuse any name outside that namespace.
type DNSRecords interface {
	// UpsertA creates or updates name's A record to ip (TTL 60).
	UpsertA(ctx context.Context, name, ip string) error
	// DeleteA removes name's A record, if any.
	DeleteA(ctx context.Context, name string) error
	// ListA returns every A record directly under suffix (one label, e.g. "label.db.<base>"),
	// name -> ip. suffix must be exactly "db.<BaseDomain>".
	ListA(ctx context.Context, suffix string) (map[string]string, error)
}

// ErrRecordNameOutOfScope is returned by every DNSRecords method for a name (or ListA suffix)
// outside <label>.db.<BaseDomain>.
type ErrRecordNameOutOfScope struct{ Name string }

func (e ErrRecordNameOutOfScope) Error() string {
	return "DNS record name out of scope: " + e.Name
}

var dnsLabelRE = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

// PlatformDNSRecords returns a DNSRecords backed by the platform's default DNS provider,
// scoped to db.<BaseDomain>. core.ErrInvalid: no BaseDomain configured. core.ErrNotFound: no
// default provider set, or it no longer exists.
func (m *Manager) PlatformDNSRecords(ctx context.Context) (DNSRecords, error) {
	if m.cfg.BaseDomain == "" {
		return nil, core.ErrInvalid
	}
	c, err := m.httpsConfig(ctx, "")
	if err != nil {
		return nil, err
	}
	if c.DefaultProviderID == "" {
		return nil, core.ErrNotFound
	}
	var provider *store.DNSProvider
	for i := range c.Providers {
		if c.Providers[i].ID == c.DefaultProviderID {
			provider = &c.Providers[i]
		}
	}
	if provider == nil {
		return nil, core.ErrNotFound
	}
	base := strings.ToLower(m.cfg.BaseDomain)
	zone, err := bestZone("db."+base, provider.Zones)
	if err != nil {
		return nil, err
	}
	creds, err := m.providerCredentials(ctx, "", c.DefaultProviderID)
	if err != nil {
		return nil, err
	}
	if m.newRecords == nil {
		return nil, errors.New("DNS record provider unavailable")
	}
	api, err := m.newRecords(creds)
	if err != nil {
		return nil, err
	}
	return &scopedRecords{base: base, zone: zone, api: api}, nil
}

// bestZone returns the longest zone in zones that is name or a suffix-parent of name.
func bestZone(name string, zones []string) (string, error) {
	best := ""
	for _, z := range zones {
		z = strings.ToLower(z)
		if name != z && !strings.HasSuffix(name, "."+z) {
			continue
		}
		if len(z) > len(best) {
			best = z
		}
	}
	if best == "" {
		return "", fmt.Errorf("no DNS zone manages %s: %w", name, core.ErrNotFound)
	}
	return best, nil
}

// providerRecords is one cloud DNS provider's A-record API, zone-scoped. name is always the
// full, lowercase hostname (e.g. "shop.db.example.com"); zone is its registrable parent known
// to the provider (e.g. "example.com").
type providerRecords interface {
	upsertA(ctx context.Context, zone, name, ip string) error
	deleteA(ctx context.Context, zone, name string) error
	// listA returns every A record of zone, full name -> ip (not limited to db.<base>;
	// scopedRecords.ListA filters it down to one level under the requested suffix).
	listA(ctx context.Context, zone string) (map[string]string, error)
}

func newProviderRecords(c DNSCredentials) (providerRecords, error) {
	switch c.Kind {
	case "cloudflare":
		return &cfRecords{token: c.Token, hc: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
	case "alidns", "tencentcloud", "baiducloud":
		return newSDKClients(c)
	case "route53":
		return rrAPI{newRoute53Records(c)}, nil
	case "digitalocean":
		return rrAPI{newDigitalOceanRecords(c)}, nil
	case "hetzner":
		return rrAPI{newHetznerRecords(c)}, nil
	}
	return nil, errors.New("unsupported DNS provider")
}

// scopedRecords implements DNSRecords: it validates names/suffix are within db.<base> and
// delegates to one provider's zone-scoped A-record API.
type scopedRecords struct {
	base string // lowercase BaseDomain
	zone string // the provider zone that covers db.<base>
	api  providerRecords
}

func (s *scopedRecords) dbSuffix() string  { return "db." + s.base }
func (s *scopedRecords) tcpSuffix() string { return "tcp." + s.base }

// checkName normalizes and validates name is exactly <label>.db.<base> or <label>.tcp.<base>,
// label matching [a-z0-9-]{1,63}. Returns the normalized (lowercase, no trailing dot) name.
func (s *scopedRecords) checkName(name string) (string, error) {
	norm := strings.ToLower(strings.TrimSuffix(name, "."))
	for _, ns := range []string{s.dbSuffix(), s.tcpSuffix()} {
		suffix := "." + ns
		if strings.HasSuffix(norm, suffix) {
			label := strings.TrimSuffix(norm, suffix)
			if dnsLabelRE.MatchString(label) {
				return norm, nil
			}
			return "", ErrRecordNameOutOfScope{Name: name}
		}
	}
	return "", ErrRecordNameOutOfScope{Name: name}
}

func (s *scopedRecords) UpsertA(ctx context.Context, name, ip string) error {
	norm, err := s.checkName(name)
	if err != nil {
		return err
	}
	addr := net.ParseIP(ip)
	if addr == nil || addr.To4() == nil {
		return fmt.Errorf("%q is not an IPv4 address: %w", ip, core.ErrInvalid)
	}
	return s.api.upsertA(ctx, s.zone, norm, addr.To4().String())
}

func (s *scopedRecords) DeleteA(ctx context.Context, name string) error {
	norm, err := s.checkName(name)
	if err != nil {
		return err
	}
	return s.api.deleteA(ctx, s.zone, norm)
}

func (s *scopedRecords) ListA(ctx context.Context, suffix string) (map[string]string, error) {
	norm := strings.ToLower(strings.TrimSuffix(suffix, "."))
	if norm != s.dbSuffix() && norm != s.tcpSuffix() {
		return nil, ErrRecordNameOutOfScope{Name: suffix}
	}
	all, err := s.api.listA(ctx, s.zone)
	if err != nil {
		return nil, err
	}
	want := "." + norm
	out := map[string]string{}
	for name, ip := range all {
		if !strings.HasSuffix(name, want) {
			continue
		}
		label := strings.TrimSuffix(name, want)
		if label == "" || strings.Contains(label, ".") {
			continue // the suffix itself, or more than one level under it
		}
		out[name] = ip
	}
	return out, nil
}

// cfRecords is providerRecords over the Cloudflare REST API.
type cfRecords struct {
	token string
	hc    *http.Client
	base  string // API base URL; empty is the real Cloudflare API (tests point it at a server)

	mu      sync.Mutex
	zoneIDs map[string]string
}

func (c *cfRecords) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	base := c.base
	if base == "" {
		base = "https://api.cloudflare.com/client/v4"
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.hc.Do(req)
}

func (c *cfRecords) zoneID(ctx context.Context, zone string) (string, error) {
	c.mu.Lock()
	if id, ok := c.zoneIDs[zone]; ok {
		c.mu.Unlock()
		return id, nil
	}
	c.mu.Unlock()
	resp, err := c.do(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(zone), nil)
	if err != nil {
		return "", errors.New("Cloudflare zone lookup failed")
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
		Result  []struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil || !out.Success || len(out.Result) == 0 {
		return "", errors.New("Cloudflare zone lookup failed")
	}
	id := out.Result[0].ID
	c.mu.Lock()
	if c.zoneIDs == nil {
		c.zoneIDs = map[string]string{}
	}
	c.zoneIDs[zone] = id
	c.mu.Unlock()
	return id, nil
}

// findA returns the ids of every A record exactly named name in zoneID.
func (c *cfRecords) findA(ctx context.Context, zoneID, name string) ([]string, error) {
	resp, err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records?type=A&name="+url.QueryEscape(name), nil)
	if err != nil {
		return nil, errors.New("Cloudflare A record lookup failed")
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
		Result  []struct {
			ID string `json:"id"`
		} `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil || !out.Success {
		return nil, errors.New("Cloudflare A record lookup failed")
	}
	ids := make([]string, 0, len(out.Result))
	for _, r := range out.Result {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func (c *cfRecords) upsertA(ctx context.Context, zone, name, ip string) error {
	id, err := c.zoneID(ctx, zone)
	if err != nil {
		return err
	}
	existing, err := c.findA(ctx, id, name)
	if err != nil {
		return err
	}
	body := map[string]any{"type": "A", "name": name, "content": ip, "ttl": 60}
	var resp *http.Response
	if len(existing) > 0 {
		resp, err = c.do(ctx, http.MethodPatch, "/zones/"+id+"/dns_records/"+existing[0], body)
	} else {
		resp, err = c.do(ctx, http.MethodPost, "/zones/"+id+"/dns_records", body)
	}
	if err != nil {
		return errors.New("Cloudflare A record write failed")
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil || !out.Success {
		return errors.New("Cloudflare A record write failed")
	}
	return nil
}

func (c *cfRecords) deleteA(ctx context.Context, zone, name string) error {
	id, err := c.zoneID(ctx, zone)
	if err != nil {
		return err
	}
	existing, err := c.findA(ctx, id, name)
	if err != nil {
		return err
	}
	for _, rid := range existing {
		resp, err := c.do(ctx, http.MethodDelete, "/zones/"+id+"/dns_records/"+rid, nil)
		if err != nil {
			return errors.New("Cloudflare A record delete failed")
		}
		// A refused delete (403, 429) still answers: without this the stale record stays, unreported.
		var out struct {
			Success bool `json:"success"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out)
		resp.Body.Close()
		if err != nil || !out.Success {
			return errors.New("Cloudflare A record delete failed")
		}
	}
	return nil
}

func (c *cfRecords) listA(ctx context.Context, zone string) (map[string]string, error) {
	id, err := c.zoneID(ctx, zone)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for page := 1; ; page++ {
		resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/zones/%s/dns_records?type=A&per_page=100&page=%d", id, page), nil)
		if err != nil {
			return nil, errors.New("Cloudflare A record listing failed")
		}
		var body struct {
			Success bool `json:"success"`
			Result  []struct {
				Name    string `json:"name"`
				Content string `json:"content"`
			} `json:"result"`
			ResultInfo struct {
				TotalPages int `json:"total_pages"`
			} `json:"result_info"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
		resp.Body.Close()
		if err != nil || !body.Success {
			return nil, errors.New("Cloudflare A record listing failed")
		}
		for _, r := range body.Result {
			out[strings.ToLower(r.Name)] = r.Content
		}
		if len(body.Result) == 0 || page >= body.ResultInfo.TotalPages {
			return out, nil
		}
	}
}

// reconcileDBRecords keeps the *.db.<BaseDomain> A records in sync with what database
// external access wants (Config.DBRecordsWanted). Called at the end of every Sync; it never
// fails Sync - every error is only logged. At most 20 writes per call; the rest catch up on
// the next Sync.
func (m *Manager) reconcileDBRecords(ctx context.Context) {
	if m.cfg.DBRecordsWanted == nil || m.cfg.BaseDomain == "" {
		return
	}
	rawWanted, err := m.cfg.DBRecordsWanted(ctx)
	if err != nil {
		m.log.Warn("database DNS records: load wanted set", "err", err)
		return
	}
	wanted := make(map[string]string, len(rawWanted))
	for name, ip := range rawWanted {
		wanted[strings.ToLower(name)] = ip
	}
	if len(wanted) == 0 && !m.hasDBCertificateRequest(ctx) {
		return // the feature has never been turned on; do not even open the DNS provider
	}
	recs, err := m.PlatformDNSRecords(ctx)
	if err != nil {
		m.log.Warn("database DNS records: provider unavailable", "err", err)
		return
	}
	suffix := "db." + strings.ToLower(m.cfg.BaseDomain)
	m.reconcileRecordsSuffix(ctx, recs, suffix, wanted, "database")
}

// reconcileTCPRecords keeps the *.tcp.<BaseDomain> A records in sync with what service public
// TCP/UDP ports want (Config.TCPRecordsWanted). Called at the end of every Sync; never fails Sync.
func (m *Manager) reconcileTCPRecords(ctx context.Context) {
	if m.cfg.TCPRecordsWanted == nil || m.cfg.BaseDomain == "" {
		return
	}
	rawWanted, err := m.cfg.TCPRecordsWanted(ctx)
	if err != nil {
		m.log.Warn("public TCP DNS records: load wanted set", "err", err)
		return
	}
	wanted := make(map[string]string, len(rawWanted))
	for name, ip := range rawWanted {
		wanted[strings.ToLower(name)] = ip
	}
	recs, err := m.PlatformDNSRecords(ctx)
	if err != nil {
		if len(wanted) > 0 {
			m.log.Warn("public TCP DNS records: provider unavailable", "err", err)
		}
		return
	}
	suffix := "tcp." + strings.ToLower(m.cfg.BaseDomain)
	m.reconcileRecordsSuffix(ctx, recs, suffix, wanted, "public TCP")
}

func (m *Manager) reconcileRecordsSuffix(ctx context.Context, recs DNSRecords, suffix string, wanted map[string]string, kind string) {
	current, err := recs.ListA(ctx, suffix)
	if err != nil {
		m.log.Warn(kind+" DNS records: list failed", "err", err)
		return
	}
	type change struct {
		upsert   bool
		name, ip string
	}
	var changes []change
	for name, ip := range wanted {
		if cur, ok := current[name]; !ok || cur != ip {
			changes = append(changes, change{upsert: true, name: name, ip: ip})
		}
	}
	for name := range current {
		if _, ok := wanted[name]; !ok {
			changes = append(changes, change{name: name})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].name < changes[j].name })
	if len(changes) > 20 {
		changes = changes[:20]
	}
	for _, c := range changes {
		var err error
		if c.upsert {
			err = recs.UpsertA(ctx, c.name, c.ip)
		} else {
			err = recs.DeleteA(ctx, c.name)
		}
		if err != nil {
			op := "delete"
			if c.upsert {
				op = "upsert"
			}
			m.log.Warn(kind+" DNS record reconcile", "op", op, "name", c.name, "err", err)
		}
	}
}

// hasDBCertificateRequest reports whether the platform already has a *.db.<BaseDomain>
// certificate request, so reconcileDBRecords still cleans up leftover A records after
// DBRecordsWanted drops to empty (feature turned off) instead of silently stopping.
func (m *Manager) hasDBCertificateRequest(ctx context.Context) bool {
	c, err := m.httpsConfig(ctx, "")
	if err != nil {
		return false
	}
	name := dbCertificateName(strings.ToLower(m.cfg.BaseDomain))
	for _, r := range c.Requests {
		if r.Name == name {
			return true
		}
	}
	return false
}
