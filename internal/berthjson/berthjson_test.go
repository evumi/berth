package berthjson

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestParseBerthExample(t *testing.T) {
	c, err := Parse([]byte(`{"crons":[{"name":"cleanup","schedule":"0 3 * * *","command":["node","scripts/cleanup.js"],"timeout":"1h"},{"name":"digest","schedule":"*/15  * * * *","path":"/api/cron/digest"}],"predeploy":["npm","run","migrate"],"future_extension":{"produce":["emails"]}}`),
		[]byte(`{not json`), true, true) // vercel.json is ignored next to a berth.json
	if err != nil {
		t.Fatal(err)
	}
	if c.Source != SourceBerth || len(c.Crons) != 2 || !slices.Equal(c.Predeploy, []string{"npm", "run", "migrate"}) {
		t.Fatalf("%+v", c)
	}
	a, b := c.Crons[0], c.Crons[1]
	if a.Kind != KindCommand || a.TimeoutSeconds != 3600 || !slices.Equal(a.Command, []string{"node", "scripts/cleanup.js"}) {
		t.Fatalf("%+v", a)
	}
	if b.Kind != KindHTTP || b.Method != "POST" || b.TimeoutSeconds != 30 || b.Schedule != "*/15 * * * *" || b.Previews || b.VercelAuth {
		t.Fatalf("%+v", b)
	}
}

func TestParseBerthErrors(t *testing.T) {
	cmd := `"command":["x"]`
	for body, want := range map[string]string{
		`[]`:           "not a JSON object",
		`null`:         "not a JSON object",
		`{"crons":{}}`: "crons: must be an array",
		`{"crons":[{"name":"a","schedule":"@daily",` + cmd + `,"tiemout":"1h"}]}`:                               `unknown field "tiemout"`,
		`{"crons":[{"name":"a","schedule":"@daily"}]}`:                                                          "set command",
		`{"crons":[{"name":"a","schedule":"@daily","command":[]}]}`:                                             "crons[0].command: must not be empty",
		`{"crons":[{"name":"a","schedule":"@daily",` + cmd + `,"path":"/x"}]}`:                                  "not both",
		`{"crons":[{"name":"a b","schedule":"@daily",` + cmd + `}]}`:                                            "crons[0].name",
		`{"crons":[{"name":"a","schedule":"0 0 30 2 *",` + cmd + `}]}`:                                          "crons[0].schedule: the schedule never runs",
		`{"crons":[{"name":"a","schedule":"@daily",` + cmd + `},{"name":"a","schedule":"@daily",` + cmd + `}]}`: "used twice",
		`{"crons":[{"name":"a","schedule":"@daily",` + cmd + `,"timeout":"25h"}]}`:                              "between 1 second and 24 hours",
		`{"crons":[{"name":"a","schedule":"@daily",` + cmd + `,"timeout":"1.5s"}]}`:                             "timeout",
		`{"crons":[{"name":"a","schedule":"@daily","path":"/x","timeout":"1h"}]}`:                               "15 minutes",
		`{"crons":[{"name":"a","schedule":"@daily","path":"x"}]}`:                                               "single /",
		`{"crons":[{"name":"a","schedule":"@daily","path":"//evil/x"}]}`:                                        "single /",
		`{"crons":[{"name":"a","schedule":"@daily","path":"/a b"}]}`:                                            "spaces",
		`{"crons":[{"name":"a","schedule":"@daily","path":"/x","method":"DELETE"}]}`:                            "POST or GET",
		`{"crons":[{"name":"a","schedule":"@daily","command":"npm run x"}]}`:                                    "wrong type",
		`{"predeploy":"npm run migrate"}`:                                                                       "argv",
		`{"predeploy":[]}`:                                                                                      "predeploy: must not be empty",
		`{"predeploy":["a\u0000b"]}`:                                                                            "NUL",
		`{"crons":[` + strings.Repeat(`{"name":"a","schedule":"@daily",`+cmd+`},`, 20) + `{}]}`:                 "at most 20",
	} {
		_, err := Parse([]byte(body), nil, true, false)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), "berth.json: ") {
			t.Errorf("%s: err %v, want %q", body, err, want)
		}
	}
	if _, err := ParseBerth([]byte(`{"x":"` + strings.Repeat("a", MaxFileBytes) + `"}`)); err == nil {
		t.Error("too large accepted")
	}
}

