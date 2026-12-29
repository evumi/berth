package build

import (
	"archive/tar"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	registrydocker "github.com/containerd/containerd/v2/core/remotes/docker"
	"github.com/moby/buildkit/util/resolver"
	resolverconfig "github.com/moby/buildkit/util/resolver/config"
	"github.com/moby/moby/client"
)

func TestBuildkitMirrorsPreserveAdminOrderAndPathWithoutCredentials(t *testing.T) {
	config, hash, err := buildkitMirrorConfig([]string{"https://mirror.example/", "https://harbor.example:443/proxy.docker.io/"}, nil)
	if err != nil || len(hash) != 64 {
		t.Fatal(err, hash)
	}
	var decoded struct {
		Registry map[string]struct {
			Mirrors []string `toml:"mirrors"`
		} `toml:"registry"`
	}
	if err := toml.Unmarshal(config, &decoded); err != nil {
		t.Fatal(err)
	}
	got := decoded.Registry["docker.io"].Mirrors
	if len(decoded.Registry) != 3 || len(got) != 2 || got[0] != "mirror.example" || got[1] != "harbor.example:443/proxy.docker.io" {
		t.Fatalf("wrong BuildKit mirror form: %s", config)
	}
	_, different, _ := buildkitMirrorConfig([]string{"https://another.example"}, nil)
	if hash == different {
		t.Fatal("config label did not change")
	}
	for _, bad := range []string{"http://mirror.example", "https://user:password-secret@mirror.example", "https://mirror.example?token=secret", "https://mirror.example/#secret", "https://mirror.example/%2e%2e/cache"} {
		_, _, err := buildkitMirrorConfig([]string{bad}, nil)
		if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), bad) {
			t.Fatalf("unsafe mirror or error leak: %v", err)
		}
	}
}

