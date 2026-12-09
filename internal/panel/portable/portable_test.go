package portable

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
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

func TestOTelRoundTripAndValidation(t *testing.T) {
	ratio := 0.5
	storeRatio := 0.2
	orig := &core.Service{
		Name: "api", Slug: "api", Port: 8080,
		Source: core.Source{Type: core.SourceImage, Image: "app:1"},
		OTel: &core.ServiceOTel{
			Mode:               core.OTelModeOn,
			ServiceName:        "checkout-api",
			Protocol:           core.OTelSDKProtocolHTTP,
			TracesSamplerRatio: &ratio,
			SlowThresholdMS:    350,
			StoreNormalRatio:   &storeRatio,
			Signals:            []string{core.OTelSignalTraces, core.OTelSignalMetrics},
			EdgeTracing:        true,
		},
	}
	ps, _ := FromService(orig)
	back := ps.ToCore()
	if back.OTel == nil || back.OTel.ServiceName != "checkout-api" || *back.OTel.TracesSamplerRatio != 0.5 || back.OTel.SlowThresholdMS != 350 || !back.OTel.EdgeTracing {
		t.Fatalf("roundtrip = %+v", back.OTel)
	}
	// Mutating original pointer must not mutate exported copy.
	*orig.OTel.TracesSamplerRatio = 0.9
	if *ps.OTel.TracesSamplerRatio != 0.5 {
		t.Fatal("shared pointer in FromService")
	}
	// JSON/YAML document roundtrip + validation.
	withOTel := strings.Replace(minimal, `"production_deploy":"auto"`, `"production_deploy":"auto","otel":{"mode":"on","service_name":"web-svc","slow_threshold_ms":400}`, 1)
	doc, err := Parse([]byte(withOTel))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Projects[0].Services[0].OTel == nil || doc.Projects[0].Services[0].OTel.ServiceName != "web-svc" {
		t.Fatalf("parsed otel = %+v", doc.Projects[0].Services[0].OTel)
	}
	badOTel := strings.Replace(minimal, `"production_deploy":"auto"`, `"production_deploy":"auto","otel":{"mode":"invalid"}`, 1)
	if _, err := Parse([]byte(badOTel)); err == nil || !strings.Contains(err.Error(), "otel") {
		t.Fatalf("bad otel accepted: %v", err)
	}
}

func TestExtraPortsRoundTripAndValidation(t *testing.T) {
	orig := &core.Service{
		Name: "lgtm", Slug: "lgtm", Port: 3000, ExtraPorts: []int{4317, 4318},
		Source: core.Source{Type: core.SourceImage, Image: "grafana/otel-lgtm:0.11.4"},
	}
	ps, _ := FromService(orig)
	back := ps.ToCore()
	if len(back.ExtraPorts) != 2 || back.ExtraPorts[0] != 4317 || back.ExtraPorts[1] != 4318 {
		t.Fatalf("roundtrip ExtraPorts = %v", back.ExtraPorts)
	}
	// Mutating original slice must not mutate exported copy or roundtripped copy.
	orig.ExtraPorts[0] = 9999
	if ps.ExtraPorts[0] != 4317 || back.ExtraPorts[0] != 4317 {
		t.Fatalf("shared slice: ps=%v back=%v", ps.ExtraPorts, back.ExtraPorts)
	}

	withExtra := strings.Replace(minimal, `"port":80`, `"port":3000,"extra_ports":[4317,4318]`, 1)
	doc, err := Parse([]byte(withExtra))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Projects[0].Services[0].ExtraPorts; len(got) != 2 || got[0] != 4317 || got[1] != 4318 {
		t.Fatalf("parsed extra_ports = %v", got)
	}

	for _, tc := range []struct {
		name  string
		ports string
		want  string
	}{
		{"too many", `[4317,4318,4319,4320,4321]`, "more than 4"},
		{"zero", `[0]`, "1 to 65535"},
		{"out of range", `[65536]`, "1 to 65535"},
		{"duplicate", `[4317,4317]`, "duplicated"},
		{"matches primary", `[80]`, "matches port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(minimal, `"port":80`, `"port":80,"extra_ports":`+tc.ports, 1)
			if _, err := Parse([]byte(raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestUserRoundTripAndConfigFileValidation(t *testing.T) {
	ps, _ := FromService(&core.Service{Name: "api", Slug: "api", Port: 80, Source: core.Source{Type: core.SourceImage, Image: "a:1"}, User: "1000:1000"})
	if ps.User != "1000:1000" || ps.ToCore().User != "1000:1000" {
		t.Fatalf("user %q -> %q", ps.User, ps.ToCore().User)
	}
	withFile := func(cf string) string {
		return strings.Replace(minimal, `"domains":[`, `"config_files":[`+cf+`],"domains":[`, 1)
	}
	for name, tc := range map[string]struct {
		cf  string
		bad string
	}{
		"ok":          {`{"service":"web","path":"/etc/a.yml","mode":292,"uid":0,"gid":0,"size":3}`, ""},
		"bad path":    {`{"service":"web","path":"etc/a.yml","mode":292,"size":3}`, "config_files[0]"},
		"setuid mode": {`{"service":"web","path":"/etc/a","mode":2541,"size":3}`, "mode"},
		"no service":  {`{"service":"nope","path":"/etc/a","mode":292,"size":3}`, "not a service"},
		"duplicate":   {`{"service":"web","path":"/etc/a","mode":292,"size":3},{"service":"web","path":"/etc/a","mode":292,"size":3}`, "duplicate"},
	} {
		_, err := Parse([]byte(withFile(tc.cf)))
		if tc.bad == "" && err != nil || tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Unknown service config files must not trigger spurious ValidateServiceFileSet errors.
	_, err := Parse([]byte(withFile(`{"service":"ghost","path":"/etc/a","mode":292,"size":3},{"service":"ghost","path":"/etc/a","mode":292,"size":3}`)))
	if err == nil || !strings.Contains(err.Error(), "not a service") || strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("unknown service config files: %v", err)
	}
}
