package certs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// route53BaseEndpoint overrides the Route 53 endpoint; empty is the real global endpoint.
// Tests point it at an httptest server.
var route53BaseEndpoint string

func route53HTTPClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// route53Denial classifies a Route 53 error: IAM/signature codes (or HTTP 403/401) are a refusal,
// a hosted zone the account does not have is Zone true.
func route53Denial(err error) (ErrDNSDenied, bool) {
	var ae *route53APIError
	if errors.As(err, &ae) {
		switch ae.Code {
		case "AccessDenied", "AccessDeniedException", "UnrecognizedClientException", "InvalidClientTokenId", "SignatureDoesNotMatch":
			return ErrDNSDenied{}, true
		case "NoSuchHostedZone":
			return ErrDNSDenied{Zone: true}, true
		}
		if ae.StatusCode == http.StatusForbidden || ae.StatusCode == http.StatusUnauthorized {
			return ErrDNSDenied{}, true
		}
	}
	return ErrDNSDenied{}, false
}

var errRoute53NoZone = ErrDNSDenied{Kind: "route53", Zone: true}

// route53Zones lists public hosted zones (ListHostedZones, 100 per page), capped at maxZones.
func route53Zones(ctx context.Context, c DNSCredentials) ([]string, error) {
	cli := newRoute53Client(c, route53HTTPClient())
	var zones []string
	var marker string
	for range 100 {
		out, err := cli.listHostedZones(ctx, marker, 100)
		if err != nil {
			return nil, zoneListFail(ctx, "Route 53", err)
		}
		for _, z := range out.HostedZones {
			if z.Config != nil && z.Config.PrivateZone {
				continue
			}
			zones = append(zones, r53Name(z.Name))
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		if !out.IsTruncated || out.NextMarker == "" {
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
	c *route53Client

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
	dnsName, hostedZoneID := zone, ""
	for range 5 {
		out, err := r.c.listHostedZonesByName(ctx, dnsName, hostedZoneID, 20)
		if err != nil {
			return "", err
		}
		for _, z := range out.HostedZones {
			if r53Name(z.Name) != zone {
				return "", errRoute53NoZone // sorted by name: the rest are other zones
			}
			if z.Config != nil && z.Config.PrivateZone {
				continue
			}
			id := strings.TrimPrefix(z.ID, "/hostedzone/")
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
		dnsName, hostedZoneID = out.NextDNSName, out.NextHostedZoneID
	}
	return "", errRoute53NoZone
}

// rrset returns the RRset of typ at name, nil when there is none (or it is an alias, which
// has no values to manage; alias is reported separately).
func (r *route53Records) rrset(ctx context.Context, zid, name, typ string) (*r53ResourceRecordSet, error) {
	out, err := r.c.listResourceRecordSets(ctx, zid, name, typ, "", 1)
	if err != nil {
		return nil, err
	}
	for i := range out.ResourceRecordSets {
		s := &out.ResourceRecordSets[i]
		if r53Name(s.Name) == name && s.Type == typ && s.SetIdentifier == "" {
			return s, nil
		}
	}
	return nil, nil
}

func r53Values(s *r53ResourceRecordSet) []string {
	v := make([]string, 0, len(s.ResourceRecords))
	for _, x := range s.ResourceRecords {
		v = append(v, x.Value)
	}
	return v
}

func (r *route53Records) change(ctx context.Context, zid, action string, set r53ResourceRecordSet) error {
	_, err := r.c.changeResourceRecordSets(ctx, zid, "Managed by Berth", action, set)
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
	var cur []r53ResourceRecord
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
	ttl := int64(60)
	set := r53ResourceRecordSet{
		Name:            name,
		Type:            typ,
		TTL:             &ttl,
		ResourceRecords: append(cur, r53ResourceRecord{Value: wire}),
	}
	if err := r.change(ctx, zid, "UPSERT", set); err != nil {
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
	var keep []r53ResourceRecord
	for _, rec := range s.ResourceRecords {
		if recordValue(typ, rec.Value) != value {
			keep = append(keep, rec)
		}
	}
	if len(keep) == len(s.ResourceRecords) {
		return nil
	}
	if len(keep) == 0 {
		err = r.change(ctx, zid, "DELETE", *s) // DELETE must repeat the set exactly
	} else {
		next := *s
		next.ResourceRecords = keep
		err = r.change(ctx, zid, "UPSERT", next)
	}
	if err != nil {
		var ae *route53APIError
		if errors.As(err, &ae) && ae.Code == "InvalidChangeBatch" {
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
	startName, startType, startID := "", "", ""
	for range 100 {
		res, err := r.c.listResourceRecordSets(ctx, zid, startName, startType, startID, 300)
		if err != nil {
			return nil, r.fail(ctx, "lookup", err)
		}
		for _, s := range res.ResourceRecordSets {
			if s.Type != "A" || s.AliasTarget != nil || len(s.ResourceRecords) == 0 || s.SetIdentifier != "" {
				continue
			}
			out[r53Name(s.Name)] = s.ResourceRecords[0].Value
			if len(out) >= maxZones {
				return out, nil
			}
		}
		if !res.IsTruncated {
			break
		}
		startName, startType, startID = res.NextRecordName, res.NextRecordType, res.NextRecordIdentifier
	}
	return out, nil
}
