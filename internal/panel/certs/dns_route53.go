package certs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	r53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/smithy-go"
)

// route53BaseEndpoint overrides the Route 53 endpoint; empty is the real global endpoint.
// Tests point it at an httptest server.
var route53BaseEndpoint string

// newRoute53Client builds a Route 53 client from the sealed key pair only: no environment,
// shared config file or instance role is consulted. Route 53 is global, signed for us-east-1.
func newRoute53Client(c DNSCredentials, hc *http.Client) *route53.Client {
	cfg := aws.Config{
		Region:           "us-east-1",
		Credentials:      credentials.NewStaticCredentialsProvider(c.KeyID, c.KeySecret, ""),
		HTTPClient:       hc,
		RetryMaxAttempts: 3,
	}
	return route53.NewFromConfig(cfg, func(o *route53.Options) {
		if route53BaseEndpoint != "" {
			o.BaseEndpoint = aws.String(route53BaseEndpoint)
		}
	})
}

func route53HTTPClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// route53Denial classifies a Route 53 error: IAM/signature codes (or HTTP 403) are a refusal,
// a hosted zone the account does not have is Zone true.
func route53Denial(err error) (ErrDNSDenied, bool) {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "AccessDenied", "AccessDeniedException", "UnrecognizedClientException", "InvalidClientTokenId", "SignatureDoesNotMatch":
			return ErrDNSDenied{}, true
		case "NoSuchHostedZone":
			return ErrDNSDenied{Zone: true}, true
		}
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) && (re.HTTPStatusCode() == http.StatusForbidden || re.HTTPStatusCode() == http.StatusUnauthorized) {
		return ErrDNSDenied{}, true
	}
	return ErrDNSDenied{}, false
}

var errRoute53NoZone = ErrDNSDenied{Kind: "route53", Zone: true}

// route53Zones lists public hosted zones (ListHostedZones, 100 per page), capped at maxZones.
func route53Zones(ctx context.Context, c DNSCredentials) ([]string, error) {
	cli := newRoute53Client(c, route53HTTPClient())
	var zones []string
	var marker *string
	for range 100 {
		out, err := cli.ListHostedZones(ctx, &route53.ListHostedZonesInput{Marker: marker, MaxItems: aws.Int32(100)})
		if err != nil {
			return nil, zoneListFail(ctx, "Route 53", err)
		}
		for _, z := range out.HostedZones {
			if z.Config != nil && z.Config.PrivateZone {
				continue
			}
			zones = append(zones, r53Name(aws.ToString(z.Name)))
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		if !out.IsTruncated || out.NextMarker == nil {
			break
		}
		marker = out.NextMarker
	}
	return zones, nil
}

// r53Name lowercases a Route 53 name, drops the trailing dot and unescapes the wildcard.
func r53Name(n string) string {
	return strings.TrimSuffix(strings.ReplaceAll(strings.ToLower(n), `\052`, "*"), ".")
}

// route53Records is the Route 53 record API. Records are RRset values; ids are synthesized.
type route53Records struct {
	c *route53.Client

	mu    sync.Mutex
	zones map[string]string
}

func newRoute53Records(c DNSCredentials) *route53Records {
	return &route53Records{c: newRoute53Client(c, route53HTTPClient())}
}

func (r *route53Records) fail(ctx context.Context, op string, err error) error {
	if errors.Is(err, errRoute53NoZone) {
		return errRoute53NoZone
	}
	return recordFail(ctx, "route53", op, err, route53Denial)
}

// hostedZone resolves the public hosted zone id of zone (ListHostedZonesByName).
func (r *route53Records) hostedZone(ctx context.Context, zone string) (string, error) {
	r.mu.Lock()
	id, ok := r.zones[zone]
	r.mu.Unlock()
	if ok {
		return id, nil
	}
	in := &route53.ListHostedZonesByNameInput{DNSName: aws.String(zone), MaxItems: aws.Int32(20)}
	for range 5 {
		out, err := r.c.ListHostedZonesByName(ctx, in)
		if err != nil {
			return "", err
		}
		for _, z := range out.HostedZones {
			if r53Name(aws.ToString(z.Name)) != zone {
				return "", errRoute53NoZone // sorted by name: the rest are other zones
			}
			if z.Config != nil && z.Config.PrivateZone {
				continue
			}
			id := strings.TrimPrefix(aws.ToString(z.Id), "/hostedzone/")
			r.mu.Lock()
			if r.zones == nil {
				r.zones = map[string]string{}
			}
			r.zones[zone] = id
			r.mu.Unlock()
			return id, nil
		}
		if !out.IsTruncated {
			break
		}
		in.DNSName, in.HostedZoneId = out.NextDNSName, out.NextHostedZoneId
	}
	return "", errRoute53NoZone
}

// rrset returns the RRset of typ at name, nil when there is none (or it is an alias, which
// has no values to manage; alias is reported separately).
func (r *route53Records) rrset(ctx context.Context, zid, name, typ string) (set *r53types.ResourceRecordSet, err error) {
	out, err := r.c.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{
		HostedZoneId: aws.String(zid), StartRecordName: aws.String(name), StartRecordType: r53types.RRType(typ), MaxItems: aws.Int32(1),
	})
	if err != nil {
		return nil, err
	}
	for i := range out.ResourceRecordSets {
		s := &out.ResourceRecordSets[i]
		if r53Name(aws.ToString(s.Name)) == name && string(s.Type) == typ && s.SetIdentifier == nil {
			return s, nil
		}
	}
	return nil, nil
}

