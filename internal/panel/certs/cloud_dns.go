package certs

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	"github.com/alibabacloud-go/tea/dara"
	aliapi "github.com/go-acme/alidns-20150109/v4/client"
	"github.com/go-acme/lego/v4/challenge/dns01"
	dnspod "github.com/go-acme/tencentclouddnspod/v20210323"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	errorsdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
)

type dnsRecord struct{ id, zone, name, value string }
type cloudRecords interface {
	create(context.Context, dnsRecord) (string, error)
	find(context.Context, dnsRecord) ([]string, error)
	remove(context.Context, string, string) error
}
type cloudDNS struct {
	ctx      context.Context
	api      cloudRecords
	discover func(context.Context, string, string) (dnsRecord, error)
	mu       sync.Mutex
	records  map[string]dnsRecord
}

func newCloudDNS(ctx context.Context, c DNSCredentials) (*cloudDNS, error) {
	a := &sdkDNS{}
	var err error
	if c.Kind == "alidns" {
		a.ali, err = aliapi.NewClient(new(openapi.Config).SetAccessKeyId(c.KeyID).SetAccessKeySecret(c.KeySecret).SetRegionId("cn-hangzhou").SetReadTimeout(10000).SetConnectTimeout(10000))
	} else {
		p := profile.NewClientProfile()
		p.HttpProfile.Endpoint = "dnspod.tencentcloudapi.com"
		p.HttpProfile.ReqTimeout = 10
		a.tencent, err = dnspod.NewClient(common.NewCredential(c.KeyID, c.KeySecret), "", p)
	}
	if err != nil {
		return nil, errors.New("DNS provider client unavailable")
	}
	return &cloudDNS{ctx: ctx, api: a, discover: discoverDNSRecord, records: map[string]dnsRecord{}}, nil
}
func discoverDNSRecord(ctx context.Context, domain, key string) (dnsRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type result struct {
		record dnsRecord
		err    error
	}
	done := make(chan result, 1)
	// Lego's resolver has socket deadlines but no Context. Only these read-only
	// lookups may finish after cancellation; all later cloud writes use the order ctx.
	go func() {
		info := dns01.GetChallengeInfo(domain, key)
		zone, err := dns01.FindZoneByFqdn(info.EffectiveFQDN)
		if err != nil {
			done <- result{err: errors.New("DNS zone discovery failed")}
			return
		}
		name, err := dns01.ExtractSubDomain(info.EffectiveFQDN, zone)
		done <- result{dnsRecord{zone: strings.TrimSuffix(zone, "."), name: name, value: info.Value}, err}
	}()
	select {
	case <-ctx.Done():
		return dnsRecord{}, ctx.Err()
	case r := <-done:
		return r.record, r.err
	}
}
func (p *cloudDNS) Present(domain, token, key string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	r, err := p.discover(p.ctx, domain, key)
	if err != nil {
		return err
	}
	if err = p.ctx.Err(); err != nil {
		return err
	}
	k := domain + "/" + key
	p.mu.Lock()
	p.records[k] = r
	p.mu.Unlock()
	r.id, err = p.api.create(p.ctx, r)
	p.mu.Lock()
	p.records[k] = r
	p.mu.Unlock()
	return err
}
func (p *cloudDNS) CleanUp(domain, token, key string) error {
	k := domain + "/" + key
	p.mu.Lock()
	r, ok := p.records[k]
	p.mu.Unlock()
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ids := []string{r.id}
	if r.id == "" {
		var err error
		ids, err = p.api.find(ctx, r)
		if err != nil {
			return err
		}
	}
	for _, id := range ids {
		if id != "" {
			if err := p.api.remove(ctx, r.zone, id); err != nil {
				return err
			}
		}
	}
	p.mu.Lock()
	delete(p.records, k)
	p.mu.Unlock()
	return nil
}
func (*cloudDNS) Timeout() (time.Duration, time.Duration) { return 2 * time.Minute, 2 * time.Second }

type sdkDNS struct {
	ali     *aliapi.Client
	tencent *dnspod.Client
}

