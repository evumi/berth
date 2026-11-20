package certs

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// hetznerAPIBase is the Hetzner Cloud API origin (DNS lives in the Cloud API; the legacy
// dns.hetzner.com API is not used). Tests point it at an httptest server.
var hetznerAPIBase = "https://api.hetzner.cloud/v1"

// hetznerRecords is the Hetzner Cloud DNS API (zones and RRSets). Names are zone-relative
// ("@" for the apex). RRsets have no record ids, so each value gets a synthesized one.
type hetznerRecords struct{ c *restClient }

func newHetznerRecords(c DNSCredentials) *hetznerRecords {
	return &hetznerRecords{newRESTClient(hetznerAPIBase, c.Token)}
}

func (h *hetznerRecords) fail(ctx context.Context, op string, zoneScoped bool, err error) error {
	return recordFail(ctx, "hetzner", op, err, restDenial(zoneScoped))
}

type hzMeta struct {
	Pagination struct {
		NextPage *int `json:"next_page"`
	} `json:"pagination"`
}

type hzRRSet struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Records []struct {
		Value string `json:"value"`
	} `json:"records"`
}

func (r hzRRSet) values() []string {
	v := make([]string, 0, len(r.Records))
	for _, x := range r.Records {
		v = append(v, x.Value)
	}
	return v
}

// hetznerZones pages GET /zones (50 per page), capped at maxZones.
func hetznerZones(ctx context.Context, token string) ([]string, error) {
	c := newRESTClient(hetznerAPIBase, token)
	var zones []string
	for page := 1; page <= 100; page++ {
		var out struct {
			Zones []struct {
				Name string `json:"name"`
			} `json:"zones"`
			Meta hzMeta `json:"meta"`
		}
		if err := c.do(ctx, http.MethodGet, "/zones?per_page=50&page="+strconv.Itoa(page), nil, &out); err != nil {
			return nil, zoneListFail(ctx, "Hetzner", err)
		}
		for _, z := range out.Zones {
			zones = append(zones, strings.ToLower(z.Name))
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		if len(out.Zones) == 0 || out.Meta.Pagination.NextPage == nil {
			break
		}
	}
	return zones, nil
}

func hzZonePath(zone string) string { return "/zones/" + url.PathEscape(zone) }
func hzSetPath(zone, rr, typ string) string {
	return hzZonePath(zone) + "/rrsets/" + url.PathEscape(rr) + "/" + typ
}

// rrsets pages the zone's RRsets with the given encoded query.
func (h *hetznerRecords) rrsets(ctx context.Context, zone, query string) ([]hzRRSet, error) {
	var all []hzRRSet
	for page := 1; page <= 100; page++ {
		var out struct {
			RRSets []hzRRSet `json:"rrsets"`
			Meta   hzMeta    `json:"meta"`
		}
		if err := h.c.do(ctx, http.MethodGet, hzZonePath(zone)+"/rrsets?per_page=100&page="+strconv.Itoa(page)+query, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.RRSets...)
		if len(out.RRSets) == 0 || out.Meta.Pagination.NextPage == nil || len(all) >= maxZones*4 {
			break
		}
	}
	return all, nil
}

// rrset returns one RRset, nil when it does not exist.
func (h *hetznerRecords) rrset(ctx context.Context, zone, rr, typ string) (*hzRRSet, error) {
	var out struct {
		RRSet hzRRSet `json:"rrset"`
	}
	err := h.c.do(ctx, http.MethodGet, hzSetPath(zone, rr, typ), nil, &out)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out.RRSet, nil
}

// wait follows an RRset action until it leaves "running" (bounded; a slow action is not an
// error, the change is already accepted).
func (h *hetznerRecords) wait(ctx context.Context, a *struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
}) error {
	if a == nil || a.ID == 0 || a.Status == "success" {
		return nil
	}
	if a.Status == "error" {
		return errors.New("Hetzner DNS change failed")
	}
	for range 20 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		var out struct {
			Action *struct {
				Status string `json:"status"`
			} `json:"action"`
		}
		if err := h.c.do(ctx, http.MethodGet, "/actions/"+strconv.FormatInt(a.ID, 10), nil, &out); err != nil {
			return err
		}
		if out.Action == nil {
			return nil
		}
		switch out.Action.Status {
		case "error":
			return errors.New("Hetzner DNS change failed")
		case "running":
		default:
			return nil
		}
	}
	return nil
}

