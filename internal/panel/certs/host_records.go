package certs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/alibabacloud-go/tea/dara"
	aliapi "github.com/go-acme/alidns-20150109/v4/client"
	dnspod "github.com/go-acme/tencentclouddnspod/v20210323"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	errorsdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"

	"github.com/evumi/berth/internal/core"
)

// HostRecords manages the A record set of individual generated hostnames
// (<service>-<env>.<org>.<BaseDomain> and the preview form), so a name can resolve to the
// ingress nodes near its service instead of the organization wildcard (docs/ARCHITECTURE.md
// "Placement-aware generated hostnames"). Names outside the generated namespace, wildcards
// and the database namespace db.<BaseDomain> are refused.
type HostRecords interface {
	// LookupA returns the addresses of name's A records (none: the wildcard answers).
	LookupA(ctx context.Context, name string) ([]string, error)
	// SetA makes name's A records exactly ips (TTL 60); an empty ips deletes them all.
	SetA(ctx context.Context, name string, ips []string) error
}

type aRecord struct{ id, ip string }

// recordSets is the multi-value A record API of a provider. Name is the full lowercase
// hostname; zone its provider zone.
type recordSets interface {
	aRecords(ctx context.Context, zone, name string) ([]aRecord, error)
	createA(ctx context.Context, zone, name, ip string) error
	deleteRecord(ctx context.Context, zone, id string) error
}

// PlatformHostRecords returns HostRecords on the platform's default DNS provider.
// core.ErrInvalid: no BaseDomain. core.ErrNotFound: no default provider, or none of its zones
// covers the base domain.
func (m *Manager) PlatformHostRecords(ctx context.Context) (HostRecords, error) {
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
	var provider bool
	var zones []string
	for i := range c.Providers {
		if c.Providers[i].ID == c.DefaultProviderID {
			provider, zones = true, c.Providers[i].Zones
		}
	}
	if !provider {
		return nil, core.ErrNotFound
	}
	base := strings.ToLower(m.cfg.BaseDomain)
	zone, err := bestZone(base, zones)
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
	sets, ok := api.(recordSets)
	if !ok {
		return nil, errors.New("DNS provider does not support record sets")
	}
	return &hostRecords{base: base, zone: zone, api: sets}, nil
}

type hostRecords struct {
	base, zone string
	api        recordSets
}

// CheckGeneratedName normalizes name and reports whether it is a concrete hostname at least
// two labels under base (the generated forms), outside db.<base>.
func CheckGeneratedName(base, name string) (string, error) {
	norm := strings.ToLower(strings.TrimSuffix(name, "."))
	base = strings.ToLower(base)
	rest, ok := strings.CutSuffix(norm, "."+base)
	if !ok || base == "" {
		return "", ErrRecordNameOutOfScope{Name: name}
	}
	labels := strings.Split(rest, ".")
	if len(labels) < 2 || labels[len(labels)-1] == "db" || labels[len(labels)-1] == "tcp" { // db and tcp namespaces belong to reconcileDBRecords/reconcileTCPRecords
		return "", ErrRecordNameOutOfScope{Name: name}
	}
	for _, l := range labels {
		if !dnsLabelRE.MatchString(l) || l[0] == '-' || l[len(l)-1] == '-' {
			return "", ErrRecordNameOutOfScope{Name: name}
		}
	}
	return norm, nil
}

func (h *hostRecords) LookupA(ctx context.Context, name string) ([]string, error) {
	norm, err := CheckGeneratedName(h.base, name)
	if err != nil {
		return nil, err
	}
	recs, err := h.api.aRecords(ctx, h.zone, norm)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.ip)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (h *hostRecords) SetA(ctx context.Context, name string, ips []string) error {
	norm, err := CheckGeneratedName(h.base, name)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, ip := range ips {
		a, err := netip.ParseAddr(ip)
		if err != nil || !a.Is4() {
			return fmt.Errorf("%q is not an IPv4 address: %w", ip, core.ErrInvalid)
		}
		want[a.String()] = true
	}
	cur, err := h.api.aRecords(ctx, h.zone, norm)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	// Add before removing, so the name never has an empty set (NODATA instead of the wildcard)
	// while it changes.
	for _, r := range cur {
		if want[r.ip] && !have[r.ip] {
			have[r.ip] = true
		}
	}
	for ip := range want {
		if !have[ip] {
			if err := h.api.createA(ctx, h.zone, norm, ip); err != nil {
				return err
			}
		}
	}
	kept := map[string]bool{}
	for _, r := range cur {
		if want[r.ip] && !kept[r.ip] {
			kept[r.ip] = true // a duplicate record of a wanted address goes too
			continue
		}
		if err := h.api.deleteRecord(ctx, h.zone, r.id); err != nil {
			return err
		}
	}
	return nil
}

// Cloudflare.

