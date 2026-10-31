package certs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fakeCloudRecords struct {
	records map[string]dnsRecord
	lost    bool
	calls   int
}

// dnsHTTP is a fake HTTP transport. body answers every call identically; bodies, when set,
// answers call N with bodies[N] (pagination), repeating the last entry past the end - lets a
// zone/record listing test hand back one JSON page per request.
type dnsHTTP struct {
	body   string
	bodies []string
	calls  int
}

func (h *dnsHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	b := h.body
	if len(h.bodies) > 0 {
		i := h.calls
		if i >= len(h.bodies) {
			i = len(h.bodies) - 1
		}
		b = h.bodies[i]
	}
	h.calls++
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(b)), Request: r}, nil
}
func (h *dnsHTTP) Call(r *http.Request, _ *http.Transport) (*http.Response, error) {
	return h.RoundTrip(r)
}
func TestCloudSDKLookupFiltersForeignChallenge(t *testing.T) {
	for _, kind := range []string{"alidns", "tencentcloud"} {
		t.Run(kind, func(t *testing.T) {
			p, err := newCloudDNS(context.Background(), DNSCredentials{Kind: kind, KeyID: "example-id", KeySecret: "example-secret"})
			if err != nil {
				t.Fatal(err)
			}
			a := p.api.(*sdkDNS)
			h := &dnsHTTP{}
			if kind == "alidns" {
				h.body = `{"RequestId":"example","TotalCount":2,"DomainRecords":{"Record":[{"RecordId":"1","RR":"_acme-challenge","Type":"TXT","Value":"ours"},{"RecordId":"2","RR":"_acme-challenge","Type":"TXT","Value":"foreign"}]}}`
				a.ali.HttpClient = h
			} else {
				h.body = `{"Response":{"RequestId":"example","RecordList":[{"RecordId":1,"Name":"_acme-challenge","Type":"TXT","Value":"ours"},{"RecordId":2,"Name":"_acme-challenge","Type":"TXT","Value":"foreign"}]}}`
				a.tencent.WithHttpTransport(h)
			}
			ids, err := a.find(context.Background(), dnsRecord{zone: "example.com", name: "_acme-challenge", value: "ours"})
			if err != nil || len(ids) != 1 || ids[0] != "1" || h.calls != 1 {
				t.Fatalf("lookup %v %v calls=%d", ids, err, h.calls)
			}
		})
	}
}

func (f *fakeCloudRecords) create(ctx context.Context, r dnsRecord) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f.calls++
	id := "record-" + r.value
	r.id = id
	f.records[id] = r
	if f.lost {
		return "", errors.New("lost response")
	}
	return id, nil
}
func (f *fakeCloudRecords) find(ctx context.Context, r dnsRecord) ([]string, error) {
	ids := []string{}
	for id, x := range f.records {
		if x.zone == r.zone && x.name == r.name && x.value == r.value {
			ids = append(ids, id)
		}
	}
	return ids, ctx.Err()
}
func (f *fakeCloudRecords) remove(ctx context.Context, zone, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	delete(f.records, id)
	return nil
}
func TestCloudDNSCleansOnlyOwnRecords(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(map[bool]string{true: "lost-create-response", false: "record-id"}[lost], func(t *testing.T) {
			api := &fakeCloudRecords{records: map[string]dnsRecord{"foreign": {zone: "example.com", name: "_acme-challenge", value: "foreign"}}, lost: lost}
			p := &cloudDNS{ctx: context.Background(), api: api, records: map[string]dnsRecord{}, discover: func(_ context.Context, _, key string) (dnsRecord, error) {
				return dnsRecord{zone: "example.com", name: "_acme-challenge", value: key}, nil
			}}
			for _, key := range []string{"first", "second"} {
				err := p.Present("example.com", "", key)
				if (err != nil) != lost {
					t.Fatal(err)
				}
			}
			if err := p.CleanUp("example.com", "", "first"); err != nil {
				t.Fatal(err)
			}
			if len(api.records) != 2 || api.records["foreign"].value != "foreign" || api.records["record-second"].value != "second" {
				t.Fatal("another challenge was deleted")
			}
			if err := p.CleanUp("example.com", "", "second"); err != nil {
				t.Fatal(err)
			}
			if len(api.records) != 1 {
				t.Fatal(api.records)
			}
		})
	}
}
func TestCloudDNSCancellationNeverWritesAfterDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	api := &fakeCloudRecords{records: map[string]dnsRecord{}}
	p := &cloudDNS{ctx: ctx, api: api, records: map[string]dnsRecord{}, discover: func(context.Context, string, string) (dnsRecord, error) { cancel(); return dnsRecord{}, nil }}
	if err := p.Present("example.com", "", "key"); !errors.Is(err, context.Canceled) || api.calls != 0 {
		t.Fatalf("%v writes=%d", err, api.calls)
	}
}
