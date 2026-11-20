package memstore

import (
	"context"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// cpDomain copies a domain with its own DNS state, so callers never share it with the store.
func cpDomain(d *core.Domain) *core.Domain {
	c := *d
	if d.DNS != nil {
		c.DNS = cp(d.DNS)
	}
	c.DNSAuto = cpDNSAuto(d.DNSAuto)
	return &c
}

func cpDNSAuto(a *core.DomainDNSAuto) *core.DomainDNSAuto {
	if a == nil {
		return nil
	}
	c := *a
	c.Records = slices.Clone(a.Records)
	c.Conflicts = slices.Clone(a.Conflicts)
	return &c
}

// UpdateDomainDNSAuto stores the automatic DNS record state of one domain (nil clears it).
func (o *orgStore) UpdateDomainDNSAuto(ctx context.Context, id string, st *core.DomainDNSAuto) error {
	defer o.lock()()
	x, ok := o.s.domains[id]
	if !ok || x.OrgID != o.org {
		return notFound("domain", id)
	}
	d2 := *x
	d2.DNSAuto = cpDNSAuto(st)
	o.s.domains[id] = &d2
	return nil
}

func (o *orgStore) OwnedDNSRecords(ctx context.Context) ([]store.OwnedDNSRecord, error) {
	defer o.lock()()
	var out []store.OwnedDNSRecord
	for _, r := range o.s.dnsRecords {
		if r.OrgID == o.org {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b store.OwnedDNSRecord) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		switch {
		case a.RecordID < b.RecordID:
			return -1
		case a.RecordID > b.RecordID:
			return 1
		}
		return 0
	})
	return out, nil
}

// AddOwnedDNSRecord upserts on (org, provider, record id), as the sqlite primary key does.
func (o *orgStore) AddOwnedDNSRecord(ctx context.Context, r *store.OwnedDNSRecord) error {
	defer o.lock()()
	r.OrgID = o.org
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now()
	}
	c := *r
	for i, x := range o.s.dnsRecords {
		if x.OrgID == o.org && x.ProviderID == r.ProviderID && x.RecordID == r.RecordID {
			o.s.dnsRecords[i] = c
			return nil
		}
	}
	o.s.dnsRecords = append(o.s.dnsRecords, c)
	return nil
}

func (o *orgStore) DeleteOwnedDNSRecord(ctx context.Context, providerID, recordID string) error {
	defer o.lock()()
	o.s.dnsRecords = slices.DeleteFunc(o.s.dnsRecords, func(x store.OwnedDNSRecord) bool {
		return x.OrgID == o.org && x.ProviderID == providerID && x.RecordID == recordID
	})
	return nil
}
