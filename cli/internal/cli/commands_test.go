package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// specCase drives one command through a fake panel and checks the request it produced.
type specCase struct {
	spec   string   // the spec it exercises (coverage)
	args   []string // command line without --panel/--config-dir; @FILE@ is a temp file holding file
	method string
	uri    string // path and query as sent
	body   string // JSON the panel must receive ("" for no body)
	file   string
	env    map[string]string
	// errContains expects the command to fail before any request is made.
	errContains string
}

type capture struct {
	method, uri, contentType string
	length                   int64
	body                     []byte
	calls                    int
}

func runCase(t *testing.T, c specCase) (capture, string) {
	t.Helper()
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	for k, v := range c.env {
		t.Setenv(k, v)
	}
	if c.spec == "static patch" {
		t.Chdir(t.TempDir())
	}
	var got capture
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		got.calls++
		got.method, got.uri, got.contentType, got.length = r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.ContentLength
		got.body, _ = io.ReadAll(r.Body)
		if c.spec == "static patch" {
			io.WriteString(w, `{"id":"dep_2","status":"live","url":"https://docs.example.test"}`)
			return
		}
		if c.spec == "static stats" {
			io.WriteString(w, `{"summary":{"pages":123,"visitors":45},"series":[{"requests":999}]}`)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	args := append([]string{}, c.args...)
	if c.file != "" {
		p := filepath.Join(t.TempDir(), "input")
		if err := os.WriteFile(p, []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		for i := range args {
			args[i] = strings.ReplaceAll(args[i], "@FILE@", p)
		}
	}
	args = append(args, "--panel", server.URL, "--config-dir", s.dir)
	var out, errOut bytes.Buffer
	err := Run(context.Background(), args, &out, &errOut, "test")
	if c.errContains != "" {
		if err == nil || !strings.Contains(err.Error(), c.errContains) {
			t.Fatalf("%v: error = %v, want %q", c.args, err, c.errContains)
		}
		if got.calls != 0 {
			t.Fatalf("%v: API called despite the error", c.args)
		}
		return got, out.String()
	}
	if err != nil {
		t.Fatalf("%v: %v (stderr %q)", c.args, err, errOut.String())
	}
	if got.method != c.method || got.uri != c.uri {
		t.Fatalf("%v: sent %s %s, want %s %s", c.args, got.method, got.uri, c.method, c.uri)
	}
	if c.spec == "static stats" && (!strings.Contains(out.String(), "123") || !strings.Contains(out.String(), "45") || strings.Contains(out.String(), "series") || strings.Contains(out.String(), "summary")) {
		t.Errorf("expected the traffic summary only, got %s", out.String())
	}
	if sp := getRegistry().byName[c.spec]; sp != nil && sp.out == outUpload {
		if string(got.body) != c.file {
			t.Fatalf("%v: uploaded %q, want %q", c.args, got.body, c.file)
		}
	} else if c.body == "" {
		if len(got.body) != 0 {
			t.Fatalf("%v: unexpected body %s", c.args, got.body)
		}
	} else {
		var want, have any
		if err := json.Unmarshal([]byte(c.body), &want); err != nil {
			t.Fatalf("bad expectation %q: %v", c.body, err)
		}
		if err := json.Unmarshal(got.body, &have); err != nil {
			t.Fatalf("%v: body %q is not JSON", c.args, got.body)
		}
		if !reflect.DeepEqual(want, have) {
			t.Fatalf("%v: body %s, want %s", c.args, got.body, c.body)
		}
		if got.contentType != "application/json" {
			t.Fatalf("%v: content type %q", c.args, got.contentType)
		}
	}
	return got, out.String()
}

func allCases() []specCase {
	var all []specCase
	for _, group := range [][]specCase{coreCases, serviceCases, variableCases, dataCases, queueCases, storageCases, githubCases, gitCases, platformCases, transferCases, extensionCases, monitorCases, sandboxCases, cloudCases} {
		all = append(all, group...)
	}
	return all
}

func TestSpecRequests(t *testing.T) {
	for _, c := range allCases() {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) { runCase(t, c) })
	}
}

