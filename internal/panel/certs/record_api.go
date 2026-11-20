package certs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alibabacloud-go/tea/dara"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/baidubce/bce-sdk-go/bce"
	baidudns "github.com/baidubce/bce-sdk-go/services/dns"
	aliapi "github.com/go-acme/alidns-20150109/v4/client"
	dnspod "github.com/go-acme/tencentclouddnspod/v20210323"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	errorsdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
)

// recordAPI is a provider's record API for custom domains: the A, AAAA and CNAME records at
// one name. Berth only creates and deletes; it never edits a record in place, so the
// providers' "update record" permission is not needed. name is the full lowercase hostname,
// zone the provider zone that holds it.
type recordAPI interface {
	// recordsAt returns the A, AAAA and CNAME records at name (no other types, no other
	// names). IP values as stored; CNAME values lowercase without the trailing dot.
	recordsAt(ctx context.Context, zone, name string) ([]typedRecord, error)
	// createRecord creates one record with TTL 60 (Cloudflare: not proxied) and returns the
	// provider's record id. typ is A, AAAA or CNAME; a CNAME value has no trailing dot.
	createRecord(ctx context.Context, zone, name, typ, value string) (string, error)
	// deleteRecord deletes record id from zone. A record that is already gone is not an error.
	deleteRecord(ctx context.Context, zone, id string) error
}

// typedRecord is one record at a name.
type typedRecord struct {
	id, typ, value string
}

// ErrDNSDenied is returned by recordAPI calls the provider refused for lack of permission.
// Zone is true when the credentials cannot see the zone at all (a Cloudflare token without
// it, a domain not in the AliDNS/DNSPod/Baidu account); false when they see it but may not
// change records. Bad or revoked credentials are reported the same way (Zone false).
type ErrDNSDenied struct {
	Kind string // provider kind: cloudflare, alidns, tencentcloud, baiducloud
	Zone bool
}

func (e ErrDNSDenied) Error() string {
	if e.Zone {
		return e.Kind + ": the credentials cannot access this DNS zone"
	}
	return e.Kind + ": the credentials may not change DNS records in this zone"
}

// newRecordAPI builds the recordAPI for credentials.
func newRecordAPI(c DNSCredentials) (recordAPI, error) {
	switch c.Kind {
	case "cloudflare":
		return &cfRecordAPI{&cfRecords{token: c.Token, hc: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}}, nil
	case "alidns", "tencentcloud", "baiducloud":
		a, err := newSDKClients(c)
		if err != nil {
			return nil, err
		}
		return &sdkRecordAPI{kind: c.Kind, a: a}, nil
	case "route53":
		return rrAPI{newRoute53Records(c)}, nil
	case "digitalocean":
		return rrAPI{newDigitalOceanRecords(c)}, nil
	case "hetzner":
		return rrAPI{newHetznerRecords(c)}, nil
	}
	return nil, errors.New("unsupported DNS provider")
}

// Shared helpers.

// normCNAME lowercases a CNAME value and drops the trailing dot some providers store.
func normCNAME(v string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(v)), ".")
}

func recordValue(typ, v string) string {
	if typ == "CNAME" {
		return normCNAME(v)
	}
	return v
}

func wantedType(t string) (string, bool) {
	t = strings.ToUpper(t)
	return t, t == "A" || t == "AAAA" || t == "CNAME"
}

// apexRR is the zone-relative label of name: "@" for the zone apex.
func apexRR(zone, name string) (string, error) {
	if name == zone {
		return "@", nil
	}
	return zoneRR(zone, name)
}

// recordFail turns a provider error into the error callers see: ErrDNSDenied when the
// provider refused for lack of rights, the context error when ctx ended, else a fixed
// message. The provider's own text (it can echo request data) is never returned.
func recordFail(ctx context.Context, kind, op string, err error, classify func(error) (ErrDNSDenied, bool)) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if d, ok := classify(err); ok {
		d.Kind = kind
		return d
	}
	return errors.New(kind + " DNS record " + op + " failed")
}

// Cloudflare.

type cfRecordAPI struct{ c *cfRecords }

