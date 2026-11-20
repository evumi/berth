package certs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func kinds(t *testing.T) map[string]fakeDNS {
	r := newFakeR53(t)
	r.addPrivate("example.com") // a private zone of the same name must be skipped
	return map[string]fakeDNS{"route53": r, "digitalocean": newFakeDO(t), "hetzner": newFakeHZ(t)}
}

func noSecret(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	for _, s := range []string{fakeToken, fakeKeyID, fakeKeySec, "Bearer"} {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("error leaks %q: %v", s, err)
		}
	}
}

func TestRRKindsRecordAPI(t *testing.T) {
	ctx := context.Background()
	for kind, f := range kinds(t) {
		t.Run(kind, func(t *testing.T) {
			f.addZone("example.com")
			f.addZone("other.org")
			api, err := newRecordAPI(f.creds())
			if err != nil {
				t.Fatal(err)
			}
			const name = "app.example.com"
			f.seed(name, "TXT", "\"v=x\"")
			f.seed("other.example.com", "A", "9.9.9.9")
			if recs, err := api.recordsAt(ctx, "example.com", name); err != nil || len(recs) != 0 {
				t.Fatalf("recordsAt empty: %v %v", recs, err)
			}
			id1, err := api.createRecord(ctx, "example.com", name, "A", "1.2.3.4")
			if err != nil || id1 == "" {
				t.Fatalf("create A: %q %v", id1, err)
			}
			id2, err := api.createRecord(ctx, "example.com", name, "A", "5.6.7.8")
			if err != nil {
				t.Fatal(err)
			}
			if id1 == id2 {
				t.Fatal("ids of two values must differ")
			}
			if _, err := api.createRecord(ctx, "example.com", name, "AAAA", "2001:db8::1"); err != nil {
				t.Fatal(err)
			}
			recs, err := api.recordsAt(ctx, "example.com", name)
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, r := range recs {
				got[r.typ+" "+r.value] = true
			}
			want := []string{"A 1.2.3.4", "A 5.6.7.8", "AAAA 2001:db8::1"}
			if len(recs) != 3 || !got[want[0]] || !got[want[1]] || !got[want[2]] {
				t.Fatalf("recordsAt = %v", recs)
			}
			// TXT and other names never show.
			if slices.ContainsFunc(recs, func(r typedRecord) bool { return r.typ == "TXT" }) {
				t.Fatal("TXT returned")
			}
			// Delete one value of the RRset; the other stays.
			if err := api.deleteRecord(ctx, "example.com", id1); err != nil {
				t.Fatal(err)
			}
			if v := f.values(name, "A"); len(v) != 1 || v[0] != "5.6.7.8" {
				t.Fatalf("after delete one: %v", v)
			}
			// Delete the last value: the set is gone. A repeat is not an error.
			if err := api.deleteRecord(ctx, "example.com", id2); err != nil {
				t.Fatal(err)
			}
			if v := f.values(name, "A"); len(v) != 0 {
				t.Fatalf("after delete last: %v", v)
			}
			if err := api.deleteRecord(ctx, "example.com", id2); err != nil {
				t.Fatalf("repeat delete: %v", err)
			}
			// CNAME goes out absolute, comes back lowercase without the dot.
			cid, err := api.createRecord(ctx, "example.com", "www.example.com", "CNAME", "Target.Example.NET")
			if err != nil {
				t.Fatal(err)
			}
			if v := f.values("www.example.com", "CNAME"); len(v) != 1 || strings.ToLower(v[0]) != "target.example.net." {
				t.Fatalf("stored CNAME %v", v)
			}
			recs, _ = api.recordsAt(ctx, "example.com", "www.example.com")
			if len(recs) != 1 || recs[0].typ != "CNAME" || recs[0].value != "target.example.net" {
				t.Fatalf("CNAME records %v", recs)
			}
			if err := api.deleteRecord(ctx, "example.com", cid); err != nil {
				t.Fatal(err)
			}
			// Zone apex.
			if _, err := api.createRecord(ctx, "example.com", "example.com", "A", "1.1.1.1"); err != nil {
				t.Fatal(err)
			}
			recs, _ = api.recordsAt(ctx, "example.com", "example.com")
			if len(recs) != 1 || recs[0].value != "1.1.1.1" {
				t.Fatalf("apex records %v", recs)
			}
			// Unsupported type.
			if _, err := api.createRecord(ctx, "example.com", name, "TXT", "x"); err == nil {
				t.Fatal("TXT creation accepted")
			}
		})
	}
}

