package staticstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/secrets"
)

type fakeInternalS3 struct {
	status  map[string]string // org/project -> none|provisioning|ready|error
	buckets map[string]bool   // org/project/bucket
	objects map[string][]byte
}

func newFakeInternalS3() *fakeInternalS3 {
	return &fakeInternalS3{
		status:  map[string]string{},
		buckets: map[string]bool{},
		objects: map[string][]byte{},
	}
}

func (f *fakeInternalS3) PrepareStaticBucket(_ context.Context, orgID, projectID, bucket string, autoEnable bool, _ string) (*core.StaticStoragePrepareResult, error) {
	pk := orgID + "/" + projectID
	st := f.status[pk]
	if st == "" {
		st = "none"
	}
	res := &core.StaticStoragePrepareResult{Status: st, Enabled: st != "none", Bucket: bucket}
	if st == "none" {
		if !autoEnable {
			return nil, invalid("backend", "storage disabled")
		}
		f.status[pk] = "provisioning"
		res.Status = "provisioning"
		res.Enabled = true
		res.AutoEnabled = true
		return res, nil
	}
	if st == "provisioning" {
		return res, nil
	}
	if st == "error" {
		return res, errors.New("storage failed")
	}
	if f.buckets[pk+"/"+bucket] {
		res.BucketBound = true
		return res, nil
	}
	if !autoEnable {
		return nil, invalid("bucket", "bucket not found")
	}
	f.buckets[pk+"/"+bucket] = true
	res.BucketBound = true
	res.BucketCreated = true
	return res, nil
}

func (f *fakeInternalS3) EnsureStaticBucket(_ context.Context, orgID, projectID, bucket, _ string) error {
	pk := orgID + "/" + projectID
	if f.status[pk] != "ready" {
		return errors.New("storage not ready")
	}
	f.buckets[pk+"/"+bucket] = true
	return nil
}

func (f *fakeInternalS3) VerifyStaticBucket(_ context.Context, orgID, projectID, bucket string) error {
	if !f.buckets[orgID+"/"+projectID+"/"+bucket] {
		return invalid("bucket", "bucket not found")
	}
	return nil
}

func (f *fakeInternalS3) PutStaticObject(_ context.Context, orgID, projectID, bucket, key string, r io.Reader, _ int64) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.objects[orgID+"/"+projectID+"/"+bucket+"/"+key] = b
	return nil
}

func (f *fakeInternalS3) OpenStaticObject(_ context.Context, orgID, projectID, bucket, key string) (io.ReadCloser, error) {
	b, ok := f.objects[orgID+"/"+projectID+"/"+bucket+"/"+key]
	if !ok {
		return nil, core.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f *fakeInternalS3) DeleteStaticObject(_ context.Context, orgID, projectID, bucket, key string) error {
	delete(f.objects, orgID+"/"+projectID+"/"+bucket+"/"+key)
	return nil
}

type fakeExternalS3 struct {
	buckets map[string]bool
	objects map[string][]byte
}

func (f *fakeExternalS3) BucketExists(_ context.Context, bucket string) (bool, error) {
	return f.buckets[bucket], nil
}

func (f *fakeExternalS3) Put(_ context.Context, bucket, key string, r io.Reader, _ int64) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.objects[bucket+"/"+key] = b
	return nil
}

