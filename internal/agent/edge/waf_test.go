package edge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

type fakeWAF struct {
	err     error
	request wafwire.Request
	action  string
	events  []core.WAFEvent
}

func (f *fakeWAF) Configure(context.Context, []core.WAFProfile) error { return nil }
func (f *fakeWAF) Inspect(_ context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	f.request = r
	return wafwire.Verdict{Action: f.action, Matches: []core.WAFMatch{{RuleID: 942100}}}, f.err
}
func (f *fakeWAF) Event(e core.WAFEvent) { f.events = append(f.events, e) }
func TestWAFUnavailableAndReplay(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "closed"}[closed], func(t *testing.T) {
			p := core.DefaultWAFPlatform()
			p.Enabled = true
			s := core.DefaultWAFSettings()
			s.Production.Enabled = true
			if closed {
				s.Production.FailMode = "closed"
			}
			profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
			b, _ := json.Marshal(profile)
			srv := New(Config{})
			if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("GET", "http://example.com/", nil)
			w := httptest.NewRecorder()
			ok := srv.inspectWAF(w, r, srv.tab.Load().hosts["example.com"], "req")
			if ok == closed {
				t.Fatalf("allowed=%v closed=%v", ok, closed)
			}
			if closed && w.Code != 503 {
				t.Fatalf("status=%d", w.Code)
			}
		})
	}
	f := &fakeWAF{action: "allow"}
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.BodyLimitKB = 1
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	b, _ := json.Marshal(profile)
	srv := New(Config{WAF: f})
	_ = srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}})
	body := strings.Repeat("x", 4096)
	r := httptest.NewRequest("POST", "http://example.com/upload", strings.NewReader(body))
	r.Header.Set("Upgrade", "websocket")
	w := httptest.NewRecorder()
	if !srv.inspectWAF(w, r, srv.tab.Load().hosts["example.com"], "r") {
		t.Fatal("blocked")
	}
	got, _ := io.ReadAll(r.Body)
	if string(got) != body || len(f.request.Body) != 1024 || !f.request.Truncated {
		t.Fatal("body replay or limit failed")
	}
	f.err = errors.New("down")
	profile.FailClosed = true
	b, _ = json.Marshal(profile)
	_ = srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}})
	if srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil), srv.tab.Load().hosts["example.com"], "r") {
		t.Fatal("RPC failure bypassed closed")
	}
}
func TestWAFCloudflareTrust(t *testing.T) {
	c := core.DefaultWAFPlatform().ClientIP
	c.TrustedCIDRs = []string{"173.245.48.0/20", "2606:4700::/32"}
	for _, tt := range []struct {
		name, remote, xff, cf, want string
		trusted                     bool
	}{
		{"trusted", "127.0.0.1:1234", "173.245.48.1", "203.0.113.4", "203.0.113.4", true},
		{"direct", "127.0.0.1:1234", "198.51.100.1", "", "198.51.100.1", false},
		{"direct spoof", "127.0.0.1:1234", "198.51.100.1", "203.0.113.4", "198.51.100.1", false},
		{"untrusted edge caller", "198.51.100.8:1234", "173.245.48.1", "203.0.113.4", "198.51.100.8", false},
		{"forged left chain", "127.0.0.1:1234", "173.245.48.1, 198.51.100.1", "203.0.113.4", "198.51.100.1", false},
		{"invalid header", "127.0.0.1:1234", "173.245.48.1", "evil", "173.245.48.1", false},
		{"IPv6", "127.0.0.1:1234", "2606:4700::1", "2001:db8::1", "2001:db8::1", true},
		{"direct IPv6 spoof", "[::1]:1234", "2001:db8::8", "203.0.113.4", "2001:db8::8", false},
		{"mapped IPv4", "127.0.0.1:1234", "::ffff:173.245.48.1", "::ffff:203.0.113.4", "203.0.113.4", true},
		{"missing CF header", "127.0.0.1:1234", "173.245.48.1", "", "173.245.48.1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", tt.xff)
			r.Header.Set("CF-Connecting-IP", tt.cf)
			got, trust := resolveClientIP(r, c)
			if got != tt.want || trust != tt.trusted {
				t.Fatalf("%s %v", got, trust)
			}
		})
	}
}

