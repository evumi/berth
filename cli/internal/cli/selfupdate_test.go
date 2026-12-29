package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	minisign "github.com/jedisct1/go-minisign"
)

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		tag, cur string
		want     bool
	}{
		{"v0.0.41", "v0.0.40", true},
		{"v0.1.0", "v0.0.99", true},
		{"v0.0.40", "v0.0.40", false},
		{"v0.0.39", "v0.0.40", false},
		{"v0.0.40", "v0.0.40-rc.1", true},
		{"v0.0.40-rc.1", "v0.0.40", false},
		{"v0.0.1", "dev", true},
		{"latest", "dev", false},
	}
	for _, c := range cases {
		if got := newerVersion(c.tag, c.cur); got != c.want {
			t.Errorf("newerVersion(%s, %s) = %v", c.tag, c.cur, got)
		}
	}
}

func TestSelfUpdate(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var sk minisign.PrivateKey
	sk.SignatureAlgorithm = [2]byte{'E', 'd'}
	_, _ = rand.Read(sk.KeyId[:])
	copy(sk.SecretKey[:], priv)
	key := base64.StdEncoding.EncodeToString(append(append([]byte("Ed"), sk.KeyId[:]...), pub...))

	name := "berth-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := []byte("new binary")
	sum := sha256.Sum256(bin)

	cases := []struct {
		name    string
		sums    string
		sign    bool
		comment string
		bin     []byte
		version string
		wantErr string
		updated bool
	}{
		{"installs", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, "berth v0.0.2 SHA256SUMS", bin, "v0.0.1", "", true},
		{"up to date", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, "berth v0.0.2 SHA256SUMS", bin, "v0.0.2", "", false},
		{"replayed older release", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, "berth v0.0.1 SHA256SUMS", bin, "v0.0.1", "advertised version", false},
		{"unsigned sums", hex.EncodeToString(sum[:]) + "  " + name + "\n", false, "", bin, "v0.0.1", "signature", false},
		{"tampered binary", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, "berth v0.0.2 SHA256SUMS", []byte("evil"), "v0.0.1", "checksum", false},
		{"not listed", hex.EncodeToString(sum[:]) + "  berth-plan9-mips\n", true, "berth v0.0.2 SHA256SUMS", bin, "v0.0.1", "does not list", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sig := "untrusted comment: x\nnot a signature\n"
			if c.sign {
				s, err := sk.Sign([]byte(c.sums), minisign.SignOptions{Hashed: true, TrustedComment: c.comment})
				if err != nil {
					t.Fatal(err)
				}
				sig = string(s.Encode())
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Error("public download leaked credentials")
				}
				switch r.URL.Path {
				case "/latest.json":
					fmt.Fprintf(w, `{"schema":1,"tag_name":"v0.0.2","assets":[{"name":"SHA256SUMS","size":%d},{"name":"SHA256SUMS.minisig","size":%d},{"name":%q,"size":%d}]}`, len(c.sums), len(sig), name, len(c.bin))
				case "/v0.0.2/SHA256SUMS":
					io.WriteString(w, c.sums)
				case "/v0.0.2/SHA256SUMS.minisig":
					io.WriteString(w, sig)
				case "/v0.0.2/" + name:
					w.Write(c.bin)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			exe := filepath.Join(t.TempDir(), "berth")
			if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			oldTransport, oldKey, oldExe := updateTransport, releasePublicKey, executablePath
			updateTransport, releasePublicKey, executablePath = server.Client().Transport, key, func() (string, error) { return exe, nil }
			t.Cleanup(func() { updateTransport, releasePublicKey, executablePath = oldTransport, oldKey, oldExe })
			t.Setenv("BERTH_UPDATE_RELEASE_URL", server.URL)
			t.Setenv("GITHUB_TOKEN", "must-not-be-sent")
			t.Setenv("GH_TOKEN", "")

			var out bytes.Buffer
			err := Run(context.Background(), []string{"self-update"}, &out, io.Discard, c.version)
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err %v, want %q", err, c.wantErr)
			}
			b, _ := os.ReadFile(exe)
			if updated := string(b) == string(bin); updated != c.updated {
				t.Errorf("exe now %q", b)
			}
			if entries, _ := os.ReadDir(filepath.Dir(exe)); len(entries) != 1 {
				t.Errorf("left temp files: %v", entries)
			}
		})
	}
}

func TestSelfUpdateCheckAndSize(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("public download leaked credentials")
		}
		switch r.URL.Path {
		case "/v0.0.1/release.json":
			io.WriteString(w, `{"schema":1,"tag_name":"v0.0.1","assets":[]}`)
		case "/latest.json":
			io.WriteString(w, `{"schema":1,"tag_name":"v0.0.41","assets":[{"id":1,"name":"SHA256SUMS","size":999999999}]}`)
		default:
			t.Errorf("downloaded %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	old := updateTransport
	updateTransport = server.Client().Transport
	t.Cleanup(func() { updateTransport = old })
	t.Setenv("BERTH_UPDATE_RELEASE_URL", server.URL)
	t.Setenv("GITHUB_TOKEN", "must-not-be-sent")
	t.Setenv("GH_TOKEN", "")
	var out bytes.Buffer
	if err := Run(context.Background(), []string{"self-update", "--check", "--version", "v0.0.1"}, &out, io.Discard, "v0.0.40"); err != nil || !strings.Contains(out.String(), "up to date") {
		t.Errorf("%q %v", out.String(), err)
	}
	if err := Run(context.Background(), []string{"self-update"}, io.Discard, io.Discard, "v0.0.40"); err == nil || !strings.Contains(err.Error(), "larger than expected") {
		t.Errorf("err %v", err)
	}
	if err := Run(context.Background(), []string{"self-update", "--version", "nope"}, io.Discard, io.Discard, "v0.0.40"); err == nil {
		t.Error("bad --version accepted")
	}
	// The panel updater keeps its own group.
	if len(getRegistry().byNoun["update"]) == 0 {
		t.Error("the panel updater group is gone")
	}
}

func TestHomebrewSelfUpdateUsesPackageManager(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/latest.json" {
			t.Error("download attempted for Homebrew installation")
		}
		io.WriteString(w, `{"schema":1,"tag_name":"v0.0.2","assets":[]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "bin", "berth")
	os.MkdirAll(filepath.Dir(exe), 0755)
	os.WriteFile(exe, []byte("brew-managed"), 0755)
	os.WriteFile(filepath.Join(dir, "INSTALL_RECEIPT.json"), []byte("{}"), 0644)
	oldTransport, oldExe := updateTransport, executablePath
	updateTransport, executablePath = server.Client().Transport, func() (string, error) { return exe, nil }
	t.Cleanup(func() { updateTransport, executablePath = oldTransport, oldExe })
	t.Setenv("BERTH_UPDATE_RELEASE_URL", server.URL)
	err := Run(context.Background(), []string{"self-update"}, io.Discard, io.Discard, "v0.0.1")
	if err == nil || !strings.Contains(err.Error(), "brew upgrade evumi/berth/cli") {
		t.Fatalf("%v", err)
	}
	b, _ := os.ReadFile(exe)
	if string(b) != "brew-managed" {
		t.Fatal("Homebrew file replaced")
	}
	if err := Run(context.Background(), []string{"self-update", "--check"}, io.Discard, io.Discard, "v0.0.1"); err != nil {
		t.Fatal(err)
	}
}