func TestParseBerthNumericTimeoutAndPreviews(t *testing.T) {
	c, err := ParseBerth([]byte(`{"crons":[{"name":"x.y_z-1","schedule":"@hourly","path":"/h","method":"get","timeout":120,"previews":true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cr := c.Crons[0]; cr.Method != "GET" || cr.TimeoutSeconds != 120 || !cr.Previews {
		t.Fatalf("%+v", cr)
	}
	if c.Predeploy != nil {
		t.Fatal("predeploy")
	}
}

func TestParseVercel(t *testing.T) {
	c, err := Parse(nil, []byte(`{"buildCommand":"x","crons":[{"path":"/api/cron/digest?x=1","schedule":"*/15 * * * *"},{"path":"/api/cron/digest","schedule":"0 3 * * *"},{"path":"/","schedule":"@daily"}]}`), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if c.Source != SourceVercel || len(c.Crons) != 3 {
		t.Fatalf("%+v", c)
	}
	names := []string{c.Crons[0].Name, c.Crons[1].Name, c.Crons[2].Name}
	if !slices.Equal(names, []string{"api-cron-digest", "api-cron-digest-2", "root"}) {
		t.Fatalf("names %v", names)
	}
	for _, cr := range c.Crons {
		if cr.Kind != KindHTTP || cr.Method != "GET" || !cr.VercelAuth || cr.TimeoutSeconds != 30 {
			t.Fatalf("%+v", cr)
		}
	}
	if c.Crons[0].Path != "/api/cron/digest?x=1" {
		t.Fatal(c.Crons[0].Path)
	}
	for body, want := range map[string]string{
		`{not`:                              "not a JSON object",
		`{"crons":[{"schedule":"@daily"}]}`: "crons[0].path: is required",
		`{"crons":[{"path":"/x","schedule":"x"}]}`: "crons[0].schedule",
		`{"crons":"x"}`: "array of {path, schedule}",
	} {
		_, err := Parse(nil, []byte(body), false, true)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), "vercel.json: ") {
			t.Errorf("%s: %v", body, err)
		}
	}
	// no crons: an empty config
	if c, err := ParseVercel([]byte(`{"rewrites":[]}`)); err != nil || len(c.Crons) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestParseNothing(t *testing.T) {
	c, err := Parse(nil, nil, false, false)
	if err != nil || c.Source != "" || c.Crons == nil || len(c.Crons) != 0 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestValidateAPI(t *testing.T) {
	c := Cron{Name: "a", Schedule: "@daily", Kind: KindCommand, Command: []string{"x"}}
	if err := Validate(&c, ""); err != nil || c.TimeoutSeconds != 3600 {
		t.Fatalf("%+v %v", c, err)
	}
	bad := Cron{Name: "a", Schedule: "@daily", Kind: "shell"}
	err := Validate(&bad, "")
	var fe *FieldError
	if err == nil || !strings.HasPrefix(err.Error(), "kind:") {
		t.Fatalf("%v", err)
	}
	if e, ok := err.(*FieldError); !ok || e.Field != "kind" {
		t.Fatalf("%T %v", err, fe)
	}
}

func TestParseWorkerApp(t *testing.T) {
	c, err := ParseBerth([]byte(`{"worker": {"framework": "tanstack-start", "events": "src/berth/events.ts"}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := WorkerApp{Framework: FrameworkTanStackStart, Build: []string{"bun", "run", "build"}, Entry: "dist/server/server.js", Assets: "dist/client", Events: "src/berth/events.ts"}
	if c.Worker == nil || !reflect.DeepEqual(*c.Worker, want) {
		t.Fatalf("worker %+v", c.Worker)
	}
	c, err = ParseBerth([]byte(`{"worker": {"framework": "custom", "entry": "server/index.mjs", "build": ["bun", "x", "vite", "build"]}}`))
	if err != nil || c.Worker.Assets != "" || c.Worker.Build[2] != "vite" {
		t.Fatalf("custom: %+v %v", c.Worker, err)
	}
	if c, err := ParseBerth([]byte(`{}`)); err != nil || c.Worker != nil {
		t.Fatalf("no section: %+v %v", c, err)
	}
	for name, body := range map[string]string{
		"no framework":      `{"worker": {"entry": "a.js"}}`,
		"unknown framework": `{"worker": {"framework": "next"}}`,
		"custom no entry":   `{"worker": {"framework": "custom"}}`,
		"unknown field":     `{"worker": {"framework": "tanstack-start", "port": 1}}`,
		"absolute entry":    `{"worker": {"framework": "custom", "entry": "/etc/a.js"}}`,
		"escaping entry":    `{"worker": {"framework": "custom", "entry": "../a.js"}}`,
		"dot segment":       `{"worker": {"framework": "custom", "entry": "a/./b.js"}}`,
		"overlay entry":     `{"worker": {"framework": "custom", "entry": ".berth/runner.ts"}}`,
		"overlay assets":    `{"worker": {"framework": "tanstack-start", "assets": ".berth"}}`,
		"not a module":      `{"worker": {"framework": "custom", "entry": "a.json"}}`,
		"empty build":       `{"worker": {"framework": "tanstack-start", "build": []}}`,
		"shell build":       `{"worker": {"framework": "tanstack-start", "build": "bun run build"}}`,
		"backslash":         `{"worker": {"framework": "custom", "entry": "a\\b.js"}}`,
	} {
		if _, err := ParseBerth([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseBerthOTel(t *testing.T) {
	c, err := ParseBerth([]byte(`{"otel":{"mode":"on","service_name":"checkout","protocol":"grpc","traces_sampler_ratio":0.5,"slow_threshold_ms":300,"store_normal_ratio":0.2,"signals":["traces","metrics"],"include_previews":true,"edge_tracing":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.OTel == nil || c.OTel.Mode != "on" || c.OTel.ServiceName != "checkout" || c.OTel.Protocol != "grpc" || c.OTel.SlowThresholdMS != 300 || !c.OTel.EdgeTracing {
		t.Fatalf("otel = %+v", c.OTel)
	}
	for name, body := range map[string]string{
		"bad mode":        `{"otel":{"mode":"always"}}`,
		"bad ratio":       `{"otel":{"traces_sampler_ratio":2.5}}`,
		"bad signal":      `{"otel":{"signals":["profiles"]}}`,
		"unknown field":   `{"otel":{"mode":"on","unknown":1}}`,
		"script rejected": `{"otel":{"mode":"on","sampling_script":"export default () => ({})"}}`,
	} {
		if _, err := ParseBerth([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
