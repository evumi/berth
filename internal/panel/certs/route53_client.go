package certs

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-acme/lego/v4/challenge/dns01"
)

const (
	route53DefaultEndpoint = "https://route53.amazonaws.com"
	route53XMLNS           = "https://route53.amazonaws.com/doc/2013-04-01/"
	route53Region          = "us-east-1"
	route53Service         = "route53"
	route53MaxResponseSize = 4 << 20
)

// Test hooks for deterministic backoff and polling in unit tests.
var (
	route53RetryDelay   = 200 * time.Millisecond
	route53PollInterval = 4 * time.Second
	route53Now          = func() time.Time { return time.Now().UTC() }
)

// route53APIError is a Route 53 HTTP/XML error. Error() intentionally omits the upstream
// message so provider-echoed tokens or secrets can never leak into logs or API responses.
type route53APIError struct {
	StatusCode int
	Code       string
}

func (e *route53APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("route53 HTTP %d (%s)", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("route53 HTTP %d", e.StatusCode)
}

func (e *route53APIError) retryable() bool {
	switch e.StatusCode {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	switch e.Code {
	case "Throttling", "ThrottlingException", "TooManyRequestsException", "RequestExpired", "PriorRequestNotComplete", "InternalError", "ServiceUnavailable":
		return true
	}
	return false
}

// route53Client talks to the Route 53 2013-04-01 REST XML API using explicit static
// credentials and AWS Signature Version 4. It never consults process env or IMDS.
type route53Client struct {
	keyID     string
	keySecret string
	endpoint  string
	hc        *http.Client
}

func newRoute53Client(c DNSCredentials, hc *http.Client) *route53Client {
	ep := route53DefaultEndpoint
	if route53BaseEndpoint != "" {
		ep = strings.TrimRight(route53BaseEndpoint, "/")
	}
	if hc == nil {
		hc = route53HTTPClient()
	}
	return &route53Client{
		keyID:     c.KeyID,
		keySecret: c.KeySecret,
		endpoint:  ep,
		hc:        hc,
	}
}

func (c *route53Client) doXML(ctx context.Context, method, reqPath string, query url.Values, reqBody any, out any) error {
	var bodyBytes []byte
	if reqBody != nil {
		var err error
		bodyBytes, err = xml.Marshal(reqBody)
		if err != nil {
			return err
		}
	}
	rawURL := c.endpoint + reqPath
	if len(query) > 0 {
		rawURL += "?" + canonicalAWSQuery(query)
	}

	const maxAttempts = 5
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			base := route53RetryDelay * time.Duration(1<<(attempt-1))
			// Add up to 25% jitter to avoid synchronized retries against Route 53's 5 req/s quota.
			jitter := time.Duration(0)
			if base > 4 {
				jitter = time.Duration(rand.Int64N(int64(base / 4)))
			}
			if err := sleepContext(ctx, base+jitter); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return err
		}
		if len(bodyBytes) > 0 {
			req.Header.Set("Content-Type", "application/xml")
		}
		signAWSv4(req, bodyBytes, c.keyID, c.keySecret, route53Region, route53Service, route53Now())

		resp, err := c.hc.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return err
			}
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, route53MaxResponseSize))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if ctx.Err() != nil {
				return readErr
			}
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(raw) > 0 {
				if err := xml.Unmarshal(raw, out); err != nil {
					return fmt.Errorf("route53 decode XML: %w", err)
				}
			}
			return nil
		}
		apiErr := parseRoute53Error(resp.StatusCode, raw)
		lastErr = apiErr
		if !apiErr.retryable() {
			return apiErr
		}
	}
	return lastErr
}