func r53Values(s *r53types.ResourceRecordSet) []string {
	v := make([]string, 0, len(s.ResourceRecords))
	for _, x := range s.ResourceRecords {
		v = append(v, aws.ToString(x.Value))
	}
	return v
}

func (r *route53Records) change(ctx context.Context, zid string, action r53types.ChangeAction, set *r53types.ResourceRecordSet) error {
	_, err := r.c.ChangeResourceRecordSets(ctx, &route53.ChangeResourceRecordSetsInput{
		HostedZoneId: aws.String(zid),
		ChangeBatch:  &r53types.ChangeBatch{Comment: aws.String("Managed by Berth"), Changes: []r53types.Change{{Action: action, ResourceRecordSet: set}}},
	})
	return err
}

func (r *route53Records) recordsAt(ctx context.Context, zone, name string) ([]typedRecord, error) {
	zid, err := r.hostedZone(ctx, zone)
	if err != nil {
		return nil, r.fail(ctx, "lookup", err)
	}
	out := []typedRecord{}
	for _, typ := range []string{"A", "AAAA", "CNAME"} {
		s, err := r.rrset(ctx, zid, name, typ)
		if err != nil {
			return nil, r.fail(ctx, "lookup", err)
		}
		if s == nil || s.AliasTarget != nil {
			continue
		}
		for _, v := range r53Values(s) {
			v = recordValue(typ, v)
			out = append(out, typedRecord{id: rrID(typ, name, v), typ: typ, value: v})
		}
	}
	return out, nil
}

func (r *route53Records) createRecord(ctx context.Context, zone, name, typ, value string) (string, error) {
	typ = strings.ToUpper(typ)
	if _, ok := wantedType(typ); !ok {
		return "", errors.New("unsupported DNS record type")
	}
	value = recordValue(typ, value)
	zid, err := r.hostedZone(ctx, zone)
	if err != nil {
		return "", r.fail(ctx, "creation", err)
	}
	s, err := r.rrset(ctx, zid, name, typ)
	if err != nil {
		return "", r.fail(ctx, "creation", err)
	}
	wire := value
	if typ == "CNAME" {
		wire = cnameTarget(value)
	}
	var cur []r53types.ResourceRecord
	if s != nil {
		if s.AliasTarget != nil {
			return "", errors.New("route53 DNS record creation failed")
		}
		for _, v := range r53Values(s) {
			if recordValue(typ, v) == value {
				return rrID(typ, name, value), nil
			}
		}
		cur = s.ResourceRecords
	}
	set := &r53types.ResourceRecordSet{
		Name: aws.String(name), Type: r53types.RRType(typ), TTL: aws.Int64(60),
		ResourceRecords: append(cur, r53types.ResourceRecord{Value: aws.String(wire)}),
	}
	if err := r.change(ctx, zid, r53types.ChangeActionUpsert, set); err != nil {
		return "", r.fail(ctx, "creation", err)
	}
	return rrID(typ, name, value), nil
}

func (r *route53Records) deleteRecord(ctx context.Context, zone, id string) error {
	typ, name, value, ok := parseRRID(id)
	if !ok {
		return errors.New("invalid DNS record ID")
	}
	zid, err := r.hostedZone(ctx, zone)
	if err != nil {
		return r.fail(ctx, "delete", err)
	}
	s, err := r.rrset(ctx, zid, name, typ)
	if err != nil {
		return r.fail(ctx, "delete", err)
	}
	if s == nil || s.AliasTarget != nil {
		return nil
	}
	var keep []r53types.ResourceRecord
	for _, rec := range s.ResourceRecords {
		if recordValue(typ, aws.ToString(rec.Value)) != value {
			keep = append(keep, rec)
		}
	}
	if len(keep) == len(s.ResourceRecords) {
		return nil
	}
	if len(keep) == 0 {
		err = r.change(ctx, zid, r53types.ChangeActionDelete, s) // DELETE must repeat the set exactly
	} else {
		next := *s
		next.ResourceRecords = keep
		err = r.change(ctx, zid, r53types.ChangeActionUpsert, &next)
	}
	if err != nil {
		var ae smithy.APIError
		if errors.As(err, &ae) && ae.ErrorCode() == "InvalidChangeBatch" {
			return nil // changed under us: the value is gone or the set moved on
		}
		return r.fail(ctx, "delete", err)
	}
	return nil
}

func (r *route53Records) listA(ctx context.Context, zone string) (map[string]string, error) {
	zid, err := r.hostedZone(ctx, zone)
	if err != nil {
		return nil, r.fail(ctx, "lookup", err)
	}
	out := map[string]string{}
	in := &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(zid), MaxItems: aws.Int32(300)}
	for range 100 {
		res, err := r.c.ListResourceRecordSets(ctx, in)
		if err != nil {
			return nil, r.fail(ctx, "lookup", err)
		}
		for _, s := range res.ResourceRecordSets {
			if s.Type != r53types.RRTypeA || s.AliasTarget != nil || len(s.ResourceRecords) == 0 || s.SetIdentifier != nil {
				continue
			}
			out[r53Name(aws.ToString(s.Name))] = aws.ToString(s.ResourceRecords[0].Value)
			if len(out) >= maxZones {
				return out, nil
			}
		}
		if !res.IsTruncated {
			break
		}
		in.StartRecordName, in.StartRecordType, in.StartRecordIdentifier = res.NextRecordName, res.NextRecordType, res.NextRecordIdentifier
	}
	return out, nil
}
