package registry

import (
	"archive/tar"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"

	"github.com/evumi/berth/internal/panel/agentsrv"
)

// aeadSealer is a stand-in for the master-key box.
type aeadSealer struct{ a cipher.AEAD }

func newSealer(t *testing.T) *aeadSealer {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	b, _ := aes.NewCipher(key)
	a, _ := cipher.NewGCM(b)
	return &aeadSealer{a: a}
}

func (s *aeadSealer) Seal(p []byte) ([]byte, []byte, error) {
	n := make([]byte, s.a.NonceSize())
	_, _ = rand.Read(n)
	return s.a.Seal(nil, n, p, []byte("registry")), n, nil
}

func (s *aeadSealer) Open(c, n []byte) ([]byte, error) {
	return s.a.Open(nil, n, c, []byte("registry"))
}

func testCA(t *testing.T) *agentsrv.CA {
	ca, err := agentsrv.LoadOrCreateCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func TestCredentialsSealedAndStable(t *testing.T) {
	dir := t.TempDir()
	seal := newSealer(t)
	ca := testCA(t)
	r1, err := New(Config{DataDir: dir, Addr: "100.64.0.1:5000"}, seal, ca.IssueServerCert)
	if err != nil {
		t.Fatal(err)
	}
	pw := r1.Auth().GetPassword()
	if len(pw) < 40 || r1.Auth().GetUsername() != Username || r1.Auth().GetServer() != "100.64.0.1:5000" {
		t.Fatalf("auth = %+v", r1.Auth())
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "credentials.json"))
	if bytes.Contains(raw, []byte(pw)) {
		t.Fatal("password stored in plain text")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "credentials.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	r2, err := New(Config{DataDir: dir, Addr: "100.64.0.1:5000"}, seal, ca.IssueServerCert)
	if err != nil || r2.Auth().GetPassword() != pw {
		t.Fatalf("reload: %v", err)
	}
	if _, err := New(Config{DataDir: dir}, newSealer(t), ca.IssueServerCert); err == nil {
		t.Fatal("opened with another master key")
	}
	for _, bad := range []string{"registry.local:5000", "100.64.0.1", "100.64.0.1:0", "100.64.0.1:99999"} {
		if _, err := New(Config{DataDir: t.TempDir(), Addr: bad}, seal, ca.IssueServerCert); err == nil {
			t.Fatalf("address %q accepted", bad)
		}
	}
}

func TestImageNamespace(t *testing.T) {
	host := ""
	r, err := New(Config{DataDir: t.TempDir(), HostFunc: func() string { return host }}, newSealer(t), testCA(t).IssueServerCert)
	if err != nil {
		t.Fatal(err)
	}
	if r.ImageRef("org_a", "svc_b", "dep_c") != "" || r.Owns("x") || r.Addr() != "" {
		t.Fatal("ready without an address")
	}
	host = "100.64.0.1"
	if got := r.ImageRef("org_A1", "svc_b2", "dep_C3"); got != "100.64.0.1:5000/org_a1/svc_b2:dep_c3" {
		t.Fatalf("ref = %q", got)
	}
	for _, ids := range [][3]string{{"../x", "s", "d"}, {"o", "s/../t", "d"}, {"o", "s", "d:latest"}, {"", "s", "d"}, {"o", "s", "-d"}} {
		if ref := r.ImageRef(ids[0], ids[1], ids[2]); ref != "" {
			t.Fatalf("%v -> %q", ids, ref)
		}
	}
	if !r.Owns("100.64.0.1:5000/org_a/svc:dep") || r.Owns("100.64.0.1:50001/x/y:z") || r.Owns("docker.io/library/nginx") {
		t.Fatal("Owns")
	}
	var nilReg *Registry
	if nilReg.Addr() != "" || nilReg.Auth() != nil || nilReg.Owns("x") {
		t.Fatal("nil registry")
	}
}

func TestContainerSpecAndMaterial(t *testing.T) {
	dir := t.TempDir()
	ca := testCA(t)
	host := "100.64.0.1"
	r, err := New(Config{DataDir: dir, Addr: ":5000", HostFunc: func() string { return host }, Labels: map[string]string{"berth.test": "1"}}, newSealer(t), ca.IssueServerCert)
	if err != nil {
		t.Fatal(err)
	}
	m, err := r.material(r.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if !htpasswdMatches(m.htpasswd, r.password) || !strings.HasPrefix(string(m.htpasswd), "berth:$2") {
		t.Fatalf("htpasswd %q", m.htpasswd)
	}
	pair, err := tls.X509KeyPair(m.certPEM, m.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert())
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool}); err != nil || leaf.VerifyHostname(host) != nil {
		t.Fatalf("cert: %v %v", err, leaf.VerifyHostname(host))
	}
	// Stable while nothing changes, new spec when the address changes.
	m2, _ := r.material(r.Addr())
	if m2.spec != m.spec {
		t.Fatal("spec changed without a change")
	}
	host = "100.64.0.9"
	m3, _ := r.material(r.Addr())
	if m3.spec == m.spec || certValidFor(m3.certPEM, m3.keyPEM, "100.64.0.1", time.Now()) {
		t.Fatal("certificate not reissued for the new address")
	}

	opts, err := r.createOptions(r.Addr(), m3)
	if err != nil {
		t.Fatal(err)
	}
	hc := opts.HostConfig
	if hc.Privileged || len(hc.Binds) != 0 || hc.NetworkMode == "host" {
		t.Fatalf("host config %+v", hc)
	}
	for _, mt := range hc.Mounts {
		if mt.Type != mount.TypeVolume {
			t.Fatalf("mount %+v", mt)
		}
	}
	for _, bs := range hc.PortBindings {
		for _, b := range bs {
			if b.HostIP.String() != "100.64.0.9" || b.HostPort != "5000" {
				t.Fatalf("published on %v:%s", b.HostIP, b.HostPort)
			}
		}
	}
	if opts.Config.Labels["berth.test"] != "1" || opts.Config.Labels[LabelSystem] != "registry" || opts.Config.Image != DefaultImage {
		t.Fatalf("config %+v", opts.Config)
	}
	if _, err := r.createOptions("0.0.0.0:5000", m3); err == nil {
		t.Fatal("published on all interfaces")
	}

	archive, _ := materialTar(m3)
	tr := tar.NewReader(bytes.NewReader(archive))
	files := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = string(b)
	}
	if files["berth/auth/htpasswd"] != string(m3.htpasswd) || !strings.Contains(files["berth/certs/tls.key"], "PRIVATE KEY") {
		t.Fatalf("tar files %v", len(files))
	}
}
