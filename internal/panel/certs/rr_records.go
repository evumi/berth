package certs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// recordPrims is the small record API each REST/SDK provider (DigitalOcean, Hetzner Cloud,
// Route 53) implements. rrAPI turns it into the three interfaces the package consumes:
// recordAPI (custom domains), providerRecords (database names) and recordSets (generated
// hostnames).
type recordPrims interface {
	// recordsAt returns the A, AAAA and CNAME records at name (see recordAPI).
	recordsAt(ctx context.Context, zone, name string) ([]typedRecord, error)
	// createRecord adds one record (TTL 60) and returns its id.
	createRecord(ctx context.Context, zone, name, typ, value string) (string, error)
	// deleteRecord deletes one record by id; an already-gone record is not an error.
	deleteRecord(ctx context.Context, zone, id string) error
	// listA returns every A record of zone, full lowercase name -> ip (first value wins).
	listA(ctx context.Context, zone string) (map[string]string, error)
}

type rrAPI struct{ recordPrims }

func (r rrAPI) aRecords(ctx context.Context, zone, name string) ([]aRecord, error) {
	recs, err := r.recordsAt(ctx, zone, name)
	if err != nil {
		return nil, err
	}
	out := []aRecord{}
	for _, x := range recs {
		if x.typ == "A" {
			out = append(out, aRecord{id: x.id, ip: x.value})
		}
	}
	return out, nil
}

func (r rrAPI) createA(ctx context.Context, zone, name, ip string) error {
	_, err := r.createRecord(ctx, zone, name, "A", ip)
	return err
}

// upsertA makes name's A set exactly {ip}: add first, then remove the others, so the name
// never goes empty.
func (r rrAPI) upsertA(ctx context.Context, zone, name, ip string) error {
	cur, err := r.aRecords(ctx, zone, name)
	if err != nil {
		return err
	}
	have := false
	for _, c := range cur {
		have = have || c.ip == ip
	}
	if !have {
		if err := r.createA(ctx, zone, name, ip); err != nil {
			return err
		}
	}
	kept := false
	for _, c := range cur {
		if c.ip == ip && !kept {
			kept = true
			continue
		}
		if err := r.deleteRecord(ctx, zone, c.id); err != nil {
			return err
		}
	}
	return nil
}

func (r rrAPI) deleteA(ctx context.Context, zone, name string) error {
	cur, err := r.aRecords(ctx, zone, name)
	if err != nil {
		return err
	}
	for _, c := range cur {
		if err := r.deleteRecord(ctx, zone, c.id); err != nil {
			return err
		}
	}
	return nil
}

// rrID builds the synthesized id of one value of an RRset: TYPE|name|value. Providers whose
// API works on RRsets have no record ids; the name travels in the id because deleteRecord is
// not told it.
func rrID(typ, name, value string) string { return typ + "|" + name + "|" + value }

func parseRRID(id string) (typ, name, value string, ok bool) {
	p := strings.SplitN(id, "|", 3)
	if len(p) != 3 || p[0] == "" || p[1] == "" || p[2] == "" {
		return "", "", "", false
	}
	return p[0], p[1], p[2], true
}

// fullName is the lowercase hostname of the zone-relative label rr ("@" is the apex).
func fullName(zone, rr string) string {
	rr = strings.ToLower(rr)
	if rr == "@" || rr == "" {
		return zone
	}
	if rr == zone || strings.HasSuffix(rr, "."+zone) {
		return rr
	}
	return rr + "." + zone
}

// cnameTarget is a CNAME value in the absolute form (trailing dot) the APIs want.
func cnameTarget(v string) string { return normCNAME(v) + "." }

// restErr is a failed REST call: only the status and the provider's short error code are
// kept, never the body.
type restErr struct {
	status int
	code   string
}

func (e *restErr) Error() string { return "HTTP " + strconv.Itoa(e.status) }

// restClient is a minimal bearer-token JSON client shared by DigitalOcean and Hetzner Cloud.
type restClient struct {
	base, token string
	hc          *http.Client
}

func newRESTClient(base, token string) *restClient {
	return &restClient{base: strings.TrimSuffix(base, "/"), token: token, hc: &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// do sends the request; a non-2xx status is a *restErr, a transport failure a fixed error
// (the url.Error text names the request, not the token, but is not worth passing on).
func (c *restClient) do(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return errors.New("invalid DNS API request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("DNS API request failed")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			ID    string `json:"id"` // DigitalOcean
			Error struct {
				Code string `json:"code"`
			} `json:"error"` // Hetzner
		}
		_ = json.Unmarshal(raw, &e)
		code := e.ID
		if e.Error.Code != "" {
			code = e.Error.Code
		}
		return &restErr{status: resp.StatusCode, code: code}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if json.Unmarshal(raw, out) != nil {
		return errors.New("DNS API returned an unreadable response")
	}
	return nil
}

// restDenial classifies a REST failure: 401/403 is a refusal; with zoneScoped, a 404 means
// the credentials do not see the zone.
func restDenial(zoneScoped bool) func(error) (ErrDNSDenied, bool) {
	return func(err error) (ErrDNSDenied, bool) {
		var re *restErr
		if !errors.As(err, &re) {
			return ErrDNSDenied{}, false
		}
		switch {
		case re.status == http.StatusUnauthorized || re.status == http.StatusForbidden || re.code == "unauthorized" || re.code == "forbidden":
			return ErrDNSDenied{}, true
		case zoneScoped && re.status == http.StatusNotFound:
			return ErrDNSDenied{Zone: true}, true
		}
		return ErrDNSDenied{}, false
	}
}

func isNotFound(err error) bool {
	var re *restErr
	return errors.As(err, &re) && re.status == http.StatusNotFound
}

// zoneListFail is the fixed error of a failed zone listing.
func zoneListFail(ctx context.Context, name string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = err
	return errors.New(name + " zone listing failed")
}