func TestBuildkitLocalhostMirrorsRemainHTTPS(t *testing.T) {
	config, _, err := buildkitMirrorConfig([]string{"https://localhost:5443", "https://127.0.0.1:5443/proxy/", "https://[::1]:5443", "https://mirror.example"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Registry map[string]resolverconfig.RegistryConfig `toml:"registry"`
	}
	if err := toml.Unmarshal(config, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"localhost:5443", "127.0.0.1:5443", "[::1]:5443", "mirror.example"} {
		if http := decoded.Registry[host].PlainHTTP; http == nil || *http {
			t.Fatalf("mirror %s must explicitly disable BuildKit's HTTP inference", host)
		}
	}
	hosts, err := resolver.NewRegistryConfig(decoded.Registry)("docker.io")
	if err != nil || len(hosts) != 5 {
		t.Fatalf("resolve configured mirrors: hosts=%v err=%v", hosts, err)
	}
	for _, host := range hosts {
		if host.Scheme != "https" {
			t.Fatalf("BuildKit downgraded %s to %s", host.Host, host.Scheme)
		}
	}
	if hosts[1].Path != "/v2/proxy" {
		t.Fatalf("mirror path lost: %q", hosts[1].Path)
	}
}

type buildRoundTripper func(*http.Request) (*http.Response, error)

func (f buildRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBuildkitMirrorConfigCopiedBeforeStartWithoutHostMount(t *testing.T) {
	config, hash, _ := buildkitMirrorConfig([]string{"https://mirror.example"}, []string{"https://ghcr.example"})
	var created, copied, started bool
	cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
		body := "{}"
		status := http.StatusOK
		switch {
		case strings.HasSuffix(r.URL.Path, "/volumes/create"):
			body = `{"Name":"state"}`
		case strings.HasSuffix(r.URL.Path, "/networks/create"):
			body = `{"Id":"network"}`
		case strings.Contains(r.URL.Path, "/networks/"):
			status = http.StatusNotFound
			body = `{"message":"not found"}`
		case strings.Contains(r.URL.Path, "/images/"):
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var request struct {
				Cmd        []string
				Labels     map[string]string
				HostConfig struct{ Mounts []struct{ Type string } }
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			if request.Labels[labelMirrors] != hash || !strings.Contains(strings.Join(request.Cmd, " "), "--config "+buildkitMirrorConfigPath) {
				t.Error("mirror config not recorded on container", request)
			}
			for _, mount := range request.HostConfig.Mounts {
				if mount.Type != "volume" {
					t.Error("host mount introduced")
				}
			}
			created = true
			body = `{"Id":"buildkit"}`
			status = http.StatusCreated
		case strings.HasSuffix(r.URL.Path, "/archive"):
			if !created || started || r.URL.Query().Get("path") != "/tmp" {
				t.Error("config copied at wrong time/location")
			}
			tr := tar.NewReader(r.Body)
			hdr, err := tr.Next()
			if err != nil {
				t.Error(err)
			} else if hdr.Name != "berth-buildkitd.toml" || hdr.Mode != 0644 {
				t.Error("wrong config archive", hdr)
			}
			got, _ := io.ReadAll(tr)
			if string(got) != string(config) {
				t.Error("wrong mirror config copied")
			}
			copied = true
		case strings.HasSuffix(r.URL.Path, "/start"):
			if !copied {
				t.Error("started without mirror config")
			}
			started = true
			status = http.StatusNoContent
		default:
			t.Errorf("unexpected Docker API %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := newDaemons(cli, &Config{NamePrefix: "berth-test-", BuildkitImage: DefaultBuildkitImage}, slog.Default())
	sp := m.spec(ModeStandard)
	sp.args = append(sp.args, "--config", buildkitMirrorConfigPath)
	if err := m.create(context.Background(), pool{org: "org"}, ModeStandard, sp, newLineWriter(NewRedactor(nil), nil), config, hash); err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Fatal("container never started")
	}
}

func TestBuildkitGHCRMirrorsAreExplicitAndRegistryScoped(t *testing.T) {
	config, hash, err := buildkitMirrorConfig([]string{"https://docker.example"}, configuredGHCRMirrors(" https://ghcr.example/cache/ , https://localhost:5443 "))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Registry map[string]resolverconfig.RegistryConfig `toml:"registry"`
	}
	if err := toml.Unmarshal(config, &decoded); err != nil {
		t.Fatal(err)
	}
	registryHosts := resolver.NewRegistryConfig(decoded.Registry)
	for _, tc := range []struct {
		registry string
		want     []string
	}{
		{"docker.io", []string{"docker.example", "registry-1.docker.io"}},
		{"ghcr.io", []string{"ghcr.example", "localhost:5443", "ghcr.io"}},
		{"private.example", []string{"private.example"}},
	} {
		hosts, err := registryHosts(tc.registry)
		if err != nil || len(hosts) != len(tc.want) {
			t.Fatalf("%s: hosts=%v err=%v", tc.registry, hosts, err)
		}
		for i, host := range hosts {
			if host.Host != tc.want[i] || host.Scheme != "https" {
				t.Fatalf("%s host %d: %+v", tc.registry, i, host)
			}
			if i < len(hosts)-1 && host.Capabilities != registrydocker.HostCapabilityPull|registrydocker.HostCapabilityResolve {
				t.Fatalf("mirror capabilities must explicitly match BuildKit's pull+resolve trust, got %v", host.Capabilities)
			}
		}
		if tc.registry == "ghcr.io" && hosts[0].Path != "/v2/cache" {
			t.Fatalf("GHCR path lost: %q", hosts[0].Path)
		}
	}
	_, withoutGHCR, err := buildkitMirrorConfig([]string{"https://docker.example"}, nil)
	if err != nil || hash == withoutGHCR {
		t.Fatal("enabling GHCR did not change daemon config hash", err)
	}
	_, changedGHCR, err := buildkitMirrorConfig([]string{"https://docker.example"}, []string{"https://other.example"})
	if err != nil || hash == changedGHCR {
		t.Fatal("changing GHCR did not change daemon config hash", err)
	}
}

func TestBuildkitMirrorRegistryHostOverlapPreservesBothMappings(t *testing.T) {
	config, _, err := buildkitMirrorConfig([]string{"https://ghcr.io/hub"}, []string{"https://docker.io/ghcr"})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Registry map[string]resolverconfig.RegistryConfig `toml:"registry"`
	}
	if err := toml.Unmarshal(config, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded.Registry["docker.io"].Mirrors; len(got) != 1 || got[0] != "ghcr.io/hub" {
		t.Fatalf("Docker Hub mapping overwritten: %s", config)
	}
	if got := decoded.Registry["ghcr.io"].Mirrors; len(got) != 1 || got[0] != "docker.io/ghcr" {
		t.Fatalf("GHCR mapping overwritten: %s", config)
	}
}

func TestBuildkitGHCRMirrorValidationDoesNotExposeConfiguration(t *testing.T) {
	for _, raw := range []string{
		"http://mirror.example", "https://user:secret@mirror.example", "https://mirror.example?token=secret",
		"https://mirror.example/#secret", "https://mirror.example/%2e%2e/cache", "https://mirror.example:0",
		"https://mirror.example:65536", "https://mirror.example:", "https://mirror.example,,https://second.example",
		strings.Repeat("https://mirror.example,", 33),
	} {
		_, _, err := buildkitMirrorConfig(nil, configuredGHCRMirrors(raw))
		if err == nil || !strings.Contains(err.Error(), buildkitGHCRMirrorsEnv) || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), raw) {
			t.Fatalf("invalid GHCR mirror accepted or disclosed: %v", err)
		}
	}
	config, hash, err := buildkitMirrorConfig(nil, configuredGHCRMirrors(" \t "))
	if err != nil || len(config) != 0 || hash != "" {
		t.Fatal("empty environment must preserve direct GHCR access", err)
	}
}

func TestBuildkitGHCRMirrorsReadOnlyAgentEnvironmentEvenWithoutDockerMirrors(t *testing.T) {
	t.Setenv(buildkitGHCRMirrorsEnv, "https://ghcr.example")
	cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/info") {
			t.Fatalf("unexpected Docker request %s", r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := newDaemons(cli, &Config{}, slog.Default())
	config, _, _, err := m.registryMirrors(context.Background())
	if err != nil || !strings.Contains(string(config), "ghcr.example") || strings.Contains(string(config), "docker.io") {
		t.Fatalf("GHCR configuration depends on Docker Hub mirrors: %s, %v", config, err)
	}
	t.Setenv(buildkitGHCRMirrorsEnv, "")
	config, _, _, err = m.registryMirrors(context.Background())
	if err != nil || len(config) != 0 {
		t.Fatal("unset node setting must restore official registries", err)
	}
}

func TestBuildkitGHCRConfigChangeRecreatesOnlyIdleDaemon(t *testing.T) {
	t.Setenv(buildkitGHCRMirrorsEnv, "https://ghcr.example")
	for _, active := range []int{0, 1} {
		t.Run(fmt.Sprintf("active=%d", active), func(t *testing.T) {
			removed, recreated := false, false
			cfg := &Config{NamePrefix: "berth-test-", BuildkitRootlessImage: DefaultBuildkitRootlessImage, StartTimeout: time.Nanosecond}
			cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, `{}`
				switch {
				case strings.HasSuffix(r.URL.Path, "/info"):
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/berth-test-org/json"):
					payload := map[string]any{"Config": map[string]any{"Labels": map[string]string{
						LabelBuildkit: "1", LabelOrg: "org", labelMode: string(ModeRootless), labelImage: cfg.BuildkitRootlessImage, labelLimits: "mem=0,cpu=0,pids=0", labelMirrors: "old-config", labelRuntime: (&daemons{cfg: cfg}).spec(ModeRootless).runtimeKey(),
					}}, "State": map[string]bool{"Running": true}}
					encoded, _ := json.Marshal(payload)
					body = string(encoded)
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/containers/berth-test-org"):
					removed = true
					status = http.StatusNoContent
				case strings.HasSuffix(r.URL.Path, "/volumes/create"):
					recreated = true
					status, body = http.StatusInternalServerError, `{"message":"test stops after recreate begins"}`
				case strings.HasSuffix(r.URL.Path, "/exec"):
					status, body = http.StatusInternalServerError, `{"message":"test has no BuildKit socket"}`
				default:
					t.Errorf("unexpected Docker request %s %s", r.Method, r.URL.Path)
					status = http.StatusInternalServerError
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			m := newDaemons(cli, cfg, slog.Default())
			m.orgs[pool{org: "org"}] = &daemon{active: active}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, err = m.ensureMode(ctx, pool{org: "org"}, ModeRootless, newLineWriter(NewRedactor(nil), nil))
			if err == nil {
				t.Fatal("fake must stop before connecting")
			}
			if want := active == 0; removed != want || recreated != want {
				t.Fatalf("active=%d removed=%v recreated=%v", active, removed, recreated)
			}
		})
	}
}

// Blacksmith runners (and LAN pull-through caches) give Docker an http:// mirror.
func TestBuildkitSkipsPlainHTTPDockerMirrors(t *testing.T) {
	t.Setenv(buildkitGHCRMirrorsEnv, "")
	info := `{"RegistryConfig":{"Mirrors":["http://192.168.127.1:5000/","https://mirror.example/"]}}`
	cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(info)), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := newDaemons(cli, &Config{}, slog.Default())
	config, _, skipped, err := m.registryMirrors(context.Background())
	if err != nil || skipped != 1 || strings.Contains(string(config), "192.168.127.1") || !strings.Contains(string(config), "mirror.example") {
		t.Fatalf("skipped=%d err=%v config=%s", skipped, err, config)
	}
	info = `{"RegistryConfig":{"Mirrors":["http://192.168.127.1:5000/"]}}`
	config, hash, skipped, err := m.registryMirrors(context.Background())
	if err != nil || skipped != 1 || len(config) != 0 || hash != "" {
		t.Fatalf("only an HTTP mirror must leave official registries: skipped=%d err=%v config=%s", skipped, err, config)
	}
	if kept, n := withoutPlainHTTP([]string{"https://user:secret@mirror.example"}); n != 0 || len(kept) != 1 {
		t.Fatal("non-HTTP entries must still reach validation")
	}
}

func testSelfSignedCAPEM(t *testing.T, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestBuildkitRegistryCAInjectedWithoutHostMount(t *testing.T) {
	ca1 := testSelfSignedCAPEM(t, "berth-ca-1")
	ca2 := testSelfSignedCAPEM(t, "berth-ca-2")

	cfg1, hash1, err := buildkitRegistryConfig(nil, nil, &registryCA{server: "https://Registry.Internal:5000/", caPEM: ca1})
	if err != nil || len(hash1) != 64 {
		t.Fatalf("buildkitRegistryConfig: err=%v hash=%q", err, hash1)
	}
	var decoded struct {
		Registry map[string]resolverconfig.RegistryConfig `toml:"registry"`
	}
	if err := toml.Unmarshal(cfg1, &decoded); err != nil {
		t.Fatal(err)
	}
	entry, ok := decoded.Registry["registry.internal:5000"]
	if !ok || entry.PlainHTTP == nil || *entry.PlainHTTP || len(entry.RootCAs) != 1 || entry.RootCAs[0] != buildkitRegistryCAPath {
		t.Fatalf("unexpected registry CA config: %+v\n%s", entry, cfg1)
	}
	_, hash2, err := buildkitRegistryConfig(nil, nil, &registryCA{server: "registry.internal:5000", caPEM: ca2})
	if err != nil || hash1 == hash2 {
		t.Fatalf("rotating CA must change config digest: h1=%q h2=%q err=%v", hash1, hash2, err)
	}
	if _, _, err := buildkitRegistryConfig(nil, nil, &registryCA{server: "registry.internal:5000", caPEM: []byte("not-a-cert")}); err == nil {
		t.Fatal("invalid CA PEM must be rejected")
	}

	var files map[string]string
	cli, err := client.New(client.WithHost("http://docker.test"), client.WithAPIVersion("1.56"), client.WithHTTPClient(&http.Client{Transport: buildRoundTripper(func(r *http.Request) (*http.Response, error) {
		body, status := "{}", http.StatusOK
		switch {
		case strings.HasSuffix(r.URL.Path, "/volumes/create"):
			body = `{"Name":"state"}`
		case strings.HasSuffix(r.URL.Path, "/networks/create"):
			body = `{"Id":"network"}`
		case strings.Contains(r.URL.Path, "/networks/"):
			status, body = http.StatusNotFound, `{"message":"not found"}`
		case strings.Contains(r.URL.Path, "/images/"):
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			var req struct {
				Cmd        []string
				Labels     map[string]string
				HostConfig struct{ Mounts []struct{ Type string } }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.Labels[labelMirrors] != hash1 || !strings.Contains(strings.Join(req.Cmd, " "), "--config "+buildkitMirrorConfigPath) {
				t.Errorf("CA config hash/flag missing: %+v", req)
			}
			for _, mnt := range req.HostConfig.Mounts {
				if mnt.Type != "volume" {
					t.Errorf("host mount introduced: %+v", mnt)
				}
			}
			body, status = `{"Id":"buildkit"}`, http.StatusCreated
		case strings.HasSuffix(r.URL.Path, "/archive"):
			files = map[string]string{}
			tr := tar.NewReader(r.Body)
			for {
				hdr, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Error(err)
					break
				}
				raw, _ := io.ReadAll(tr)
				files[hdr.Name] = string(raw)
			}
		case strings.HasSuffix(r.URL.Path, "/start"):
			status = http.StatusNoContent
		default:
			t.Errorf("unexpected Docker API %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	m := newDaemons(cli, &Config{NamePrefix: "berth-test-", BuildkitImage: DefaultBuildkitImage}, slog.Default())
	sp := m.spec(ModeStandard)
	sp.args = append(sp.args, "--config", buildkitMirrorConfigPath)
	if err := m.createWithCA(context.Background(), pool{org: "org"}, ModeStandard, sp, newLineWriter(NewRedactor(nil), nil), cfg1, ca1, hash1); err != nil {
		t.Fatal(err)
	}
	if files["berth-buildkitd.toml"] != string(cfg1) || files["berth-registry-ca.crt"] != string(ca1) {
		t.Fatalf("copied files mismatch: got keys=%v", files)
	}
}