func TestRRKindsProviderRecordsAndSets(t *testing.T) {
	ctx := context.Background()
	for kind, f := range kinds(t) {
		t.Run(kind, func(t *testing.T) {
			f.addZone("example.com")
			pr, err := newProviderRecords(f.creds())
			if err != nil {
				t.Fatal(err)
			}
			f.seed("old.db.example.com", "A", "10.0.0.1")
			f.seed("x.y.example.com", "A", "10.0.0.2", "10.0.0.3")
			f.seed("c.example.com", "CNAME", "t.example.net.")
			f.seed("six.example.com", "AAAA", "2001:db8::1")
			// upsert: create, same value (no-op), replace.
			if err := pr.upsertA(ctx, "example.com", "a.db.example.com", "1.1.1.1"); err != nil {
				t.Fatal(err)
			}
			if err := pr.upsertA(ctx, "example.com", "a.db.example.com", "1.1.1.1"); err != nil {
				t.Fatal(err)
			}
			if err := pr.upsertA(ctx, "example.com", "a.db.example.com", "2.2.2.2"); err != nil {
				t.Fatal(err)
			}
			if v := f.values("a.db.example.com", "A"); len(v) != 1 || v[0] != "2.2.2.2" {
				t.Fatalf("upsert result %v", v)
			}
			all, err := pr.listA(ctx, "example.com") // 4 A names: pages of 2
			if err != nil {
				t.Fatal(err)
			}
			if all["a.db.example.com"] != "2.2.2.2" || all["old.db.example.com"] != "10.0.0.1" || all["x.y.example.com"] == "" || len(all) != 3 {
				t.Fatalf("listA = %v", all)
			}
			if err := pr.deleteA(ctx, "example.com", "old.db.example.com"); err != nil {
				t.Fatal(err)
			}
			if err := pr.deleteA(ctx, "example.com", "old.db.example.com"); err != nil {
				t.Fatal(err)
			}
			if len(f.values("old.db.example.com", "A")) != 0 {
				t.Fatal("deleteA left the record")
			}
			// recordSets: multi-value A sets through the interface hostRecords uses.
			sets, ok := pr.(recordSets)
			if !ok {
				t.Fatal("providerRecords does not satisfy recordSets")
			}
			recs, err := sets.aRecords(ctx, "example.com", "x.y.example.com")
			if err != nil || len(recs) != 2 {
				t.Fatalf("aRecords %v %v", recs, err)
			}
			if err := sets.createA(ctx, "example.com", "x.y.example.com", "10.0.0.4"); err != nil {
				t.Fatal(err)
			}
			if err := sets.deleteRecord(ctx, "example.com", recs[0].id); err != nil {
				t.Fatal(err)
			}
			if v := f.values("x.y.example.com", "A"); len(v) != 2 || slices.Contains(v, recs[0].ip) {
				t.Fatalf("set after create/delete: %v", v)
			}
			// SetA through hostRecords end to end.
			h := &hostRecords{base: "example.com", zone: "example.com", api: sets}
			if err := h.SetA(ctx, "shop-prod.acme.example.com", []string{"3.3.3.3", "4.4.4.4"}); err != nil {
				t.Fatal(err)
			}
			if err := h.SetA(ctx, "shop-prod.acme.example.com", []string{"4.4.4.4"}); err != nil {
				t.Fatal(err)
			}
			if v := f.values("shop-prod.acme.example.com", "A"); len(v) != 1 || v[0] != "4.4.4.4" {
				t.Fatalf("SetA result %v", v)
			}
			if err := h.SetA(ctx, "shop-prod.acme.example.com", nil); err != nil {
				t.Fatal(err)
			}
			if len(f.values("shop-prod.acme.example.com", "A")) != 0 {
				t.Fatal("SetA(nil) left records")
			}
		})
	}
}

