package certs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/baidubce/bce-sdk-go/bce"
	baidudns "github.com/baidubce/bce-sdk-go/services/dns"
	"github.com/go-acme/lego/v4/challenge/dns01"
)

// Baidu Cloud DNS (kind "baiducloud") talks to the same SDK lego's baiducloud provider uses,
// but through Berth's cloudDNS adapter instead of the lego provider itself: lego's provider
// pins the SDK default endpoint (plain-HTTP http://dns.baidubce.com), cannot carry the order
// context, and on cleanup deletes the first TXT record in the zone with a matching value.
// Here every call goes over HTTPS, carries the caller's context, and cleanup matches the
// exact name/type/value like AliDNS/DNSPod.
const baiduEndpoint = "https://dns.baidubce.com"

// TTLs in seconds. 300 is lego's default and the lowest TTL Baidu Cloud DNS accepts on free
// zones, so it is also the floor: a lower value would pass validation and fail every issuance.
// The user's TTL applies to challenge TXT records only; A records use a fixed TTL.
const (
	baiduDefaultTTL = 300
	baiduMinTTL     = 300
	baiduMaxTTL     = 86400
	// A records (*.db.<base>, generated hostnames) are not tied to the TXT setting. Other
	// providers use 60; Baidu's free-zone floor is 300, so 60 would fail there.
	baiduATTL = 300
)

// Propagation wait, in seconds. The default matches the other providers (2 minutes). The cap
// keeps the wait well inside orderTimeout, which also covers account, order, validation and
// finalize; a longer wait could never be honored.
const (
	baiduDefaultPropagation = 120
	baiduMinPropagation     = 30
	baiduMaxPropagation     = 300
)

// baiduSettings resolves the optional TXT TTL / propagation timeout to their defaults.
func baiduSettings(c DNSCredentials) (ttl int32, timeout, interval time.Duration) {
	ttl = baiduDefaultTTL
	if c.TTL > 0 {
		ttl = int32(c.TTL)
	}
	timeout = baiduDefaultPropagation * time.Second
	if c.PropagationTimeout > 0 {
		timeout = time.Duration(c.PropagationTimeout) * time.Second
	}
	return ttl, timeout, dns01.DefaultPollingInterval
}

func newBaiduClient(c DNSCredentials) (*baidudns.Client, error) {
	cli, err := baidudns.NewClient(c.KeyID, c.KeySecret, baiduEndpoint)
	if err != nil {
		return nil, errors.New("Baidu Cloud DNS client unavailable")
	}
	// Retries in the SDK sleep without watching the context; the order already retries.
	cli.Config.Retry = bce.NewNoRetryPolicy()
	cli.Config.ConnectionTimeoutInMillis = 10000
	cli.HTTPClient = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return cli, nil
}

// baiduCtx binds one call to ctx. The SDK's service functions take a bce.Client and build the
// request themselves; this sets the request's context just before it is sent (with a context,
// the SDK also stops rewriting the shared http.Client's Timeout per request).
type baiduCtx struct {
	*baidudns.Client
	ctx context.Context
}

func (b baiduCtx) SendRequest(req *bce.BceRequest, resp *bce.BceResponse) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	req.SetContext(b.ctx)
	return b.Client.SendRequest(req, resp)
}

// baiduZones pages ListZone by marker, capped at maxZones.
func baiduZones(ctx context.Context, cli *baidudns.Client, failure error) ([]string, error) {
	var zones []string
	marker := ""
	for range 1000 {
		res, err := baidudns.ListZone(baiduCtx{cli, ctx}, &baidudns.ListZoneRequest{}, "", marker, 100)
		if err != nil || res == nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, failure
		}
		for _, z := range res.Zones {
			if z.Name == "" {
				continue
			}
			zones = append(zones, strings.TrimSuffix(z.Name, "."))
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		if !res.IsTruncated || res.NextMarker == "" || res.NextMarker == marker {
			return zones, nil
		}
		marker = res.NextMarker
	}
	return nil, failure
}

// baiduRecords pages ListRecord for rr (every record of the zone when rr is "").
func (a *sdkDNS) baiduRecords(ctx context.Context, zone, rr string) ([]baidudns.Record, error) {
	var out []baidudns.Record
	marker := ""
	for range 100 {
		res, err := baidudns.ListRecord(baiduCtx{a.baidu, ctx}, zone, rr, "", marker, 1000)
		if err != nil || res == nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("Baidu Cloud DNS record lookup failed")
		}
		out = append(out, res.Records...)
		if !res.IsTruncated || res.NextMarker == "" || res.NextMarker == marker {
			return out, nil
		}
		marker = res.NextMarker
	}
	return nil, errors.New("DNS record lookup exceeds page budget")
}

// baiduCreate adds one record. Baidu's CreateRecord does not return the new record's ID, so
// the TXT cleanup always recovers it by exact name/type/value (cloudDNS.CleanUp via find).
// SDK errors are never returned as-is: keep provider error text out of API responses.
func (a *sdkDNS) baiduCreate(ctx context.Context, zone, rr, typ, value string) error {
	ttl := int32(baiduATTL)
	if typ == "TXT" {
		ttl = a.ttl
		if ttl == 0 {
			ttl = baiduDefaultTTL
		}
	}
	req := &baidudns.CreateRecordRequest{Rr: rr, Type: typ, Value: value, Ttl: &ttl, Description: new("berth")}
	if err := baidudns.CreateRecord(baiduCtx{a.baidu, ctx}, zone, req, ""); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Baidu Cloud DNS " + typ + " record creation failed")
	}
	return nil
}

func (a *sdkDNS) baiduRemove(ctx context.Context, zone, id string) error {
	if err := baidudns.DeleteRecord(baiduCtx{a.baidu, ctx}, zone, id, ""); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Baidu Cloud DNS record cleanup failed")
	}
	return nil
}

// baiduFind returns the IDs of records exactly matching rr/type (and value, when set).
func (a *sdkDNS) baiduFind(ctx context.Context, zone, rr, typ, value string) ([]aRecord, error) {
	rows, err := a.baiduRecords(ctx, zone, rr)
	if err != nil {
		return nil, err
	}
	out := []aRecord{}
	for _, row := range rows {
		if row.Id != "" && row.Rr == rr && strings.EqualFold(row.Type, typ) && (value == "" || row.Value == value) {
			out = append(out, aRecord{id: row.Id, ip: row.Value})
		}
	}
	return out, nil
}

func (a *sdkDNS) baiduUpdateA(ctx context.Context, zone, id, rr, ip string) error {
	ttl := int32(baiduATTL)
	req := &baidudns.UpdateRecordRequest{Rr: rr, Type: "A", Value: ip, Ttl: &ttl, Description: new("berth")}
	if err := baidudns.UpdateRecord(baiduCtx{a.baidu, ctx}, zone, id, req, ""); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Baidu Cloud DNS A record update failed")
	}
	return nil
}

func (a *sdkDNS) baiduListA(ctx context.Context, zone string) (map[string]string, error) {
	rows, err := a.baiduRecords(ctx, zone, "")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range rows {
		if !strings.EqualFold(row.Type, "A") {
			continue
		}
		name := strings.ToLower(zone)
		if row.Rr != "@" && row.Rr != "" {
			name = strings.ToLower(row.Rr + "." + zone)
		}
		out[name] = row.Value
	}
	return out, nil
}
