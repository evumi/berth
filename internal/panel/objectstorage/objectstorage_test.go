package objectstorage

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

type testBox struct{}

func (testBox) SealOrgSecret(_ context.Context, org, purpose, id string, b []byte) ([]byte, []byte, error) {
	block, _ := aes.NewCipher(make([]byte, 32))
	g, _ := cipher.NewGCM(block)
	n := make([]byte, g.NonceSize())
	_, _ = rand.Read(n)
	return g.Seal(nil, n, b, []byte(org+"/"+purpose+"/"+id)), n, nil
}
func (testBox) OpenOrgSecret(_ context.Context, org, purpose, id string, b, n []byte) ([]byte, error) {
	block, _ := aes.NewCipher(make([]byte, 32))
	g, _ := cipher.NewGCM(block)
	return g.Open(nil, n, b, []byte(org+"/"+purpose+"/"+id))
}

type fakeObject struct {
	o    Object
	body string
}
type fakeClient struct {
	mu        sync.Mutex
	settings  map[string]BucketSettings
	objects   map[string]map[string]fakeObject
	grants    map[string]string
	revoked   []string
	verifyErr error
	deleteErr error
	writes    int
}

func newFake() *fakeClient {
	return &fakeClient{settings: map[string]BucketSettings{}, objects: map[string]map[string]fakeObject{}, grants: map[string]string{}}
}
func (f *fakeClient) Verify(context.Context) error { return f.verifyErr }
func (f *fakeClient) Buckets(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := []string{}
	for b := range f.objects {
		v = append(v, b)
	}
	sort.Strings(v)
	return v, nil
}
func (f *fakeClient) CreateBucket(_ context.Context, b string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.objects[b] == nil {
		f.objects[b] = map[string]fakeObject{}
	}
	return nil
}
func (f *fakeClient) DeleteBucket(_ context.Context, b string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if len(f.objects[b]) > 0 {
		return fmt.Errorf("bucket %s is not empty", b)
	}
	delete(f.objects, b)
	delete(f.settings, b)
	return nil
}
func (f *fakeClient) Settings(_ context.Context, b string, s BucketSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settings[b] = s
	return nil
}
func (f *fakeClient) ReadSettings(_ context.Context, b string) (BucketSettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.settings[b], nil
}
func (f *fakeClient) List(_ context.Context, b, prefix, cursor string, limit int, recursive bool) (*ObjectPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	objects, ok := f.objects[b]
	if !ok {
		return nil, core.ErrNotFound
	}
	p := &ObjectPage{Items: []Object{}, Prefixes: []string{}}
	keys := []string{}
	for k := range objects {
		if strings.HasPrefix(k, prefix) && k > cursor {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i == limit {
			p.Next = keys[i-1]
			break
		}
		p.Items = append(p.Items, objects[k].o)
	}
	return p, nil
}
func (f *fakeClient) Stat(_ context.Context, b, k string) (Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o, ok := f.objects[b][k]; ok {
		return o.o, nil
	}
	return Object{}, core.ErrNotFound
}
func (f *fakeClient) Read(_ context.Context, b, k string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objects[b][k]
	if !ok {
		return nil, core.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(o.body)), nil
}
func (f *fakeClient) Write(_ context.Context, b string, o Object, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.objects[b] == nil {
		f.objects[b] = map[string]fakeObject{}
	}
	f.objects[b][o.Key] = fakeObject{o, string(data)}
	f.writes++
	return nil
}
func (f *fakeClient) Delete(_ context.Context, b, k string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects[b], k)
	return nil
}
func (f *fakeClient) Presign(_ context.Context, endpoint, b string, in PresignInput) (string, error) {
	return endpoint + "/" + b + "/" + in.Key + "?signed", nil
}
func (f *fakeClient) Grant(_ context.Context, user, policy, b, permission string) (credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grants[user] = accessPolicy(b, permission)
	return credential{user + "-access", user + "-secret"}, nil
}
func (f *fakeClient) Revoke(_ context.Context, user, policy, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, key)
	delete(f.grants, user)
	return nil
}

