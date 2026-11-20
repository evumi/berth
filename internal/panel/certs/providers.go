package certs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	"github.com/alibabacloud-go/tea/dara"
	baidudns "github.com/baidubce/bce-sdk-go/services/dns"
	aliapi "github.com/go-acme/alidns-20150109/v4/client"
	"github.com/go-acme/lego/v4/challenge"
	"github.com/go-acme/lego/v4/providers/dns/cloudflare"
	"github.com/go-acme/lego/v4/providers/dns/digitalocean"
	"github.com/go-acme/lego/v4/providers/dns/hetzner"
	"github.com/go-acme/lego/v4/providers/dns/route53"
	dnspod "github.com/go-acme/tencentclouddnspod/v20210323"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
)

// maxZones is the cap on how many of a provider's zones (and, separately, A records of one
// zone) are ever held or listed; callers that hit it log a warning and keep only the first
// maxZones entries.
const maxZones = 500

// Use explicit configs: never read another project's credentials from process env.
// Cloud SDK calls receive the order context and a 10s network timeout.
func newDNSProvider(ctx context.Context, c DNSCredentials) (challenge.ProviderTimeout, *dnsTransport, error) {
	if !c.valid() {
		return nil, nil, errors.New("invalid DNS credentials")
	}
	switch c.Kind {
	case "cloudflare":
		transport := &dnsTransport{ctx: ctx}
		p, err := cloudflare.NewDNSProviderConfig(&cloudflare.Config{
			AuthToken: c.Token, BaseURL: "https://api.cloudflare.com/client/v4", TTL: 120,
			PropagationTimeout: 2 * time.Minute, PollingInterval: 2 * time.Second,
			HTTPClient: &http.Client{Timeout: 10 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		})
		return p, transport, err
	case "alidns", "tencentcloud", "baiducloud":
		p, err := newCloudDNS(ctx, c)
		return p, nil, err
	case "route53":
		transport := &dnsTransport{ctx: ctx}
		p, err := route53.NewDNSProviderConfig(&route53.Config{
			Client:                   newRoute53Client(c, &http.Client{Timeout: 10 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}),
			TTL:                      120,
			PropagationTimeout:       2 * time.Minute,
			PollingInterval:          4 * time.Second,
			WaitForRecordSetsChanged: true,
		})
		return p, transport, err
	case "digitalocean":
		transport := &dnsTransport{ctx: ctx}
		p, err := digitalocean.NewDNSProviderConfig(&digitalocean.Config{
			BaseURL: doAPIBase, AuthToken: c.Token, TTL: 120,
			PropagationTimeout: 2 * time.Minute, PollingInterval: 2 * time.Second,
			HTTPClient: &http.Client{Timeout: 10 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		})
		return p, transport, err
	case "hetzner":
		transport := &dnsTransport{ctx: ctx}
		p, err := hetzner.NewDNSProviderConfig(&hetzner.Config{
			APIToken: c.Token, TTL: 120,
			PropagationTimeout: 2 * time.Minute, PollingInterval: 2 * time.Second,
			HTTPClient: &http.Client{Timeout: 10 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		})
		return p, transport, err
	}
	return nil, nil, errors.New("unsupported DNS provider")
}

// Connection checks are read-only. They never create a TXT record to test write access.
func testCloudDNS(ctx context.Context, c DNSCredentials) error {
	failure := errors.New("DNS provider rejected the zone read request; check credentials, list-zone permission and network access")
	switch c.Kind {
	case "alidns":
		cfg := new(openapi.Config).SetAccessKeyId(c.KeyID).SetAccessKeySecret(c.KeySecret).SetRegionId("cn-hangzhou").SetReadTimeout(10000).SetConnectTimeout(10000)
		cli, err := aliapi.NewClient(cfg)
		if err != nil {
			return failure
		}
		req := new(aliapi.DescribeDomainsRequest).SetPageSize(1)
		resp, err := aliapi.DescribeDomainsWithContext(ctx, cli, req, &dara.RuntimeOptions{})
		if err != nil || resp == nil || resp.Body == nil || resp.Body.TotalCount == nil || *resp.Body.TotalCount == 0 {
			return failure
		}
		return nil
	case "tencentcloud":
		p := profile.NewClientProfile()
		p.HttpProfile.Endpoint = "dnspod.tencentcloudapi.com"
		p.HttpProfile.ReqTimeout = 10
		cli, err := dnspod.NewClient(common.NewCredential(c.KeyID, c.KeySecret), "", p)
		if err != nil {
			return failure
		}
		req := dnspod.NewDescribeDomainListRequest()
		req.Limit = common.Int64Ptr(1)
		resp, err := dnspod.DescribeDomainListWithContext(ctx, cli, req)
		if err != nil || resp == nil || resp.Response == nil || len(resp.Response.DomainList) == 0 {
			return failure
		}
		return nil
	case "baiducloud":
		cli, err := newBaiduClient(c)
		if err != nil {
			return failure
		}
		resp, err := baidudns.ListZone(baiduCtx{cli, ctx}, &baidudns.ListZoneRequest{}, "", "", 1)
		if err != nil || resp == nil || len(resp.Zones) == 0 {
			return failure
		}
		return nil
	case "route53", "digitalocean", "hetzner":
		zones, err := fetchZones(ctx, c)
		if err != nil || len(zones) == 0 {
			return failure
		}
		return nil
	}
	return failure
}

// fetchZones lists every zone the credentials can read, paginated to the provider's native
// page size, capped at maxZones (truncated, no error - the caller logs a warning).
func fetchZones(ctx context.Context, c DNSCredentials) ([]string, error) {
	if !c.valid() {
		return nil, errors.New("invalid DNS credentials")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch c.Kind {
	case "cloudflare":
		hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		return cloudflareZones(ctx, c.Token, hc)
	case "alidns":
		cfg := new(openapi.Config).SetAccessKeyId(c.KeyID).SetAccessKeySecret(c.KeySecret).SetRegionId("cn-hangzhou").SetReadTimeout(10000).SetConnectTimeout(10000)
		cli, err := aliapi.NewClient(cfg)
		if err != nil {
			return nil, errors.New("AliDNS client unavailable")
		}
		return aliDNSZones(ctx, cli)
	case "tencentcloud":
		p := profile.NewClientProfile()
		p.HttpProfile.Endpoint = "dnspod.tencentcloudapi.com"
		p.HttpProfile.ReqTimeout = 10
		cli, err := dnspod.NewClient(common.NewCredential(c.KeyID, c.KeySecret), "", p)
		if err != nil {
			return nil, errors.New("DNSPod client unavailable")
		}
		return dnspodZones(ctx, cli)
	case "baiducloud":
		cli, err := newBaiduClient(c)
		if err != nil {
			return nil, err
		}
		return baiduZones(ctx, cli, errors.New("Baidu Cloud DNS zone listing failed"))
	case "route53":
		return route53Zones(ctx, c)
	case "digitalocean":
		return doZones(ctx, c.Token)
	case "hetzner":
		return hetznerZones(ctx, c.Token)
	}
	return nil, errors.New("unsupported DNS provider")
}

// cloudflareZones pages GET /zones?per_page=50&page=N.
func cloudflareZones(ctx context.Context, token string, hc *http.Client) ([]string, error) {
	var zones []string
	for page := 1; ; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("https://api.cloudflare.com/client/v4/zones?per_page=50&page=%d", page), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := hc.Do(req)
		if err != nil {
			return nil, errors.New("Cloudflare zone listing failed")
		}
		var body struct {
			Success bool `json:"success"`
			Result  []struct {
				Name string `json:"name"`
			} `json:"result"`
			ResultInfo struct {
				TotalPages int `json:"total_pages"`
			} `json:"result_info"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || !body.Success {
			return nil, errors.New("Cloudflare zone listing failed")
		}
		for _, z := range body.Result {
			zones = append(zones, z.Name)
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		if len(body.Result) == 0 || page >= body.ResultInfo.TotalPages {
			return zones, nil
		}
	}
}

// aliDNSZones pages DescribeDomains, PageSize=100, until TotalCount is exhausted.
func aliDNSZones(ctx context.Context, cli *aliapi.Client) ([]string, error) {
	var zones []string
	for page := int64(1); ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req := new(aliapi.DescribeDomainsRequest).SetPageSize(100).SetPageNumber(page)
		resp, err := aliapi.DescribeDomainsWithContext(ctx, cli, req, &dara.RuntimeOptions{})
		if err != nil || resp == nil || resp.Body == nil || resp.Body.Domains == nil {
			return nil, errors.New("AliDNS zone listing failed")
		}
		rows := resp.Body.Domains.Domain
		for _, d := range rows {
			if d == nil || d.DomainName == nil {
				continue
			}
			zones = append(zones, *d.DomainName)
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		total := int64(len(zones))
		if resp.Body.TotalCount != nil {
			total = *resp.Body.TotalCount
		}
		if len(rows) == 0 || int64(len(zones)) >= total {
			return zones, nil
		}
	}
}

// dnspodZones pages DescribeDomainList, Limit=100, by Offset until a page comes back short.
func dnspodZones(ctx context.Context, cli *dnspod.Client) ([]string, error) {
	const limit = int64(100)
	var zones []string
	for offset := int64(0); ; offset += limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req := dnspod.NewDescribeDomainListRequest()
		req.Limit = common.Int64Ptr(limit)
		req.Offset = new(offset)
		resp, err := dnspod.DescribeDomainListWithContext(ctx, cli, req)
		if err != nil || resp == nil || resp.Response == nil {
			return nil, errors.New("DNSPod zone listing failed")
		}
		rows := resp.Response.DomainList
		for _, d := range rows {
			if d == nil || d.Name == nil {
				continue
			}
			zones = append(zones, *d.Name)
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		if int64(len(rows)) < limit {
			return zones, nil
		}
	}
}
