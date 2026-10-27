package certs

import (
	"context"
	"errors"
	"net/http"
	"time"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	"github.com/alibabacloud-go/tea/dara"
	aliapi "github.com/go-acme/alidns-20150109/v4/client"
	"github.com/go-acme/lego/v4/challenge"
	"github.com/go-acme/lego/v4/providers/dns/cloudflare"
	dnspod "github.com/go-acme/tencentclouddnspod/v20210323"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
)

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
	case "alidns", "tencentcloud":
		p, err := newCloudDNS(ctx, c)
		return p, nil, err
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
	}
	return failure
}