type fixture struct {
	m             *Manager
	st            *memstore.Store
	c             *fakeClient
	prod, preview *core.Environment
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	must(t, st.System().CreateOrg(ctx, &core.Org{ID: "org1", Slug: "acme"}, "user", nil))
	prod, err := st.Org("org1").CreateProject(ctx, &core.Project{ID: "project", Name: "Shop", Slug: "shop"})
	must(t, err)
	preview := &core.Environment{ID: "preview", ProjectID: "project", Kind: core.EnvPreview, Name: "pr-1", Status: core.EnvActive}
	must(t, st.Org("org1").CreateEnvironment(ctx, preview))
	must(t, st.System().UpsertNode(ctx, &core.Node{ID: "node1", BackendIP: "100.64.0.1", Worker: true, Status: core.NodeOnline}))
	must(t, st.System().UpsertNode(ctx, &core.Node{ID: "node2", BackendIP: "100.64.0.2", Worker: true, Status: core.NodeOnline}))
	c := newFake()
	m := &Manager{Store: st, Box: testBox{}, Image: "example/vaults3:pinned", BaseDomain: "example.com", Client: func(context.Context, Connection) (Client, error) { return c, nil }, EnsureDomain: func(_ context.Context, _ string, _ *core.Service, e *core.Environment) (string, error) {
		if e.ID != prod.ID {
			t.Fatalf("domain was created in preview: %s", e.ID)
		}
		return "s3-shop-production.acme.example.com", nil
	}}
	return &fixture{m, st, c, prod, preview}
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func (f *fixture) live(t *testing.T) *View {
	t.Helper()
	ctx := context.Background()
	v, err := f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "managed", NodeID: "node1"}, "user")
	must(t, err)
	must(t, f.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "instance", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, NodeID: "node1", BackendAddr: "100.64.0.1:31900", State: core.InstanceHealthy, Weight: 100}))
	f.m.reconcileProject(ctx, "org1", "project")
	return v
}

