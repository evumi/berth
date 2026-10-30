package deploy

import (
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