// Every command the CLI offers is exercised by at least one case, binds its flags without a
// clash, and is listed by help.
func TestEverySpecIsCoveredAndListed(t *testing.T) {
	// The terminal is a WebSocket, exercised by TestTerminalSession rather than a request case.
	covered := map[string]bool{"service terminal": true, "sandbox terminal": true}
	for _, c := range allCases() {
		if c.errContains == "" {
			covered[c.spec] = true
		}
	}
	var help bytes.Buffer
	reg := getRegistry()
	nu := getNounUse()
	for _, noun := range reg.nouns() {
		if err := reg.help(&help, noun); err != nil {
			t.Fatal(err)
		}
		if nu[noun] == "" {
			t.Errorf("group %s has no description", noun)
		}
	}
	for _, s := range getSpecs() {
		if !covered[s.name] {
			t.Errorf("no request test for %q", s.name)
		}
		if !strings.Contains(help.String(), "  "+s.name+" ") && !strings.Contains(help.String(), "  "+s.name+"\n") {
			t.Errorf("help does not list %q", s.name)
		}
		fs := flag.NewFlagSet(s.name, flag.ContinueOnError)
		func() {
			defer func() {
				if v := recover(); v != nil {
					t.Errorf("%s: %v", s.name, v)
				}
			}()
			s.bind(fs)
		}()
		if s.scope == "" {
			t.Errorf("%s: no scope", s.name)
		}
		if s.name == "whoami" {
			continue
		}
		if !strings.Contains(s.name, " ") {
			if s.name != "logs" {
				t.Errorf("%s: commands are <group> <verb>", s.name)
			}
		}
	}
	var top bytes.Buffer
	if err := reg.help(&top, ""); err != nil {
		t.Fatal(err)
	}
	for _, noun := range reg.nouns() {
		if !strings.Contains(top.String(), "  "+noun) {
			t.Errorf("top-level help misses %s", noun)
		}
	}
	if err := reg.help(io.Discard, "nope"); err == nil {
		t.Error("unknown group accepted")
	}
}