// Cloudflare error codes for authentication/authorization failures. 10000 "Authentication
// error", 10001 "Unable to authenticate request", 9109 "Invalid access token"/unauthorized
// to access the resource, 9103 "Unknown X-Auth-Key or X-Auth-Email", 9106/9107 missing
// auth headers, 6102 "Invalid format for User-Agent/Key". See cloudflare.com error docs.
var cfAuthCodes = map[int]bool{10000: true, 10001: true, 9109: true, 9103: true, 9106: true, 9107: true, 6102: true}

const cfRecordNotFound = 81044 // "Record does not exist"

type cfEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code int `json:"code"`
	} `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

func (e cfEnvelope) has(code int) bool {
	for _, x := range e.Errors {
		if x.Code == code {
			return true
		}
	}
	return false
}

// cfDenial classifies a Cloudflare response (status plus error codes) as a permission refusal.
func cfDenial(status int, codes []int) (ErrDNSDenied, bool) {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return ErrDNSDenied{Kind: "cloudflare"}, true
	}
	for _, c := range codes {
		if cfAuthCodes[c] {
			return ErrDNSDenied{Kind: "cloudflare"}, true
		}
	}
	return ErrDNSDenied{}, false
}

func (a *cfRecordAPI) call(ctx context.Context, method, path string, body any) (int, cfEnvelope, error) {
	var env cfEnvelope
	resp, err := a.c.do(ctx, method, path, body)
	if err != nil {
		if ctx.Err() != nil {
			return 0, env, ctx.Err()
		}
		return 0, env, errors.New("Cloudflare request failed")
	}
	defer resp.Body.Close()
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env) // an unparsable body is judged by status
	return resp.StatusCode, env, nil
}

// check maps a finished call to nil, ErrDNSDenied or a plain error.
func (a *cfRecordAPI) check(status int, env cfEnvelope) error {
	codes := make([]int, 0, len(env.Errors))
	for _, e := range env.Errors {
		codes = append(codes, e.Code)
	}
	if d, ok := cfDenial(status, codes); ok {
		return d
	}
	if status < 200 || status > 299 || !env.Success {
		return errors.New("Cloudflare request failed (HTTP " + strconv.Itoa(status) + ")")
	}
	return nil
}

func (a *cfRecordAPI) zone(ctx context.Context, zone string) (string, error) {
	c := a.c
	c.mu.Lock()
	id, ok := c.zoneIDs[zone]
	c.mu.Unlock()
	if ok {
		return id, nil
	}
	status, env, err := a.call(ctx, http.MethodGet, "/zones?name="+url.QueryEscape(zone), nil)
	if err != nil {
		return "", err
	}
	if err := a.check(status, env); err != nil {
		return "", err
	}
	var zones []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(env.Result, &zones) != nil {
		return "", errors.New("Cloudflare zone lookup failed")
	}
	if len(zones) == 0 {
		return "", ErrDNSDenied{Kind: "cloudflare", Zone: true} // a valid token sees no such zone
	}
	c.mu.Lock()
	if c.zoneIDs == nil {
		c.zoneIDs = map[string]string{}
	}
	c.zoneIDs[zone] = zones[0].ID
	c.mu.Unlock()
	return zones[0].ID, nil
}

func (a *cfRecordAPI) recordsAt(ctx context.Context, zone, name string) ([]typedRecord, error) {
	zid, err := a.zone(ctx, zone)
	if err != nil {
		return nil, err
	}
	out := []typedRecord{}
	for page := 1; page <= 100; page++ {
		status, env, err := a.call(ctx, http.MethodGet, "/zones/"+zid+"/dns_records?per_page=100&page="+strconv.Itoa(page)+"&name="+url.QueryEscape(name), nil)
		if err != nil {
			return nil, err
		}
		if err := a.check(status, env); err != nil {
			return nil, err
		}
		var rows []struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Name    string `json:"name"`
			Content string `json:"content"`
		}
		if json.Unmarshal(env.Result, &rows) != nil {
			return nil, errors.New("Cloudflare record lookup failed")
		}
		for _, r := range rows {
			if t, ok := wantedType(r.Type); ok && strings.EqualFold(r.Name, name) {
				out = append(out, typedRecord{id: r.ID, typ: t, value: recordValue(t, r.Content)})
			}
		}
		if len(rows) == 0 || page >= env.ResultInfo.TotalPages {
			break
		}
	}
	return out, nil
}

func (a *cfRecordAPI) createRecord(ctx context.Context, zone, name, typ, value string) (string, error) {
	zid, err := a.zone(ctx, zone)
	if err != nil {
		return "", err
	}
	status, env, err := a.call(ctx, http.MethodPost, "/zones/"+zid+"/dns_records", map[string]any{"type": typ, "name": name, "content": value, "ttl": 60, "proxied": false})
	if err != nil {
		return "", err
	}
	if err := a.check(status, env); err != nil {
		return "", err
	}
	var res struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(env.Result, &res) != nil || res.ID == "" {
		return "", errors.New("Cloudflare record creation returned no id")
	}
	return res.ID, nil
}

func (a *cfRecordAPI) deleteRecord(ctx context.Context, zone, id string) error {
	zid, err := a.zone(ctx, zone)
	if err != nil {
		return err
	}
	status, env, err := a.call(ctx, http.MethodDelete, "/zones/"+zid+"/dns_records/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound && env.has(cfRecordNotFound) {
		return nil
	}
	return a.check(status, env)
}

// AliDNS, DNSPod, Baidu.

type sdkRecordAPI struct {
	kind string
	a    *sdkDNS
}

func (s *sdkRecordAPI) fail(ctx context.Context, op string, err error) error {
	switch s.kind {
	case "alidns":
		return recordFail(ctx, s.kind, op, err, aliDenial)
	case "baiducloud":
		return recordFail(ctx, s.kind, op, err, baiduDenial)
	}
	return recordFail(ctx, s.kind, op, err, dnspodDenial)
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// aliDenial classifies an AliDNS error. Codes are from the Alibaba Cloud DNS / common OpenAPI
// error tables (Forbidden.RAM, InvalidAccessKeyId.*, SignatureDoesNotMatch,
// InvalidDomainName.NoExist, IncorrectDomainUser, DomainRecordNotBelongToUser).
func aliDenial(err error) (ErrDNSDenied, bool) {
	var code string
	var status int
	var de *dara.SDKError
	var te *tea.SDKError
	switch {
	case errors.As(err, &de):
		if de.Code != nil {
			code = *de.Code
		}
		if de.StatusCode != nil {
			status = *de.StatusCode
		}
	case errors.As(err, &te):
		if te.Code != nil {
			code = *te.Code
		}
		if te.StatusCode != nil {
			status = *te.StatusCode
		}
	default:
		return ErrDNSDenied{}, false
	}
	switch code {
	case "InvalidDomainName.NoExist", "IncorrectDomainUser", "DomainRecordNotBelongToUser":
		return ErrDNSDenied{Zone: true}, true
	}
	if hasAnyPrefix(code, "Forbidden", "NoPermission", "InvalidAccessKeyId") || code == "SignatureDoesNotMatch" || status == http.StatusForbidden || status == http.StatusUnauthorized {
		return ErrDNSDenied{}, true
	}
	return ErrDNSDenied{}, false
}

// aliRecordGone reports a delete of a record id AliDNS no longer knows.
func aliRecordGone(err error) bool {
	var de *dara.SDKError
	if errors.As(err, &de) && de.Code != nil {
		return strings.HasPrefix(*de.Code, "InvalidRecordId")
	}
	var te *tea.SDKError
	if errors.As(err, &te) && te.Code != nil {
		return strings.HasPrefix(*te.Code, "InvalidRecordId")
	}
	return false
}

// dnspodDenial classifies a DNSPod cloud API error using the SDK's code constants.
func dnspodDenial(err error) (ErrDNSDenied, bool) {
	var e *errorsdk.TencentCloudSDKError
	if !errors.As(err, &e) {
		return ErrDNSDenied{}, false
	}
	switch e.Code {
	case dnspod.RESOURCENOTFOUND_NODATAOFDOMAIN, dnspod.INVALIDPARAMETERVALUE_DOMAINNOTEXISTS, dnspod.INVALIDPARAMETER_DOMAININVALID,
		dnspod.OPERATIONDENIED_NOPERMISSIONTOOPERATEDOMAIN, dnspod.OPERATIONDENIED_NOTRESOURCEOWNER, dnspod.OPERATIONDENIED_DOMAINOWNERALLOWEDONLY:
		return ErrDNSDenied{Zone: true}, true
	}
	if hasAnyPrefix(e.Code, dnspod.UNAUTHORIZEDOPERATION, dnspod.AUTHFAILURE, dnspod.OPERATIONDENIED) {
		return ErrDNSDenied{}, true
	}
	return ErrDNSDenied{}, false
}

func dnspodRecordGone(err error) bool {
	var e *errorsdk.TencentCloudSDKError
	return errors.As(err, &e) && (e.Code == dnspod.RESOURCENOTFOUND_NODATAOFRECORD || e.Code == dnspod.INVALIDPARAMETER_RECORDIDINVALID)
}

// baiduDenial classifies a Baidu Cloud error: HTTP 401/403 or access-denied codes are a
// refusal; a missing zone is Zone true.
func baiduDenial(err error) (ErrDNSDenied, bool) {
	var e *bce.BceServiceError
	if !errors.As(err, &e) {
		return ErrDNSDenied{}, false
	}
	lc := strings.ToLower(e.Code)
	switch {
	case strings.Contains(lc, "zone") && (e.StatusCode == http.StatusNotFound || strings.Contains(lc, "notexist") || strings.Contains(lc, "notfound") || strings.Contains(lc, "nosuch")):
		return ErrDNSDenied{Zone: true}, true
	case e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden,
		e.Code == bce.EACCESS_DENIED, e.Code == bce.EINVALID_ACCESS_KEY_ID, e.Code == bce.ESIGNATURE_DOES_NOT_MATCH, e.Code == bce.EINVALID_HTTP_AUTH_HEADER:
		return ErrDNSDenied{}, true
	}
	return ErrDNSDenied{}, false
}

func baiduRecordGone(err error) bool {
	var e *bce.BceServiceError
	if !errors.As(err, &e) || e.StatusCode != http.StatusNotFound {
		return false
	}
	_, zone := baiduDenial(err)
	return !zone
}

func (s *sdkRecordAPI) recordsAt(ctx context.Context, zone, name string) ([]typedRecord, error) {
	rr, err := apexRR(zone, name)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := []typedRecord{}
	switch {
	case s.a.baidu != nil:
		for marker, n := "", 0; n < 100; n++ {
			res, err := baidudns.ListRecord(baiduCtx{s.a.baidu, ctx}, zone, rr, "", marker, 1000)
			if err != nil || res == nil {
				return nil, s.fail(ctx, "lookup", err)
			}
			for _, row := range res.Records {
				if t, ok := wantedType(row.Type); ok && row.Id != "" && row.Rr == rr {
					out = append(out, typedRecord{id: row.Id, typ: t, value: recordValue(t, row.Value)})
				}
			}
			if !res.IsTruncated || res.NextMarker == "" || res.NextMarker == marker {
				break
			}
			marker = res.NextMarker
		}
	case s.a.ali != nil:
		for page := int64(1); page <= 100; page++ {
			q := new(aliapi.DescribeDomainRecordsRequest).SetDomainName(zone).SetRRKeyWord(rr).SetSearchMode("COMBINATION").SetPageSize(100).SetPageNumber(page)
			res, err := aliapi.DescribeDomainRecordsWithContext(ctx, s.a.ali, q, &dara.RuntimeOptions{})
			if err != nil || res == nil || res.Body == nil || res.Body.DomainRecords == nil {
				return nil, s.fail(ctx, "lookup", err)
			}
			rows := res.Body.DomainRecords.Record
			for _, row := range rows {
				if row == nil || row.RR == nil || row.Type == nil || row.RecordId == nil || row.Value == nil || *row.RR != rr {
					continue
				}
				if t, ok := wantedType(*row.Type); ok {
					out = append(out, typedRecord{id: *row.RecordId, typ: t, value: recordValue(t, *row.Value)})
				}
			}
			if len(rows) < 100 {
				break
			}
		}
	default:
		for page := 0; page < 100; page++ {
			q := dnspod.NewDescribeRecordListRequest()
			q.Domain = new(zone)
			q.Subdomain = new(rr)
			q.Limit = common.Uint64Ptr(100)
			q.Offset = new(uint64(page * 100))
			res, err := dnspod.DescribeRecordListWithContext(ctx, s.a.tencent, q)
			if dnspodRecordGone(err) {
				break
			}
			if err != nil || res == nil || res.Response == nil {
				return nil, s.fail(ctx, "lookup", err)
			}
			rows := res.Response.RecordList
			for _, row := range rows {
				if row == nil || row.Name == nil || row.Type == nil || row.RecordId == nil || row.Value == nil || *row.Name != rr {
					continue
				}
				if t, ok := wantedType(*row.Type); ok {
					out = append(out, typedRecord{id: strconv.FormatUint(*row.RecordId, 10), typ: t, value: recordValue(t, *row.Value)})
				}
			}
			if len(rows) < 100 {
				break
			}
		}
	}
	return out, nil
}

func (s *sdkRecordAPI) createRecord(ctx context.Context, zone, name, typ, value string) (string, error) {
	rr, err := apexRR(zone, name)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	typ = strings.ToUpper(typ)
	if _, ok := wantedType(typ); !ok {
		return "", errors.New("unsupported DNS record type")
	}
	if typ == "CNAME" {
		value = normCNAME(value)
	}
	switch {
	case s.a.baidu != nil:
		// Baidu's create answers no id: create, then find the record by rr/type/value.
		// 300 is Baidu's TTL floor (baiduATTL), not 60.
		ttl := int32(baiduATTL)
		req := &baidudns.CreateRecordRequest{Rr: rr, Type: typ, Value: value, Ttl: &ttl, Description: new("berth")}
		if err := baidudns.CreateRecord(baiduCtx{s.a.baidu, ctx}, zone, req, ""); err != nil {
			return "", s.fail(ctx, "creation", err)
		}
		recs, err := s.recordsAt(ctx, zone, name)
		if err != nil {
			return "", err
		}
		for _, r := range recs {
			if r.typ == typ && recordValue(typ, r.value) == recordValue(typ, value) {
				return r.id, nil
			}
		}
		return "", errors.New("baiducloud DNS record was created but not found")
	case s.a.ali != nil:
		q := new(aliapi.AddDomainRecordRequest).SetDomainName(zone).SetRR(rr).SetType(typ).SetValue(value).SetTTL(60)
		res, err := aliapi.AddDomainRecordWithContext(ctx, s.a.ali, q, &dara.RuntimeOptions{})
		if err != nil {
			return "", s.fail(ctx, "creation", err)
		}
		if res == nil || res.Body == nil || res.Body.RecordId == nil {
			return "", errors.New("alidns DNS record creation returned no id")
		}
		return *res.Body.RecordId, nil
	}
	q := dnspod.NewCreateRecordRequest()
	q.Domain = new(zone)
	q.SubDomain = new(rr)
	q.RecordType = new(typ)
	q.RecordLine = new("默认")
	if typ == "CNAME" {
		value += "." // the DNSPod API takes a CNAME target as an absolute name
	}
	q.Value = new(value)
	q.TTL = common.Uint64Ptr(60)
	res, err := dnspod.CreateRecordWithContext(ctx, s.a.tencent, q)
	if err != nil {
		return "", s.fail(ctx, "creation", err)
	}
	if res == nil || res.Response == nil || res.Response.RecordId == nil {
		return "", errors.New("tencentcloud DNS record creation returned no id")
	}
	return strconv.FormatUint(*res.Response.RecordId, 10), nil
}

func (s *sdkRecordAPI) deleteRecord(ctx context.Context, zone, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case s.a.baidu != nil:
		if err := baidudns.DeleteRecord(baiduCtx{s.a.baidu, ctx}, zone, id, ""); err != nil {
			if baiduRecordGone(err) {
				return nil
			}
			return s.fail(ctx, "delete", err)
		}
	case s.a.ali != nil:
		if _, err := aliapi.DeleteDomainRecordWithContext(ctx, s.a.ali, new(aliapi.DeleteDomainRecordRequest).SetRecordId(id), &dara.RuntimeOptions{}); err != nil {
			if aliRecordGone(err) {
				return nil
			}
			return s.fail(ctx, "delete", err)
		}
	default:
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			return errors.New("invalid DNS record ID")
		}
		q := dnspod.NewDeleteRecordRequest()
		q.Domain = new(zone)
		q.RecordId = &n
		if _, err := dnspod.DeleteRecordWithContext(ctx, s.a.tencent, q); err != nil {
			if dnspodRecordGone(err) {
				return nil
			}
			return s.fail(ctx, "delete", err)
		}
	}
	return nil
}
