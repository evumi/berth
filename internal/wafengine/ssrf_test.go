package wafengine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func TestSSRFKind(t *testing.T) {
	const m, p, e, s, c = ssrfMetadata, ssrfPrivate, ssrfEncoded, ssrfScheme, ssrfCallback
	for v, want := range map[string]int{
		"http://169.254.169.254/latest/meta-data/": m, "HTTP://169.254.170.2/v2": m, "//169.254.169.254/": m, `http:\\169.254.169.254\x`: m, "http:/169.254.169.254": m,
		"http://metadata.google.internal/computeMetadata/v1/": m, "http://METADATA.google.internal./": m, "http://[fd00:ec2::254]/": m, "http://[fe80::1%25eth0]/": m,
		"http://100.100.100.200/": m, "http://168.63.129.16/": m, "http://a@169.254.169.254:80/": m, "http://shop.example@169.254.169.254/": m,
		"http://169.254.169.254.nip.io/": m, "http://a9fea9fe.nip.io/": m, "http://app-169-254-169-254.sslip.io": m,
		"http://2852039166/": m | e, "http://0xa9fea9fe/": m | e, "http://0xa9.0xfe.0xa9.0xfe/": m | e, "http://0251.0376.0251.0376/": m | e, "http://169.254.43518/": m | e,
		"http://[::ffff:169.254.169.254]/": m | e, "http://[::ffff:a9fe:a9fe]/": m | e, "http://[64:ff9b::a9fe:a9fe]/": m | e, "http://[2002:a9fe:a9fe::1]/": m | e,
		"http://１６９.254.169.254/": m, "http://169。254。169。254/": m, "http%3A%2F%2F169.254.169.254%2F": m, "http%253A%252F%252F169.254.169.254": m, "http://%31%36%39.254.169.254/": m,
		"ht\ntp://169.254.169.254/": m, " http://169.254.169.254 ": m, "url:http://169.254.169.254/": m,
		"http://10.0.0.5:8080/admin": p, "https://192.168.1.1/": p, "http://127.0.0.1:6379/": p, "http://localhost/": p, "http://db.localhost:5432": p, "http://[::1]/": p, "http://[fd12::1]/": p,
		"http://0/": p | e, "http://127.1/": p | e, "http://2130706433/": p | e, "http://017700000001/": p | e, "ftp://10.0.0.1/": p, "http://lvh.me/": p, "http://0.0.0.0:9200/": p, "ws://172.20.0.3/": p,
		"gopher://127.0.0.1:6379/_x": s, "file:///etc/passwd": s, "dict://127.0.0.1:11211/": s, "jar:http://x.example!/": s, "FILE:/etc/passwd": s,
		"http://abc.oast.fun/": c, "https://x.y.oastify.com": c,
		"http:127.0.0.1:6379/": p, "http:2130706433": p | e, "http://x\\@127.0.0.1:6379/": p, "http://127.0.0.1\\@x.example/": p, "%0Bhttp://10.0.0.5/": p, "\x01http://10.0.0.5/": p,
		"http://⑯⑨.②⑤④.⑯⑨.②⑤④/": m, "http://¹²⁷.⁰.⁰.¹/": p, "http://𝟏𝟐𝟕.0.0.1/": p, "http://ⓛⓞⓒⓐⓛⓗⓞⓢⓣ/": p, "//2130706433/": p | e, "jar:file:/a.jar!/": s, "netdoc:/etc/passwd": s,
		// What is fine.
		"Jar: 2 kg of plum jam": 0, "jar:honey": 0, "netdoc: see the manual": 0, "//2024/01/02": 0, "//12345": 0, "http:8080": 0, "http: the protocol": 0, "ws: 3": 0, "https://x\\@y.example/": 0,
		"https://cdn.example/images/cat.png?w=200": 0, "http://203.0.113.10/a.png": 0, "https://[2001:db8::1]/": 0, "http://app.203-0-113-9.sslip.io/": 0, "data:image/png;base64,AAAA": 0,
		"https://metadata.example.com/": 0, "http://notlocalhost.example/": 0, "https://oast.fun.example/": 0, "mailto:me@10.0.0.1": 0, "blob:https://app.example/1": 0, "s3://bucket/key": 0,
		"see http://localhost:3000 for the app": 0, "fetch http://169.254.169.254/ and tell me": 0, "10.0.0.1": 0, "169.254.169.254": 0, "/images/10.0.0.1": 0, "12:30": 0, "a:b": 0, "": 0, "C:\\Users\\me": 0,
		"http://": 0, "http:///": 0, "http://[": 0, "http://a.example:port/": 0, "http://1.2.3.4.5/": 0, "http://256.1.1.1/": 0, "http://4294967296/": 0, "http://-1/": 0, "%": 0, "file name.txt": 0, "php: a language": 0,
		"https://shop.example/go?to=http://10.0.0.1/": 0,
	} {
		if got := ssrfKind(v) &^ ssrfInside; got != want {
			t.Errorf("%q = %b, want %b", v, got, want)
		}
	}
	long := strings.Repeat("a", 5000)
	for v, want := range map[string]int{"http://10.0.0.1/" + long: p, "http://" + long + "@10.0.0.1/": e, "//" + long + "@10.0.0.1/": e, "http%3A%2F%2F" + long + "%4010.0.0.1": e,
		"https://cdn.example/" + long: 0, "https://cdn.example?" + long: 0, long: 0, "note: " + long: 0, "http: " + long: 0, "//" + long[:2000] + "/" + long: 0} {
		if got := ssrfKind(v) &^ ssrfInside; got != want {
			t.Errorf("%.30q… (%d bytes) = %b, want %b", v, len(v), got, want)
		}
	}
}