func (f *fakeExternalS3) Get(_ context.Context, bucket, key string) (io.ReadCloser, error) {
	b, ok := f.objects[bucket+"/"+key]
	if !ok {
		return nil, core.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f *fakeExternalS3) Delete(_ context.Context, bucket, key string) error {
	delete(f.objects, bucket+"/"+key)
	return nil
}

func setupManager(t *testing.T) (*Manager, *fakeInternalS3, *fakeExternalS3, string) {
	t.Helper()
	st := memstore.New()
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		t.Fatal(err)
	}
	box, err := secrets.New(kek, st.System())
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org_test1"
	okKey, err := box.NewOrgKey(orgID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.System().CreateOrg(context.Background(), &core.Org{ID: orgID, Slug: "test", Name: "Test", CreatedAt: time.Now()}, "usr_owner", okKey); err != nil {
		t.Fatal(err)
	}
	is3 := newFakeInternalS3()
	es3 := &fakeExternalS3{buckets: map[string]bool{"sites-ext": true}, objects: map[string][]byte{}}
	mgr := New(Config{
		DataDir: t.TempDir(),
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "s3.example.com":
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			case "internal.local":
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			case "metadata.local":
				return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
			default:
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			}
		},
		LocalAddrs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("198.51.100.10")} },
		ExternalS3Factory: func(_ *core.StaticStorageConfig, _ string) (ExternalS3, error) {
			return es3, nil
		},
	}, st, box, is3)
	return mgr, is3, es3, orgID
}

func writeSampleBundle(t *testing.T, content string) (string, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sample.site")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(sum[:])
}

