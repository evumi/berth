//go:build docker

package panelmove

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/panelmove/registrytest"
	"github.com/evumi/berth/internal/panel/registry"
)

// TestRegistryMoveDocker copies between two real registry containers as a move does: the old
// one read through the old panel's handler (TLS from the panel CA, its credential added by
// the panel), the new one started the way the move-in starts it (the credential given, no
// sealed file).
func TestRegistryMoveDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Skipf("docker: %v", err)
	}
	if _, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Skipf("docker: %v", err)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	dataDir := t.TempDir()
	ca, err := agentsrv.LoadOrCreateCA(filepath.Join(dataDir, "ca"))
	if err != nil {
		t.Fatal(err)
	}
	const password = "move-test-password"
	start := func(side string) RegistryEndpoint {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		name := "berth-test-move-" + side + "-" + run
		t.Cleanup(func() {
			c := context.Background()
			_, _ = cli.ContainerRemove(c, name, client.ContainerRemoveOptions{Force: true})
			_, _ = cli.VolumeRemove(c, name, client.VolumeRemoveOptions{Force: true})
		})
		addr := "127.0.0.1:" + strconv.Itoa(port)
		r, err := registry.New(registry.Config{Addr: addr, DataDir: t.TempDir(), Name: name, Volume: name, Password: password,
			Labels: map[string]string{"berth.test": "1"}}, nil, ca.IssueServerCert)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Ensure(ctx, cli); err != nil {
			t.Fatal(err)
		}
		e := RegistryEndpoint{Base: "https://" + addr, Client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool()}}},
			Authorize: func(r *http.Request) { r.SetBasicAuth(registry.Username, password) }}
		for i := 0; ; i++ {
			resp, err := e.do(ctx, http.MethodGet, "/v2/", nil, 0, nil)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					break
				}
			}
			if i > 100 {
				t.Fatalf("registry %s never answered: %v", side, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
		if side == "old" {
			if err := writeRegistryInfo(dataDir, &RegistryInfo{Addr: addr, Username: registry.Username, Password: password}); err != nil {
				t.Fatal(err)
			}
		}
		return e
	}
	oldDirect, target := start("old"), start("new")

	// Fill the old registry: three repositories, a shared layer, a multi-platform index.
	seed := registrytest.New()
	shared, big := randomBytes(t, 4096), randomBytes(t, 6<<20)
	seed.AddImage("org_a/svc_web", "dep_1", []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`), shared, big)
	seed.AddImage("org_b/svc_api", "dep_9", []byte(`{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`), shared)
	amd := seed.AddImage("org_c/svc_multi", "", []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]},"n":1}`), randomBytes(t, 100))
	arm := seed.AddImage("org_c/svc_multi", "", []byte(`{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[]},"n":2}`), randomBytes(t, 100))
	seed.AddIndex("org_c/svc_multi", "dep_3", amd, arm)
	seedSrv := httptest.NewServer(seed)
	defer seedSrv.Close()
	if p, err := SyncRegistry(ctx, RegistryEndpoint{Base: seedSrv.URL}, oldDirect, nil); err != nil {
		t.Fatalf("seed the old registry: %+v %v", p, err)
	}

	token := strings.Repeat("d", 43)
	if err := WriteSidecarForTest(dataDir, "pmv_docker", token, PhasePrepared); err != nil {
		t.Fatal(err)
	}
	panel := httptest.NewServer(Handler(dataDir, nil))
	defer panel.Close()
	via := RegistryEndpoint{Base: panel.URL + RegistryPath, Authorize: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+TokenBearer(token)) }}

	p, err := SyncRegistry(ctx, via, target, nil)
	if err != nil || p.Repositories != 3 || p.Tags != 3 || p.Skipped != 0 || p.Bytes < int64(len(big)) {
		t.Fatalf("copy: %+v %v", p, err)
	}
	for _, c := range []struct{ repo, ref string }{{"org_a/svc_web", "dep_1"}, {"org_b/svc_api", "dep_9"}, {"org_c/svc_multi", "dep_3"}, {"org_c/svc_multi", amd}, {"org_c/svc_multi", arm}} {
		want, err1 := digestOf(ctx, oldDirect, c.repo, c.ref)
		got, err2 := digestOf(ctx, target, c.repo, c.ref)
		if err1 != nil || err2 != nil || want == "" || got != want {
			t.Fatalf("%s:%s is %q on the target, %q on the old registry (%v %v)", c.repo, c.ref, got, want, err1, err2)
		}
	}
	// The layer itself, byte for byte by its digest.
	resp, err := target.do(ctx, http.MethodHead, "/v2/org_a/svc_web/blobs/"+registrytest.Digest(big), nil, 0, nil)
	if err != nil || resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(big)) {
		t.Fatalf("the big layer on the target: %v %v", resp, err)
	}
	resp.Body.Close()
	if p, err = SyncRegistry(ctx, via, target, nil); err != nil || p.Skipped != 3 || p.Copied != 0 {
		t.Fatalf("the copy run again: %+v %v", p, err)
	}
}