func (a *sdkDNS) create(ctx context.Context, r dnsRecord) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if a.ali != nil {
		q := new(aliapi.AddDomainRecordRequest).SetDomainName(r.zone).SetRR(r.name).SetType("TXT").SetValue(r.value).SetTTL(600)
		res, err := aliapi.AddDomainRecordWithContext(ctx, a.ali, q, &dara.RuntimeOptions{})
		if err != nil || res == nil || res.Body == nil || res.Body.RecordId == nil {
			return "", errors.New("AliDNS TXT creation failed")
		}
		return *res.Body.RecordId, nil
	}
	q := dnspod.NewCreateRecordRequest()
	q.Domain = common.StringPtr(r.zone)
	q.SubDomain = common.StringPtr(r.name)
	q.RecordType = common.StringPtr("TXT")
	q.Value = common.StringPtr(r.value)
	q.RecordLine = common.StringPtr("默认")
	q.TTL = common.Uint64Ptr(600)
	res, err := dnspod.CreateRecordWithContext(ctx, a.tencent, q)
	if err != nil || res == nil || res.Response == nil || res.Response.RecordId == nil {
		return "", errors.New("DNSPod TXT creation failed")
	}
	return strconv.FormatUint(*res.Response.RecordId, 10), nil
}
func (a *sdkDNS) remove(ctx context.Context, zone, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.ali != nil {
		_, err := aliapi.DeleteDomainRecordWithContext(ctx, a.ali, new(aliapi.DeleteDomainRecordRequest).SetRecordId(id), &dara.RuntimeOptions{})
		if err != nil {
			return errors.New("AliDNS TXT cleanup failed")
		}
		return nil
	}
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return errors.New("invalid DNS record ID")
	}
	q := dnspod.NewDeleteRecordRequest()
	q.Domain = common.StringPtr(zone)
	q.RecordId = &n
	if _, err = dnspod.DeleteRecordWithContext(ctx, a.tencent, q); err != nil {
		return errors.New("DNSPod TXT cleanup failed")
	}
	return nil
}

// A lost create response can only be recovered by exact name/type/value matching.
func (a *sdkDNS) find(ctx context.Context, r dnsRecord) ([]string, error) {
	ids := []string{}
	for page := 0; page < 100; page++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if a.ali != nil {
			q := new(aliapi.DescribeDomainRecordsRequest).SetDomainName(r.zone).SetRRKeyWord(r.name).SetTypeKeyWord("TXT").SetValueKeyWord(r.value).SetSearchMode("COMBINATION").SetPageSize(100).SetPageNumber(int64(page + 1))
			res, err := aliapi.DescribeDomainRecordsWithContext(ctx, a.ali, q, &dara.RuntimeOptions{})
			if err != nil || res == nil || res.Body == nil || res.Body.DomainRecords == nil {
				return nil, errors.New("AliDNS TXT lookup failed")
			}
			rows := res.Body.DomainRecords.Record
			for _, row := range rows {
				if row != nil && row.RecordId != nil && row.RR != nil && row.Type != nil && row.Value != nil && *row.RR == r.name && *row.Type == "TXT" && *row.Value == r.value {
					ids = append(ids, *row.RecordId)
				}
			}
			if len(rows) < 100 {
				return ids, nil
			}
		} else {
			q := dnspod.NewDescribeRecordListRequest()
			q.Domain = common.StringPtr(r.zone)
			q.Subdomain = common.StringPtr(r.name)
			q.RecordType = common.StringPtr("TXT")
			q.Limit = common.Uint64Ptr(100)
			q.Offset = common.Uint64Ptr(uint64(page * 100))
			res, err := dnspod.DescribeRecordListWithContext(ctx, a.tencent, q)
			var e *errorsdk.TencentCloudSDKError
			if errors.As(err, &e) && e.Code == dnspod.RESOURCENOTFOUND_NODATAOFRECORD {
				return ids, nil
			}
			if err != nil || res == nil || res.Response == nil {
				return nil, errors.New("DNSPod TXT lookup failed")
			}
			rows := res.Response.RecordList
			for _, row := range rows {
				if row != nil && row.RecordId != nil && row.Name != nil && row.Type != nil && row.Value != nil && *row.Name == r.name && *row.Type == "TXT" && *row.Value == r.value {
					ids = append(ids, strconv.FormatUint(*row.RecordId, 10))
				}
			}
			if len(rows) < 100 {
				return ids, nil
			}
		}
	}
	return nil, errors.New("DNS TXT lookup exceeds page budget")
}
