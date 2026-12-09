package deploy

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestRedactorMultiLineValues(t *testing.T) {
	pem := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj\nNMoSfm76oqFvAp8Gy0iz5sxjZmSnXyCdPEovGhLa0VzMaQ8s+CLOyS56YyCFGeJZ\n-----END PRIVATE KEY-----\n"
	sa := "{\n  \"type\": \"service_account\",\n  \"private_key_id\": \"3f1c2b0a9e8d7c6b5a493827161504f3e2d1c0b9\"\n}"
	crlf := strings.ReplaceAll(pem, "\n", "\r\n")
	tests := []struct {
		name   string
		values []string
		in     string
		gone   []string
		kept   []string
	}{
		{"pem line in build progress", []string{pem}, "#7 0.512 MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj\n", []string{"MIIEvQIBADAN"}, []string{"#7 0.512 "}},
		{"pem in an error, crlf", []string{pem}, "bad key: " + crlf, []string{"MIIEvQIBADAN", "NMoSfm76oqFv"}, []string{"bad key: "}},
		{"crlf value, lf output", []string{crlf}, pem, []string{"MIIEvQIBADAN", "NMoSfm76oqFv"}, nil},
		{"json line", []string{sa}, `#9 1.004   "private_key_id": "3f1c2b0a9e8d7c6b5a493827161504f3e2d1c0b9"`, []string{"3f1c2b0a9e8d"}, []string{"#9 1.004"}},
		{"structure survives", []string{sa}, "{\n}\n", nil, []string{"{\n}\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRedactor(tt.values)
			got := r.String(tt.in)
			for _, g := range tt.gone {
				if strings.Contains(got, g) {
					t.Fatalf("%q survived in %q", g, got)
				}
			}
			for _, k := range tt.kept {
				if !strings.Contains(got, k) {
					t.Fatalf("%q lost in %q", k, got)
				}
			}
			// The agent receives Values; lines must be among them.
			if !strings.Contains(strings.Join(r.Add().Values(), "\x00"), "MIIEvQIBADAN") && strings.Contains(tt.values[0], "MIIEvQIBADAN") {
				t.Fatal("line patterns not sent to the agent")
			}
		})
	}
}

func TestRedactorRules(t *testing.T) {
	basic := func(up string) string { return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(up)) }
	tests := []struct {
		name   string
		values []string
		env    map[string]string // when set, Relax(env) is applied
		in     string
		want   string
	}{
		{"basic auth with a 7 byte password", []string{"hunter2"}, map[string]string{"DB_PASSWORD": "hunter2"}, basic("admin:hunter2"), "Authorization: Basic YWRtaW46***"},
		{"basic auth, token-only value", []string{"hunter2"}, map[string]string{"SOME_VALUE": "hunter2"}, basic("admin:hunter2"), "Authorization: Basic YWRtaW46***"},
		{"basic auth, nameless", []string{"hunter2"}, nil, basic("admin:hunter2"), "Authorization: Basic YWRtaW46***"},
		{"nameless values are substrings", []string{"admin"}, nil, "password=admin and administrator", "password=*** and ***istrator"},
		{"bool values are patterns when given", []string{"true"}, nil, "x true", "x ***"},
		{"admin user is a token", []string{"admin"}, map[string]string{"ADMIN_USER": "admin"}, "password=admin and administrator", "password=*** and administrator"},
		{"admin password is a substring", []string{"admin"}, map[string]string{"ADMIN_PASSWORD": "admin"}, "administrator", "***istrator"},
		{"shared with a secret name", []string{"admin"}, map[string]string{"ADMIN_USER": "admin", "API_KEY": "admin"}, "administrator", "***istrator"},
		{"PIN", []string{"4821"}, map[string]string{"PIN": "4821"}, "pin 4821 ok", "pin *** ok"},
		{"quotes", []string{"admin"}, map[string]string{"ADMIN_USER": "admin"}, `"admin"`, `"***"`},
		{"7 byte secret is short", []string{"secret7"}, map[string]string{"NAME": "secret7"}, "secret7s secret7", "secret7s ***"},
		{"8 byte secret is substring", []string{"secret78"}, map[string]string{"NAME": "secret78"}, "xsecret78y", "x***y"},
		{"url-encoded form of a short value", []string{"a b-cd"}, map[string]string{"NAME": "a b-cd"}, "a%20b-cd a%20b-cdx", "*** ***x"},
		{"6-digit integer", []string{"123456"}, nil, "pin 123456", "pin ***"},
		{"long value still wins inside", []string{"adminpassword1", "admin"}, nil, "adminpassword1 admin", "*** ***"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRedactor(tt.values)
			if tt.env != nil {
				r = r.Relax(tt.env)
			}
			if got := r.String(tt.in); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

// The agent derives the encoded forms itself, so Values carries the plain values only; Add
// keeps what Relax found, except for a value that is added again without its names.
func TestRedactorValuesArePlain(t *testing.T) {
	r := NewRedactor([]string{"admin", "hunter2-supersecret"}).Relax(map[string]string{"ADMIN_USER": "admin"})
	got := r.Add("another-secret").Values()
	want := map[string]bool{"admin": true, "hunter2-supersecret": true, "another-secret": true}
	if len(got) != len(want) {
		t.Fatalf("values %q", got)
	}
	for _, v := range got {
		if !want[v] {
			t.Fatalf("unexpected %q in %q", v, got)
		}
	}
	if s := r.Add("x-y-z-long").String("administrator admin"); s != "administrator ***" {
		t.Fatalf("got %q", s)
	}
	if s := r.Add("admin").String("administrator admin"); s != "***istrator ***" {
		t.Fatalf("a value added without names is strict: got %q", s)
	}
	// A value added via Add (e.g. build/git/registry secret) must stay strict even if a later
	// AddFromEnv/Relax holds the same short value under a non-secret env var name.
	rStrict := NewRedactor().Add("ab>?").AddFromEnv([]string{"ab>?"}, map[string]string{"APP_TAG": "ab>?"})
	if got := rStrict.String("xab>?y rawurl=" + base64.RawURLEncoding.EncodeToString([]byte("ab>?"))); got != "x***y rawurl=***" {
		t.Fatalf("strict value downgraded or RawURLEncoding missed: got %q", got)
	}
}
