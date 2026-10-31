package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPrintTable(t *testing.T) {
	cases := []struct {
		name, in string
		want     []string // substrings, in order
		notWant  []string
	}{
		{"list envelope", `{"items":[{"id":"prj_1","name":"shop","created_at":"2026-01-02T03:04:05.123Z","previews_enabled":true},{"id":"prj_2","name":"api","created_at":"2026-02-03T04:05:06Z","previews_enabled":false}],"next":""}`,
			[]string{"ID     NAME  PREVIEWS_ENABLED  CREATED_AT", "prj_1  shop  true", "2026-01-02 03:04:05", "prj_2  api   false"}, []string{"next:"}},
		{"cursor", `{"items":[{"id":"a"}],"next":"opaque"}`, []string{"ID", "a", "next: opaque"}, nil},
		{"empty list", `{"items":[],"next":""}`, []string{"(no items)"}, nil},
		{"nested summarized", `{"items":[{"id":"svc_1","name":"web","source":{"type":"image","image":"nginx"},"environments":[{"environment_id":"e1"},{"environment_id":"e2"}],"command":["node","x.js"],"resources":{"cpu_milli":1000}}]}`,
			[]string{"ID     NAME  COMMAND    ENVIRONMENTS  RESOURCES   SOURCE", "svc_1  web   node,x.js  [2 items]     {1 fields}  image"}, nil},
		{"object", `{"user":{"id":"u1","email":"a@x"},"platform_admin":true,"orgs":[{"org":{"id":"o1"},"role":"owner"}]}`, []string{"orgs", "[1 items]", "platform_admin  true", "user"}, nil},
		{"list with extra fields", `{"target":{"path":"/alarm"},"stats":null,"items":[{"key":"k1","scheduled_time":"2026-01-01T00:00:00Z"}],"next":""}`, []string{"stats   -", "target  /alarm", "KEY", "k1"}, nil},
		{"bare array", `[{"id":"n1","status":"online"}]`, []string{"ID  STATUS", "n1  online"}, nil},
		{"scalars and escapes", `{"items":[{"id":"x","line":"a\u001b[2Jb\nc","n":12.5}]}`, []string{"a?[2Jb c", "12.5"}, []string{"\x1b"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := printTable([]byte(c.in), &out); err != nil {
				t.Fatal(err)
			}
			got := out.String()
			last := 0
			for _, w := range c.want {
				i := strings.Index(got[last:], w)
				if i < 0 {
					t.Fatalf("missing %q in order in:\n%s", w, got)
				}
				last += i
			}
			for _, w := range c.notWant {
				if strings.Contains(got, w) {
					t.Fatalf("unexpected %q in:\n%s", w, got)
				}
			}
		})
	}
}

// A body that is not JSON is a panel error, not a table: the JSON path's error is kept.
func TestPrintTableRejectsNonJSON(t *testing.T) {
	var out bytes.Buffer
	if err := printTable([]byte("plain"), &out); err == nil || !strings.Contains(err.Error(), "did not return JSON") || out.Len() != 0 {
		t.Fatalf("err = %v, out = %q", err, out.String())
	}
}

// --table is opt-in: without it every data command still prints JSON, so scripts keep working.
func TestTableFlagKeepsJSONDefault(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"items":[{"id":"prj_1","name":"shop"}],"next":""}`)
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	common := []string{"--org", "org_1", "--panel", server.URL, "--config-dir", s.dir}
	var out bytes.Buffer
	if err := Run(context.Background(), append([]string{"project", "list"}, common...), &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("default output is not JSON: %q", out.String())
	}
	out.Reset()
	if err := Run(context.Background(), append([]string{"projects", "--table"}, common...), &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "ID     NAME\nprj_1  shop\n") {
		t.Fatalf("table output: %q", out.String())
	}
	// A text route and a stream are not tables; the flag is refused there.
	if err := Run(context.Background(), append([]string{"deployment", "log", "--deployment", "dep_1", "--table"}, common...), io.Discard, io.Discard, "test"); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
		t.Fatalf("text route accepted --table: %v", err)
	}
}
