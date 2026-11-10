package panelmove

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove/registrytest"
)

// oldRegistry is the old panel's registry behind TLS and its credential, with the data
// directory of a move whose Handler serves it to the target.
func oldRegistry(t *testing.T, token string) (src *registrytest.Registry, dataDir string, viaPanel RegistryEndpoint) {
	t.Helper()
	src = registrytest.New()
	src.User, src.Password = "berth", "registry-password"
	srv := httptest.NewTLSServer(src)
	t.Cleanup(srv.Close)
	dataDir = t.TempDir()
	// The registry's certificate is from the panel CA: here the test server's own.
	if err := os.MkdirAll(filepath.Join(dataDir, "ca"), 0o700); err != nil {
		t.Fatal(err)
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dataDir, "ca", "ca.crt"), ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteSidecarForTest(dataDir, "pmv_1", token, PhaseSwitching); err != nil {
		t.Fatal(err)
	}
	if err := writeRegistryInfo(dataDir, &RegistryInfo{Addr: strings.TrimPrefix(srv.URL, "https://"), Username: src.User, Password: src.Password}); err != nil {
		t.Fatal(err)
	}
	// The retired panel's handler: the registry is still read after the switch.
	panel := httptest.NewServer(Handler(dataDir, nil))
	t.Cleanup(panel.Close)
	return src, dataDir, RegistryEndpoint{Base: panel.URL + RegistryPath, Client: panel.Client(),
		Authorize: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+TokenBearer(token)) }}
}