func TestLocalBackendRoundTrip(t *testing.T) {
	ctx := context.Background()
	mgr, _, _, orgID := setupManager(t)

	cfg, err := mgr.PlatformConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Backend != core.StaticStorageLocal || cfg.RetainCount != core.DefaultStaticRetainCount {
		t.Fatalf("unexpected default platform config: %+v", cfg)
	}

	src, sum := writeSampleBundle(t, "local-site-packfile-bytes")
	loc, err := mgr.PutFile(ctx, orgID, "dep_1", src, sum)
	if err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if loc.Backend != core.StaticStorageLocal || loc.SizeBytes != int64(len("local-site-packfile-bytes")) || loc.SHA256 != sum {
		t.Fatalf("unexpected PutFile result: %+v", loc)
	}

	bundle := &core.StaticBundle{DeploymentID: "dep_1", OrgID: orgID, Backend: loc.Backend, StorageKey: loc.StorageKey}
	rc, err := mgr.Open(ctx, bundle)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "local-site-packfile-bytes" {
		t.Fatalf("Open got %q", got)
	}

	if err := mgr.Delete(ctx, bundle); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := mgr.Open(ctx, bundle); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestInternalS3BackendRoundTripAndCrossOrgIsolation(t *testing.T) {
	ctx := context.Background()
	mgr, is3, _, orgID := setupManager(t)

	is3.status[orgID+"/prj_1"] = "ready"
	is3.buckets[orgID+"/prj_1/static-assets"] = true
	is3.status["org_other/prj_2"] = "ready"
	is3.buckets["org_other/prj_2/other-bucket"] = true

	// Org override always forces vaultOrg = orgID, so attempting to reference another org's project fails.
	if _, _, err := mgr.PutOrgConfig(ctx, orgID, ConfigInput{
		Backend:   core.StaticStorageInternalS3,
		OrgID:     "org_other",
		ProjectID: "prj_2",
		Bucket:    "other-bucket",
	}, "usr_1"); err == nil {
		t.Fatal("expected org override to refuse another org's VaultS3 project")
	}

	cfg, prep, err := mgr.PutOrgConfig(ctx, orgID, ConfigInput{
		Backend:     core.StaticStorageInternalS3,
		ProjectID:   "prj_1",
		Bucket:      "static-assets",
		Prefix:      "bundles",
		RetainCount: 3,
	}, "usr_1")
	if err != nil {
		t.Fatalf("PutOrgConfig internal_s3: %v", err)
	}
	if cfg.RetainCount != 3 || cfg.Bucket != "static-assets" || !prep.BucketBound {
		t.Fatalf("unexpected org config: %+v prep=%+v", cfg, prep)
	}

	src, sum := writeSampleBundle(t, "vaults3-packfile")
	loc, err := mgr.PutFile(ctx, orgID, "dep_2", src, sum)
	if err != nil {
		t.Fatalf("PutFile internal_s3: %v", err)
	}
	if loc.Backend != core.StaticStorageInternalS3 {
		t.Fatalf("backend = %s, want internal_s3", loc.Backend)
	}

	bundle := &core.StaticBundle{DeploymentID: "dep_2", OrgID: orgID, Backend: loc.Backend, StorageKey: loc.StorageKey}
	rc, err := mgr.Open(ctx, bundle)
	if err != nil {
		t.Fatalf("Open internal_s3: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "vaults3-packfile" {
		t.Fatalf("got %q", got)
	}

	// Switching org back to local does not break reading/deleting existing internal_s3 bundles!
	if err := mgr.DeleteOrgConfig(ctx, orgID); err != nil {
		t.Fatal(err)
	}
	rc2, err := mgr.Open(ctx, bundle)
	if err != nil {
		t.Fatalf("Open internal_s3 after DeleteOrgConfig: %v", err)
	}
	rc2.Close()
	if err := mgr.Delete(ctx, bundle); err != nil {
		t.Fatalf("Delete internal_s3: %v", err)
	}
}

func TestInternalS3AutoEnableAndServiceBindingStates(t *testing.T) {
	ctx := context.Background()
	mgr, is3, _, orgID := setupManager(t)

	// 1. Storage not enabled yet: fails without AutoEnableStorage, succeeds with AutoEnableStorage=true.
	sc := &core.StaticConfig{
		StorageBackend:    core.StaticStorageInternalS3,
		StorageBucket:     "static-sites",
		AutoEnableStorage: false,
	}
	if _, err := mgr.PrepareServiceStorage(ctx, orgID, "prj_new", sc, "usr_1"); err == nil {
		t.Fatal("expected error when storage is disabled and auto_enable_storage is false")
	}

	sc.AutoEnableStorage = true
	prep, err := mgr.PrepareServiceStorage(ctx, orgID, "prj_new", sc, "usr_1")
	if err != nil {
		t.Fatalf("PrepareServiceStorage auto-enable: %v", err)
	}
	if !prep.AutoEnabled || prep.Status != "provisioning" || prep.BucketBound {
		t.Fatalf("unexpected auto-enable result: %+v", prep)
	}

	// 2. While provisioning, re-saving desired bucket succeeds cleanly.
	sc.StorageBucket = "marketing-assets"
	prep2, err := mgr.PrepareServiceStorage(ctx, orgID, "prj_new", sc, "usr_1")
	if err != nil || prep2.Status != "provisioning" {
		t.Fatalf("PrepareServiceStorage while provisioning: prep=%+v err=%v", prep2, err)
	}

	// 3. Once VaultS3 becomes ready, PutFileForService ensures bucket creation and uploads cleanly!
	is3.status[orgID+"/prj_new"] = "ready"
	src, sum := writeSampleBundle(t, "service-vaults3-packfile")
	loc, err := mgr.PutFileForService(ctx, orgID, "prj_new", "dep_svc1", src, sum, sc, "usr_1")
	if err != nil {
		t.Fatalf("PutFileForService: %v", err)
	}
	if loc.Backend != core.StaticStorageInternalS3 || !is3.buckets[orgID+"/prj_new/marketing-assets"] {
		t.Fatalf("expected internal_s3 bucket created and bound, loc=%+v", loc)
	}
}

func TestExternalS3SSRFAndSecretPersistence(t *testing.T) {
	ctx := context.Background()
	mgr, _, _, orgID := setupManager(t)

	// SSRF: reject loopback, link-local metadata, private IP, HTTP.
	for _, bad := range []string{
		"http://s3.example.com",
		"https://internal.local",
		"https://metadata.local",
		"https://10.0.0.1",
		"https://198.51.100.10", // panel host IP
	} {
		_, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{
			Backend:   core.StaticStorageExternalS3,
			Endpoint:  bad,
			Bucket:    "sites-ext",
			AccessKey: "AKIA123",
			SecretKey: "super-secret-key-1234567890",
		}, "usr_admin")
		if err == nil {
			t.Fatalf("expected SSRF/scheme rejection for %s", bad)
		}
	}

	// Valid external S3 platform config.
	cfg, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{
		Backend:     core.StaticStorageExternalS3,
		Endpoint:    "https://s3.example.com",
		Bucket:      "sites-ext",
		Region:      "auto",
		Prefix:      "prod",
		AccessKey:   "AKIA123",
		SecretKey:   "super-secret-key-1234567890",
		RetainCount: 7,
	}, "usr_admin")
	if err != nil {
		t.Fatalf("PutPlatformConfig external_s3: %v", err)
	}
	if cfg.SecretLast4 != "7890" {
		t.Fatalf("SecretLast4 = %q, want 7890", cfg.SecretLast4)
	}

	// Updating without resupplying secret_key preserves existing encrypted secret.
	cfg2, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{
		Backend:     core.StaticStorageExternalS3,
		Endpoint:    "https://s3.example.com",
		Bucket:      "sites-ext",
		Region:      "auto",
		Prefix:      "prod-v2",
		AccessKey:   "AKIA123",
		RetainCount: 8,
	}, "usr_admin")
	if err != nil {
		t.Fatalf("PutPlatformConfig keep secret: %v", err)
	}
	if cfg2.SecretLast4 != "7890" || cfg2.RetainCount != 8 {
		t.Fatalf("unexpected updated config: %+v", cfg2)
	}

	// P0-2: Changing endpoint or access_key without re-entering secret_key MUST be rejected!
	if _, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{
		Backend:   core.StaticStorageExternalS3,
		Endpoint:  "https://s3.example.com:8443",
		Bucket:    "sites-ext",
		Region:    "auto",
		AccessKey: "AKIA123",
	}, "usr_admin"); err == nil {
		t.Fatal("expected secret_key re-entry error when endpoint changes")
	}
	if _, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{
		Backend:   core.StaticStorageExternalS3,
		Endpoint:  "https://s3.example.com",
		Bucket:    "sites-ext",
		Region:    "auto",
		AccessKey: "AKIA_DIFFERENT",
	}, "usr_admin"); err == nil {
		t.Fatal("expected secret_key re-entry error when access_key changes")
	}

	// DirectUploadTarget decrypts the secret for builder use over mTLS.
	target, upLoc, ok, err := mgr.DirectUploadTarget(ctx, orgID, "dep_3")
	if err != nil || !ok {
		t.Fatalf("DirectUploadTarget: ok=%v err=%v", ok, err)
	}
	if target.GetSecretKey() != "super-secret-key-1234567890" || upLoc.StorageKey != "prod-v2/"+orgID+"/dep_3.site" || len(upLoc.MetaCipher) == 0 {
		t.Fatalf("unexpected direct target: loc=%+v secret=%s", upLoc, target.GetSecretKey())
	}

	// Service override to local suppresses DirectUploadTargetForService.
	if _, _, ok, err := mgr.DirectUploadTargetForService(ctx, orgID, "dep_3", &core.StaticConfig{StorageBackend: core.StaticStorageLocal}); err != nil || ok {
		t.Fatalf("expected no external S3 target when service overrides to local: ok=%v err=%v", ok, err)
	}

	// Put / Open / Delete through external_s3.
	src, sum := writeSampleBundle(t, "external-s3-packfile")
	loc, err := mgr.PutFile(ctx, orgID, "dep_4", src, sum)
	if err != nil || loc.Backend != core.StaticStorageExternalS3 {
		t.Fatalf("PutFile external_s3: loc=%+v err=%v", loc, err)
	}
	b := &core.StaticBundle{
		DeploymentID:      "dep_4",
		OrgID:             orgID,
		Backend:           loc.Backend,
		StorageKey:        loc.StorageKey,
		StorageMetaCipher: loc.MetaCipher,
		StorageMetaNonce:  loc.MetaNonce,
	}
	rc, err := mgr.Open(ctx, b)
	if err != nil {
		t.Fatalf("Open external_s3: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "external-s3-packfile" {
		t.Fatalf("got %q", got)
	}
	if err := mgr.Delete(ctx, b); err != nil {
		t.Fatalf("Delete external_s3: %v", err)
	}

	// P1-12: Explicit service external_s3 override must NEVER silently fall back to local/internal_s3.
	if _, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{Backend: core.StaticStorageLocal}, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	extSvc := &core.StaticConfig{StorageBackend: core.StaticStorageExternalS3}
	if _, err := mgr.PutFileForService(ctx, orgID, "prj_1", "dep_5", src, sum, extSvc, "usr_1"); err == nil {
		t.Fatal("expected explicit error when service requests external_s3 but none is configured")
	}
	if _, _, _, err := mgr.DirectUploadTargetForService(ctx, orgID, "dep_5", extSvc); err == nil {
		t.Fatal("expected DirectUploadTargetForService error when service requests unconfigured external_s3")
	}
}

