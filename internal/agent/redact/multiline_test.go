package redact

import (
	"strings"
	"testing"
)

// A 2048-bit-shaped (shortened) PEM key and a service-account JSON: values that span lines.
const pemKey = `-----BEGIN PRIVATE KEY-----
MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7VJTUt9Us8cKj
MzEfYyjiWA4R4/M2bS1GB4t7NXp98C3SC6dVMvDuictGeurT8jNbvJZHtCSuYEvu
NMoSfm76oqFvAp8Gy0iz5sxjZmSnXyCdPEovGhLa0VzMaQ8s+CLOyS56YyCFGeJZ
-----END PRIVATE KEY-----
`

const serviceAccount = `{
  "type": "service_account",
  "project_id": "acme-prod",
  "private_key_id": "3f1c2b0a9e8d7c6b5a493827161504f3e2d1c0b9",
  "client_email": "deployer@acme-prod.iam.gserviceaccount.com",
  "client_id": "104857600123456789012"
}`

func TestMultiLineSecrets(t *testing.T) {
	crlf := strings.ReplaceAll(pemKey, "\n", "\r\n")
	r := New([]string{pemKey, serviceAccount})
	rc := New([]string{crlf})
	keyLine := "MzEfYyjiWA4R4/M2bS1GB4t7NXp98C3SC6dVMvDuictGeurT8jNbvJZHtCSuYEvu"
	tests := []struct {
		name string
		r    *Redactor
		in   string
		gone []string // must not survive
		kept []string // must survive
	}{
		{"pem printed line by line", r, "#7 0.512 " + keyLine + "\n", []string{keyLine}, []string{"#7 0.512 "}},
		{"pem whole", r, pemKey, []string{"MIIEvQIBADAN", "NMoSfm76oqFv"}, nil},
		{"pem with crlf output", r, crlf, []string{"MIIEvQIBADAN", "MzEfYyjiWA4R"}, nil},
		{"crlf value, lf output", rc, pemKey, []string{"MIIEvQIBADAN", "NMoSfm76oqFv"}, nil},
		{"json key id", r, `#9 1.004   "private_key_id": "3f1c2b0a9e8d7c6b5a493827161504f3e2d1c0b9",`, []string{"3f1c2b0a9e8d7c6b5a49"}, []string{"#9 1.004"}},
		{"json reindented", r, `{"client_email": "deployer@acme-prod.iam.gserviceaccount.com",`, []string{"deployer@acme-prod"}, []string{"{"}},
		{"short structure lines survive", r, "{\n}\n", nil, []string{"{\n}\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.r.String(tt.in)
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
		})
	}
}

// Through LineWriter, the way build and container logs are redacted.
func TestMultiLineSecretThroughLineWriter(t *testing.T) {
	var out strings.Builder
	w := &LineWriter{R: New([]string{pemKey}), MaxLine: 64 << 10, Emit: func(b []byte) { out.Write(b) }}
	for _, l := range strings.SplitAfter(pemKey, "\n") {
		_, _ = w.Write([]byte("#5 0.1" + l[:len(l)/2]))
		_, _ = w.Write([]byte(l[len(l)/2:]))
	}
	w.Flush()
	if strings.Contains(out.String(), "MIIEvQIBADAN") || strings.Contains(out.String(), "PRIVATE KEY") {
		t.Fatalf("leaked: %q", out.String())
	}
}

func TestLines(t *testing.T) {
	if Lines("single line secret") != nil {
		t.Fatal("single-line value split")
	}
	got := Lines("  abcdefgh  \r\nshort\r\n\r\nijklmnopq")
	if len(got) != 2 || got[0] != "abcdefgh" || got[1] != "ijklmnopq" {
		t.Fatalf("got %q", got)
	}
}
