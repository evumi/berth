package panelmove

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBundleCarriesConfigurationAndKeyFilesSealed(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	keyFile := filepath.Join(dir, "etc", "dr.key")
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("key-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	inData := filepath.Join(dataDir, "master.key")
	_ = os.WriteFile(inData, []byte("never in the bundle"), 0o600)
	rt := &Runtime{Version: "v1", Arch: "amd64", Exe: "/opt/berth/berth-panel", User: "berth", DataDir: dataDir,
		Args:    []string{"--data-dir", dataDir, "--dr-key-file=" + keyFile, "--http", "127.0.0.1:7000"},
		Environ: []string{"PATH=/usr/bin", "HOME=/root", "BERTH_DR_S3_SECRET=s3-secret", "BERTH_STANDBY=1", "BERTH_PANEL_ARGS=--x", "BERTH_GITHUB_KEY=" + inData}}
	b, err := rt.bundle(&sidecar{TargetMeshIP: "100.64.0.9", TargetPublicIP: "203.0.113.9", GRPCEndpoint: "100.64.0.9:7001"})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Files) != 1 || b.Files[0].Path != keyFile || string(b.Files[0].Data) != "key-bytes" || b.Files[0].Mode != 0o600 {
		t.Fatalf("files %+v", b.Files)
	}
	// The service's own settings only: nothing of the unit's environment, no standby flag.
	if len(b.Env) != 2 || b.Env["BERTH_DR_S3_SECRET"] != "s3-secret" || b.Env["BERTH_GITHUB_KEY"] != inData {
		t.Fatalf("env %v", b.Env)
	}
	key := TokenKey("a-move-token")
	sealed, err := sealBundle(b, key)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), "s3-secret") || strings.Contains(string(sealed), "key-bytes") {
		t.Fatal("the configuration travels in the clear")
	}
	got, err := OpenBundle(sealed, key)
	if err != nil || got.Env["BERTH_DR_S3_SECRET"] != "s3-secret" || got.GRPCEndpoint != "100.64.0.9:7001" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := OpenBundle(sealed, TokenKey("another-token")); err == nil {
		t.Fatal("opened with another move's token")
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := OpenBundle(sealed, key); err == nil {
		t.Fatal("a tampered bundle opened")
	}
	if _, err := OpenBundle([]byte("x"), key); err == nil {
		t.Fatal("a truncated bundle opened")
	}
}

func TestBundleCarriesAgentAndBuilderBinaries(t *testing.T) {
	binDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(binDir, "berth-agent-linux-amd64"), []byte("agent-amd64"), 0o755)
	_ = os.WriteFile(filepath.Join(binDir, "berth-builder-linux-amd64"), []byte("builder-amd64"), 0o755)
	_ = os.WriteFile(filepath.Join(binDir, "berth-builder-linux-amd64.prev"), []byte("ignored"), 0o755)
	_ = os.WriteFile(filepath.Join(binDir, "unrelated"), []byte("ignored"), 0o644)
	rt := &Runtime{Version: "v1", Arch: "amd64", Exe: "/opt/berth/berth-panel", User: "berth", DataDir: t.TempDir(), AgentBinDir: binDir}
	b, err := rt.bundle(&sidecar{})
	if err != nil {
		t.Fatal(err)
	}
	if len(b.AgentBinaries) != 2 || b.AgentBinaries["berth-agent-linux-amd64"] == "" || b.AgentBinaries["berth-builder-linux-amd64"] == "" {
		t.Fatalf("AgentBinaries = %v, want agent + builder only", b.AgentBinaries)
	}
}

