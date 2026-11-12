package portable

import (
	"strings"
	"testing"
)

const minimal = `{"apiVersion":"berth.dev/v1","kind":"BerthExport","metadata":{"scope":"project","values":"excluded","exported_at":"2026-01-01T00:00:00Z"},
"projects":[{"name":"Shop","slug":"shop","previews":{"enabled":false,"idle_hours":0,"copy_keys":[]},"protection":{"previews":true,"production":false,"forward_user":false},
"toolbar":{"previews":true,"production":false},"services":[{"name":"web","slug":"web","source":{"type":"image","image":"nginx"},"port":80,"public":true,"replicas":1,
"strategy":"bluegreen","health":{"interval_seconds":2,"timeout_seconds":2,"healthy_threshold":2,"start_timeout_seconds":120},"resources":{"cpu_milli":1000,"memory_mb":512},
"drain_seconds":30,"stop_grace_seconds":10,"build":{"executor":""},"production_deploy":"auto"}],
"environments":[{"name":"production","variables":[{"key":"TOKEN","value":null},{"key":"DB","service":"web","build_time":true,"value":null}],"domains":[{"hostname":"shop.example.com","service":"web"}]}]}]}`

func TestParse(t *testing.T) {
	d, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	y, err := Marshal(d, "yaml")
	if err != nil {
		t.Fatal(err)
	}
	d2, err := Parse(y)
	if err != nil {
		t.Fatalf("yaml: %v\n%s", err, y)
	}
	if d2.Projects[0].Services[0].Port != 80 || d2.Projects[0].Environments[0].Variables[1].Service != "web" || d2.Projects[0].Environments[0].Variables[0].Value != nil {
		t.Fatalf("yaml round trip %+v", d2.Projects[0])
	}
	for _, tc := range []struct{ name, from, to, want string }{
		{"version", `"berth.dev/v1"`, `"berth.dev/v9"`, "apiVersion must be"},
		{"kind", `"BerthExport"`, `"Other"`, "kind must be"},
		{"plaintext", `"key":"TOKEN","value":null`, `"key":"TOKEN","value":"hunter2"`, "plaintext values are never accepted"},
		{"unknown field", `"slug":"shop"`, `"slug":"shop","id":"prj_x"`, "unknown field"},
		{"bad key", `"key":"TOKEN"`, `"key":"BERTH_TOKEN"`, "must not start with BERTH_"},
		{"dangling service", `"service":"web","build_time"`, `"service":"api","build_time"`, "is not a service of the project"},
		{"bad slug", `"slug":"web"`, `"slug":"Web!"`, "must be a slug"},
		{"encrypted without envelope", `"key":"TOKEN","value":null`, `"key":"TOKEN","value":null,"encrypted":true`, "no secrets block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(minimal, tc.from, tc.to, 1)
			if raw == minimal {
				t.Fatal("replacement did not apply")
			}
			_, err := Parse([]byte(raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	// The digest survives JSON and YAML round trips and metadata, and follows any setting.
	j, err := Marshal(d, "json")
	if err != nil {
		t.Fatal(err)
	}
	d3, err := Parse(j)
	if err != nil {
		t.Fatal(err)
	}
	d3.Metadata.Scope = "org"
	digest := func(d *Document) string {
		t.Helper()
		s, err := d.Digest()
		if err != nil || s == "" {
			t.Fatalf("digest %q %v", s, err)
		}
		return s
	}
	if digest(d) != digest(d2) || digest(d) != digest(d3) {
		t.Fatal("digest changed in a round trip")
	}
	d3.Projects[0].Services[0].Source.Image = "evil"
	if digest(d3) == digest(d) {
		t.Fatal("digest ignores the image")
	}
	if d.Projects[0].Protection == nil || !d.Projects[0].Protection.Previews {
		t.Fatal("protection")
	}
	if _, err := Parse([]byte("  ")); err == nil {
		t.Fatal("empty accepted")
	}
}