func TestRRKindsZones(t *testing.T) {
	ctx := context.Background()
	for kind, f := range kinds(t) {
		t.Run(kind, func(t *testing.T) {
			for _, z := range []string{"a.com", "b.com", "c.com", "d.com", "e.com"} {
				f.addZone(z)
			}
			zs, err := fetchZones(ctx, f.creds())
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(zs)
			zs = slices.Compact(zs) // the private Route 53 zone is skipped, so no duplicate
			if strings.Join(zs, ",") != "a.com,b.com,c.com,d.com,e.com" {
				t.Fatalf("zones = %v", zs)
			}
			if err := testCloudDNS(ctx, f.creds()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRRKindsDenied(t *testing.T) {
	ctx := context.Background()
	for kind, f := range kinds(t) {
		t.Run(kind, func(t *testing.T) {
			f.addZone("example.com")
			bad := f.creds()
			bad.Token, bad.KeyID, bad.KeySecret = map[bool]string{true: "wrong", false: ""}[bad.Token != ""], map[bool]string{true: "AKIDWRONG", false: ""}[bad.KeyID != ""], map[bool]string{true: "wrongsecret", false: ""}[bad.KeySecret != ""]
			api, _ := newRecordAPI(bad)
			_, err := api.recordsAt(ctx, "example.com", "a.example.com")
			var d ErrDNSDenied
			if !errors.As(err, &d) || d.Zone || d.Kind != kind {
				t.Fatalf("bad credentials: %#v", err)
			}
			noSecret(t, err)
			if _, err := api.createRecord(ctx, "example.com", "a.example.com", "A", "1.2.3.4"); !errors.As(err, &d) || d.Zone {
				t.Fatalf("create with bad credentials: %v", err)
			}
			if _, err := fetchZones(ctx, bad); err == nil {
				t.Fatal("zone listing with bad credentials succeeded")
			} else {
				noSecret(t, err)
			}
			if testCloudDNS(ctx, bad) == nil {
				t.Fatal("test with bad credentials succeeded")
			}
			// Zone the account does not have.
			good, _ := newRecordAPI(f.creds())
			for _, op := range []func() error{
				func() error { _, err := good.recordsAt(ctx, "missing.net", "a.missing.net"); return err },
				func() error {
					_, err := good.createRecord(ctx, "missing.net", "a.missing.net", "A", "1.2.3.4")
					return err
				},
			} {
				err := op()
				if !errors.As(err, &d) || !d.Zone || d.Kind != kind {
					t.Fatalf("missing zone: %#v", err)
				}
			}
		})
	}
}

func TestRRKindsOtherFailuresAreSanitized(t *testing.T) {
	ctx := context.Background()
	// DigitalOcean and Hetzner: a 500 whose body echoes the credential.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"id":"server_error","error":{"code":"boom"},"message":"` + r.Header.Get("Authorization") + `"}`))
	}))
	defer srv.Close()
	oldDO, oldHZ := doAPIBase, hetznerAPIBase
	doAPIBase, hetznerAPIBase = srv.URL, srv.URL
	defer func() { doAPIBase, hetznerAPIBase = oldDO, oldHZ }()
	for _, c := range []DNSCredentials{{Kind: "digitalocean", Token: fakeToken}, {Kind: "hetzner", Token: fakeToken}} {
		api, _ := newRecordAPI(c)
		_, err := api.recordsAt(ctx, "example.com", "a.example.com")
		var d ErrDNSDenied
		if err == nil || errors.As(err, &d) {
			t.Fatalf("%s: want plain failure, got %#v", c.Kind, err)
		}
		noSecret(t, err)
		_, err = fetchZones(ctx, c)
		if err == nil {
			t.Fatal("zone listing succeeded")
		}
		noSecret(t, err)
		if err := testCloudDNS(ctx, c); err == nil {
			t.Fatal("connection test succeeded")
		} else {
			noSecret(t, err)
		}
	}
	// Route 53 with an unreachable endpoint: transport errors name the URL, never the key.
	old := route53BaseEndpoint
	route53BaseEndpoint = srv.URL
	defer func() { route53BaseEndpoint = old }()
	c := DNSCredentials{Kind: "route53", KeyID: fakeKeyID, KeySecret: fakeKeySec}
	api, _ := newRecordAPI(c)
	_, err := api.recordsAt(ctx, "example.com", "a.example.com")
	if err == nil {
		t.Fatal("expected failure")
	}
	noSecret(t, err)
	if _, err := fetchZones(ctx, c); err != nil {
		noSecret(t, err)
	} else {
		t.Fatal("zone listing succeeded")
	}
}

func TestRoute53SkipsAliasAndRefusesToClobberIt(t *testing.T) {
	ctx := context.Background()
	f := newFakeR53(t)
	f.addZone("example.com")
	f.sets = append(f.sets, &r53FakeSet{zid: "Z1", name: "alias.example.com.", typ: "A", alias: true})
	api, _ := newRecordAPI(f.creds())
	recs, err := api.recordsAt(ctx, "example.com", "alias.example.com")
	if err != nil || len(recs) != 0 {
		t.Fatalf("alias listed: %v %v", recs, err)
	}
	if _, err := api.createRecord(ctx, "example.com", "alias.example.com", "A", "1.2.3.4"); err == nil {
		t.Fatal("alias record overwritten")
	}
	pr, _ := newProviderRecords(f.creds())
	if m, _ := pr.listA(ctx, "example.com"); len(m) != 0 {
		t.Fatalf("alias in listA: %v", m)
	}
}

func TestHetznerWaitsForActionAndAppliesFailure(t *testing.T) {
	ctx := context.Background()
	f := newFakeHZ(t)
	f.addZone("example.com")
	f.running = 2
	api, _ := newRecordAPI(f.creds())
	if _, err := api.createRecord(ctx, "example.com", "a.example.com", "A", "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	polled := 0
	for _, c := range f.calls() {
		if strings.HasPrefix(c, "GET /v1/actions/") {
			polled++
		}
	}
	if polled != 3 {
		t.Fatalf("polled the action %d times, want 3", polled)
	}
}

func TestRRIDs(t *testing.T) {
	id := rrID("CNAME", "www.example.com", "t.example.net")
	typ, name, value, ok := parseRRID(id)
	if !ok || typ != "CNAME" || name != "www.example.com" || value != "t.example.net" {
		t.Fatal(typ, name, value, ok)
	}
	for _, bad := range []string{"", "A|x", "|x|y", "A||y"} {
		if _, _, _, ok := parseRRID(bad); ok {
			t.Fatalf("%q parsed", bad)
		}
	}
	api, _ := newRecordAPI(DNSCredentials{Kind: "digitalocean", Token: "t"})
	if err := api.deleteRecord(context.Background(), "example.com", "not-a-number"); err == nil {
		t.Fatal("bad DO id accepted")
	}
}

func TestDNSCredentialsValidNewKinds(t *testing.T) {
	cases := []struct {
		c  DNSCredentials
		ok bool
	}{
		{DNSCredentials{Kind: "route53", KeyID: "a", KeySecret: "b"}, true},
		{DNSCredentials{Kind: "route53", KeyID: "a"}, false},
		{DNSCredentials{Kind: "route53", Token: "t"}, false},
		{DNSCredentials{Kind: "route53", KeyID: "a", KeySecret: "b", Token: "t"}, false},
		{DNSCredentials{Kind: "route53", KeyID: "a", KeySecret: "b", TTL: 60}, false},
		{DNSCredentials{Kind: "digitalocean", Token: "t"}, true},
		{DNSCredentials{Kind: "digitalocean"}, false},
		{DNSCredentials{Kind: "digitalocean", Token: "t", KeyID: "a"}, false},
		{DNSCredentials{Kind: "digitalocean", KeyID: "a", KeySecret: "b"}, false},
		{DNSCredentials{Kind: "hetzner", Token: "t"}, true},
		{DNSCredentials{Kind: "hetzner", Token: "t", KeySecret: "b"}, false},
		{DNSCredentials{Kind: "hetzner", KeyID: "a", KeySecret: "b"}, false},
		{DNSCredentials{Kind: "hetzner", Token: "t\nx"}, false},
		{DNSCredentials{Kind: "hetzner", Token: "t", PropagationTimeout: 60}, false},
	}
	for i, tc := range cases {
		if got := tc.c.valid(); got != tc.ok {
			t.Errorf("case %d %+v: valid = %v", i, tc.c, got)
		}
	}
}

func TestNewDNSProviderNewKinds(t *testing.T) {
	for _, c := range []DNSCredentials{{Kind: "route53", KeyID: fakeKeyID, KeySecret: fakeKeySec}, {Kind: "digitalocean", Token: fakeToken}, {Kind: "hetzner", Token: fakeToken}} {
		p, tr, err := newDNSProvider(context.Background(), c)
		if err != nil || p == nil || tr == nil {
			t.Fatalf("%s: %v", c.Kind, err)
		}
		if to, iv := p.Timeout(); to <= 0 || iv <= 0 || to > 5*60*1e9 {
			t.Fatalf("%s: timeout %v %v", c.Kind, to, iv)
		}
	}
}
