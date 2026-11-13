package certs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// baiduHTTP is a fake Baidu Cloud DNS API. Each request is recorded; answer picks the reply
// for a request (method + path + query), defaulting to an empty 200.
type baiduHTTP struct {
	mu     sync.Mutex
	reqs   []baiduReq
	answer func(r baiduReq) (int, string)
}

type baiduReq struct {
	method, path, query, body, auth, scheme string
}

func (h *baiduHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	req := baiduReq{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(body), auth: r.Header.Get("Authorization"), scheme: r.URL.Scheme}
	h.mu.Lock()
	h.reqs = append(h.reqs, req)
	h.mu.Unlock()
	status, out := 200, ""
	if h.answer != nil {
		status, out = h.answer(req)
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(out)), Request: r}, nil
}

func newBaiduFake(t *testing.T, c DNSCredentials, answer func(baiduReq) (int, string)) (*sdkDNS, *baiduHTTP) {
	t.Helper()
	a, err := newSDKClients(c)
	if err != nil {
		t.Fatal(err)
	}
	h := &baiduHTTP{answer: answer}
	a.baidu.HTTPClient.Transport = h
	return a, h
}

var baiduTestCreds = DNSCredentials{Kind: "baiducloud", KeyID: "test-ak", KeySecret: "test-sk-never-sent"}