func TestExternalS3PreservesBundleLocationAcrossConfigChanges(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		t.Fatal(err)
	}
	box, err := secrets.New(kek, st.System())
	if err != nil {
		t.Fatal(err)
	}
	orgID := "org_ext_migrate"
	okKey, err := box.NewOrgKey(orgID)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.System().CreateOrg(ctx, &core.Org{ID: orgID, Slug: "extmig", Name: "ExtMig", CreatedAt: time.Now()}, "usr_owner", okKey); err != nil {
		t.Fatal(err)
	}

	// Separate fake S3 backends keyed by endpoint + credentials to prove requests target the original location.
	storeA := &fakeExternalS3{buckets: map[string]bool{"bucket-a": true}, objects: map[string][]byte{}}
	storeB := &fakeExternalS3{buckets: map[string]bool{"bucket-b": true}, objects: map[string][]byte{}}
	storeOrg := &fakeExternalS3{buckets: map[string]bool{"bucket-org": true}, objects: map[string][]byte{}}

	is3 := newFakeInternalS3()
	is3.status[orgID+"/prj_1"] = "ready"
	is3.buckets[orgID+"/prj_1/static-sites"] = true

	mgr := New(Config{
		DataDir: t.TempDir(),
		LookupIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		LocalAddrs: func() []netip.Addr { return nil },
		ExternalS3Factory: func(cfg *core.StaticStorageConfig, secretKey string) (ExternalS3, error) {
			switch {
			case cfg.Endpoint == "https://s3-a.example.com" && cfg.AccessKey == "AKIA_A" && secretKey == "secret-key-alpha-1234567890":
				return storeA, nil
			case cfg.Endpoint == "https://s3-b.example.com" && cfg.AccessKey == "AKIA_B" && secretKey == "secret-key-bravo-0987654321":
				return storeB, nil
			case cfg.Endpoint == "https://s3-org.example.com" && cfg.AccessKey == "AKIA_ORG" && secretKey == "secret-key-org-override-1234":
				return storeOrg, nil
			default:
				return nil, errors.New("unexpected external S3 endpoint or credentials: " + cfg.Endpoint + " " + cfg.AccessKey)
			}
		},
	}, st, box, is3)

	// 1. Configure external S3 A on platform and upload bundle A via PutFile and bundle A2 via DirectUploadTarget.
	if _, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{
		Backend:   core.StaticStorageExternalS3,
		Endpoint:  "https://s3-a.example.com",
		Bucket:    "bucket-a",
		Region:    "us-east-1",
		Prefix:    "pfx-a",
		AccessKey: "AKIA_A",
		SecretKey: "secret-key-alpha-1234567890",
	}, "usr_admin"); err != nil {
		t.Fatalf("PutPlatformConfig A: %v", err)
	}

	srcA, sumA := writeSampleBundle(t, "bundle-stored-in-config-A")
	locA, err := mgr.PutFile(ctx, orgID, "dep_a1", srcA, sumA)
	if err != nil {
		t.Fatalf("PutFile A: %v", err)
	}
	bundleA := &core.StaticBundle{
		DeploymentID:      "dep_a1",
		OrgID:             orgID,
		Backend:           locA.Backend,
		StorageKey:        locA.StorageKey,
		StorageMetaCipher: locA.MetaCipher,
		StorageMetaNonce:  locA.MetaNonce,
	}

	// Ensure StaticBundle JSON marshaling never leaks sealed credentials.
	if rawJSON, err := json.Marshal(bundleA); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(rawJSON), "secret-key-alpha") || strings.Contains(string(rawJSON), "StorageMeta") {
		t.Fatalf("StaticBundle JSON leaked storage meta: %s", rawJSON)
	}

	// Simulate builder direct upload under config A.
	upTarget, locA2, ok, err := mgr.DirectUploadTarget(ctx, orgID, "dep_a2")
	if err != nil || !ok {
		t.Fatalf("DirectUploadTarget A: ok=%v err=%v", ok, err)
	}
	if err := storeA.Put(ctx, upTarget.GetBucket(), locA2.StorageKey, strings.NewReader("direct-bundle-A2"), int64(len("direct-bundle-A2"))); err != nil {
		t.Fatal(err)
	}
	bundleA2 := &core.StaticBundle{
		DeploymentID:      "dep_a2",
		OrgID:             orgID,
		Backend:           locA2.Backend,
		StorageKey:        locA2.StorageKey,
		StorageMetaCipher: locA2.MetaCipher,
		StorageMetaNonce:  locA2.MetaNonce,
	}

	assertStillAccessible := func(stage string, b *core.StaticBundle, wantBody string) {
		t.Helper()
		rc, err := mgr.Open(ctx, b)
		if err != nil {
			t.Fatalf("%s: Open failed: %v", stage, err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || string(got) != wantBody {
			t.Fatalf("%s: Open got %q err=%v, want %q", stage, got, err, wantBody)
		}
		ft, key, ok, err := mgr.DirectFetchTarget(ctx, b)
		if err != nil || !ok {
			t.Fatalf("%s: DirectFetchTarget failed: ok=%v err=%v", stage, ok, err)
		}
		if ft.GetEndpoint() != "https://s3-a.example.com" || ft.GetBucket() != "bucket-a" || ft.GetRegion() != "us-east-1" ||
			ft.GetAccessKey() != "AKIA_A" || ft.GetSecretKey() != "secret-key-alpha-1234567890" || key != b.StorageKey {
			t.Fatalf("%s: DirectFetchTarget mismatch: target=%+v key=%q", stage, ft, key)
		}
	}

	// 2. Change platform config to external S3 B (different endpoint, bucket, region, prefix, credentials).
	if _, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{
		Backend:   core.StaticStorageExternalS3,
		Endpoint:  "https://s3-b.example.com",
		Bucket:    "bucket-b",
		Region:    "eu-west-1",
		Prefix:    "pfx-b",
		AccessKey: "AKIA_B",
		SecretKey: "secret-key-bravo-0987654321",
	}, "usr_admin"); err != nil {
		t.Fatalf("PutPlatformConfig B: %v", err)
	}
	assertStillAccessible("after platform change to B", bundleA, "bundle-stored-in-config-A")
	assertStillAccessible("after platform change to B (direct)", bundleA2, "direct-bundle-A2")

	// 3. Add an org override to a third external S3 config.
	if _, _, err := mgr.PutOrgConfig(ctx, orgID, ConfigInput{
		Backend:   core.StaticStorageExternalS3,
		Endpoint:  "https://s3-org.example.com",
		Bucket:    "bucket-org",
		Region:    "ap-southeast-1",
		AccessKey: "AKIA_ORG",
		SecretKey: "secret-key-org-override-1234",
	}, "usr_owner"); err != nil {
		t.Fatalf("PutOrgConfig external_s3: %v", err)
	}
	assertStillAccessible("after org external_s3 override", bundleA, "bundle-stored-in-config-A")

	// 4. Switch org override to internal_s3, then remove override and switch platform to local.
	if _, _, err := mgr.PutOrgConfig(ctx, orgID, ConfigInput{
		Backend:   core.StaticStorageInternalS3,
		ProjectID: "prj_1",
		Bucket:    "static-sites",
	}, "usr_owner"); err != nil {
		t.Fatalf("PutOrgConfig internal_s3: %v", err)
	}
	assertStillAccessible("after org switch to internal_s3", bundleA, "bundle-stored-in-config-A")

	if err := mgr.DeleteOrgConfig(ctx, orgID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.PutPlatformConfig(ctx, ConfigInput{Backend: core.StaticStorageLocal}, "usr_admin"); err != nil {
		t.Fatalf("PutPlatformConfig local: %v", err)
	}
	assertStillAccessible("after platform switch to local", bundleA, "bundle-stored-in-config-A")
	assertStillAccessible("after platform switch to local (direct)", bundleA2, "direct-bundle-A2")

	// 5. Delete still targets storeA / bucket-a and removes both objects cleanly.
	if err := mgr.Delete(ctx, bundleA); err != nil {
		t.Fatalf("Delete bundleA after switching to local: %v", err)
	}
	if err := mgr.Delete(ctx, bundleA2); err != nil {
		t.Fatalf("Delete bundleA2 after switching to local: %v", err)
	}
	if len(storeA.objects) != 0 {
		t.Fatalf("expected storeA empty after Delete, still has %d objects", len(storeA.objects))
	}
}

func TestBlockedIPUsesSharedNonPublicGuard(t *testing.T) {
	for _, raw := range []string{
		"168.63.129.16",
		"169.254.169.254",
		"100.100.100.200",
		"fd00:ec2::254",
		"2002:a00:1::1",
		"64:ff9b:1::1",
		"2001::1",
	} {
		if !blockedIP(netip.MustParseAddr(raw), nil) {
			t.Fatalf("blockedIP(%s) = false, want true", raw)
		}
	}
	if blockedIP(netip.MustParseAddr("93.184.216.34"), nil) {
		t.Fatal("blockedIP rejected public IP 93.184.216.34")
	}
}

func TestExternalS3ClientCachedByFingerprint(t *testing.T) {
	mgr := New(Config{DataDir: t.TempDir()}, memstore.New(), nil, nil)
	cfgA := &core.StaticStorageConfig{
		Endpoint:  "https://s3.example.com",
		Region:    "us-east-1",
		AccessKey: "AKIA_ONE",
	}
	c1, err := mgr.newExternalS3(cfgA, "secret-1")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := mgr.newExternalS3(cfgA, "secret-1")
	if err != nil {
		t.Fatal(err)
	}
	if c1.(*minioExternalS3).c != c2.(*minioExternalS3).c {
		t.Fatal("expected identical endpoint/credentials to reuse cached minio.Client")
	}
	c3, err := mgr.newExternalS3(cfgA, "secret-2")
	if err != nil {
		t.Fatal(err)
	}
	if c1.(*minioExternalS3).c == c3.(*minioExternalS3).c {
		t.Fatal("expected different secret key to produce a distinct minio.Client")
	}
}

func TestCopyFileAtomicRepeatLeavesNoTempFiles(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src.site")
	if err := os.WriteFile(src, []byte("bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for range 2 { // the second copy links onto the same inode
		if err := copyFileAtomic(src, filepath.Join(dir, "b.site")); err != nil {
			t.Fatal(err)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "b.site" {
		t.Fatalf("files after repeated copies: %v", left)
	}
}