func TestWAFCustomProxyTrust(t *testing.T) {
	for _, tt := range []struct{ name, remote, xff, header, value, want string }{
		{"trusted header", "127.0.0.1:1234", "192.0.2.1", "X-Real-IP", "203.0.113.4", "203.0.113.4"},
		{"untrusted header", "127.0.0.1:1234", "198.51.100.1", "X-Real-IP", "203.0.113.4", "198.51.100.1"},
		{"CF not custom proxy", "127.0.0.1:1234", "173.245.48.1", "X-Real-IP", "203.0.113.4", "173.245.48.1"},
		{"trusted chain", "127.0.0.1:1234", "203.0.113.4, 192.0.2.2, 192.0.2.1", "X-Forwarded-For", "", "203.0.113.4"},
		{"forged left chain", "127.0.0.1:1234", "203.0.113.4, 198.51.100.1, 192.0.2.1", "X-Forwarded-For", "", "198.51.100.1"},
		{"external edge caller", "198.51.100.1:1234", "192.0.2.1", "X-Real-IP", "203.0.113.4", "198.51.100.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", tt.xff)
			r.Header.Set("CF-Connecting-IP", "203.0.113.99")
			if tt.header != "X-Forwarded-For" {
				r.Header.Set(tt.header, tt.value)
			}
			c := core.WAFClientIP{Mode: "custom", Header: tt.header, TrustedCIDRs: []string{"192.0.2.0/24"}}
			if ip, cf := resolveClientIP(r, c); ip != tt.want || cf {
				t.Fatalf("got %q, CF=%v; want %q", ip, cf, tt.want)
			}
		})
	}
}

type responseFake struct {
	fakeWAF
	response    wafwire.Verdict
	responseErr error
	released    int
}

func (f *responseFake) InspectResponse(context.Context, wafwire.Response) (wafwire.Verdict, error) {
	return f.response, f.responseErr
}
func (f *responseFake) Release(context.Context, wafwire.Release) { f.released++ }
func TestWAFResponseFailureAndCleanup(t *testing.T) {
	for _, tt := range []struct {
		name, action  string
		closed, block bool
		err, want     error
	}{{name: "block", action: "block", block: true, want: errWAFBlocked}, {name: "log", action: "log", block: true}, {name: "closed timeout", closed: true, err: context.DeadlineExceeded, want: errWAFUnavailable}, {name: "open timeout", err: context.DeadlineExceeded}} {
		t.Run(tt.name, func(t *testing.T) {
			f := &responseFake{fakeWAF: fakeWAF{action: "allow"}, response: wafwire.Verdict{Action: tt.action}, responseErr: tt.err}
			srv := New(Config{WAF: f})
			p := core.DefaultWAFPlatform()
			p.Enabled = true
			s := core.DefaultWAFSettings()
			s.Production.Enabled = true
			s.Production.ResponseHeaders = true
			profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
			profile.FailClosed = tt.closed
			profile.Block = tt.block
			b, _ := json.Marshal(profile)
			if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
				t.Fatal(err)
			}
			e := srv.tab.Load().hosts["example.com"]
			request := httptest.NewRequest("GET", "http://example.com/", nil)
			request.Header.Set("Upgrade", "websocket")
			r, release := srv.prepareWAFResponse(request, e)
			if !srv.inspectWAF(httptest.NewRecorder(), r, e, "rid") {
				t.Fatal("request rejected")
			}
			body := io.NopCloser(strings.NewReader("stream remains untouched"))
			resp := &http.Response{StatusCode: 200, Proto: "HTTP/1.1", Header: http.Header{}, Body: body}
			err := srv.inspectWAFResponse(r, resp, e, "rid")
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v want %v", err, tt.want)
			}
			got, _ := io.ReadAll(resp.Body)
			if string(got) != "stream remains untouched" {
				t.Fatal("response body was consumed")
			}
			release()
			if f.released != 1 {
				t.Fatal("transaction not released")
			}
		})
	}
}
