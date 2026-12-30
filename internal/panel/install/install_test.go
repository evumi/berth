package install

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"text/template/parse"
)

func render(t *testing.T, cfg Config) []byte {
	t.Helper()
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.Script()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func shells() []string {
	var out []string
	for _, s := range []string{"sh", "dash", "bash"} {
		if p, err := exec.LookPath(s); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func TestScriptSyntax(t *testing.T) {
	s := render(t, Config{PanelURL: "https://berth.example.com/", Mesh: true, RegistryAddr: func() string { return "100.64.0.1:5000" }})
	path := filepath.Join(t.TempDir(), "install.sh")
	if err := os.WriteFile(path, s, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, sh := range shells() {
		if out, err := exec.Command(sh, "-n", path).CombinedOutput(); err != nil {
			t.Fatalf("%s -n: %v\n%s", sh, err, out)
		}
	}
	if busybox, err := exec.LookPath("busybox"); err == nil {
		if out, err := exec.Command(busybox, "sh", "-n", path).CombinedOutput(); err != nil {
			t.Fatalf("busybox sh -n: %v\n%s", err, out)
		}
	}
	for _, want := range []string{
		"PANEL_URL='https://berth.example.com'", "REGISTRY_ADDR='100.64.0.1:5000'", "MESH='1'",
		"TRAEFIK_IMAGE='" + DefaultTraefikImage + "'",
	} {
		if !bytes.Contains(s, []byte(want)) {
			t.Fatalf("script lacks %q", want)
		}
	}
	if bytes.Contains(s, []byte("[[")) {
		t.Fatal("unrendered template action")
	}
}

// TestNoUntrustedInterpolation: the template only references the four config fields, each in a
// single-quoted assignment, and config values that could break out of the quotes are refused.
func TestNoUntrustedInterpolation(t *testing.T) {
	tree, err := parse.Parse("install.sh", scriptTmpl, "[[", "]]")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]string{
		"PanelURL": "PANEL_URL", "TraefikImage": "TRAEFIK_IMAGE", "RegistryAddr": "REGISTRY_ADDR", "Mesh": "MESH",
		"Insecure": "INSECURE", "SHA256Amd64": "AGENT_SHA256_AMD64", "SHA256Arm64": "AGENT_SHA256_ARM64",
		"BuilderSHA256Amd64": "BUILDER_SHA256_AMD64", "BuilderSHA256Arm64": "BUILDER_SHA256_ARM64",
		"TailscaleVersion": "TS_PINNED", "TailscaleNewHandshake": "TS_HANDSHAKE",
		"HeadscaleVersion": "HEADSCALE_VERSION", "HeadscaleFirstMixed": "HEADSCALE_MIXED",
	}
	n := 0
	for _, node := range tree["install.sh"].Root.Nodes {
		a, ok := node.(*parse.ActionNode)
		if !ok {
			continue
		}
		n++
		f, ok := a.Pipe.Cmds[0].Args[0].(*parse.FieldNode)
		if !ok || len(a.Pipe.Cmds) != 1 || len(f.Ident) != 1 || allowed[f.Ident[0]] == "" {
			t.Fatalf("template action %s is not one of the config fields", a)
		}
		if !strings.Contains(scriptTmpl, allowed[f.Ident[0]]+"='[[."+f.Ident[0]+"]]'") {
			t.Fatalf("%s is not a single-quoted assignment", f.Ident[0])
		}
	}
	if n != len(allowed) {
		t.Fatalf("%d template actions", n)
	}

	for _, bad := range []string{
		"https://x'; rm -rf / #", "https://x/$(id)", "https://x/`id`", "https://x\n", "https://x y", "javascript:x",
		"https://x/?a=b", "https://u:p@x", "https://x/%27",
	} {
		if _, err := New(Config{PanelURL: bad}); err == nil {
			t.Fatalf("panel URL %q accepted", bad)
		}
	}
	if _, err := New(Config{PanelURL: "https://x", TraefikImage: "traefik' ; id"}); err == nil {
		t.Fatal("bad image accepted")
	}
	h, _ := New(Config{PanelURL: "https://x", RegistryAddr: func() string { return "1.2.3.4:5000'; id; '" }})
	if _, err := h.Script(); err == nil {
		t.Fatal("bad registry address rendered")
	}

	// Request data never reaches the script.
	h, _ = New(Config{PanelURL: "https://berth.example.com"})
	get := func(target string, hdr map[string]string) []byte {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
			t.Fatalf("GET %s: %d %s", target, rec.Code, rec.Header().Get("Content-Type"))
		}
		return rec.Body.Bytes()
	}
	a := get("/install.sh", nil)
	b := get("/install.sh?panel=evil';id;'&token=x", map[string]string{"Host": "evil.example", "X-Forwarded-Host": "evil"})
	if !bytes.Equal(a, b) || bytes.Contains(b, []byte("evil")) {
		t.Fatal("request input changed the script")
	}
}

const (
	goodPanel = "panel.example.com:7001"
	goodToken = "bjt_abcdefghijklmnopqrstabcdefghijklmnopqrst"
	goodFP    = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func TestCheckArgs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "install.sh")
	_ = os.WriteFile(path, render(t, Config{PanelURL: "https://berth.example.com"}), 0o644)
	run := func(sh string, args ...string) (string, error) {
		out, err := exec.Command(sh, append([]string{path}, args...)...).CombinedOutput()
		return string(out), err
	}
	for _, sh := range shells() {
		out, err := run(sh, "--panel", goodPanel, "--token="+goodToken, "--ca-sha256", goodFP, "--ingress", "--hostname", "node-1.lan", "--backend-ip", "10.0.0.2", "--check-args")
		if err != nil || !strings.Contains(out, "panel="+goodPanel+"\n") || !strings.Contains(out, "ingress=1\n") || !strings.Contains(out, "hostname=node-1.lan\n") || !strings.Contains(out, "gvisor=1\n") {
			t.Fatalf("%s: %v\n%s", sh, err, out)
		}
		if out, err := run(sh, "--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--no-gvisor", "--check-args"); err != nil || !strings.Contains(out, "gvisor=0\n") {
			t.Fatalf("%s --no-gvisor: %v\n%s", sh, err, out)
		}
		if out, err := run(sh, "--panel", "[fd7a::1]:7001", "--token", goodToken, "--ca-sha256", goodFP, "--check-args"); err != nil {
			t.Fatalf("%s: IPv6 panel rejected: %s", sh, out)
		}
		bad := [][]string{
			{"--panel", "x;id:1", "--token", goodToken, "--ca-sha256", goodFP},
			{"--panel", "$(id):1", "--token", goodToken, "--ca-sha256", goodFP},
			{"--panel", "--evil:1", "--token", goodToken, "--ca-sha256", goodFP},
			{"--panel", "host-without-port", "--token", goodToken, "--ca-sha256", goodFP},
			{"--panel", goodPanel, "--token", "abc' rm", "--ca-sha256", goodFP},
			{"--panel", goodPanel, "--token", "a\nb", "--ca-sha256", goodFP},
			{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", "zz"},
			{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--data-dir", "relative"},
			{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--data-dir", "/var/../etc"},
			{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--data-dir", "/x y"},
			{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--hostname", "a%n"},
			{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--backend-ip", "1.2.3.4;id"},
			{"--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--unknown"},
			{"--panel"},
			{"--token", goodToken, "--ca-sha256", goodFP},
		}
		for _, args := range bad {
			if out, err := run(sh, append(args, "--check-args")...); err == nil {
				t.Fatalf("%s accepted %q:\n%s", sh, args, out)
			}
		}
	}
}

// TestInstallFlow runs the whole script against the real handler with stub host commands
// (id, docker, systemctl, tailscale) and a stub agent binary; files land under a temp root.
func TestInstallFlow(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not installed")
	}
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		t.Skip("no /dev/net/tun")
	}
	dir := t.TempDir()
	root, stubs, bins := filepath.Join(dir, "root"), filepath.Join(dir, "stubs"), filepath.Join(dir, "bins")
	logf := filepath.Join(dir, "calls.log")
	for _, d := range []string{root, stubs, bins} {
		_ = os.MkdirAll(d, 0o755)
	}
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("id", `echo 0`)
	stub("docker", `echo "docker $*" >>"$CALLS"; case "$1" in container) exit 1;; esac; exit 0`)
	stub("systemctl", `echo "systemctl $*" >>"$CALLS"`)
	stub("tailscale", `echo "tailscale $*" >>"$CALLS"`)
	agent := []byte("#!/bin/sh\necho \"agent $* token=${BERTH_JOIN_TOKEN:-unset}\" >>\"$CALLS\"\n")
	for _, b := range binaries {
		_ = os.WriteFile(filepath.Join(bins, b), agent, 0o755)
	}

	var regAddr = "100.64.0.1:5000"
	var srvURL string
	mux := http.NewServeMux()
	var h *Handler
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL
	var err error
	h, err = New(Config{PanelURL: srvURL, BinDir: bins, Mesh: true, RegistryAddr: func() string { return regAddr }})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.Get(srvURL + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	sp := filepath.Join(dir, "install.sh")
	_ = os.WriteFile(sp, script, 0o644)

	run := func(args ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{sp}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+stubs+":"+os.Getenv("PATH"), "BERTH_INSTALL_ROOT="+root, "CALLS="+logf)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--ingress", "--hostname", "edge-1")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	calls, _ := os.ReadFile(logf)
	c := string(calls)
	dataDir := root + "/var/lib/berth/agent"
	for _, want := range []string{
		"agent enroll --panel " + goodPanel + " --ca-sha256 " + goodFP + " --data-dir " + dataDir + " --hostname edge-1 token=" + goodToken,
		"agent trust-registry --data-dir " + dataDir + " --server 100.64.0.1:5000 --certs-dir " + root + "/etc/docker/certs.d",
		"docker run -d --name berth-traefik --restart unless-stopped --network host --label berth.system=traefik -v " + dataDir + "/traefik/dynamic:" + dataDir + "/traefik/dynamic:ro " + DefaultTraefikImage,
		"--entrypoints.traefik.address=127.0.0.1:8082",
		"--metrics.prometheus.addrouterslabels=true",
		"systemctl daemon-reload", "systemctl enable berth-agent.service", "systemctl restart berth-agent.service",
		"systemctl enable berth-dataplane.service", "systemctl start berth-dataplane.service",
		// gVisor is on by default; the stub agent says Docker already has runsc.
		"agent setup-runtime --check --name runsc",
	} {
		if !strings.Contains(c, want) {
			t.Fatalf("missing call %q in:\n%s", want, c)
		}
	}
	if strings.Contains(c, "--token") {
		t.Fatalf("token passed in argv:\n%s", c)
	}
	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/berth-agent.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "ExecStart=/usr/local/bin/berth-agent run --panel "+goodPanel+" --data-dir "+dataDir+" --traefik-api http://127.0.0.1:8082 --traefik-metrics http://127.0.0.1:8083/metrics --edge 127.0.0.1:8090\n") {
		t.Fatalf("unit:\n%s", unit)
	}
	dp, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/berth-dataplane.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dp), "ExecStart=/usr/local/bin/berth-agent dataplane --data-dir "+dataDir+"\n") || !strings.Contains(string(dp), "Restart=always\n") ||
		strings.Contains(string(dp), "PartOf") || strings.Contains(string(dp), "BindsTo") || !strings.Contains(string(unit), "berth-dataplane.service") {
		t.Fatalf("dataplane unit:\n%s", dp)
	}
	if strings.Contains(c, "systemctl restart berth-dataplane") {
		t.Fatal("the installer restarts the dataplane (its connections would drop)")
	}
	if fi, err := os.Stat(filepath.Join(root, "usr/local/bin/berth-agent")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("agent binary: %v", err)
	}

	// --no-gvisor leaves Docker alone.
	_ = os.Remove(logf)
	_ = os.RemoveAll(filepath.Join(root, "var/lib/berth/agent"))
	if out, err := run("--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP, "--no-gvisor"); err != nil {
		t.Fatalf("install --no-gvisor: %v\n%s", err, out)
	}
	if calls, _ := os.ReadFile(logf); strings.Contains(string(calls), "setup-runtime") {
		t.Fatalf("--no-gvisor touched the runtime:\n%s", calls)
	}

	// --gvisor-only needs no join arguments: it downloads and checks the panel's agent and sets
	// up gVisor with it. Docker already has runsc here, so nothing is restarted.
	_ = os.Remove(logf)
	out, err = run("--gvisor-only")
	if err != nil || !strings.Contains(out, "gVisor is active") {
		t.Fatalf("--gvisor-only: %v\n%s", err, out)
	}
	calls, _ = os.ReadFile(logf)
	if !strings.Contains(string(calls), "agent setup-runtime --check --name runsc") ||
		strings.Contains(string(calls), "systemctl restart") || strings.Contains(string(calls), "enroll") {
		t.Fatalf("--gvisor-only calls:\n%s", calls)
	}

	// A swapped binary is refused even when the same origin serves a matching .sha256: the
	// checksum the script trusts is the one the panel baked into it.
	evil := []byte("#!/bin/sh\necho \"evil $*\" >>\"$CALLS\"\n")
	evilSum := sha256.Sum256(evil)
	var h3 *Handler
	h2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".sha256"):
			_, _ = io.WriteString(w, hex.EncodeToString(evilSum[:])+"  berth-agent\n")
		case strings.HasPrefix(r.URL.Path, "/downloads/"):
			_, _ = w.Write(evil)
		default:
			h3.ServeHTTP(w, r)
		}
	}))
	defer h2.Close()
	h3, _ = New(Config{PanelURL: h2.URL, BinDir: bins})
	s3, _ := h3.Script()
	_ = os.WriteFile(sp, s3, 0o644)
	if out, err := run("--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP); err == nil || !strings.Contains(out, "checksum mismatch") {
		t.Fatalf("tampered download accepted: %v\n%s", err, out)
	}
	if calls, _ := os.ReadFile(logf); strings.Contains(string(calls), "evil") {
		t.Fatal("the swapped binary ran")
	}

	// No binary for the architecture on the panel: refused before downloading anything.
	h4, _ := New(Config{PanelURL: srvURL})
	s4, _ := h4.Script()
	_ = os.WriteFile(sp, s4, 0o644)
	if out, err := run("--panel", goodPanel, "--token", goodToken, "--ca-sha256", goodFP); err == nil || !strings.Contains(out, "no berth-agent binary") {
		t.Fatalf("missing binary: %v\n%s", err, out)
	}
}

