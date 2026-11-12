package certs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
)

type fakeSets struct {
	n    int
	recs map[string][]aRecord
	ops  []string
}

func (f *fakeSets) aRecords(_ context.Context, _, name string) ([]aRecord, error) {
	return slices.Clone(f.recs[name]), nil
}
func (f *fakeSets) createA(_ context.Context, _, name, ip string) error {
	f.n++
	f.recs[name] = append(f.recs[name], aRecord{id: fmt.Sprint(f.n), ip: ip})
	f.ops = append(f.ops, "create:"+ip)
	return nil
}
func (f *fakeSets) deleteRecord(_ context.Context, _, id string) error {
	for name, rs := range f.recs {
		for i, r := range rs {
			if r.id == id {
				f.recs[name] = slices.Delete(rs, i, i+1)
				f.ops = append(f.ops, "delete:"+r.ip)
				return nil
			}
		}
	}
	return errors.New("no such record")
}

func TestCheckGeneratedName(t *testing.T) {
	for name, ok := range map[string]bool{
		"web-production.acme.example.com":      true,
		"WEB-production.acme.example.com.":     true,
		"web-pr-1.acme.preview.example.com":    true,
		"acme.example.com":                     false, // one label: the org parent itself
		"*.acme.example.com":                   false,
		"shop.db.example.com":                  false,
		"x.shop.db.example.com":                false, // the database namespace stays reconcileDBRecords'
		"web-production.acme.other.com":        false,
		"web_production.acme.example.com":      false,
		"-web.acme.example.com":                false,
		"web-production.acme.example.com.evil": false,
		"web-production.acme.notexample.com":   false,
	} {
		_, err := CheckGeneratedName("example.com", name)
		if (err == nil) != ok {
			t.Errorf("CheckGeneratedName(%q) = %v, want ok=%v", name, err, ok)
		}
	}
}

func TestHostRecordsSetA(t *testing.T) {
	ctx := context.Background()
	const name = "web-production.acme.example.com"
	f := &fakeSets{recs: map[string][]aRecord{}}
	h := &hostRecords{base: "example.com", zone: "example.com", api: f}

	if err := h.SetA(ctx, name, []string{"1.1.1.1", "2.2.2.2"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.LookupA(ctx, name); !slices.Equal(got, []string{"1.1.1.1", "2.2.2.2"}) {
		t.Fatalf("after create: %v", got)
	}
	// Move: the new address is added before the old one goes, so the name never has no records.
	f.ops = nil
	if err := h.SetA(ctx, name, []string{"2.2.2.2", "3.3.3.3"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.ops, []string{"create:3.3.3.3", "delete:1.1.1.1"}) {
		t.Fatalf("ops = %v", f.ops)
	}
	// Unchanged: no writes.
	f.ops = nil
	if err := h.SetA(ctx, name, []string{"3.3.3.3", "2.2.2.2"}); err != nil || len(f.ops) != 0 {
		t.Fatalf("unchanged set wrote %v (%v)", f.ops, err)
	}
	// Empty: everything goes, and the wildcard answers again.
	if err := h.SetA(ctx, name, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.LookupA(ctx, name); len(got) != 0 {
		t.Fatalf("after delete: %v", got)
	}
	if err := h.SetA(ctx, name, []string{"2001:db8::1"}); err == nil {
		t.Fatal("IPv6 accepted as an A record")
	}
	if err := h.SetA(ctx, "shop.db.example.com", []string{"1.1.1.1"}); !errors.As(err, new(ErrRecordNameOutOfScope)) {
		t.Fatalf("db name: %v", err)
	}
}