func parseRoute53Error(status int, body []byte) *route53APIError {
	var errResp struct {
		Error struct {
			Code string `xml:"Code"`
		} `xml:"Error"`
	}
	if xml.Unmarshal(body, &errResp) == nil && errResp.Error.Code != "" {
		return &route53APIError{StatusCode: status, Code: errResp.Error.Code}
	}
	// Route 53 returns <InvalidChangeBatch> directly on some batch validation failures.
	var root struct {
		XMLName xml.Name
	}
	if xml.Unmarshal(body, &root) == nil && root.XMLName.Local == "InvalidChangeBatch" {
		return &route53APIError{StatusCode: status, Code: "InvalidChangeBatch"}
	}
	return &route53APIError{StatusCode: status}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// signAWSv4 signs req in place using AWS Signature Version 4.
func signAWSv4(req *http.Request, body []byte, accessKey, secretKey, region, service string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	payloadHash := sha256Hex(body)
	host := req.Host
	if host == "" {
		host = req.URL.Host
		req.Host = host
	}
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	headers := map[string]string{
		"host":                 host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		headers["content-type"] = ct
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonHeaders strings.Builder
	for _, k := range keys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(strings.TrimSpace(headers[k]))
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonURI := awsURIEncode(req.URL.Path, false)
	if canonURI == "" {
		canonURI = "/"
	}
	canonQuery := canonicalAWSQuery(req.URL.Query())

	canonReq := req.Method + "\n" +
		canonURI + "\n" +
		canonQuery + "\n" +
		canonHeaders.String() + "\n" +
		signedHeaders + "\n" +
		payloadHash

	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonReq))

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", accessKey, scope, signedHeaders, sig))
}

func canonicalAWSQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	pairs := make([]kv, 0, len(q))
	for k, vals := range q {
		ek := awsURIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, kv{ek, ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, kv{ek, awsURIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

// awsURIEncode percent-encodes s per AWS SigV4 (RFC 3986 unreserved characters stay bare).
func awsURIEncode(s string, encodeSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' || ch == '.' || ch == '~' || (!encodeSlash && ch == '/') {
			b.WriteByte(ch)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[ch>>4])
		b.WriteByte(hexDigits[ch&0x0F])
	}
	return b.String()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

// ---- Route 53 XML types & operations ----

type r53HostedZone struct {
	ID     string `xml:"Id"`
	Name   string `xml:"Name"`
	Config *struct {
		PrivateZone bool `xml:"PrivateZone"`
	} `xml:"Config"`
}

type r53ListHostedZonesOutput struct {
	HostedZones []r53HostedZone `xml:"HostedZones>HostedZone"`
	IsTruncated bool            `xml:"IsTruncated"`
	NextMarker  string          `xml:"NextMarker"`
}

type r53ListHostedZonesByNameOutput struct {
	HostedZones      []r53HostedZone `xml:"HostedZones>HostedZone"`
	IsTruncated      bool            `xml:"IsTruncated"`
	NextDNSName      string          `xml:"NextDNSName"`
	NextHostedZoneID string          `xml:"NextHostedZoneId"`
}

type r53ResourceRecord struct {
	Value string `xml:"Value"`
}

type r53AliasTarget struct {
	HostedZoneID string `xml:"HostedZoneId"`
	DNSName      string `xml:"DNSName"`
}

type r53ResourceRecordSet struct {
	Name            string              `xml:"Name"`
	Type            string              `xml:"Type"`
	SetIdentifier   string              `xml:"SetIdentifier,omitempty"`
	TTL             *int64              `xml:"TTL,omitempty"`
	ResourceRecords []r53ResourceRecord `xml:"ResourceRecords>ResourceRecord,omitempty"`
	AliasTarget     *r53AliasTarget     `xml:"AliasTarget,omitempty"`
}

type r53ListRRSetOutput struct {
	ResourceRecordSets    []r53ResourceRecordSet `xml:"ResourceRecordSets>ResourceRecordSet"`
	IsTruncated           bool                   `xml:"IsTruncated"`
	NextRecordName        string                 `xml:"NextRecordName"`
	NextRecordType        string                 `xml:"NextRecordType"`
	NextRecordIdentifier  string                 `xml:"NextRecordIdentifier"`
}

type r53ChangeRequest struct {
	XMLName     xml.Name       `xml:"ChangeResourceRecordSetsRequest"`
	XMLNS       string         `xml:"xmlns,attr"`
	ChangeBatch r53ChangeBatch `xml:"ChangeBatch"`
}

type r53ChangeBatch struct {
	Comment string      `xml:"Comment,omitempty"`
	Changes []r53Change `xml:"Changes>Change"`
}

type r53Change struct {
	Action            string               `xml:"Action"`
	ResourceRecordSet r53ResourceRecordSet `xml:"ResourceRecordSet"`
}

type r53ChangeInfo struct {
	ID     string `xml:"Id"`
	Status string `xml:"Status"`
}

type r53ChangeOutput struct {
	ChangeInfo r53ChangeInfo `xml:"ChangeInfo"`
}

func (c *route53Client) listHostedZones(ctx context.Context, marker string, maxItems int) (*r53ListHostedZonesOutput, error) {
	q := url.Values{}
	if marker != "" {
		q.Set("marker", marker)
	}
	if maxItems > 0 {
		q.Set("maxitems", strconv.Itoa(maxItems))
	}
	var out r53ListHostedZonesOutput
	if err := c.doXML(ctx, http.MethodGet, "/2013-04-01/hostedzone", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *route53Client) listHostedZonesByName(ctx context.Context, dnsName, hostedZoneID string, maxItems int) (*r53ListHostedZonesByNameOutput, error) {
	q := url.Values{}
	if dnsName != "" {
		q.Set("dnsname", dnsName)
	}
	if hostedZoneID != "" {
		q.Set("hostedzoneid", hostedZoneID)
	}
	if maxItems > 0 {
		q.Set("maxitems", strconv.Itoa(maxItems))
	}
	var out r53ListHostedZonesByNameOutput
	if err := c.doXML(ctx, http.MethodGet, "/2013-04-01/hostedzonesbyname", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func validRoute53ID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func (c *route53Client) listResourceRecordSets(ctx context.Context, zoneID, startName, startType, startID string, maxItems int) (*r53ListRRSetOutput, error) {
	if !validRoute53ID(zoneID) {
		return nil, fmt.Errorf("route53: invalid hosted zone id")
	}
	q := url.Values{}
	if startName != "" {
		q.Set("name", startName)
	}
	if startType != "" {
		q.Set("type", startType)
	}
	if startID != "" {
		q.Set("identifier", startID)
	}
	if maxItems > 0 {
		q.Set("maxitems", strconv.Itoa(maxItems))
	}
	var out r53ListRRSetOutput
	if err := c.doXML(ctx, http.MethodGet, "/2013-04-01/hostedzone/"+zoneID+"/rrset", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *route53Client) changeResourceRecordSets(ctx context.Context, zoneID, comment, action string, set r53ResourceRecordSet) (r53ChangeInfo, error) {
	if !validRoute53ID(zoneID) {
		return r53ChangeInfo{}, fmt.Errorf("route53: invalid hosted zone id")
	}
	req := r53ChangeRequest{
		XMLNS: route53XMLNS,
		ChangeBatch: r53ChangeBatch{
			Comment: comment,
			Changes: []r53Change{{Action: action, ResourceRecordSet: set}},
		},
	}
	var out r53ChangeOutput
	if err := c.doXML(ctx, http.MethodPost, "/2013-04-01/hostedzone/"+zoneID+"/rrset", nil, req, &out); err != nil {
		return r53ChangeInfo{}, err
	}
	return out.ChangeInfo, nil
}

func (c *route53Client) getChange(ctx context.Context, changeID string) (r53ChangeInfo, error) {
	id := strings.TrimPrefix(changeID, "/change/")
	if !validRoute53ID(id) {
		return r53ChangeInfo{}, fmt.Errorf("route53: invalid change id")
	}
	var out r53ChangeOutput
	if err := c.doXML(ctx, http.MethodGet, "/2013-04-01/change/"+id, nil, nil, &out); err != nil {
		return r53ChangeInfo{}, err
	}
	return out.ChangeInfo, nil
}

// ---- ACME DNS-01 provider for Route 53 ----

type route53ACMEProvider struct {
	ctx           context.Context
	records       *route53Records
	challengeInfo func(domain, keyAuth string) dns01.ChallengeInfo

	mu sync.Mutex // serializes read-modify-write on TXT RRsets for concurrent apex+wildcard challenges
}

func newRoute53ACMEProvider(ctx context.Context, c DNSCredentials, hc *http.Client) *route53ACMEProvider {
	return &route53ACMEProvider{
		ctx:           ctx,
		records:       &route53Records{c: newRoute53Client(c, hc)},
		challengeInfo: dns01.GetChallengeInfo,
	}
}

func (p *route53ACMEProvider) Timeout() (time.Duration, time.Duration) {
	return 2 * time.Minute, route53PollInterval
}

func (p *route53ACMEProvider) resolveZoneID(ctx context.Context, fqdn string) (string, error) {
	name := strings.TrimSuffix(strings.ToLower(fqdn), ".")
	labels := strings.Split(name, ".")
	// Walk from the exact FQDN upward (i := 0) so dedicated _acme-challenge.<domain> zones
	// and CNAME-delegated zone apexes match before falling back to parent zones.
	for i := 0; i < len(labels); i++ {
		candidate := strings.Join(labels[i:], ".")
		if candidate == "" {
			continue
		}
		zid, err := p.records.hostedZone(ctx, candidate)
		if err == nil {
			return zid, nil
		}
		if errors.Is(err, errRoute53NoZone) {
			continue
		}
		return "", err
	}
	return "", errRoute53NoZone
}

func (p *route53ACMEProvider) Present(domain, token, keyAuth string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	info := p.challengeInfo(domain, keyAuth)
	name := strings.TrimSuffix(strings.ToLower(info.EffectiveFQDN), ".")
	quoted := strconv.Quote(info.Value)

	p.mu.Lock()
	zid, err := p.resolveZoneID(p.ctx, info.EffectiveFQDN)
	if err != nil {
		p.mu.Unlock()
		return p.records.fail(p.ctx, "TXT creation", err)
	}
	cur, err := p.records.rrset(p.ctx, zid, name, "TXT")
	if err != nil {
		p.mu.Unlock()
		return p.records.fail(p.ctx, "TXT creation", err)
	}
	var recs []r53ResourceRecord
	ttl := int64(120)
	already := false
	if cur != nil {
		if cur.TTL != nil && *cur.TTL > 0 {
			ttl = *cur.TTL
		}
		for _, rec := range cur.ResourceRecords {
			if rec.Value == quoted {
				already = true
			}
			recs = append(recs, rec)
		}
	}
	if !already {
		recs = append(recs, r53ResourceRecord{Value: quoted})
	}
	set := r53ResourceRecordSet{
		Name:            name,
		Type:            "TXT",
		TTL:             &ttl,
		ResourceRecords: recs,
	}
	change, err := p.records.c.changeResourceRecordSets(p.ctx, zid, "Managed by Berth ACME DNS-01", "UPSERT", set)
	p.mu.Unlock()
	if err != nil {
		return p.records.fail(p.ctx, "TXT creation", err)
	}
	return p.waitInSync(p.ctx, change)
}

func (p *route53ACMEProvider) CleanUp(domain, token, keyAuth string) error {
	// Detach from order cancellation so cleanup still removes TXT records on aborted orders.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	info := p.challengeInfo(domain, keyAuth)
	name := strings.TrimSuffix(strings.ToLower(info.EffectiveFQDN), ".")
	quoted := strconv.Quote(info.Value)

	p.mu.Lock()
	defer p.mu.Unlock()

	zid, err := p.resolveZoneID(ctx, info.EffectiveFQDN)
	if err != nil {
		if errors.Is(err, errRoute53NoZone) {
			return nil
		}
		return p.records.fail(ctx, "TXT cleanup", err)
	}
	cur, err := p.records.rrset(ctx, zid, name, "TXT")
	if err != nil {
		return p.records.fail(ctx, "TXT cleanup", err)
	}
	if cur == nil {
		return nil
	}
	var keep []r53ResourceRecord
	for _, rec := range cur.ResourceRecords {
		if rec.Value != quoted {
			keep = append(keep, rec)
		}
	}
	if len(keep) == len(cur.ResourceRecords) {
		return nil
	}
	var changeErr error
	if len(keep) == 0 {
		_, changeErr = p.records.c.changeResourceRecordSets(ctx, zid, "Managed by Berth ACME DNS-01", "DELETE", *cur)
	} else {
		next := *cur
		next.ResourceRecords = keep
		_, changeErr = p.records.c.changeResourceRecordSets(ctx, zid, "Managed by Berth ACME DNS-01", "UPSERT", next)
	}
	if changeErr != nil {
		var ae *route53APIError
		if errors.As(changeErr, &ae) && ae.Code == "InvalidChangeBatch" {
			return nil
		}
		return p.records.fail(ctx, "TXT cleanup", changeErr)
	}
	return nil
}

func (p *route53ACMEProvider) waitInSync(ctx context.Context, change r53ChangeInfo) error {
	if change.ID == "" || strings.EqualFold(change.Status, "INSYNC") {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		if err := sleepContext(waitCtx, route53PollInterval); err != nil {
			return err
		}
		cur, err := p.records.c.getChange(waitCtx, change.ID)
		if err != nil {
			return p.records.fail(waitCtx, "TXT propagation", err)
		}
		if strings.EqualFold(cur.Status, "INSYNC") {
			return nil
		}
	}
}