func TestDownloads(t *testing.T) {
	bins := t.TempDir()
	body := []byte("\x7fELF fake agent")
	builderBody := []byte("\x7fELF fake builder")
	_ = os.WriteFile(filepath.Join(bins, "berth-agent-linux-arm64"), body, 0o755)
	_ = os.WriteFile(filepath.Join(bins, "berth-builder-linux-arm64"), builderBody, 0o755)
	h, _ := New(Config{PanelURL: "https://x", BinDir: bins})
	get := func(p string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		return rec
	}
	if r := get("/downloads/berth-agent-linux-arm64"); r.Code != 200 || !bytes.Equal(r.Body.Bytes(), body) || r.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("binary: %d %q", r.Code, r.Body.String())
	}
	sum := sha256.Sum256(body)
	if r := get("/downloads/berth-agent-linux-arm64.sha256"); r.Body.String() != hex.EncodeToString(sum[:])+"  berth-agent-linux-arm64\n" {
		t.Fatalf("sha256: %q", r.Body.String())
	}
	if r := get("/downloads/berth-builder-linux-arm64"); r.Code != 200 || !bytes.Equal(r.Body.Bytes(), builderBody) || r.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("builder binary: %d %q", r.Code, r.Body.String())
	}
	bsum := sha256.Sum256(builderBody)
	if r := get("/downloads/berth-builder-linux-arm64.sha256"); r.Body.String() != hex.EncodeToString(bsum[:])+"  berth-builder-linux-arm64\n" {
		t.Fatalf("builder sha256: %q", r.Body.String())
	}
	if s, err := h.Script(); err != nil || !bytes.Contains(s, []byte("BUILDER_SHA256_ARM64='"+hex.EncodeToString(bsum[:])+"'")) {
		t.Fatalf("install.sh missing baked builder sha256: %v", err)
	}
	for _, p := range []string{"/downloads/berth-agent-linux-amd64", "/downloads/berth-builder-linux-amd64", "/downloads/../install.go", "/downloads/berth-panel", "/downloads/", "/other"} {
		if r := get(p); r.Code != 404 {
			t.Fatalf("%s: %d", p, r.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/install.sh", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
}

func TestInstallScriptReadsBerthJoinTokenEnv(t *testing.T) {
	s := render(t, Config{PanelURL: "https://panel.example.com"})
	sp := filepath.Join(t.TempDir(), "install.sh")
	if err := os.WriteFile(sp, s, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", sp, "--panel", "panel.example.com:7001", "--ca-sha256", "ab:cd:ef", "--check-args")
	cmd.Env = append(os.Environ(), "BERTH_JOIN_TOKEN=tok_cloud_init_123")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install.sh --check-args with BERTH_JOIN_TOKEN failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "token=tok_cloud_init_123\n") {
		t.Fatalf("expected BERTH_JOIN_TOKEN to populate TOKEN, got:\n%s", out)
	}
}