func randomBytes(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// The registry's images are not in the data directory, so no snapshot carries them: a move
// copies them through the old panel under the move's bearer, and a copy that is run again
// sends only what the target lacks.
func TestRegistryMovesWithThePanel(t *testing.T) {
	ctx := context.Background()
	token := strings.Repeat("k", 43)
	src, _, via := oldRegistry(t, token)
	shared, big := randomBytes(t, 4096), randomBytes(t, 3<<20)
	src.AddImage("org_a/svc_web", "dep_1", []byte(`{"web":1}`), shared, big)
	src.AddImage("org_a/svc_web", "dep_2", []byte(`{"web":2}`), shared)
	src.AddImage("org_b/svc_api", "dep_9", []byte(`{"api":9}`), shared)
	amd := src.AddImage("org_c/svc_multi", "", []byte(`{"arch":"amd64"}`), randomBytes(t, 100))
	arm := src.AddImage("org_c/svc_multi", "", []byte(`{"arch":"arm64"}`), randomBytes(t, 100))
	src.AddIndex("org_c/svc_multi", "dep_3", amd, arm)

	dst := registrytest.New()
	dstSrv := httptest.NewServer(dst)
	defer dstSrv.Close()
	to := RegistryEndpoint{Base: dstSrv.URL, Client: dstSrv.Client()}

	var reports int
	p, err := SyncRegistry(ctx, via, to, func(RegistryProgress) { reports++ })
	if err != nil {
		t.Fatal(err)
	}
	if p.State != "done" || p.Repositories != 3 || p.Tags != 4 || p.Skipped != 0 || p.Copied == 0 || reports == 0 {
		t.Fatalf("first copy: %+v", p)
	}
	for _, c := range []struct{ repo, tag string }{{"org_a/svc_web", "dep_1"}, {"org_a/svc_web", "dep_2"}, {"org_b/svc_api", "dep_9"}, {"org_c/svc_multi", "dep_3"}, {"org_c/svc_multi", amd}, {"org_c/svc_multi", arm}} {
		if want := src.Manifest(c.repo, c.tag); want == "" || dst.Manifest(c.repo, c.tag) != want {
			t.Fatalf("%s:%s is %q on the target, %q on the old panel", c.repo, c.tag, dst.Manifest(c.repo, c.tag), want)
		}
	}
	if !dst.HasBlob(registrytest.Digest(big)) || dst.BlobBytes < int64(len(big)) {
		t.Fatal("a layer did not arrive")
	}

	// Again: every tag is already there. Nothing is read from the old registry but the
	// listings and one HEAD a tag, nothing is written.
	blobGets, puts := src.Count("GET blob"), dst.Count("PUT upload")+dst.Count("PUT manifest")
	p, err = SyncRegistry(ctx, via, to, nil)
	if err != nil || p.Skipped != 4 || p.Copied != 0 || p.Bytes != 0 {
		t.Fatalf("second copy: %+v %v", p, err)
	}
	if src.Count("GET blob") != blobGets || dst.Count("PUT upload")+dst.Count("PUT manifest") != puts {
		t.Fatal("a repeated copy sent what the target already had")
	}

	// What is built between the preparation and the switch: only its new layer travels.
	fresh := randomBytes(t, 2048)
	src.AddImage("org_a/svc_web", "dep_4", []byte(`{"web":4}`), shared, fresh)
	before := dst.BlobBytes
	p, err = SyncRegistry(ctx, via, to, nil)
	if err != nil || p.Skipped != 4 || p.Copied != 2 || dst.Manifest("org_a/svc_web", "dep_4") == "" {
		t.Fatalf("incremental copy: %+v %v", p, err)
	}
	if sent := dst.BlobBytes - before; sent != int64(len(fresh)+len(`{"web":4}`)) {
		t.Fatalf("the incremental copy sent %d bytes", sent)
	}

	// An upload that breaks is sent again; one that keeps breaking fails the copy without
	// leaving the tag behind, and the next run finishes it.
	src.AddImage("org_b/svc_api", "dep_10", []byte(`{"api":10}`), randomBytes(t, 8192))
	dst.FailBlobPuts = 1
	if p, err = SyncRegistry(ctx, via, to, nil); err != nil || dst.Manifest("org_b/svc_api", "dep_10") == "" {
		t.Fatalf("copy with one broken upload: %+v %v", p, err)
	}
	src.AddImage("org_b/svc_api", "dep_11", []byte(`{"api":11}`), randomBytes(t, 8192))
	dst.FailBlobPuts = 3
	if _, err = SyncRegistry(ctx, via, to, nil); err == nil || dst.Manifest("org_b/svc_api", "dep_11") != "" {
		t.Fatalf("a copy whose upload kept failing: %v", err)
	}
	if p, err = SyncRegistry(ctx, via, to, nil); err != nil || dst.Manifest("org_b/svc_api", "dep_11") != src.Manifest("org_b/svc_api", "dep_11") {
		t.Fatalf("the copy run again: %+v %v", p, err)
	}
}

// The old panel's registry is served to the move's target only: with the move's bearer,
// read-only, and never with the registry's own credential in an answer.
func TestRegistryIsServedToTheMoveOnly(t *testing.T) {
	token := strings.Repeat("k", 43)
	src, dataDir, via := oldRegistry(t, token)
	src.AddImage("org_a/svc_web", "dep_1", []byte(`{}`), []byte("layer"))
	do := func(method, path, bearer string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, via.Base+path, bytes.NewReader([]byte("{}")))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := via.Client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	good := TokenBearer(token)
	if resp := do(http.MethodGet, "/v2/org_a/svc_web/tags/list", good); resp.StatusCode != http.StatusOK {
		t.Fatalf("the target's read: HTTP %d", resp.StatusCode)
	}
	if resp := do(http.MethodHead, "/v2/org_a/svc_web/manifests/dep_1", good); resp.StatusCode != http.StatusOK || resp.Header.Get("Docker-Content-Digest") == "" {
		t.Fatalf("the target's HEAD: HTTP %d", resp.StatusCode)
	}
	for name, resp := range map[string]*http.Response{
		"no bearer":       do(http.MethodGet, "/v2/_catalog", ""),
		"another move":    do(http.MethodGet, "/v2/_catalog", TokenBearer(strings.Repeat("x", 43))),
		"the token":       do(http.MethodGet, "/v2/_catalog", token),
		"a write":         do(http.MethodPut, "/v2/org_a/svc_web/manifests/dep_1", good),
		"an upload":       do(http.MethodPost, "/v2/org_a/svc_web/blobs/uploads/", good),
		"a delete":        do(http.MethodDelete, "/v2/org_a/svc_web/manifests/dep_1", good),
		"outside the API": do(http.MethodGet, "/debug/vars", good),
	} {
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: HTTP %d", name, resp.StatusCode)
		}
	}
	if src.Count("PUT manifest")+src.Count("POST upload")+src.Count("DELETE manifest") != 0 {
		t.Fatal("a write reached the old registry")
	}
	// A wrong registry credential on the old panel's side is not the target's to answer.
	if err := writeRegistryInfo(dataDir, &RegistryInfo{Addr: readRegistryInfo(dataDir).Addr, Username: "berth", Password: "wrong"}); err != nil {
		t.Fatal(err)
	}
	if resp := do(http.MethodGet, "/v2/_catalog", good); resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Www-Authenticate") != "" {
		t.Fatalf("HTTP %d, challenge %q", resp.StatusCode, resp.Header.Get("Www-Authenticate"))
	}
	// A panel without a registry, or a move that was cancelled, serves none.
	_ = os.Remove(filepath.Join(dataDir, registryFile))
	if resp := do(http.MethodGet, "/v2/_catalog", good); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("without a registry: HTTP %d", resp.StatusCode)
	}
}

