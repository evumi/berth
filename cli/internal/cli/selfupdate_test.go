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
		bin     []byte
		version string
		wantErr string
		updated bool
	}{
		{"installs", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, bin, "v0.0.1", "", true},
		{"up to date", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, bin, "v0.0.2", "", false},
		{"unsigned sums", hex.EncodeToString(sum[:]) + "  " + name + "\n", false, bin, "v0.0.1", "signature", false},
		{"tampered binary", hex.EncodeToString(sum[:]) + "  " + name + "\n", true, []byte("evil"), "v0.0.1", "checksum", false},
		{"not listed", hex.EncodeToString(sum[:]) + "  berth-plan9-mips\n", true, bin, "v0.0.1", "does not list", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sig := "untrusted comment: x\nnot a signature\n"
			if c.sign {
				s, err := sk.Sign([]byte(c.sums), minisign.SignOptions{Hashed: true, TrustedComment: "berth test"})
				if err != nil {
					t.Fatal(err)
				}
				sig = string(s.Encode())
			}
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/evumi/berth/releases/latest":
					fmt.Fprintf(w, `{"tag_name":"v0.0.2","assets":[{"id":1,"name":"SHA256SUMS"},{"id":2,"name":"SHA256SUMS.minisig"},{"id":3,"name":%q}]}`, name)
				case "/repos/evumi/berth/releases/assets/1":
					io.WriteString(w, c.sums)
				case "/repos/evumi/berth/releases/assets/2":
					io.WriteString(w, sig)
				case "/repos/evumi/berth/releases/assets/3":
					w.Write(c.bin)
				default:
					http.NotFound(w, r)
				}
			})
			exe := filepath.Join(t.TempDir(), "berth")
			if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			oldAPI, oldKey, oldExe := githubAPI, releasePublicKey, executablePath
			githubAPI, releasePublicKey, executablePath = server.URL, key, func() (string, error) { return exe, nil }
			t.Cleanup(func() { githubAPI, releasePublicKey, executablePath = oldAPI, oldKey, oldExe })
			t.Setenv("GITHUB_TOKEN", "")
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
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/evumi/berth/releases/tags/v0.0.1":
			io.WriteString(w, `{"tag_name":"v0.0.1","assets":[]}`)
		case "/repos/evumi/berth/releases/latest":
			io.WriteString(w, `{"tag_name":"v0.0.41","assets":[{"id":1,"name":"SHA256SUMS","size":999999999}]}`)
		default:
			t.Errorf("downloaded %s", r.URL.Path)
		}
	})
	old := githubAPI
	githubAPI = server.URL
	t.Cleanup(func() { githubAPI = old })
	t.Setenv("GITHUB_TOKEN", "")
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
	if len(reg.byNoun["update"]) == 0 {
		t.Error("the panel updater group is gone")
	}
}