func (c *cfRecords) aRecords(ctx context.Context, zone, name string) ([]aRecord, error) {
	id, err := c.zoneID(ctx, zone)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodGet, "/zones/"+id+"/dns_records?type=A&per_page=100&name="+url.QueryEscape(name), nil)
	if err != nil {
		return nil, errors.New("Cloudflare A record lookup failed")
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
		Result  []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Content string `json:"content"`
		} `json:"result"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil || !out.Success {
		return nil, errors.New("Cloudflare A record lookup failed")
	}
	recs := []aRecord{}
	for _, r := range out.Result {
		if strings.EqualFold(r.Name, name) {
			recs = append(recs, aRecord{id: r.ID, ip: r.Content})
		}
	}
	return recs, nil
}

func (c *cfRecords) createA(ctx context.Context, zone, name, ip string) error {
	id, err := c.zoneID(ctx, zone)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPost, "/zones/"+id+"/dns_records", map[string]any{"type": "A", "name": name, "content": ip, "ttl": 60, "proxied": false})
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

func (c *cfRecords) deleteRecord(ctx context.Context, zone, rid string) error {
	id, err := c.zoneID(ctx, zone)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodDelete, "/zones/"+id+"/dns_records/"+url.PathEscape(rid), nil)
	if err != nil {
		return errors.New("Cloudflare A record delete failed")
	}
	defer resp.Body.Close()
	var out struct {
		Success bool `json:"success"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil || !out.Success {
		return errors.New("Cloudflare A record delete failed")
	}
	return nil
}

// AliDNS, DNSPod and Baidu Cloud DNS.

func zoneRR(zone, name string) (string, error) {
	rr := strings.TrimSuffix(name, "."+zone)
	if rr == "" || rr == name {
		return "", fmt.Errorf("%s is not under zone %s", name, zone)
	}
	return rr, nil
}

func (a *sdkDNS) aRecords(ctx context.Context, zone, name string) ([]aRecord, error) {
	rr, err := zoneRR(zone, name)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	recs := []aRecord{}
	if a.baidu != nil {
		return a.baiduFind(ctx, zone, rr, "A", "")
	}
	if a.ali != nil {
		q := new(aliapi.DescribeDomainRecordsRequest).SetDomainName(zone).SetRRKeyWord(rr).SetTypeKeyWord("A").SetSearchMode("COMBINATION").SetPageSize(100)
		res, err := aliapi.DescribeDomainRecordsWithContext(ctx, a.ali, q, &dara.RuntimeOptions{})
		if err != nil || res == nil || res.Body == nil || res.Body.DomainRecords == nil {
			return nil, errors.New("AliDNS A record lookup failed")
		}
		for _, row := range res.Body.DomainRecords.Record {
			if row != nil && row.RR != nil && row.Type != nil && *row.RR == rr && *row.Type == "A" && row.RecordId != nil && row.Value != nil {
				recs = append(recs, aRecord{id: *row.RecordId, ip: *row.Value})
			}
		}
		return recs, nil
	}
	q := dnspod.NewDescribeRecordListRequest()
	q.Domain = new(zone)
	q.Subdomain = new(rr)
	q.RecordType = new("A")
	q.Limit = common.Uint64Ptr(100)
	res, err := dnspod.DescribeRecordListWithContext(ctx, a.tencent, q)
	var e *errorsdk.TencentCloudSDKError
	if errors.As(err, &e) && e.Code == dnspod.RESOURCENOTFOUND_NODATAOFRECORD {
		return recs, nil
	}
	if err != nil || res == nil || res.Response == nil {
		return nil, errors.New("DNSPod A record lookup failed")
	}
	for _, row := range res.Response.RecordList {
		if row != nil && row.Name != nil && row.Type != nil && *row.Name == rr && *row.Type == "A" && row.RecordId != nil && row.Value != nil {
			recs = append(recs, aRecord{id: strconv.FormatUint(*row.RecordId, 10), ip: *row.Value})
		}
	}
	return recs, nil
}

func (a *sdkDNS) createA(ctx context.Context, zone, name, ip string) error {
	rr, err := zoneRR(zone, name)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.baidu != nil {
		return a.baiduCreate(ctx, zone, rr, "A", ip)
	}
	if a.ali != nil {
		q := new(aliapi.AddDomainRecordRequest).SetDomainName(zone).SetRR(rr).SetType("A").SetValue(ip).SetTTL(60)
		if _, err := aliapi.AddDomainRecordWithContext(ctx, a.ali, q, &dara.RuntimeOptions{}); err != nil {
			return errors.New("AliDNS A record creation failed")
		}
		return nil
	}
	q := dnspod.NewCreateRecordRequest()
	q.Domain = new(zone)
	q.SubDomain = new(rr)
	q.RecordType = new("A")
	q.RecordLine = new("默认")
	q.Value = new(ip)
	q.TTL = common.Uint64Ptr(60)
	if _, err := dnspod.CreateRecordWithContext(ctx, a.tencent, q); err != nil {
		return errors.New("DNSPod A record creation failed")
	}
	return nil
}

func (a *sdkDNS) deleteRecord(ctx context.Context, zone, id string) error {
	if err := a.remove(ctx, zone, id); err != nil {
		return errors.New("DNS A record delete failed")
	}
	return nil
}