// The switch waits for the images: a registry that is still being copied, or could not be,
// is a reason not to switch yet.
func TestSwitchWaitsForTheRegistryCopy(t *testing.T) {
	ctx := context.Background()
	agent := &statusAgent{json: `{"step":"waiting","running":true}`}
	lists := &memList{}
	dir := t.TempDir()
	m := New(Config{DataDir: dir, Epoch: 1, Settings: memSettings{}, Endpoints: lists, Backends: lists, Agents: agent,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }})
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1}
	if err := m.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	// A panel without a registry waits for nothing.
	if st, _ := m.Status(ctx); len(st.Blockers) != 0 {
		t.Fatalf("%+v", st.Blockers)
	}
	if err := writeRegistryInfo(dir, &RegistryInfo{Addr: "100.64.0.1:5000", Username: "berth", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	for json, want := range map[string]string{
		`{"step":"waiting","running":true}`:                                                       "has not started copying",
		`{"step":"waiting","running":true,"registry":{"state":"copying","blobs_copied":3}}`:       "still being copied",
		`{"step":"waiting","running":true,"registry":{"state":"failed","error":"no space left"}}`: "no space left",
	} {
		agent.json = json
		st, err := m.Status(ctx)
		if err != nil || len(st.Blockers) != 1 || !strings.Contains(st.Blockers[0], want) {
			t.Fatalf("%s: %+v %v", json, st.Blockers, err)
		}
	}
	agent.json = `{"step":"waiting","running":true,"registry":{"state":"done","stage":"prep","tags":4}}`
	st, _ := m.Status(ctx)
	if len(st.Blockers) != 0 || st.Registry == nil || st.Registry.Tags != 4 {
		t.Fatalf("a finished copy: %+v %+v", st.Blockers, st.Registry)
	}
	// On the new panel: what was built just before the switch arrives after it started.
	dest := New(Config{DataDir: t.TempDir(), Epoch: 2, Settings: memSettings{}, Endpoints: lists, Backends: lists, Agents: agent,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true }})
	s.Phase = PhasePromoted
	_ = dest.save(ctx, s)
	agent.json = `{"step":"active","registry":{"state":"failed","stage":"final","error":"the old panel is unreachable"}}`
	if st, _ := dest.Status(ctx); len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "the old panel is unreachable") {
		t.Fatalf("%+v", st.Warnings)
	}
	agent.json = `{"step":"active","registry":{"state":"done","stage":"final"}}`
	if st, _ := dest.Status(ctx); len(st.Warnings) != 0 {
		t.Fatalf("%+v", st.Warnings)
	}
	// Cancelling removes the registry's credential with the rest.
	agent.json = `{"step":"waiting"}`
	if err := m.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, registryFile)); !os.IsNotExist(err) {
		t.Fatal("the registry credential outlived the move")
	}
}