type hzActionResp struct {
	Action *struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
	} `json:"action"`
}

func (h *hetznerRecords) act(ctx context.Context, method, path string, body any) error {
	var out hzActionResp
	if err := h.c.do(ctx, method, path, body, &out); err != nil {
		return err
	}
	return h.wait(ctx, out.Action)
}

func hzValue(typ, v string) string {
	if typ == "CNAME" {
		return cnameTarget(v)
	}
	return v
}

func (h *hetznerRecords) recordsAt(ctx context.Context, zone, name string) ([]typedRecord, error) {
	rr, err := apexRR(zone, name)
	if err != nil {
		return nil, err
	}
	sets, err := h.rrsets(ctx, zone, "&name="+url.QueryEscape(rr))
	if err != nil {
		return nil, h.fail(ctx, "lookup", true, err)
	}
	out := []typedRecord{}
	for _, s := range sets {
		t, ok := wantedType(s.Type)
		if !ok || !strings.EqualFold(s.Name, rr) {
			continue
		}
		for _, v := range s.values() {
			v = recordValue(t, v)
			out = append(out, typedRecord{id: rrID(t, name, v), typ: t, value: v})
		}
	}
	return out, nil
}

func (h *hetznerRecords) createRecord(ctx context.Context, zone, name, typ, value string) (string, error) {
	rr, err := apexRR(zone, name)
	if err != nil {
		return "", err
	}
	typ = strings.ToUpper(typ)
	if _, ok := wantedType(typ); !ok {
		return "", errors.New("unsupported DNS record type")
	}
	value = recordValue(typ, value)
	id := rrID(typ, name, value)
	set, err := h.rrset(ctx, zone, rr, typ)
	if err != nil {
		return "", h.fail(ctx, "creation", true, err)
	}
	if set != nil {
		for _, v := range set.values() {
			if recordValue(typ, v) == value {
				return id, nil
			}
		}
	}
	body := map[string]any{"ttl": 60, "records": []map[string]string{{"value": hzValue(typ, value)}}}
	if err := h.act(ctx, http.MethodPost, hzSetPath(zone, rr, typ)+"/actions/add_records", body); err != nil {
		return "", h.fail(ctx, "creation", true, err)
	}
	return id, nil
}

func (h *hetznerRecords) deleteRecord(ctx context.Context, zone, id string) error {
	typ, name, value, ok := parseRRID(id)
	if !ok {
		return errors.New("invalid DNS record ID")
	}
	rr, err := apexRR(zone, name)
	if err != nil {
		return err
	}
	set, err := h.rrset(ctx, zone, rr, typ)
	if err != nil {
		return h.fail(ctx, "delete", false, err)
	}
	if set == nil {
		return nil
	}
	var stored []string
	for _, v := range set.values() {
		if recordValue(typ, v) == value {
			stored = append(stored, v)
		}
	}
	if len(stored) == 0 {
		return nil
	}
	if len(set.values()) == len(stored) {
		err = h.act(ctx, http.MethodDelete, hzSetPath(zone, rr, typ), nil)
	} else {
		recs := make([]map[string]string, 0, len(stored))
		for _, v := range slices.Compact(stored) {
			recs = append(recs, map[string]string{"value": v})
		}
		err = h.act(ctx, http.MethodPost, hzSetPath(zone, rr, typ)+"/actions/remove_records", map[string]any{"records": recs})
	}
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return h.fail(ctx, "delete", false, err)
	}
	return nil
}

func (h *hetznerRecords) listA(ctx context.Context, zone string) (map[string]string, error) {
	sets, err := h.rrsets(ctx, zone, "&type=A")
	if err != nil {
		return nil, h.fail(ctx, "lookup", true, err)
	}
	out := map[string]string{}
	for _, s := range sets {
		if s.Type != "A" || len(s.Records) == 0 {
			continue
		}
		out[fullName(zone, s.Name)] = s.Records[0].Value
		if len(out) >= maxZones {
			break
		}
	}
	return out, nil
}
