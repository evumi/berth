package certs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alibabacloud-go/tea/dara"
	"github.com/alibabacloud-go/tea/tea"
	"github.com/baidubce/bce-sdk-go/bce"
	errorsdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
)

const secretToken = "tok-SECRET-123"

type cfFake struct {
	t        *testing.T
	zones    string // JSON result of /zones
	status   int    // forced status for record calls, 0 = normal
	errBody  string // forced body for record calls
	lastBody map[string]any
	srv      *httptest.Server
}

func newCFFake(t *testing.T) (*cfFake, *cfRecordAPI) {
	f := &cfFake{t: t, zones: `[{"id":"z1"}]`}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secretToken {
			t.Errorf("bad auth header")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/zones" {
			if r.URL.Query().Get("name") != "example.com" {
				t.Errorf("zone name %q", r.URL.Query().Get("name"))
			}
			fmt.Fprintf(w, `{"success":true,"errors":[],"result":%s}`, f.zones)
			return
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			io.WriteString(w, f.errBody)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/zones/z1/dns_records":
			io.WriteString(w, `{"success":true,"result":[
{"id":"r1","type":"A","name":"app.example.com","content":"1.2.3.4"},
{"id":"r2","type":"CNAME","name":"app.example.com","content":"Target.Example.NET."},
{"id":"r3","type":"TXT","name":"app.example.com","content":"x"},
{"id":"r4","type":"A","name":"other.example.com","content":"5.6.7.8"},
{"id":"r5","type":"AAAA","name":"APP.example.com","content":"::1"}],"result_info":{"total_pages":1}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/zones/z1/dns_records":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &f.lastBody)
			io.WriteString(w, `{"success":true,"result":{"id":"new1"}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/zones/z1/dns_records/r1":
			io.WriteString(w, `{"success":true,"result":{"id":"r1"}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(404)
			io.WriteString(w, `{"success":false,"errors":[{"code":81044,"message":"Record does not exist."}],"result":null}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f, &cfRecordAPI{&cfRecords{token: secretToken, hc: f.srv.Client(), base: f.srv.URL}}
}

func TestCloudflareRecordsAt(t *testing.T) {
	_, api := newCFFake(t)
	got, err := api.recordsAt(context.Background(), "example.com", "app.example.com")
	if err != nil {
		t.Fatal(err)
	}
	want := []typedRecord{{"r1", "A", "1.2.3.4"}, {"r2", "CNAME", "target.example.net"}, {"r5", "AAAA", "::1"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestCloudflareCreateRecord(t *testing.T) {
	f, api := newCFFake(t)
	id, err := api.createRecord(context.Background(), "example.com", "app.example.com", "CNAME", "edge.example.net")
	if err != nil || id != "new1" {
		t.Fatalf("id %q err %v", id, err)
	}
	b := f.lastBody
	if b["type"] != "CNAME" || b["name"] != "app.example.com" || b["content"] != "edge.example.net" || b["ttl"] != float64(60) || b["proxied"] != false {
		t.Fatalf("body %v", b)
	}
}

func TestCloudflareDeleteRecord(t *testing.T) {
	_, api := newCFFake(t)
	if err := api.deleteRecord(context.Background(), "example.com", "r1"); err != nil {
		t.Fatal(err)
	}
	// Cloudflare answers 404 / 81044 for a record that is already gone.
	if err := api.deleteRecord(context.Background(), "example.com", "gone"); err != nil {
		t.Fatalf("missing record: %v", err)
	}
}

func TestCloudflareZoneNotVisibleDenied(t *testing.T) {
	f, api := newCFFake(t)
	f.zones = `[]`
	_, err := api.recordsAt(context.Background(), "example.com", "app.example.com")
	var d ErrDNSDenied
	if !errors.As(err, &d) || !d.Zone || d.Kind != "cloudflare" {
		t.Fatalf("err %v", err)
	}
}

func TestCloudflareDenied(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"403", 403, `{"success":false,"errors":[{"code":0,"message":"` + secretToken + `"}]}`},
		{"401", 401, `not json ` + secretToken},
		{"code 10000", 400, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`},
		{"code 9109", 400, `{"success":false,"errors":[{"code":9109}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, api := newCFFake(t)
			f.status, f.errBody = tc.status, tc.body
			ctx := context.Background()
			_, e1 := api.recordsAt(ctx, "example.com", "app.example.com")
			_, e2 := api.createRecord(ctx, "example.com", "app.example.com", "A", "1.2.3.4")
			e3 := api.deleteRecord(ctx, "example.com", "r9")
			for _, err := range []error{e1, e2, e3} {
				var d ErrDNSDenied
				if !errors.As(err, &d) || d.Zone || d.Kind != "cloudflare" {
					t.Fatalf("err %v", err)
				}
				if strings.Contains(err.Error(), secretToken) {
					t.Fatal("token leaked")
				}
			}
		})
	}
}

func TestCloudflareOtherErrorSanitized(t *testing.T) {
	f, api := newCFFake(t)
	f.status, f.errBody = 500, `{"success":false,"errors":[{"code":1,"message":"`+secretToken+`"}]}`
	_, err := api.createRecord(context.Background(), "example.com", "app.example.com", "A", "1.2.3.4")
	var d ErrDNSDenied
	if err == nil || errors.As(err, &d) || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("err %v", err)
	}
}

func TestCloudflareTransportErrorNoToken(t *testing.T) {
	f, api := newCFFake(t)
	f.srv.Close()
	_, err := api.recordsAt(context.Background(), "example.com", "app.example.com")
	if err == nil || strings.Contains(err.Error(), secretToken) {
		t.Fatalf("err %v", err)
	}
}

func TestCFDenialClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		codes  []int
		want   bool
	}{{403, nil, true}, {401, nil, true}, {400, []int{10000}, true}, {400, []int{9109}, true}, {400, []int{1004}, false}, {200, nil, false}, {404, []int{81044}, false}} {
		if _, got := cfDenial(tc.status, tc.codes); got != tc.want {
			t.Errorf("%d %v: %v", tc.status, tc.codes, got)
		}
	}
}

func s(v string) *string { return &v }
func i(v int) *int       { return &v }

func TestAliDenialClassification(t *testing.T) {
	cases := []struct {
		err    error
		denied bool
		zone   bool
	}{
		{&dara.SDKError{Code: s("Forbidden.RAM")}, true, false},
		{&dara.SDKError{Code: s("Forbidden.KeyAuthorize")}, true, false},
		{&dara.SDKError{Code: s("NoPermission.Type")}, true, false},
		{&dara.SDKError{Code: s("InvalidAccessKeyId.NotFound")}, true, false},
		{&dara.SDKError{Code: s("SignatureDoesNotMatch")}, true, false},
		{&tea.SDKError{Code: s("SignatureDoesNotMatch")}, true, false},
		{&dara.SDKError{Code: s("Whatever"), StatusCode: i(403)}, true, false},
		{&dara.SDKError{Code: s("InvalidDomainName.NoExist")}, true, true},
		{&dara.SDKError{Code: s("IncorrectDomainUser")}, true, true},
		{&tea.SDKError{Code: s("DomainRecordNotBelongToUser")}, true, true},
		{fmt.Errorf("wrapped: %w", &dara.SDKError{Code: s("Forbidden.RAM")}), true, false},
		{&dara.SDKError{Code: s("DomainRecordConflict")}, false, false},
		{errors.New("boom"), false, false},
	}
	for n, tc := range cases {
		d, ok := aliDenial(tc.err)
		if ok != tc.denied || d.Zone != tc.zone {
			t.Errorf("case %d: got %v %v", n, ok, d)
		}
	}
}

func TestDNSPodDenialClassification(t *testing.T) {
	e := func(code string) error { return &errorsdk.TencentCloudSDKError{Code: code} }
	cases := []struct {
		code   string
		denied bool
		zone   bool
	}{
		{"UnauthorizedOperation", true, false},
		{"UnauthorizedOperation.NoPermission", true, false},
		{"AuthFailure.SignatureFailure", true, false},
		{"AuthFailure.SecretIdNotFound", true, false},
		{"OperationDenied.AccessDenied", true, false},
		{"OperationDenied", true, false},
		{"ResourceNotFound.NoDataOfDomain", true, true},
		{"InvalidParameterValue.DomainNotExists", true, true},
		{"InvalidParameter.DomainInvalid", true, true},
		{"OperationDenied.NoPermissionToOperateDomain", true, true},
		{"LimitExceeded.RequestLimitExceeded", false, false},
		{"ResourceNotFound.NoDataOfRecord", false, false},
	}
	for _, tc := range cases {
		d, ok := dnspodDenial(e(tc.code))
		if ok != tc.denied || d.Zone != tc.zone {
			t.Errorf("%s: %v %v", tc.code, ok, d)
		}
	}
	if _, ok := dnspodDenial(fmt.Errorf("x: %w", e("AuthFailure"))); !ok {
		t.Error("wrapped")
	}
	if _, ok := dnspodDenial(errors.New("net")); ok {
		t.Error("plain")
	}
}

func TestBaiduDenialClassification(t *testing.T) {
	cases := []struct {
		e      *bce.BceServiceError
		denied bool
		zone   bool
	}{
		{&bce.BceServiceError{Code: "AccessDenied", StatusCode: 403}, true, false},
		{&bce.BceServiceError{Code: "InvalidAccessKeyId", StatusCode: 403}, true, false},
		{&bce.BceServiceError{Code: "SignatureDoesNotMatch", StatusCode: 400}, true, false},
		{&bce.BceServiceError{Code: "Other", StatusCode: 401}, true, false},
		{&bce.BceServiceError{Code: "ZoneNotFound", StatusCode: 404}, true, true},
		{&bce.BceServiceError{Code: "NoSuchZone", StatusCode: 404}, true, true},
		{&bce.BceServiceError{Code: "InternalError", StatusCode: 500}, false, false},
		{&bce.BceServiceError{Code: "NoSuchRecord", StatusCode: 404}, false, false},
	}
	for _, tc := range cases {
		d, ok := baiduDenial(tc.e)
		if ok != tc.denied || d.Zone != tc.zone {
			t.Errorf("%s: %v %v", tc.e.Code, ok, d)
		}
	}
	if !baiduRecordGone(&bce.BceServiceError{Code: "NoSuchRecord", StatusCode: 404}) || baiduRecordGone(&bce.BceServiceError{Code: "ZoneNotFound", StatusCode: 404}) {
		t.Error("record gone")
	}
}

func TestRecordFailSanitizes(t *testing.T) {
	err := recordFail(context.Background(), "alidns", "creation", &dara.SDKError{Code: s("X"), Message: s("key AKID123 bad")}, aliDenial)
	if strings.Contains(err.Error(), "AKID123") {
		t.Fatal("leaked")
	}
	err = recordFail(context.Background(), "alidns", "creation", &dara.SDKError{Code: s("Forbidden.RAM")}, aliDenial)
	var d ErrDNSDenied
	if !errors.As(err, &d) || d.Kind != "alidns" {
		t.Fatalf("%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := recordFail(ctx, "alidns", "x", errors.New("e"), aliDenial); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
}

func TestCNAMENormalization(t *testing.T) {
	for in, want := range map[string]string{"Target.Example.NET.": "target.example.net", "a.b": "a.b", " A.B. ": "a.b"} {
		if got := normCNAME(in); got != want {
			t.Errorf("%q -> %q", in, got)
		}
	}
	if recordValue("A", "1.2.3.4") != "1.2.3.4" || recordValue("CNAME", "X.") != "x" {
		t.Error("recordValue")
	}
}

func TestNewRecordAPIKinds(t *testing.T) {
	for _, k := range []string{"cloudflare", "alidns", "tencentcloud", "baiducloud"} {
		if a, err := newRecordAPI(DNSCredentials{Kind: k, Token: "t", KeyID: "i", KeySecret: "s"}); err != nil || a == nil {
			t.Errorf("%s: %v", k, err)
		}
	}
	if _, err := newRecordAPI(DNSCredentials{Kind: "nope"}); err == nil {
		t.Error("unsupported kind")
	}
}
