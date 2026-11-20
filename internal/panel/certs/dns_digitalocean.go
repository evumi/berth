package certs

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// doAPIBase is the DigitalOcean API origin; tests point it at an httptest server.
var doAPIBase = "https://api.digitalocean.com"

// digitalOceanRecords is the DigitalOcean DNS record API (https://docs.digitalocean.com/
// reference/api/digitalocean/#tag/Domain-Records). Records have numeric ids.
type digitalOceanRecords struct{ c *restClient }

func newDigitalOceanRecords(c DNSCredentials) *digitalOceanRecords {
	return &digitalOceanRecords{newRESTClient(doAPIBase, c.Token)}
}

func (d *digitalOceanRecords) fail(ctx context.Context, op string, zoneScoped bool, err error) error {
	return recordFail(ctx, "digitalocean", op, err, restDenial(zoneScoped))
}

type doRecord struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
}

type doRecordPage struct {
	Records []doRecord `json:"domain_records"`
	Links   struct {
		Pages struct {
			Next string `json:"next"`
		} `json:"pages"`
	} `json:"links"`
}

func doZonePath(zone string) string { return "/v2/domains/" + url.PathEscape(zone) }

// doZones lists the account's domains (GET /v2/domains, 100 per page), capped at maxZones.
func doZones(ctx context.Context, token string) ([]string, error) {
	c := newRESTClient(doAPIBase, token)
	var zones []string
	for page := 1; page <= 100; page++ {
		var out struct {
			Domains []struct {
				Name string `json:"name"`
			} `json:"domains"`
			Links struct {
				Pages struct {
					Next string `json:"next"`
				} `json:"pages"`
			} `json:"links"`
		}
		if err := c.do(ctx, http.MethodGet, "/v2/domains?per_page=100&page="+strconv.Itoa(page), nil, &out); err != nil {
			return nil, zoneListFail(ctx, "DigitalOcean", err)
		}
		for _, z := range out.Domains {
			zones = append(zones, strings.ToLower(z.Name))
			if len(zones) >= maxZones {
				return zones, nil
			}
		}
		if len(out.Domains) == 0 || out.Links.Pages.Next == "" {
			break
		}
	}
	return zones, nil
}

// list pages /records with the given query (already encoded, may be empty).
func (d *digitalOceanRecords) list(ctx context.Context, zone, query string) ([]doRecord, error) {
	var all []doRecord
	for page := 1; page <= 100; page++ {
		var out doRecordPage
		if err := d.c.do(ctx, http.MethodGet, doZonePath(zone)+"/records?per_page=200&page="+strconv.Itoa(page)+query, nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Records...)
		if len(out.Records) == 0 || out.Links.Pages.Next == "" || len(all) >= maxZones*4 {
			break
		}
	}
	return all, nil
}

func (d *digitalOceanRecords) recordsAt(ctx context.Context, zone, name string) ([]typedRecord, error) {
	rr, err := apexRR(zone, name)
	if err != nil {
		return nil, err
	}
	rows, err := d.list(ctx, zone, "&name="+url.QueryEscape(name))
	if err != nil {
		return nil, d.fail(ctx, "lookup", true, err)
	}
	out := []typedRecord{}
	for _, r := range rows {
		// The API filters by FQDN; keep only the exact label in case it ever matches loosely.
		if t, ok := wantedType(r.Type); ok && strings.EqualFold(r.Name, rr) {
			out = append(out, typedRecord{id: strconv.FormatInt(r.ID, 10), typ: t, value: recordValue(t, strings.TrimSuffix(r.Data, "."))})
		}
	}
	return out, nil
}

func (d *digitalOceanRecords) createRecord(ctx context.Context, zone, name, typ, value string) (string, error) {
	rr, err := apexRR(zone, name)
	if err != nil {
		return "", err
	}
	typ = strings.ToUpper(typ)
	if _, ok := wantedType(typ); !ok {
		return "", errors.New("unsupported DNS record type")
	}
	data := value
	if typ == "CNAME" {
		data = cnameTarget(value) // DigitalOcean reads an undotted CNAME target as relative to the zone
	}
	var out struct {
		Record doRecord `json:"domain_record"`
	}
	body := map[string]any{"type": typ, "name": rr, "data": data, "ttl": 60}
	if err := d.c.do(ctx, http.MethodPost, doZonePath(zone)+"/records", body, &out); err != nil {
		return "", d.fail(ctx, "creation", true, err)
	}
	if out.Record.ID == 0 {
		return "", errors.New("digitalocean DNS record creation returned no id")
	}
	return strconv.FormatInt(out.Record.ID, 10), nil
}

func (d *digitalOceanRecords) deleteRecord(ctx context.Context, zone, id string) error {
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 {
		return errors.New("invalid DNS record ID")
	}
	err := d.c.do(ctx, http.MethodDelete, doZonePath(zone)+"/records/"+id, nil, nil)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return d.fail(ctx, "delete", false, err)
	}
	return nil
}

func (d *digitalOceanRecords) listA(ctx context.Context, zone string) (map[string]string, error) {
	rows, err := d.list(ctx, zone, "&type=A")
	if err != nil {
		return nil, d.fail(ctx, "lookup", true, err)
	}
	out := map[string]string{}
	for _, r := range rows {
		if r.Type != "A" {
			continue
		}
		n := fullName(zone, r.Name)
		if _, ok := out[n]; !ok {
			out[n] = r.Data
		}
		if len(out) >= maxZones {
			break
		}
	}
	return out, nil
}
