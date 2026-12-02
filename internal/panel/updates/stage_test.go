package updates

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifySignature(t *testing.T) {
	k := newTestKey(t)
	data := []byte("abc  file\n")
	sig := k.sign(t, data)
	if err := VerifySignature(k.pub, data, sig); err != nil {
		t.Fatalf("good: %v", err)
	}
	if err := VerifySignature(k.pub, []byte("abd  file\n"), sig); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered data: %v", err)
	}
	other := newTestKey(t)
	if err := VerifySignature(other.pub, data, sig); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("other key: %v", err)
	}
	if err := VerifySignature(k.pub, data, []byte("garbage")); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("garbage: %v", err)
	}
	if err := CheckPublicKey(ReleasePublicKey); err != nil {
		t.Fatalf("embedded release key: %v", err)
	}
}

func TestParseSums(t *testing.T) {
	s, err := ParseSums([]byte(strings.Repeat("a", 64) + "  berth-panel-linux-amd64\n" + strings.Repeat("b", 64) + " *x.tar.gz\n"))
	if err != nil || s["berth-panel-linux-amd64"] != strings.Repeat("a", 64) || s["x.tar.gz"] == "" {
		t.Fatalf("%v %v", s, err)
	}
	for _, bad := range []string{"", "zz  file\n", strings.Repeat("a", 64) + "  ../etc/passwd\n"} {
		if _, err := ParseSums([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

type stageCase struct {
	name    string
	mutate  func(r *fakeRelease, k testKey)
	allow   bool
	version string
	wantErr string
}

func TestStage(t *testing.T) {
	k := newTestKey(t)
	panelBin := []byte("panel v0.0.2")
	for _, tc := range []stageCase{
		{name: "signed"},
		{name: "unsigned refused", mutate: func(r *fakeRelease, _ testKey) { delete(r.assets, SigAsset) }, wantErr: "not signed"},
		{name: "unsigned allowed", mutate: func(r *fakeRelease, _ testKey) { delete(r.assets, SigAsset) }, allow: true},
		{name: "bad signature", mutate: func(r *fakeRelease, _ testKey) {
			r.assets[SigAsset] = newTestKey(t).sign(t, r.assets[SumsAsset])
		}, allow: true, wantErr: "signature"},
		{name: "tampered tarball", mutate: func(r *fakeRelease, _ testKey) {
			b := r.assets[TarballName("v0.0.2", "amd64")]
			b = append([]byte(nil), b...)
			b[len(b)-1] ^= 1
			r.assets[TarballName("v0.0.2", "amd64")] = b
		}, wantErr: "checksum"},
		{name: "sums swapped without re-signing", mutate: func(r *fakeRelease, _ testKey) {
			r.assets[SumsAsset] = append([]byte(nil), bytes.ReplaceAll(r.assets[SumsAsset], []byte("a"), []byte("b"))...)
		}, wantErr: "signature"},
		{name: "builder differs from the manifest", mutate: func(r *fakeRelease, k testKey) {
			var out []string
			for _, l := range strings.Split(strings.TrimSpace(string(r.assets[SumsAsset])), "\n") {
				if strings.HasSuffix(l, " berth-builder-linux-arm64") {
					l = strings.Repeat("b", 64) + "  berth-builder-linux-arm64"
				}
				out = append(out, l)
			}
			r.assets[SumsAsset] = []byte(strings.Join(out, "\n") + "\n")
			r.assets[SigAsset] = k.signRelease(t, "v0.0.2", r.assets[SumsAsset])
		}, wantErr: "checksum mismatch for berth-builder-linux-arm64"},
		{name: "plugin differs from the manifest", mutate: func(r *fakeRelease, k testKey) {
			// The signed SHA256SUMS lists another digest for the arm64 plugin than the archive holds.
			var out []string
			for _, l := range strings.Split(strings.TrimSpace(string(r.assets[SumsAsset])), "\n") {
				if strings.HasSuffix(l, " berth-waf-linux-arm64") {
					l = strings.Repeat("a", 64) + "  berth-waf-linux-arm64"
				}
				out = append(out, l)
			}
			r.assets[SumsAsset] = []byte(strings.Join(out, "\n") + "\n")
			r.assets[SigAsset] = k.signRelease(t, "v0.0.2", r.assets[SumsAsset])
		}, wantErr: "checksum mismatch for berth-waf-linux-arm64"},
		{name: "wrong version", version: "v0.0.9", wantErr: "reports version"},
		{name: "missing asset", mutate: func(r *fakeRelease, _ testKey) { delete(r.assets, TarballName("v0.0.2", "amd64")) }, wantErr: "being published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFakeReleases(t)
			rel := buildRelease(t, "v0.0.2", &k, panelBin)
			if tc.mutate != nil {
				tc.mutate(&rel, k)
			}
			f.releases["v0.0.2"] = rel
			c := testClient(f)
			r, err := c.Release(ctx, "v0.0.2")
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			v := tc.version
			if v == "" {
				v = "v0.0.2"
			}
			st, err := stage(ctx, c, stageOptions{Release: r, Arch: "amd64", DataDir: dir, PublicKey: k.pub,
				AllowUnsigned: tc.allow, Step: func(string) {},
				Version: func(_ context.Context, bin string) (string, error) {
					if b, _ := os.ReadFile(bin); !bytes.Equal(b, panelBin) {
						return "", errors.New("not the panel")
					}
					return v, nil
				}})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(st.Panel); !bytes.Equal(b, panelBin) {
				t.Fatal("panel binary")
			}
			if b, _ := os.ReadFile(st.Agents["arm64"]); string(b) != "agent v0.0.2 arm64" {
				t.Fatalf("agent %q", b)
			}
			if b, _ := os.ReadFile(st.Builders["arm64"]); string(b) != "builder v0.0.2 arm64" {
				t.Fatalf("builder %q", b)
			}
			if b, _ := os.ReadFile(st.Plugins["arm64"]); string(b) != "waf v0.0.2 arm64" {
				t.Fatalf("bundled plugin %q", b)
			}
			if st.Signed != !tc.allow {
				t.Fatalf("signed = %v", st.Signed)
			}
			if _, err := os.Stat(filepath.Join(dir, "updates", "v0.0.2", TarballName("v0.0.2", "amd64"))); !os.IsNotExist(err) {
				t.Fatal("the downloaded archive should be removed after extraction")
			}
		})
	}
}

func TestInstallBundledPlugins(t *testing.T) {
	data, stagedDir := t.TempDir(), t.TempDir()
	src := filepath.Join(stagedDir, "berth-waf-linux-amd64")
	if err := os.WriteFile(src, []byte("waf"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, old := range []string{"v0.0.1", "v0.0.2", "v0.0.3"} {
		if err := os.MkdirAll(BundledPluginDir(data, old), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := &Manager{cfg: Config{DataDir: data, Version: "v0.0.2", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}}
	m.installBundledPlugins(&Staged{Tag: "v0.0.4", Plugins: map[string]string{"amd64": src}})
	if b, _ := os.ReadFile(filepath.Join(BundledPluginDir(data, "v0.0.4"), PluginBinary("amd64"))); string(b) != "waf" {
		t.Fatalf("installed %q", b)
	}
	// The running version stays for a rollback; older ones go.
	for v, keep := range map[string]bool{"v0.0.1": false, "v0.0.2": true, "v0.0.3": false, "v0.0.4": true} {
		if _, err := os.Stat(BundledPluginDir(data, v)); (err == nil) != keep {
			t.Errorf("%s kept = %v, want %v", v, err == nil, keep)
		}
	}
	// An archive without plugins changes nothing.
	m.installBundledPlugins(&Staged{Tag: "v0.0.5"})
	if _, err := os.Stat(BundledPluginDir(data, "v0.0.4")); err != nil {
		t.Fatal(err)
	}
}