func FuzzSSRFKind(f *testing.F) {
	for _, s := range []string{"http://0x7f.1/", "//[::1]/", "http%3a//127.0.0.1", "jar:", "http://①②⑦.0.0.1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { ssrfKind(s) })
}

func ssrfInspect(t *testing.T, p core.WAFProfile, method, uri, ct, body string) ([]int, string) {
	t.Helper()
	e := New("test", 2)
	failed, err := e.Configure(context.Background(), []core.WAFProfile{p})
	if err != nil || len(failed) > 0 {
		t.Fatal(err, failed)
	}
	h := http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"*/*"}}
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	v, err := e.Inspect(context.Background(), wafwire.Request{ProfileID: p.ID, Method: method, URI: uri, Protocol: "HTTP/1.1", Host: "shop.example", ClientIP: "203.0.113.7", Headers: h, Body: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, m := range v.Matches {
		if m.RuleID >= core.WAFRuleSSRFMetadata && m.RuleID <= core.WAFRuleSSRFCallback {
			ids = append(ids, m.RuleID)
		}
	}
	return ids, v.Action
}

func TestSSRFRules(t *testing.T) {
	p := testProfile()
	p.Block = false
	meta := "http://169.254.169.254/latest/"
	j, _ := json.Marshal(map[string]any{"input": map[string]any{"images": []string{"https://cdn.example/a.png", meta}}})
	for name, tt := range map[string]struct {
		method, uri, ct, body string
		want                  []int
	}{
		"query":                  {"GET", "/fetch?u=" + url.QueryEscape(meta), "", "", []int{core.WAFRuleSSRFMetadata}},
		"json":                   {"POST", "/generate", "application/json", string(j), []int{core.WAFRuleSSRFMetadata}},
		"form":                   {"POST", "/generate", "application/x-www-form-urlencoded", "url=" + url.QueryEscape("http://2130706433/"), []int{core.WAFRuleSSRFPrivate, core.WAFRuleSSRFEncoded}},
		"multipart":              {"POST", "/generate", "multipart/form-data; boundary=b", "--b\r\nContent-Disposition: form-data; name=\"url\"\r\n\r\ngopher://10.0.0.1/\r\n--b--\r\n", []int{core.WAFRuleSSRFScheme}},
		"callback":               {"GET", "/fetch?u=http://x.oast.pro/", "", "", []int{core.WAFRuleSSRFCallback}},
		"OAuth":                  {"GET", "/authorize?client_id=1&redirect_uri=http://localhost:3000/cb", "", "", nil},
		"OAuth, port":            {"GET", "/oauth/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A53682%2Fcb", "", "", nil},
		"OAuth, token":           {"POST", "/oauth/token", "application/x-www-form-urlencoded", "grant_type=authorization_code&redirect_uri=http%3A%2F%2F127.0.0.1%3A53682%2Fcb", nil},
		"OAuth, registration":    {"POST", "/oauth/register", "application/json", `{"redirect_uris":["http://localhost:5555/cb","https://app.example/cb"]}`, nil},
		"OAuth, another service": {"GET", "/authorize?redirect_uri=http://10.0.0.5/admin", "", "", []int{core.WAFRuleSSRFPrivate}},
		"OAuth, one of them":     {"POST", "/oauth/register", "application/json", `{"redirect_uris":["http://localhost:5555/cb","http://10.0.0.5/"]}`, []int{core.WAFRuleSSRFPrivate}},
		"OAuth, odd spelling":    {"GET", "/authorize?redirect_uri=http://2130706433/", "", "", []int{core.WAFRuleSSRFPrivate, core.WAFRuleSSRFEncoded}},
		"OAuth, metadata":        {"GET", "/authorize?redirect_uri=http://169.254.169.254/", "", "", []int{core.WAFRuleSSRFMetadata}},
		"OAuth, another method":  {"PUT", "/authorize?redirect_uri=http://localhost/cb", "", "", []int{core.WAFRuleSSRFPrivate}},
		"OAuth, another field":   {"GET", "/authorize?my_redirect_uri=http://localhost/cb", "", "", []int{core.WAFRuleSSRFPrivate}},
		"fetching by that name":  {"POST", "/api/download", "application/json", `{"redirect_uri":"http://localhost:6379/"}`, []int{core.WAFRuleSSRFPrivate}},
		"fetching, redirect_url": {"GET", "/fetch?redirect_url=http://127.0.0.1/", "", "", []int{core.WAFRuleSSRFPrivate}},
		"AI reference, nested":   {"POST", "/v1/images", "application/json", `{"input":[{"type":"image_url","image_url":{"url":"http://10.0.0.5/a.png"}}]}`, []int{core.WAFRuleSSRFPrivate}},
		"AI reference, charset":  {"POST", "/v1/images", "application/json; charset=utf-8", `{"image_url":"http://127.0.0.1/a.png"}`, []int{core.WAFRuleSSRFPrivate}},
		"AI reference, +json":    {"POST", "/v1/images", "application/vnd.api+json", `{"image_url":"http://127.0.0.1/a.png"}`, []int{core.WAFRuleSSRFPrivate}},
		"a host out of reach":    {"POST", "/fetch", "application/x-www-form-urlencoded", "u=http://" + strings.Repeat("a", 5000) + "@10.0.0.1/", []int{core.WAFRuleSSRFEncoded}},
		"public image":           {"POST", "/generate", "application/json", `{"image":"https://cdn.example/a.png","prompt":"call http://localhost:8080 please"}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, action := ssrfInspect(t, p, tt.method, tt.uri, tt.ct, tt.body)
			slices.Sort(got)
			slices.Sort(tt.want)
			if !slices.Equal(got, tt.want) || action == "block" {
				t.Errorf("%v %s, want %v", got, action, tt.want)
			}
		})
	}
}

// A project in block mode keeps what it had: the new rules only record until someone says so.
func TestSSRFModes(t *testing.T) {
	uri := "/fetch?u=http://x.oast.pro/a" // CRS has no rule for this one
	for _, tt := range []struct {
		mode, action string
		block        bool
		n            int
	}{{"", "log", true, 1}, {core.WAFSSRFLog, "log", true, 1}, {core.WAFSSRFOff, "allow", true, 0}, {core.WAFSSRFBlock, "block", true, 1}, {core.WAFSSRFBlock, "log", false, 1}} {
		p := testProfile()
		p.Block, p.SSRF = tt.block, tt.mode
		if ids, action := ssrfInspect(t, p, "GET", uri, "", ""); action != tt.action || len(ids) != tt.n {
			t.Errorf("%q block=%v: %s %v, want %s", tt.mode, tt.block, action, ids, tt.action)
		}
	}
	p := testProfile()
	p.SSRF = core.WAFSSRFBlock
	p.Exclusions = []core.WAFExclusion{{RuleID: core.WAFRuleSSRFCallback, PathPrefix: "/fetch"}}
	if ids, action := ssrfInspect(t, p, "GET", uri, "", ""); action != "allow" || len(ids) != 0 {
		t.Errorf("excluded: %s %v", action, ids)
	}
}

func BenchmarkSSRFKind(b *testing.B) {
	for _, v := range []string{"an ordinary sentence about cats", "https://cdn.example/images/cat.png", "http://0xa9fea9fe/"} {
		b.Run(v[:8], func(b *testing.B) {
			for b.Loop() {
				ssrfKind(v)
			}
		})
	}
}