func TestOpenBundleRejectsInvalidAgentBinaryName(t *testing.T) {
	for _, good := range []string{"berth-agent-linux-amd64", "berth-agent-linux-arm64", "berth-builder-linux-amd64", "berth-builder-linux-arm64"} {
		if !ValidAgentBinaryName(good) {
			t.Errorf("ValidAgentBinaryName(%q) = false, want true", good)
		}
	}
	for _, bad := range []string{"../evil", "berth-agent-linux-amd64.prev", "berth-panel", "berth-agent-linux-386", ""} {
		if ValidAgentBinaryName(bad) {
			t.Errorf("ValidAgentBinaryName(%q) = true, want false", bad)
		}
	}
	key := TokenKey("tok")
	sealed, err := sealBundle(&Bundle{
		Version:       "v1",
		AgentBinaries: map[string]string{"../evil": "deadbeef"},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBundle(sealed, key); err == nil {
		t.Fatal("OpenBundle accepted path-traversal key in AgentBinaries")
	}
}

// The target runs the old panel's arguments with its own data directory and addresses.
func TestTargetArgs(t *testing.T) {
	b := &Bundle{DataDir: "/var/lib/berth/panel", TargetMeshIP: "100.64.0.9", TargetPublicIP: "203.0.113.9", GRPCEndpoint: "100.64.0.9:7001",
		Args: []string{"--data-dir", "/var/lib/berth/panel", "--http=127.0.0.1:7000", "--grpc", "0.0.0.0:7001", "--advertise-grpc", "198.51.100.1:7001",
			"--public-ip", "198.51.100.1", "--agent-binaries", "/var/lib/berth/panel/agent-binaries", "--panel-url", "https://panel.example.com"}}
	got, err := b.TargetArgs("/var/lib/berth/panel-standby")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--data-dir", "/var/lib/berth/panel-standby", "--http=100.64.0.9:7000", "--grpc", "0.0.0.0:7001", "--advertise-grpc", "100.64.0.9:7001",
		"--public-ip", "203.0.113.9", "--agent-binaries", "/var/lib/berth/panel-standby/agent-binaries", "--panel-url", "https://panel.example.com"}
	if !slices.Equal(got, want) {
		t.Fatalf("\n got %v\nwant %v", got, want)
	}
	if !slices.Equal(b.Args[:2], []string{"--data-dir", "/var/lib/berth/panel"}) {
		t.Fatal("TargetArgs changed the bundle")
	}
	// A panel that already listened beyond loopback keeps its address; flags that were absent
	// are added only when the target needs them.
	b2 := &Bundle{DataDir: "/d", TargetMeshIP: "100.64.0.9", GRPCEndpoint: "100.64.0.9:7001", Args: []string{"--http", "0.0.0.0:7000"}}
	got, _ = b2.TargetArgs("/d")
	if !slices.Equal(got, []string{"--http", "0.0.0.0:7000", "--data-dir", "/d", "--advertise-grpc", "100.64.0.9:7001"}) {
		t.Fatalf("%v", got)
	}
	// The default listener is loopback: the new panel must be reachable over the mesh.
	b3 := &Bundle{DataDir: "/d", TargetMeshIP: "100.64.0.9", Args: []string{}}
	got, _ = b3.TargetArgs("/d")
	if v, ok := flagValue(got, "http"); !ok || v != "100.64.0.9:7000" {
		t.Fatalf("%v", got)
	}
	// An argument the environment file cannot hold is refused, not mangled.
	if _, err := (&Bundle{DataDir: "/d", Args: []string{"--acme-email", "a b@example.com"}}).TargetArgs("/d"); err == nil {
		t.Fatal("an argument with a space was accepted")
	}
}

// Only the wildcard survives the move: any address the old panel names is its own machine's.
func TestTargetArgsRewriteHTTPToTheTargetsAddress(t *testing.T) {
	for _, tc := range []struct{ name, http, want string }{
		{"loopback", "127.0.0.1:7000", "10.77.0.4:7000"},
		{"v4 wildcard", "0.0.0.0:7000", "0.0.0.0:7000"},
		{"v6 wildcard", "[::]:7000", "[::]:7000"},
		{"source private ip", "10.77.0.3:7000", "10.77.0.4:7000"},
		{"an address that is neither", "192.0.2.50:7100", "10.77.0.4:7100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &Bundle{DataDir: "/d", TargetMeshIP: "10.77.0.4", Args: []string{"--http", tc.http}}
			got, err := b.TargetArgs("/d")
			if err != nil {
				t.Fatal(err)
			}
			if v, _ := flagValue(got, "http"); v != tc.want {
				t.Fatalf("--http = %q, want %q", v, tc.want)
			}
		})
	}
}