func baiduRecordsJSON(t *testing.T, truncated bool, next string, rows ...map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"isTruncated": truncated, "nextMarker": next, "records": rows})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBaiduCredentialsValid(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   DNSCredentials
		ok   bool
	}{
		{"keys", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk"}, true},
		{"advanced", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", TTL: 600, PropagationTimeout: 120}, true},
		{"missing secret", DNSCredentials{Kind: "baiducloud", KeyID: "ak"}, false},
		{"token", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", Token: "t"}, false},
		{"ttl too high", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", TTL: 86401}, false},
		{"ttl negative", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", TTL: -1}, false},
		{"propagation too short", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", PropagationTimeout: 5}, false},
		{"propagation past order budget", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", PropagationTimeout: 301}, false},
		{"propagation at cap", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", PropagationTimeout: 300}, true},
		{"ttl below free-zone floor", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", TTL: 299}, false},
		{"ttl at floor", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", TTL: 300}, true},
		{"settings on another kind", DNSCredentials{Kind: "alidns", KeyID: "ak", KeySecret: "sk", TTL: 600}, false},
		{"newline", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "s\nk"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.in.valid(); got != tc.ok {
				t.Fatalf("valid() = %v, want %v", got, tc.ok)
			}
		})
	}
}

func TestBaiduSettings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		in      DNSCredentials
		ttl     int32
		timeout time.Duration
	}{
		{"defaults", baiduTestCreds, 300, 2 * time.Minute},
		{"overrides", DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", TTL: 600, PropagationTimeout: 300}, 600, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := newCloudDNS(context.Background(), tc.in)
			if err != nil {
				t.Fatal(err)
			}
			timeout, interval := p.Timeout()
			if timeout != tc.timeout || interval != 2*time.Second || p.api.(*sdkDNS).ttl != tc.ttl {
				t.Fatalf("timeout=%v interval=%v ttl=%d", timeout, interval, p.api.(*sdkDNS).ttl)
			}
		})
	}
}

// The DNS-01 TXT record lifecycle: create over HTTPS with the configured TTL, then clean up
// only the exact name/value we created (Baidu's create returns no record ID).
func TestBaiduTXTLifecycle(t *testing.T) {
	c := baiduTestCreds
	c.TTL = 600
	p, err := newCloudDNS(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	a := p.api.(*sdkDNS)
	h := &baiduHTTP{answer: func(r baiduReq) (int, string) {
		if r.method == http.MethodGet {
			return 200, baiduRecordsJSON(t, false, "",
				map[string]any{"id": "1", "rr": "_acme-challenge", "type": "TXT", "value": "ours"},
				map[string]any{"id": "2", "rr": "_acme-challenge", "type": "TXT", "value": "foreign"},
				map[string]any{"id": "3", "rr": "_acme-challenge.www", "type": "TXT", "value": "ours"},
				map[string]any{"id": "4", "rr": "_acme-challenge", "type": "A", "value": "ours"},
			)
		}
		return 200, ""
	}}
	a.baidu.HTTPClient.Transport = h
	p.discover = func(context.Context, string, string) (dnsRecord, error) {
		return dnsRecord{zone: "example.com", name: "_acme-challenge", value: "ours"}, nil
	}
	if err := p.Present("example.com", "", "key"); err != nil {
		t.Fatal(err)
	}
	if err := p.CleanUp("example.com", "", "key"); err != nil {
		t.Fatal(err)
	}
	if len(h.reqs) != 3 {
		t.Fatalf("requests = %+v", h.reqs)
	}
	create, list, del := h.reqs[0], h.reqs[1], h.reqs[2]
	var body struct {
		Rr, Type, Value string
		Ttl             int
	}
	if err := json.Unmarshal([]byte(create.body), &body); err != nil {
		t.Fatal(err)
	}
	if create.method != http.MethodPost || create.path != "/v1/dns/zone/example.com/record" || body.Rr != "_acme-challenge" || body.Type != "TXT" || body.Value != "ours" || body.Ttl != 600 {
		t.Fatalf("create = %+v", create)
	}
	if list.method != http.MethodGet || !strings.Contains(list.query, "rr=_acme-challenge") {
		t.Fatalf("list = %+v", list)
	}
	if del.method != http.MethodDelete || del.path != "/v1/dns/zone/example.com/record/1" {
		t.Fatalf("delete = %+v", del)
	}
	for _, r := range h.reqs {
		if r.scheme != "https" || !strings.HasPrefix(r.auth, "bce-auth-v1/test-ak/") || strings.Contains(r.auth+r.body+r.query, c.KeySecret) {
			t.Fatalf("request not HTTPS/signed or leaks the secret: %+v", r)
		}
	}
}

func TestBaiduErrorsAreGeneric(t *testing.T) {
	a, _ := newBaiduFake(t, baiduTestCreds, func(baiduReq) (int, string) {
		return 403, `{"code":"AccessDenied","message":"leaky provider detail","requestId":"x"}`
	})
	_, err := a.create(context.Background(), dnsRecord{zone: "example.com", name: "_acme-challenge", value: "v"})
	if err == nil || strings.Contains(err.Error(), "leaky") {
		t.Fatalf("err = %v", err)
	}
	if err := a.upsertA(context.Background(), "example.com", "x.db.example.com", "192.0.2.1"); err == nil || strings.Contains(err.Error(), "leaky") {
		t.Fatalf("err = %v", err)
	}
}

func TestBaiduCancelledContextSendsNothing(t *testing.T) {
	a, h := newBaiduFake(t, baiduTestCreds, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.create(ctx, dnsRecord{zone: "example.com", name: "_acme-challenge", value: "v"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := a.find(ctx, dnsRecord{zone: "example.com", name: "_acme-challenge", value: "v"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(h.reqs) != 0 {
		t.Fatalf("requests sent after cancel: %+v", h.reqs)
	}
}

func TestBaiduARecords(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing []map[string]any
		wantLast string // method of the last request; "" = only the lookup
		wantPath string
	}{
		{"create", nil, http.MethodPost, "/v1/dns/zone/example.com/record"},
		{"update", []map[string]any{{"id": "9", "rr": "shop.db", "type": "A", "value": "192.0.2.9"}}, http.MethodPut, "/v1/dns/zone/example.com/record/9"},
		{"unchanged", []map[string]any{{"id": "9", "rr": "shop.db", "type": "A", "value": "192.0.2.1"}}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A TXT TTL of 600 must not leak into A records, which keep the fixed TTL.
			creds := baiduTestCreds
			creds.TTL = 600
			a, h := newBaiduFake(t, creds, func(r baiduReq) (int, string) {
				if r.method == http.MethodGet {
					return 200, baiduRecordsJSON(t, false, "", tc.existing...)
				}
				return 200, ""
			})
			if err := a.upsertA(context.Background(), "example.com", "shop.db.example.com", "192.0.2.1"); err != nil {
				t.Fatal(err)
			}
			last := h.reqs[len(h.reqs)-1]
			if tc.wantLast == "" {
				if len(h.reqs) != 1 {
					t.Fatalf("unexpected writes: %+v", h.reqs)
				}
				return
			}
			if last.method != tc.wantLast || last.path != tc.wantPath || !strings.Contains(last.body, `"value":"192.0.2.1"`) || !strings.Contains(last.body, `"ttl":300`) {
				t.Fatalf("last = %+v", last)
			}
		})
	}
}

func TestBaiduListAAndDelete(t *testing.T) {
	a, h := newBaiduFake(t, baiduTestCreds, func(r baiduReq) (int, string) {
		if r.method != http.MethodGet {
			return 200, ""
		}
		if !strings.Contains(r.query, "marker=") {
			return 200, baiduRecordsJSON(t, true, "m2",
				map[string]any{"id": "1", "rr": "@", "type": "A", "value": "192.0.2.1"},
				map[string]any{"id": "2", "rr": "Shop.db", "type": "A", "value": "192.0.2.2"})
		}
		return 200, baiduRecordsJSON(t, false, "",
			map[string]any{"id": "3", "rr": "www", "type": "CNAME", "value": "example.net"},
			map[string]any{"id": "4", "rr": "api", "type": "A", "value": "192.0.2.4"})
	})
	got, err := a.listA(context.Background(), "example.com")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"example.com": "192.0.2.1", "shop.db.example.com": "192.0.2.2", "api.example.com": "192.0.2.4"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("listA = %v", got)
	}
	h.reqs = nil
	if err := a.deleteA(context.Background(), "example.com", "api.example.com"); err != nil {
		t.Fatal(err)
	}
	last := h.reqs[len(h.reqs)-1]
	if last.method != http.MethodDelete || last.path != "/v1/dns/zone/example.com/record/4" {
		t.Fatalf("delete = %+v", h.reqs)
	}
}

func TestBaiduZones(t *testing.T) {
	page := func(truncated bool, next string, names ...string) string {
		zs := []map[string]string{}
		for _, n := range names {
			zs = append(zs, map[string]string{"name": n})
		}
		b, _ := json.Marshal(map[string]any{"isTruncated": truncated, "nextMarker": next, "zones": zs})
		return string(b)
	}
	many := make([]string, 0, 600)
	for i := range 600 {
		many = append(many, fmt.Sprintf("z%d.com", i))
	}
	for _, tc := range []struct {
		name   string
		pages  map[string]string // marker -> body
		want   int
		first  string
		status int
	}{
		{"paginates", map[string]string{"": page(true, "m2", "a.com.", "b.com"), "m2": page(false, "", "c.com")}, 3, "a.com", 200},
		{"caps", map[string]string{"": page(false, "", many...)}, maxZones, "z0.com", 200},
		{"rejected", map[string]string{"": `{"code":"AccessDenied"}`}, -1, "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli, err := newBaiduClient(baiduTestCreds)
			if err != nil {
				t.Fatal(err)
			}
			cli.HTTPClient.Transport = &baiduHTTP{answer: func(r baiduReq) (int, string) {
				marker := ""
				if _, after, ok := strings.Cut(r.query, "marker="); ok {
					marker, _, _ = strings.Cut(after, "&")
				}
				return tc.status, tc.pages[marker]
			}}
			zones, err := baiduZones(context.Background(), cli, errors.New("listing failed"))
			if tc.want < 0 {
				if err == nil {
					t.Fatal("rejected listing succeeded")
				}
				return
			}
			if err != nil || len(zones) != tc.want || zones[0] != tc.first {
				t.Fatalf("zones=%v err=%v", zones, err)
			}
		})
	}
}

// The longest accepted propagation wait must leave room in the order budget for the account,
// order, validation and finalize steps; otherwise the configured wait could never be honored.
func TestBaiduPropagationFitsOrderBudget(t *testing.T) {
	if wait := time.Duration(baiduMaxPropagation) * time.Second; wait > orderTimeout/2 {
		t.Fatalf("max propagation %v leaves too little of the %v order budget", wait, orderTimeout)
	}
}

// Advanced settings are sealed with the keys: changing them without the key pair is rejected
// instead of silently ignored, a blank edit keeps them, and a key rotation with blank settings
// keeps the stored settings instead of resetting them to the defaults.
func TestBaiduSaveAdvancedSettings(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if _, err := st.Org("o").CreateProject(ctx, &core.Project{ID: "p", Name: "P", Slug: "p"}); err != nil {
		t.Fatal(err)
	}
	m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
	in := DNSCredentials{Kind: "baiducloud", KeyID: "ak", KeySecret: "sk", TTL: 600, PropagationTimeout: 120}
	id, err := m.SaveDNSProvider(ctx, "o", "", "Baidu", in)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit DNSCredentials
		want error
	}{
		{"settings without keys", DNSCredentials{Kind: "baiducloud", TTL: 900}, core.ErrInvalid},
		{"blank edit", DNSCredentials{Kind: "baiducloud"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.SaveDNSProvider(ctx, "o", id, "Baidu", tc.edit); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if got, err := m.providerCredentials(ctx, "o", id); err != nil || got != in {
				t.Fatalf("stored = %+v, %v", got, err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		edit DNSCredentials
		want DNSCredentials
	}{
		{"rotation keeps settings", DNSCredentials{Kind: "baiducloud", KeyID: "ak2", KeySecret: "sk2"}, DNSCredentials{Kind: "baiducloud", KeyID: "ak2", KeySecret: "sk2", TTL: 600, PropagationTimeout: 120}},
		{"rotation changes one setting", DNSCredentials{Kind: "baiducloud", KeyID: "ak3", KeySecret: "sk3", TTL: 900}, DNSCredentials{Kind: "baiducloud", KeyID: "ak3", KeySecret: "sk3", TTL: 900, PropagationTimeout: 120}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := m.SaveDNSProvider(ctx, "o", id, "Baidu", tc.edit); err != nil {
				t.Fatal(err)
			}
			if got, err := m.providerCredentials(ctx, "o", id); err != nil || got != tc.want {
				t.Fatalf("stored = %+v, %v", got, err)
			}
		})
	}
}