func TestDisabledDoesNotProvision(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for range 2 {
		v, err := f.m.Disable(ctx, "org1", "project", "")
		must(t, err)
		if v.Enabled || v.Status != "none" {
			t.Fatalf("unexpected view %+v", v)
		}
		f.m.reconcile(ctx)
	}
	services, err := f.st.Org("org1").Services(ctx, "project")
	must(t, err)
	if len(services) != 0 {
		t.Fatal("disabled storage created a service")
	}
	_, err = f.st.Org("org1").ObjectStorage(ctx, "project")
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unexpected persistence: %v", err)
	}
}
func TestManagedLifecycleAndCredentialIsolation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	v := f.live(t)
	os := f.st.Org("org1")
	svc, err := os.Service(ctx, v.ServiceID)
	must(t, err)
	if svc.Platform != core.PlatformStorage || !svc.Stateful || svc.Replicas != 1 || len(svc.Volumes) != 2 {
		t.Fatalf("source spec: %+v", svc)
	}
	pin, err := os.VolumeNode(ctx, svc.ID, f.prod.ID)
	must(t, err)
	if pin != "node1" {
		t.Fatal(pin)
	}
	labels := func(service, env string) map[string]string {
		return map[string]string{"berth.org": "org1", "berth.service": service, "berth.env": env, "berth.project": "project"}
	}
	run, err := f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: labels(svc.ID, f.prod.ID)})
	must(t, err)
	adminSecret := run.Env["VAULTS3_"+"SECRET_KEY"]
	if len(adminSecret) < 40 || !slices.Contains(run.Redact, adminSecret) {
		t.Fatal("source credentials not injected/redacted")
	}
	row, err := os.ObjectStorage(ctx, "project")
	must(t, err)
	if strings.Contains(string(row.Data), adminSecret) {
		t.Fatal("plaintext secret persisted")
	}
	app := &core.Service{ID: "app", ProjectID: "project", Name: "App", Source: core.Source{Type: core.SourceImage, Image: "whoami"}}
	must(t, os.CreateService(ctx, app))
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	binding, err := f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: "app", Bucket: b.ID, Permission: "write"}, "user")
	must(t, err)
	appRun, err := f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: labels("app", f.prod.ID)})
	must(t, err)
	if appRun.Env["BERTH_S3_SECRET_ACCESS_KEY"] == adminSecret || appRun.Env["BERTH_S3_BUCKET"] != "uploads" {
		t.Fatal("wrong application credentials")
	}
	previewRun, err := f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: labels("app", f.preview.ID)})
	must(t, err)
	if previewRun != nil {
		t.Fatal("production credentials inherited by preview")
	}
	if _, err = f.m.ListObjects(ctx, "org1", "project", f.preview.ID, b.ID, "", "", 100); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("preview could list production: %v", err)
	}
	policy := f.c.grants[binding.ID]
	if strings.Contains(policy, "s3:*") || strings.Contains(policy, "PutBucketPolicy") || !strings.Contains(policy, "arn:aws:s3:::uploads/*") {
		t.Fatal(policy)
	}
	_, err = f.m.Disable(ctx, "org1", "project", "")
	must(t, err)
	if len(f.c.revoked) != 1 {
		t.Fatalf("revoked %v", f.c.revoked)
	}
	_, err = os.Service(ctx, svc.ID)
	must(t, err)
	after, err := f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: labels("app", f.prod.ID)})
	must(t, err)
	if after != nil {
		t.Fatal("disabled capability injected app key")
	}
	again, err := f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "managed"}, "user")
	must(t, err)
	if again.ServiceID != svc.ID {
		t.Fatal("reenabling replaced source/data")
	}
	caps, err := os.ProjectCapabilities(ctx, "project")
	must(t, err)
	if !slices.Contains(caps, core.CapabilityStorage) {
		t.Fatal("capability not enabled")
	}
}
func TestAttachRequiresExplicitAdminAndPreservesSettings(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	svc := &core.Service{ID: "old", ProjectID: "project", Source: core.Source{Type: core.SourceImage, Image: "vaults3:5.0.3"}, Port: 9000}
	must(t, os.CreateService(ctx, svc))
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "old-instance", ServiceID: svc.ID, EnvironmentID: f.prod.ID, NodeID: "node1", BackendAddr: "100.64.0.1:31901", State: core.InstanceHealthy, Weight: 100}))
	_, err := f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "attached", ServiceID: "old"}, "user")
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Field != "secret_key" {
		t.Fatalf("missing credentials: %v", err)
	}
	must(t, f.c.CreateBucket(ctx, "existing"))
	f.c.settings["existing"] = BucketSettings{Public: true, CORS: []CORSRule{{AllowedOrigins: []string{"https://example.com"}, AllowedMethods: []string{"GET"}}}}
	v, err := f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "attached", ServiceID: "old", AccessKey: "admin", SecretKey: "not-in-persistence"}, "user")
	must(t, err)
	if len(v.Buckets) != 1 || !v.Buckets[0].Public {
		t.Fatal("existing settings lost")
	}
	actual, err := os.Service(ctx, "old")
	must(t, err)
	if actual.Platform != "" {
		t.Fatal("attached service was hidden/taken over")
	}
	row, _ := os.ObjectStorage(ctx, "project")
	if strings.Contains(string(row.Data), "not-in-persistence") {
		t.Fatal("plaintext attach secret")
	}
	viewBytes, _ := json.Marshal(v)
	if strings.Contains(string(viewBytes), "cipher") || strings.Contains(string(viewBytes), "secret") {
		t.Fatal("secret leaked into view")
	}
}
func TestCrossOrgAndPreviewBuckets(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	if _, err := f.m.Get(ctx, "other", "project", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	must(t, f.c.CreateBucket(ctx, "production-data"))
	if _, err := f.m.CreateBucket(ctx, "org1", "project", f.preview.ID, BucketInput{Name: "production-data", Existing: true}, "user"); err == nil {
		t.Fatal("preview adopted unscoped bucket")
	}
	b, err := f.m.CreateBucket(ctx, "org1", "project", f.preview.ID, BucketInput{Name: "preview-data"}, "user")
	must(t, err)
	if b.EnvironmentID != f.preview.ID {
		t.Fatal("wrong environment")
	}
	if _, err = f.m.ResolveBucket(ctx, "org1", "project", f.prod.ID, b.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("production obtained preview record")
	}
}
func TestReplicaCopiesMetadataAndNeverDeletesExtraObjects(t *testing.T) {
	m := &Manager{}
	source, target := newFake(), newFake()
	ctx := context.Background()
	must(t, source.CreateBucket(ctx, "source"))
	must(t, target.CreateBucket(ctx, "target"))
	now := time.Now().UTC()
	object := Object{Key: "images/空 格+%.png", Size: 4, ETag: "first", LastModified: now, ContentType: "image/png", CacheControl: "public, max-age=60", ContentDisposition: "inline", Metadata: map[string]string{"owner": "example"}}
	must(t, source.Write(ctx, "source", object, strings.NewReader("data")))
	must(t, target.Write(ctx, "target", Object{Key: "extra", Size: 4}, strings.NewReader("keep")))
	objects, bytes, err := m.copyObjects(ctx, source, target, "source", "target", "images/")
	must(t, err)
	if objects != 1 || bytes != 4 {
		t.Fatalf("copy count %d/%d", objects, bytes)
	}
	copied, err := target.Stat(ctx, "target", object.Key)
	must(t, err)
	if copied.ContentType != object.ContentType || copied.Metadata["owner"] != "example" || copied.CacheControl != object.CacheControl {
		t.Fatalf("metadata lost %+v", copied)
	}
	objects, _, err = m.copyObjects(ctx, source, target, "source", "target", "images/")
	must(t, err)
	if objects != 0 {
		t.Fatal("unchanged object copied again")
	}
	object.ETag = "updated"
	object.LastModified = now.Add(time.Second)
	must(t, source.Write(ctx, "source", object, strings.NewReader("next")))
	objects, _, err = m.copyObjects(ctx, source, target, "source", "target", "images/")
	must(t, err)
	if objects != 1 {
		t.Fatal("changed same-size object was not copied")
	}
	updated, err := target.Read(ctx, "target", object.Key)
	must(t, err)
	data, err := io.ReadAll(updated)
	updated.Close()
	must(t, err)
	if string(data) != "next" {
		t.Fatal("target retained old content")
	}
	must(t, source.Delete(ctx, "source", object.Key))
	_, _, err = m.copyObjects(ctx, source, target, "source", "target", "")
	must(t, err)
	if _, err = target.Stat(ctx, "target", object.Key); err != nil {
		t.Fatal("source deletion propagated")
	}
	if _, err = target.Stat(ctx, "target", "extra"); err != nil {
		t.Fatal("unrelated destination object deleted")
	}
}
func TestSSRFGuards(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "192.0.2.1", "::ffff:127.0.0.1", "2002:7f00:1::"} {
		if publicAddress(netip.MustParseAddr(ip)) {
			t.Errorf("allowed %s", ip)
		}
	}
	for _, ep := range []string{"http://s3.example.com", "https://127.0.0.1", "https://name:pass@s3.example.com", "https://s3.example.com/path", "https://s3.example.com?x=1"} {
		if _, err := externalConnection(ep, "", credential{}); err == nil {
			t.Errorf("allowed %s", ep)
		}
	}
	tr := fixedTransport("100.64.0.1:9000")
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:9000"); err == nil {
		t.Fatal("private client followed another address")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestVaultS3GrantUsesOnlyExactUserPolicy(t *testing.T) {
	var requests []string
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		var input map[string]any
		_ = json.Unmarshal(body, &input)
		response := "{}"
		switch r.URL.Path {
		case "/api/v1/auth/login":
			response = `{"token":"jwt"}`
		case "/api/v1/iam/policies":
			p := input["document"].(string)
			if p != accessPolicy("uploads", "read") {
				t.Fatal(p)
			}
		case "/api/v1/keys":
			if input["userPoliciesOnly"] != true || input["buckets"] != nil || input["allBuckets"] != nil {
				t.Fatalf("unsafe request %s", body)
			}
			response = `{"accessKey":"app-key","secretKey":"app-secret","access":"user"}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response)), Header: http.Header{}}, nil
	})
	client, err := newS3Client(Connection{Endpoint: "http://storage.example", Region: Region, AccessKey: "admin", SecretKey: "admin-secret", Transport: transport})
	must(t, err)
	cred, err := client.Grant(context.Background(), "app", "app-policy", "uploads", "read")
	must(t, err)
	if cred.AccessKey != "app-key" {
		t.Fatal(cred.AccessKey)
	}
	want := []string{"POST /api/v1/auth/login", "POST /api/v1/iam/users", "POST /api/v1/iam/policies", "POST /api/v1/iam/users/app/policies", "POST /api/v1/keys"}
	if !reflect.DeepEqual(requests, want) {
		t.Fatal(requests)
	}
}

func TestNewBucketCORSAndPublicGate(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	f.m.CORSOrigins = func() []string { return []string{"https://panel.example.com"} }
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	if len(b.CORS) != 1 || !slices.Contains(b.CORS[0].AllowedMethods, "PUT") || !slices.Contains(b.CORS[0].ExposeHeaders, "ETag") {
		t.Fatalf("missing browser upload CORS %+v", b.CORS)
	}
	if !reflect.DeepEqual(f.c.settings[b.Name].CORS, b.CORS) {
		t.Fatal("CORS not written to backend")
	}
	public, err := f.m.PublicBucket(ctx, "org1", "project", b.Name)
	must(t, err)
	if public {
		t.Fatal("new bucket is public")
	}
	b, err = f.m.SetBucketSettings(ctx, "org1", "project", "", b.ID, BucketSettings{Public: true, CORS: b.CORS}, "user")
	must(t, err)
	public, err = f.m.PublicBucket(ctx, "org1", "project", b.Name)
	must(t, err)
	if !public {
		t.Fatal("public bucket denied")
	}
	_, err = f.m.Disable(ctx, "org1", "project", "")
	must(t, err)
	public, err = f.m.PublicBucket(ctx, "org1", "project", b.Name)
	must(t, err)
	if public {
		t.Fatal("disabled bucket remained public")
	}
}

func TestReplicaProvisioningPinsDifferentWorkerAndRetainsCredentials(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	if _, err = f.m.AddReplica(ctx, "org1", "project", "", ReplicaInput{Mode: "node", NodeID: "node1", SourceBucket: b.ID}, "user"); err == nil {
		t.Fatal("replica selected primary node")
	}
	r, err := f.m.AddReplica(ctx, "org1", "project", "", ReplicaInput{Mode: "node", NodeID: "node2", SourceBucket: b.ID}, "user")
	must(t, err)
	os := f.st.Org("org1")
	pin, err := os.VolumeNode(ctx, r.ServiceID, f.prod.ID)
	must(t, err)
	if pin != "node2" {
		t.Fatal(pin)
	}
	must(t, f.m.RemoveReplica(ctx, "org1", "project", "", r.ID, false))
	view, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if len(view.Replicas) != 0 {
		t.Fatal("retired replica still listed")
	}
	run, err := f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.project": "project", "berth.service": r.ServiceID, "berth.env": f.prod.ID}})
	must(t, err)
	if run == nil || run.Env["VAULTS3_"+"SECRET_KEY"] == "" {
		t.Fatal("retained volume lost restart credentials")
	}
}

func TestProvisioningCanBeDisabledAndQueuedDoesNotFail(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	v, err := f.m.Enable(ctx, "org1", "project", "", EnableInput{Mode: "managed"}, "user")
	must(t, err)
	f.m.reconcileProject(ctx, "org1", "project")
	pending, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if pending.Status != "provisioning" {
		t.Fatalf("queued source marked %s", pending.Status)
	}
	disabled, err := f.m.Disable(ctx, "org1", "project", "")
	must(t, err)
	if disabled.Enabled || disabled.Status != "disabled" {
		t.Fatalf("not disabled: %+v", disabled)
	}
	_, err = f.st.Org("org1").Service(ctx, v.ServiceID)
	must(t, err)
}

func TestReplicasShareOneProcessPerNode(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	b1, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	b2, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "documents"}, "user")
	must(t, err)
	r1, err := f.m.AddReplica(ctx, "org1", "project", "", ReplicaInput{Mode: "node", NodeID: "node2", SourceBucket: b1.ID}, "user")
	must(t, err)
	r2, err := f.m.AddReplica(ctx, "org1", "project", "", ReplicaInput{Mode: "node", NodeID: "node2", SourceBucket: b2.ID}, "user")
	must(t, err)
	if r1.ServiceID != r2.ServiceID {
		t.Fatal("one worker received duplicate storage processes")
	}
	if err = f.m.RemoveReplica(ctx, "org1", "project", "", r1.ID, true); err == nil {
		t.Fatal("shared replica process could be deleted")
	}
	view, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if len(view.ReplicaNodes) != 1 || view.ReplicaNodes[0].ID != "node2" {
		t.Fatalf("replica candidates %+v", view.ReplicaNodes)
	}
}

func TestConcurrentBucketPatchesKeepUnspecifiedFields(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	yes := true
	cors := []CORSRule{{AllowedOrigins: []string{"https://example.com"}, AllowedMethods: []string{"GET"}}}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := f.m.PatchBucketSettings(ctx, "org1", "project", "", b.ID, &yes, nil, "user")
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, err := f.m.PatchBucketSettings(ctx, "org1", "project", "", b.ID, nil, &cors, "user")
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		must(t, err)
	}
	actual, err := f.m.ResolveBucket(ctx, "org1", "project", "", b.ID)
	must(t, err)
	if !actual.Public || len(actual.CORS) != 1 {
		t.Fatalf("lost concurrent patch %+v", actual)
	}
}

func TestProjectDeleteDoesNotRequireLiveSource(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	os := f.st.Org("org1")
	app := &core.Service{ID: "app", ProjectID: "project", Source: core.Source{Type: core.SourceImage, Image: "whoami"}}
	must(t, os.CreateService(ctx, app))
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "assets"}, "user")
	must(t, err)
	_, err = f.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: app.ID, Bucket: b.ID, Permission: "read"}, "user")
	must(t, err)
	must(t, os.MarkProjectDeleting(ctx, "project"))
	must(t, f.st.System().SetNodeStatus(ctx, "node1", core.NodeOffline, time.Now()))
	_, err = f.m.ServiceDeleting(ctx, os, app)
	must(t, err)
}

func previewStorageFixture(t *testing.T, f *fixture) (*Bucket, *Bucket, *Binding) {
	t.Helper()
	ctx := context.Background()
	os := f.st.Org("org1")
	app := &core.Service{ID: "app", ProjectID: "project", Source: core.Source{Type: core.SourceImage, Image: "whoami"}}
	must(t, os.CreateService(ctx, app))
	b, err := f.m.CreateBucket(ctx, "org1", "project", f.preview.ID, BucketInput{Name: "preview-assets"}, "user")
	must(t, err)
	_, err = f.m.SetBucketSettings(ctx, "org1", "project", f.preview.ID, b.ID, BucketSettings{Public: true}, "user")
	must(t, err)
	must(t, f.c.Write(ctx, b.Name, Object{Key: "preview.txt"}, strings.NewReader("preview")))
	binding, err := f.m.Bind(ctx, "org1", "project", f.preview.ID, BindingInput{ServiceID: app.ID, Bucket: b.ID, Permission: "write"}, "user")
	must(t, err)
	prodBucket, err := f.m.CreateBucket(ctx, "org1", "project", f.prod.ID, BucketInput{Name: "prod-assets"}, "user")
	must(t, err)
	must(t, f.c.Write(ctx, prodBucket.Name, Object{Key: "prod.txt"}, strings.NewReader("prod")))
	return b, prodBucket, binding
}

func TestArchiveDestroysPreviewStorage(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	os := f.st.Org("org1")
	b, prodBucket, _ := previewStorageFixture(t, f)
	run, err := f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.project": "project", "berth.service": "app", "berth.env": f.preview.ID}})
	must(t, err)
	if run == nil || run.Env["BERTH_S3_BUCKET"] != b.Name {
		t.Fatal("preview binding was not injected before archive")
	}
	must(t, os.UpdateEnvironmentStatus(ctx, f.preview.ID, core.EnvActive, core.EnvArchiving, "", time.Time{}))
	if _, err = f.m.Get(ctx, "org1", "project", f.preview.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("archiving environment still accessible")
	}
	must(t, f.m.Reclaim(ctx, "org1", f.preview.ID))

	buckets, err := f.c.Buckets(ctx)
	must(t, err)
	if slices.Contains(buckets, b.Name) {
		t.Fatal("preview bucket survived archive")
	}
	if !slices.Contains(buckets, prodBucket.Name) || f.c.objects[prodBucket.Name]["prod.txt"].body != "prod" {
		t.Fatal("production bucket or object was touched")
	}
	if len(f.c.revoked) != 1 || f.c.settings[b.Name].Public {
		t.Fatal("archive left credentials or anonymous access")
	}
	run, err = f.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.project": "project", "berth.service": "app", "berth.env": f.preview.ID}})
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
	if run != nil && run.Env["BERTH_S3_BUCKET"] != "" {
		t.Fatal("archived binding still injects variables")
	}

	must(t, os.UpdateEnvironmentStatus(ctx, f.preview.ID, core.EnvArchiving, core.EnvArchived, "", time.Time{}))
	must(t, os.UpdateEnvironmentStatus(ctx, f.preview.ID, core.EnvArchived, core.EnvActive, "", time.Now()))
	v, err := f.m.Get(ctx, "org1", "project", f.preview.ID)
	must(t, err)
	if len(v.Buckets) != 0 || len(v.Bindings) != 0 {
		t.Fatal("previous generation resurfaced")
	}
	if _, err = f.m.ResolveBucket(ctx, "org1", "project", f.preview.ID, b.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("destroyed bucket could be resolved")
	}
	if _, err = f.m.CreateBucket(ctx, "org1", "project", f.preview.ID, BucketInput{Name: b.Name}, "user"); err != nil {
		t.Fatalf("resumed preview could not recreate its bucket: %v", err)
	}
}

func TestArchiveBackendErrorKeepsRecordsAndRetries(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	os := f.st.Org("org1")
	b, _, _ := previewStorageFixture(t, f)
	must(t, os.UpdateEnvironmentStatus(ctx, f.preview.ID, core.EnvActive, core.EnvArchiving, "", time.Time{}))
	f.c.deleteErr = errors.New("backend unavailable")
	if err := f.m.Reclaim(ctx, "org1", f.preview.ID); err == nil {
		t.Fatal("backend failure reported as success")
	}
	d, err := load(ctx, os, "project")
	must(t, err)
	if !slices.ContainsFunc(d.Buckets, func(x Bucket) bool { return x.ID == b.ID }) {
		t.Fatal("bucket record dropped while backend still holds it")
	}
	buckets, err := f.c.Buckets(ctx)
	must(t, err)
	if !slices.Contains(buckets, b.Name) {
		t.Fatal("bucket removed despite backend failure")
	}
	f.c.deleteErr = nil
	must(t, f.m.Reclaim(ctx, "org1", f.preview.ID))
	must(t, f.m.Reclaim(ctx, "org1", f.preview.ID))
	d, err = load(ctx, os, "project")
	must(t, err)
	if slices.ContainsFunc(d.Buckets, func(x Bucket) bool { return x.EnvironmentID == f.preview.ID }) {
		t.Fatal("preview bucket record survived a completed reclaim")
	}
	buckets, err = f.c.Buckets(ctx)
	must(t, err)
	if slices.Contains(buckets, b.Name) {
		t.Fatal("preview bucket survived a retried reclaim")
	}
}

func TestArchiveWaitsForOfflineSourceRevocation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	os := f.st.Org("org1")
	b, err := f.m.CreateBucket(ctx, "org1", "project", f.preview.ID, BucketInput{Name: "preview-assets"}, "user")
	must(t, err)
	_, err = f.m.SetBucketSettings(ctx, "org1", "project", f.preview.ID, b.ID, BucketSettings{Public: true}, "user")
	must(t, err)
	must(t, os.UpdateEnvironmentStatus(ctx, f.preview.ID, core.EnvActive, core.EnvArchiving, "", time.Time{}))
	must(t, f.st.System().SetNodeStatus(ctx, "node1", core.NodeOffline, time.Now()))
	if err = f.m.Reclaim(ctx, "org1", f.preview.ID); err == nil {
		t.Fatal("archive succeeded without clearing backend public policy")
	}
}

func TestReplicaRejectsActualSharedEndpointAsItsOwnDestination(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.live(t)
	b, err := f.m.CreateBucket(ctx, "org1", "project", f.preview.ID, BucketInput{Name: "preview-assets"}, "user")
	must(t, err)
	os := f.st.Org("org1")
	d, err := load(ctx, os, "project")
	must(t, err)
	d.DefaultDomain = "s3-collision-random.acme.example.com"
	must(t, f.m.save(ctx, os, "project", d))
	_, err = f.m.AddReplica(ctx, "org1", "project", f.preview.ID, ReplicaInput{Mode: "s3", SourceBucket: b.ID, Endpoint: "https://S3-COLLISION-RANDOM.ACME.EXAMPLE.COM", AccessKey: "key", SecretKey: "secret"}, "user")
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Field != "endpoint" {
		t.Fatalf("self destination accepted: %v", err)
	}
}