// The deployments name their images by the old registry's address; the new panel only pulls
// with its credential what its own registry's address names.
func TestRewriteImages(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE deployments (id TEXT PRIMARY KEY, image TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	images := map[string]string{
		"dep_1": "100.64.0.1:5000/org_a/svc_web:dep_1",
		"dep_2": "ghcr.io/acme/app:1",
		"dep_3": "",
		"dep_4": "100.64.0.1:50000/org_a/svc_web:dep_4",      // another registry whose address begins the same
		"dep_5": "example.com/100.64.0.1:5000/org/svc:dep_5", // the address is not the registry here
		"dep_6": "berth-local/svc_web:dep_6",
	}
	for id, img := range images {
		if _, err := db.Exec(`INSERT INTO deployments (id, image) VALUES (?, ?)`, id, img); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	n, err := RewriteImages(ctx, dir, "100.64.0.1:5000", "100.64.0.9:5000")
	if err != nil || n != 1 {
		t.Fatalf("renamed %d: %v", n, err)
	}
	images["dep_1"] = "100.64.0.9:5000/org_a/svc_web:dep_1"
	db, _ = sql.Open("sqlite", filepath.Join(dir, "berth.db"))
	defer db.Close()
	for id, want := range images {
		var got string
		if err := db.QueryRow(`SELECT image FROM deployments WHERE id = ?`, id).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: %q, want %q (%v)", id, got, want, err)
		}
	}
	// Again, and with nothing to change: no rows.
	for _, pair := range [][2]string{{"100.64.0.1:5000", "100.64.0.9:5000"}, {"100.64.0.9:5000", "100.64.0.9:5000"}, {"", "100.64.0.9:5000"}} {
		if n, err := RewriteImages(ctx, dir, pair[0], pair[1]); err != nil || n != 0 {
			t.Fatalf("%v renamed %d: %v", pair, n, err)
		}
	}
}

// The target's registry is published on its mesh address, named in its arguments: the panel
// would otherwise look its address up in Headscale, which it may not reach from there.
func TestTargetArgsNameTheRegistry(t *testing.T) {
	b := &Bundle{DataDir: "/d", TargetMeshIP: "100.64.0.9", Args: []string{"--data-dir", "/d", "--http", "0.0.0.0:7000", "--registry"},
		Registry: &RegistryInfo{Addr: "100.64.0.1:5001", Username: "berth", Password: "pw"}}
	got, err := b.TargetArgs("/d")
	if v, ok := flagValue(got, "registry-addr"); err != nil || !ok || v != "100.64.0.9:5001" {
		t.Fatalf("%v %v", got, err)
	}
	// An address the old panel named is this machine's now, not the old one's.
	b.Args = append(b.Args, "--registry-addr=100.64.0.1:5001")
	got, _ = b.TargetArgs("/d")
	if v, _ := flagValue(got, "registry-addr"); v != "100.64.0.9:5001" {
		t.Fatalf("%v", got)
	}
	// Without a registry nothing is added.
	got, _ = (&Bundle{DataDir: "/d", TargetMeshIP: "100.64.0.9", Args: []string{"--http", "0.0.0.0:7000"}}).TargetArgs("/d")
	if _, ok := flagValue(got, "registry-addr"); ok {
		t.Fatalf("%v", got)
	}
	// The credential travels sealed with the rest of the configuration.
	sealed, err := sealBundle(b, TokenKey("a-move-token"))
	if err != nil || bytes.Contains(sealed, []byte("pw")) && bytes.Contains(sealed, []byte(`"password"`)) {
		t.Fatalf("sealed bundle: %v", err)
	}
	if open, err := OpenBundle(sealed, TokenKey("a-move-token")); err != nil || open.Registry == nil || open.Registry.Password != "pw" {
		t.Fatalf("%+v %v", open, err)
	}
}

// One image the old registry cannot serve whole (a layer that is gone, a digest that is not
// sha256) is left behind and named; every other image still arrives, and the copy ends done
// instead of failing on every run and holding the switch for ever. What is wrong with the
// target or the connection still fails the copy.
func TestRegistryCopyLeavesBrokenImagesBehindAndSaysWhich(t *testing.T) {
	ctx := context.Background()
	src, _, via := oldRegistry(t, strings.Repeat("k", 43))
	const kind = "application/vnd.docker.distribution.manifest.v2+json"
	good := randomBytes(t, 512)
	src.AddImage("org_a/svc_web", "dep_1", []byte(`{"web":1}`), good)
	cfg := src.AddBlob([]byte(`{"gone":1}`))
	missing := registrytest.Digest(randomBytes(t, 64)) // a layer the registry no longer has
	src.AddManifest("org_a/svc_web", "dep_gone", kind, []byte(fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q},"layers":[{"digest":%q}]}`, cfg, missing)))
	src.AddManifest("org_b/svc_api", "dep_md5", kind, []byte(fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q},"layers":[{"digest":"md5:0123456789abcdef"}]}`, cfg)))
	src.AddImage("org_b/svc_api", "dep_9", []byte(`{"api":9}`), good)

	dst := registrytest.New()
	dstSrv := httptest.NewServer(dst)
	to := RegistryEndpoint{Base: dstSrv.URL, Client: dstSrv.Client()}
	p, err := SyncRegistry(ctx, via, to, nil)
	if err != nil {
		t.Fatalf("a broken image failed the whole copy: %v", err)
	}
	if p.State != "done" || p.Tags != 2 || p.BrokenCount != 2 || len(p.Broken) != 2 {
		t.Fatalf("%+v", p)
	}
	left := strings.Join(p.Broken, "\n")
	for _, want := range []string{"org_a/svc_web:dep_gone", "missing", "org_b/svc_api:dep_md5", "sha256"} {
		if !strings.Contains(left, want) {
			t.Fatalf("left behind %q lacks %q", left, want)
		}
	}
	for _, c := range []struct{ repo, tag string }{{"org_a/svc_web", "dep_1"}, {"org_b/svc_api", "dep_9"}} {
		if want := src.Manifest(c.repo, c.tag); want == "" || dst.Manifest(c.repo, c.tag) != want {
			t.Fatalf("%s:%s did not arrive", c.repo, c.tag)
		}
	}
	if dst.Manifest("org_a/svc_web", "dep_gone") != "" || dst.Manifest("org_b/svc_api", "dep_md5") != "" {
		t.Fatal("a broken image was published on the target")
	}
	// A target that is away is not a broken image: the copy fails and is tried again.
	src.AddImage("org_a/svc_web", "dep_2", []byte(`{"web":2}`), randomBytes(t, 128))
	dstSrv.Close()
	if p, err := SyncRegistry(ctx, via, to, nil); err == nil || p.State == "done" {
		t.Fatalf("copy to a target that is away: %+v %v", p, err)
	}
}