func TestAliasesAndEnvDefaults(t *testing.T) {
	cases := []specCase{
		{spec: "project list", args: []string{"projects"}, env: map[string]string{"BERTH_ORG": "org_env"}, method: "GET", uri: "/api/v1/orgs/org_env/projects"},
		{spec: "deployment create", args: []string{"deploy"}, env: map[string]string{"BERTH_ORG": "org_env", "BERTH_SERVICE": "svc_env", "BERTH_ENV": "env_env"}, method: "POST", uri: "/api/v1/orgs/org_env/services/svc_env/deployments", body: `{"environment_id":"env_env","mode":"rebuild","ref":""}`},
		{spec: "service instances", args: []string{"service", "instances", "--org", "org_1", "--service", "svc_1"}, env: map[string]string{"BERTH_ENV": "env_env"}, method: "GET", uri: "/api/v1/orgs/org_1/services/svc_1/instances?environment=env_env"},
		{spec: "deployment log", args: []string{"deployment", "build-log", "--org", "org_1", "--deployment", "dep_1"}, method: "GET", uri: "/api/v1/orgs/org_1/deployments/dep_1/build-log"},
		{spec: "template list", args: []string{"templates"}, method: "GET", uri: "/api/v1/templates"},
		{spec: "preview resume", args: []string{"preview", "wake", "--org", "org_1", "--env", "env_1"}, method: "POST", uri: "/api/v1/orgs/org_1/environments/env_1/resume"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.args, " "), func(t *testing.T) { runCase(t, c) })
	}
	for _, args := range [][]string{{"service"}, {"service", "nope"}, {"nope"}, {"service", "get", "--org", "org_1", "--service", "svc_1", "extra"}} {
		if err := Run(context.Background(), append(args, "--panel", "https://p.example", "--config-dir", t.TempDir()), io.Discard, io.Discard, "test"); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestLogsStream(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	var uri string
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		uri = r.URL.RequestURI()
		if r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("accept = %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprint(w, ": ping\n\n")
		fmt.Fprint(w, "event: log\ndata: {\"instance_id\":\"ins_0123456789abcdef\",\"at\":\"2026-01-02T03:04:05Z\",\"stderr\":false,\"line\":\"hello\"}\n\n")
		f.Flush()
		fmt.Fprint(w, "event: log\ndata: {\"instance_id\":\"ins_0123456789abcdef\",\"at\":\"2026-01-02T03:04:06Z\",\"stderr\":true,\"line\":\"oops\\u001b[2J\"}\n\n")
		fmt.Fprint(w, "event: status\ndata: {\"status\":\"live\"}\n\n")
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	var out bytes.Buffer
	if err := Run(context.Background(), []string{"logs", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--tail", "50", "--panel", server.URL, "--config-dir", s.dir}, &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if uri != "/api/v1/orgs/org_1/services/svc_1/logs?environment=env_1&follow=0&tail=50" {
		t.Fatalf("uri %s", uri)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines %q", out.String())
	}
	var ev struct {
		Event string
		Data  map[string]any
	}
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil || ev.Event != "log" || ev.Data["line"] != "hello" {
		t.Fatalf("event %q: %v", lines[0], err)
	}
	out.Reset()
	if err := Run(context.Background(), []string{"logs", "--org", "org_1", "--service", "svc_1", "--follow", "--plain", "--panel", server.URL, "--config-dir", s.dir}, &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if uri != "/api/v1/orgs/org_1/services/svc_1/logs" {
		t.Fatalf("follow uri %s", uri)
	}
	want := "2026-01-02T03:04:05Z ins_01234567  hello\n2026-01-02T03:04:06Z ins_01234567! oops?[2J\n==> live\n"
	if out.String() != want {
		t.Fatalf("plain output %q", out.String())
	}
}

func TestKnownErrorCodesAreShown(t *testing.T) {
	for code, want := range map[string]string{
		"capability_disabled": "capability_disabled: turn kv on", "kv_full": "kv_full: ", "proxy_error": "API returned HTTP 422",
		// DNS provider / certificate scope errors (docs/DNS-PROVIDERS-AND-DB-TLS.md §5).
		"no_provider_for_zone": "no_provider_for_zone: turn kv on", "shared_name_not_owned": "shared_name_not_owned: turn kv on",
		"certificate_pending": "certificate_pending: turn kv on", "publicly_trusted": "publicly_trusted: turn kv on",
	} {
		server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(422)
			fmt.Fprintf(w, `{"error":{"code":%q,"message":"turn kv on"}}`, code)
		})
		s := store{dir: t.TempDir()}
		seed(t, s, server.URL, false)
		err := request(context.Background(), s, server.URL, transport(), "GET", "/me", nil, io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", code, err)
		}
	}
}

// TestAmbiguousProviderCandidatesShown checks that ambiguous_provider's candidate DNS provider
// ids (docs/DNS-PROVIDERS-AND-DB-TLS.md §3.3) reach the terminal, so a caller knows which
// --provider to resubmit with.
func TestAmbiguousProviderCandidatesShown(t *testing.T) {
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(422)
		io.WriteString(w, `{"error":{"code":"ambiguous_provider","message":"more than one DNS provider matches this name","candidates":["prov_a","prov_b"]}}`)
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	err := request(context.Background(), s, server.URL, transport(), "GET", "/me", nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ambiguous_provider:") || !strings.Contains(err.Error(), "candidates: prov_a, prov_b") {
		t.Fatalf("err = %v", err)
	}
}

func TestContentFileAndTemplateFileExactBytesAndCaps(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	runWithFile := func(t *testing.T, raw []byte, baseArgs []string) (map[string]any, error) {
		t.Helper()
		var got map[string]any
		server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &got)
			io.WriteString(w, `{"ok":true}`)
		})
		s := store{dir: t.TempDir()}
		seed(t, s, server.URL, false)
		p := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		args := append(append([]string{}, baseArgs...), p, "--panel", server.URL, "--config-dir", s.dir)
		err := Run(context.Background(), args, io.Discard, io.Discard, "test")
		return got, err
	}

	sfBase := []string{"service-file", "set", "--org", "org_1", "--env", "env_1", "--service", "svc_1", "--path", "/etc/app.conf", "--content-file"}
	for name, data := range map[string]string{
		"empty":             "",
		"no_newline":        "key=value",
		"single_newline":    "key=value\n",
		"multiple_newlines": "a: 1\n\n\n",
		"crlf":              "a=1\r\nb=2\r\n",
		"exact_64k":         strings.Repeat("x", 64<<10),
	} {
		t.Run("content-file/"+name, func(t *testing.T) {
			got, err := runWithFile(t, []byte(data), sfBase)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got["content"] != data {
				t.Fatalf("content len=%d want len=%d (got %q)", len(fmt.Sprint(got["content"])), len(data), got["content"])
			}
		})
	}
	if _, err := runWithFile(t, []byte(strings.Repeat("x", (64<<10)+1)), sfBase); err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Fatalf("over-64k content-file err = %v", err)
	}
	if _, err := runWithFile(t, []byte{0xff, 0xfe, 0x00}, sfBase); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("invalid UTF-8 content-file err = %v", err)
	}

	tplBase := []string{"project", "install-custom-template", "--org", "org_1", "--project", "prj_1", "--template-file"}
	for name, size := range map[string]int{
		"100k":       100 << 10,
		"exact_256k": 256 << 10,
	} {
		t.Run("template-file/"+name, func(t *testing.T) {
			raw := "id: big\n# " + strings.Repeat("a", size-10)
			got, err := runWithFile(t, []byte(raw), tplBase)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got["template"] != raw {
				t.Fatalf("template len=%d want %d", len(fmt.Sprint(got["template"])), len(raw))
			}
		})
	}
	if _, err := runWithFile(t, []byte(strings.Repeat("a", (256<<10)+1)), tplBase); err == nil || !strings.Contains(err.Error(), "256 KiB") {
		t.Fatalf("over-256k template-file err = %v", err)
	}
}
