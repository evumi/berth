package disaster

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/registry"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type recoveryFixture struct {
	dir                     string
	db                      *sqlite.DB
	key                     []byte
	org, project, env, user string
	clientCert              []byte
}

func fixture(t *testing.T) recoveryFixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := sqlite.Open(freshTestDB(t, filepath.Join(dir, "berth.db")))
	must(t, err)
	t.Cleanup(func() { db.Close() })
	box, err := secrets.Open(filepath.Join(dir, "master.key"), db.System())
	must(t, err)
	password, err := auth.HashPassword("recovery-test-passphrase")
	must(t, err)
	u := &core.User{Email: "recovery@example.test", Name: "Recovery", PasswordHash: password}
	must(t, db.System().CreateUser(ctx, u))
	o := &core.Org{ID: "org_recovery", Slug: "recovery", Name: "Recovery"}
	dek, err := box.NewOrgKey(o.ID)
	must(t, err)
	must(t, db.System().CreateOrg(ctx, o, u.ID, dek))
	p := &core.Project{Slug: "app", Name: "App"}
	env, err := db.Org(o.ID).CreateProject(ctx, p)
	must(t, err)
	v := &core.Variable{OrgID: o.ID, ProjectID: p.ID, EnvironmentID: env.ID, Key: "API_TOKEN"}
	must(t, box.EncryptVariable(ctx, v, []byte("private-restored-value")))
	must(t, db.Org(o.ID).SetVariable(ctx, v))
	ca, err := agentsrv.LoadOrCreateCA(filepath.Join(dir, "ca"))
	must(t, err)
	// Preserve a previously issued agent certificate, then verify it against the restored CA.
	nodeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, nodeKey)
	must(t, err)
	cert, err := ca.SignNode(csr, "node_recovery")
	must(t, err)
	must(t, db.System().UpsertNode(ctx, &core.Node{ID: "node_recovery", Name: "recovery", CertSerial: cert.SerialNumber.String(), Worker: true, Status: core.NodeOnline}))
	crt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	key := make([]byte, 32)
	_, err = rand.Read(key)
	must(t, err)
	must(t, os.Mkdir(filepath.Join(dir, "gate"), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "gate", "signing.key"), bytes.Repeat([]byte{7}, 32), 0600))
	must(t, os.WriteFile(filepath.Join(dir, "not-a-backup-secret"), []byte("excluded"), 0600))
	return recoveryFixture{dir: dir, db: db, key: key, org: o.ID, project: p.ID, env: env.ID, user: u.ID, clientCert: crt}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestControlPlaneRestorePreservesIdentityAndSecrets(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	archive := filepath.Join(t.TempDir(), "backup.bdr")
	m, err := Create(ctx, f.dir, archive, f.key, "test-version")
	must(t, err)
	if m.Version != "test-version" || len(m.Files) < 5 {
		t.Fatalf("manifest: %+v", m)
	}
	dest := filepath.Join(t.TempDir(), "restored")
	_, err = Restore(ctx, archive, dest, f.key)
	must(t, err)
	if _, err = os.Stat(filepath.Join(dest, "not-a-backup-secret")); !os.IsNotExist(err) {
		t.Fatal("copied a file outside the recovery allowlist")
	}
	db, err := sqlite.Open(filepath.Join(dest, "berth.db"))
	must(t, err)
	defer db.Close()
	u, err := db.System().UserByEmail(ctx, "recovery@example.test")
	must(t, err)
	ok, err := auth.VerifyPassword(u.PasswordHash, "recovery-test-passphrase")
	must(t, err)
	if !ok || u.ID != f.user {
		t.Fatal("restored login identity changed")
	}
	box, err := secrets.Open(filepath.Join(dest, "master.key"), db.System())
	must(t, err)
	values, _, err := box.Resolve(ctx, db.Org(f.org), f.env, "")
	must(t, err)
	if values["API_TOKEN"] != "private-restored-value" {
		t.Fatal("restored variables could not be decrypted")
	}
	ca, err := agentsrv.LoadOrCreateCA(filepath.Join(dest, "ca"))
	must(t, err)
	b, _ := pem.Decode(f.clientCert)
	if b == nil {
		t.Fatal("missing client certificate")
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	must(t, err)
	_, err = cert.Verify(x509.VerifyOptions{Roots: ca.Pool(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	must(t, err)
	node, err := db.System().Node(ctx, "node_recovery")
	must(t, err)
	if node.CertSerial != cert.SerialNumber.String() {
		t.Fatal("restored node certificate identity changed")
	}
	for _, entry := range m.Files {
		st, err := os.Stat(filepath.Join(dest, filepath.FromSlash(entry.Path)))
		must(t, err)
		if st.Mode().Perm() != 0600 {
			t.Errorf("permissions %s: %o", entry.Path, st.Mode().Perm())
		}
	}
	if _, err = Restore(ctx, archive, dest, f.key); err == nil {
		t.Fatal("overwrote an existing restore destination")
	}
}

func TestRestorePreservesDNSAndObjectStorageCredentials(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	box, err := secrets.Open(filepath.Join(f.dir, "master.key"), f.db.System())
	must(t, err)
	platformPlain := []byte(`{"kind":"cloudflare","token":"platform-dns-fixture"}`)
	projectPlain := []byte(`{"kind":"alidns","key_id":"project-id","key_secret":"project-dns-fixture"}`)
	platformProvider := store.DNSProvider{ID: "dns_platform", Name: "Platform DNS", Kind: "cloudflare"}
	platformProvider.Cipher, platformProvider.Nonce, err = box.SealCertKey("dns-provider/platform/"+platformProvider.ID, platformPlain)
	must(t, err)
	platform := &store.HTTPSConfig{DefaultProviderID: platformProvider.ID, Providers: []store.DNSProvider{platformProvider}}
	must(t, f.db.System().PutPlatformHTTPS(ctx, platform))
	projectProvider := store.DNSProvider{ID: "dns_project", Name: "Project DNS", Kind: "alidns"}
	projectProvider.Cipher, projectProvider.Nonce, err = box.SealOrgSecret(ctx, f.org, "dns-provider", f.project+"/"+projectProvider.ID, projectPlain)
	must(t, err)
	project := &store.HTTPSConfig{ProjectID: f.project, DefaultProviderID: projectProvider.ID, Providers: []store.DNSProvider{projectProvider}}
	must(t, f.db.Org(f.org).PutProjectHTTPS(ctx, project))

	// Object storage owns the document schema; its store keeps this sealed JSON
	// verbatim. Exercise admin and binding IDs because they bind the ciphertext.
	type sealed struct {
		ID     string `json:"id"`
		Cipher []byte `json:"cipher"`
		Nonce  []byte `json:"nonce"`
	}
	adminPlain := []byte(`{"access_key":"storage-admin-id","secret_key":"storage-admin-fixture"}`)
	bindingPlain := []byte(`{"access_key":"storage-binding-id","secret_key":"storage-binding-fixture"}`)
	seal := func(id string, plain []byte) sealed {
		t.Helper()
		ct, nonce, err := box.SealOrgSecret(ctx, f.org, "objectstorage", id, plain)
		must(t, err)
		return sealed{ID: id, Cipher: ct, Nonce: nonce}
	}
	adminID, bindingID := f.project+"/admin", f.project+"/binding/binding_recovery"
	storageData, err := json.Marshal(map[string]any{
		"version": 1, "enabled": true, "mode": "attached", "source_environment_id": f.env,
		"admin":    seal(adminID, adminPlain),
		"bindings": []map[string]any{{"id": "binding_recovery", "environment_id": f.env, "bucket": "uploads", "permission": "readwrite", "secret": seal(bindingID, bindingPlain)}},
	})
	must(t, err)
	stored := &store.ProjectObjectStorage{ProjectID: f.project, Data: storageData}
	must(t, f.db.Org(f.org).PutObjectStorage(ctx, stored))
	archive := filepath.Join(t.TempDir(), "encrypted-config.bdr")
	_, err = Create(ctx, f.dir, archive, f.key, "test")
	must(t, err)
	dest := filepath.Join(t.TempDir(), "restored")
	_, err = Restore(ctx, archive, dest, f.key)
	must(t, err)
	db, err := sqlite.Open(filepath.Join(dest, "berth.db"))
	must(t, err)
	defer db.Close()
	restoredBox, err := secrets.Open(filepath.Join(dest, "master.key"), db.System())
	must(t, err)
	gotPlatform, err := db.System().PlatformHTTPS(ctx)
	must(t, err)
	gotProject, err := db.Org(f.org).ProjectHTTPS(ctx, f.project)
	must(t, err)
	for _, pair := range [][2]*store.HTTPSConfig{{platform, gotPlatform}, {project, gotProject}} {
		want, err := json.Marshal(pair[0])
		must(t, err)
		got, err := json.Marshal(pair[1])
		must(t, err)
		if !bytes.Equal(want, got) {
			t.Fatal("restored DNS provider identity, configuration or version changed")
		}
	}
	assertPlain := func(got []byte, err error, want []byte) {
		t.Helper()
		must(t, err)
		defer clear(got)
		if !bytes.Equal(got, want) {
			t.Fatal("restored credential does not match its fixture")
		}
	}
	p := gotPlatform.Providers[0]
	plain, err := restoredBox.OpenCertKey("dns-provider/platform/"+p.ID, p.Cipher, p.Nonce)
	assertPlain(plain, err, platformPlain)
	p = gotProject.Providers[0]
	plain, err = restoredBox.OpenOrgSecret(ctx, f.org, "dns-provider", gotProject.ProjectID+"/"+p.ID, p.Cipher, p.Nonce)
	assertPlain(plain, err, projectPlain)
	gotStorage, err := db.Org(f.org).ObjectStorage(ctx, f.project)
	must(t, err)
	if gotStorage.OrgID != f.org || gotStorage.ProjectID != f.project || !bytes.Equal(gotStorage.Data, storageData) || !gotStorage.UpdatedAt.Equal(stored.UpdatedAt) {
		t.Fatal("restored storage scope, metadata or sealed document changed")
	}
	var document struct {
		Admin    sealed `json:"admin"`
		Bindings []struct {
			Secret sealed `json:"secret"`
		} `json:"bindings"`
	}
	must(t, json.Unmarshal(gotStorage.Data, &document))
	for _, credential := range []struct {
		secret sealed
		want   []byte
	}{{document.Admin, adminPlain}, {document.Bindings[0].Secret, bindingPlain}} {
		plain, err := restoredBox.OpenOrgSecret(ctx, gotStorage.OrgID, "objectstorage", credential.secret.ID, credential.secret.Cipher, credential.secret.Nonce)
		assertPlain(plain, err, credential.want)
	}
}

func TestArchiveRejectsTamperingTruncationWrongKeyAndTrailingBytes(t *testing.T) {
	f := fixture(t)
	file := filepath.Join(t.TempDir(), "good.bdr")
	_, err := Create(context.Background(), f.dir, file, f.key, "test")
	must(t, err)
	b, err := os.ReadFile(file)
	must(t, err)
	tampered := bytes.Clone(b)
	tampered[len(tampered)/2] ^= 1
	for name, payload := range map[string][]byte{"tampered": tampered, "truncated": b[:len(b)-20], "missing-final-tag": b[:len(b)-16], "trailing": append(bytes.Clone(b), 1)} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "bad.bdr")
			must(t, os.WriteFile(p, payload, 0600))
			dest := filepath.Join(t.TempDir(), "new")
			if _, err := Restore(context.Background(), p, dest, f.key); err == nil {
				t.Fatal("accepted invalid archive")
			}
			if _, err := os.Lstat(dest); !os.IsNotExist(err) {
				t.Fatal("published a failed restore")
			}
		})
	}
	wrong := bytes.Clone(f.key)
	wrong[0] ^= 1
	if _, err = Restore(context.Background(), file, filepath.Join(t.TempDir(), "new"), wrong); err == nil {
		t.Fatal("accepted wrong recovery key")
	}
}

func TestBackupRejectsSymlinksAndDoesNotOverwrite(t *testing.T) {
	f := fixture(t)
	out := filepath.Join(t.TempDir(), "backup.bdr")
	must(t, os.WriteFile(out, []byte("original"), 0600))
	if _, err := Create(context.Background(), f.dir, out, f.key, "test"); err == nil {
		t.Fatal("overwrote existing backup")
	}
	b, err := os.ReadFile(out)
	must(t, err)
	if string(b) != "original" {
		t.Fatal("existing backup changed")
	}
	outside := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "credentials.json"), []byte("secret"), 0600))
	must(t, os.Symlink(outside, filepath.Join(f.dir, "registry")))
	if _, err := Create(context.Background(), f.dir, filepath.Join(t.TempDir(), "new.bdr"), f.key, "test"); err == nil {
		t.Fatal("followed symlinked source parent")
	}
}

func TestBackupRejectsWrongMasterKeyAndSharedRecoveryKey(t *testing.T) {
	f := fixture(t)
	master, err := os.ReadFile(filepath.Join(f.dir, "master.key"))
	must(t, err)
	if _, err := Create(context.Background(), f.dir, filepath.Join(t.TempDir(), "bad.bdr"), master, "test"); err == nil {
		t.Fatal("accepted master.key as recovery key")
	}
	wrong := make([]byte, 32)
	_, err = rand.Read(wrong)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(f.dir, "master.key"), wrong, 0600))
	if _, err := Create(context.Background(), f.dir, filepath.Join(t.TempDir(), "bad.bdr"), f.key, "test"); err == nil {
		t.Fatal("certified an undecryptable database snapshot")
	}
}

func TestRecoveryKeyLocationResolvesParentSymlinks(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "recovery.key")
	must(t, os.WriteFile(key, bytes.Repeat([]byte{1}, 32), 0600))
	alias := filepath.Join(t.TempDir(), "alias")
	must(t, os.Symlink(dir, alias))
	if err := ValidateKeyLocation(dir, filepath.Join(alias, "recovery.key")); err == nil {
		t.Fatal("accepted recovery key inside data directory through parent symlink")
	}
	external := filepath.Join(t.TempDir(), "key")
	must(t, os.WriteFile(external, bytes.Repeat([]byte{2}, 32), 0600))
	must(t, ValidateKeyLocation(dir, external))
}

type fakeRemote struct {
	uploaded string
	removed  []string
	fail     bool
	objects  []Object
}

func (r *fakeRemote) Upload(_ context.Context, key, file string) error {
	if r.fail {
		return os.ErrPermission
	}
	r.uploaded = key
	_, err := os.Stat(file)
	return err
}
func (r *fakeRemote) List(_ context.Context, prefix string) ([]Object, error) { return r.objects, nil }
func (r *fakeRemote) Remove(_ context.Context, key string) error {
	r.removed = append(r.removed, key)
	return nil
}

func TestUploadVerifiesBeforeRetentionAndKeepsForeignObjects(t *testing.T) {
	f := fixture(t)
	keyFile := filepath.Join(t.TempDir(), "key")
	must(t, os.WriteFile(keyFile, f.key, 0600))
	r := &fakeRemote{}
	c := Config{DataDir: f.dir, KeyFile: keyFile, Version: "test", Prefix: "recovery", Interval: time.Hour, Retention: 24 * time.Hour, Remote: r}
	ca, err := digestFile(filepath.Join(f.dir, "ca", "ca.crt"))
	must(t, err)
	prefix := "recovery/" + ca.SHA256[:24] + "/"
	r.objects = []Object{{prefix + "old.bdr", time.Now().Add(-48 * time.Hour)}, {"foreign/old.bdr", time.Now().Add(-48 * time.Hour)}, {prefix + "keep.txt", time.Now().Add(-48 * time.Hour)}}
	key, err := c.BackupOnce(context.Background())
	must(t, err)
	if key != r.uploaded || len(r.removed) != 1 || r.removed[0] != prefix+"old.bdr" {
		t.Fatalf("upload/retention: %+v", r)
	}
	r.fail = true
	r.removed = nil
	if _, err = c.BackupOnce(context.Background()); err == nil || len(r.removed) != 0 {
		t.Fatal("failed upload pruned existing backups")
	}
}

type recoveryRegistrySealer struct{ box *secrets.Box }

func (s recoveryRegistrySealer) Seal(p []byte) ([]byte, []byte, error) {
	return s.box.SealCertKey("system:registry-credentials", p)
}

func (s recoveryRegistrySealer) Open(ct, nonce []byte) ([]byte, error) {
	return s.box.OpenCertKey("system:registry-credentials", ct, nonce)
}

// Rebuild an authenticated archive with matching manifest checksums, so a failed
// restore proves semantic material validation rather than ciphertext detection.
func replaceRecoveryMaterial(t *testing.T, original, output string, key []byte, name string, payload []byte) {
	t.Helper()
	input, err := os.Open(original)
	must(t, err)
	defer input.Close()
	er, err := newEncryptedReader(input, key)
	must(t, err)
	tr := tar.NewReader(er)
	files := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		files[h.Name], err = io.ReadAll(tr)
		must(t, err)
	}
	var manifest Manifest
	must(t, json.Unmarshal(files["manifest.json"], &manifest))
	files[name] = payload
	found := false
	for i := range manifest.Files {
		if manifest.Files[i].Path == name {
			h := sha256.Sum256(payload)
			manifest.Files[i].Size = int64(len(payload))
			manifest.Files[i].SHA256 = hex.EncodeToString(h[:])
			found = true
		}
	}
	if !found {
		t.Fatalf("missing fixture material %s", name)
	}
	files["manifest.json"], err = json.Marshal(manifest)
	must(t, err)
	var archive bytes.Buffer
	ew, err := newEncryptedWriter(&archive, key)
	must(t, err)
	tw := tar.NewWriter(ew)
	names := []string{"manifest.json"}
	for _, f := range manifest.Files {
		names = append(names, f.Path)
	}
	for _, name := range names {
		must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(files[name]))}))
		_, err := tw.Write(files[name])
		must(t, err)
	}
	must(t, tw.Close())
	must(t, ew.Close())
	must(t, os.WriteFile(output, archive.Bytes(), 0600))
}

func TestInvalidOptionalMaterialCannotUploadPruneOrRestore(t *testing.T) {
	f := fixture(t)
	ctx := context.Background()
	box, err := secrets.Open(filepath.Join(f.dir, "master.key"), f.db.System())
	must(t, err)
	ca, err := agentsrv.LoadOrCreateCA(filepath.Join(f.dir, "ca"))
	must(t, err)
	// Use the actual registry writer, so validation cannot silently drift from
	// the credential JSON field names, base64 representation or sealing purpose.
	_, err = registry.New(registry.Config{DataDir: filepath.Join(f.dir, "registry")}, recoveryRegistrySealer{box}, ca.IssueServerCert)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(f.dir, "gate", "previous.pub"), bytes.Repeat([]byte{8}, 32), 0600))
	const credentialPath = "registry/credentials.json"
	validCredentials, err := os.ReadFile(filepath.Join(f.dir, filepath.FromSlash(credentialPath)))
	must(t, err)
	var arrayFields map[string]json.RawMessage
	must(t, json.Unmarshal(validCredentials, &arrayFields))
	for name, raw := range arrayFields {
		if strings.HasSuffix(name, "_ct") {
			var ciphertext []byte
			must(t, json.Unmarshal(raw, &ciphertext))
			// []byte accepts numeric JSON arrays, but registry's string field
			// does not. An authentic ciphertext must still use its real format.
			numbers := make([]int, len(ciphertext))
			for i, b := range ciphertext {
				numbers[i] = int(b)
			}
			arrayFields[name], err = json.Marshal(numbers)
			must(t, err)
		}
	}
	arrayCredentials, err := json.Marshal(arrayFields)
	must(t, err)
	editCredential := func(suffix string, edit func([]byte) []byte, invalidBase64 bool) []byte {
		t.Helper()
		var fields map[string]json.RawMessage
		must(t, json.Unmarshal(validCredentials, &fields))
		found := false
		for k, raw := range fields {
			if !strings.HasSuffix(k, suffix) {
				continue
			}
			found = true
			if invalidBase64 {
				fields[k] = json.RawMessage(`"!"`)
			} else {
				var value []byte
				must(t, json.Unmarshal(raw, &value))
				fields[k], err = json.Marshal(edit(value))
				must(t, err)
			}
		}
		if !found {
			t.Fatalf("registry fixture is missing %s field", suffix)
		}
		result, err := json.Marshal(fields)
		must(t, err)
		return result
	}
	good := filepath.Join(t.TempDir(), "good.bdr")
	_, err = Create(ctx, f.dir, good, f.key, "test")
	must(t, err)
	_, err = Restore(ctx, good, filepath.Join(t.TempDir(), "valid"), f.key)
	must(t, err)
	keyFile := filepath.Join(t.TempDir(), "recovery.key")
	must(t, os.WriteFile(keyFile, f.key, 0600))
	caHash, err := digestFile(filepath.Join(f.dir, "ca", "ca.crt"))
	must(t, err)
	for _, tt := range []struct {
		name, path string
		payload    []byte
	}{
		{"short signing seed", "gate/signing.key", bytes.Repeat([]byte{1}, 31)},
		{"long signing seed", "gate/signing.key", bytes.Repeat([]byte{1}, 33)},
		{"short previous public key", "gate/previous.pub", bytes.Repeat([]byte{1}, 31)},
		{"malformed registry JSON", credentialPath, []byte(`{`)},
		{"missing registry fields", credentialPath, []byte(`{}`)},
		{"registry ciphertext numeric array", credentialPath, arrayCredentials},
		{"invalid registry base64", credentialPath, editCredential("_ct", nil, true)},
		{"invalid registry nonce", credentialPath, editCredential("_nonce", func(b []byte) []byte { return b[:len(b)-1] }, false)},
		{"unauthenticated registry ciphertext", credentialPath, editCredential("_ct", func(b []byte) []byte { b[0] ^= 1; return b }, false)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(f.dir, filepath.FromSlash(tt.path))
			original, err := os.ReadFile(file)
			must(t, err)
			t.Cleanup(func() { must(t, os.WriteFile(file, original, 0600)) })
			must(t, os.WriteFile(file, tt.payload, 0600))
			remote := &fakeRemote{objects: []Object{{"recovery/" + caHash.SHA256[:24] + "/old.bdr", time.Now().Add(-48 * time.Hour)}}}
			c := Config{DataDir: f.dir, KeyFile: keyFile, Prefix: "recovery", Interval: time.Hour, Retention: 24 * time.Hour, Remote: remote}
			if _, err := c.BackupOnce(ctx); err == nil {
				t.Fatal("accepted corrupt optional material for backup")
			}
			if remote.uploaded != "" || len(remote.removed) != 0 {
				t.Fatal("corrupt snapshot uploaded or pruned an older backup")
			}
			invalid := filepath.Join(t.TempDir(), "invalid.bdr")
			replaceRecoveryMaterial(t, good, invalid, f.key, tt.path, tt.payload)
			dest := filepath.Join(t.TempDir(), "restored")
			if _, err := Restore(ctx, invalid, dest, f.key); err == nil {
				t.Fatal("accepted authenticated archive with corrupt optional material")
			}
			if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatal("published an invalid restored tree")
			}
		})
	}
}

func TestAbsentOptionalMaterialIsNotCreatedByValidation(t *testing.T) {
	f := fixture(t)
	must(t, os.RemoveAll(filepath.Join(f.dir, "gate")))
	must(t, validateMaterial(context.Background(), f.dir))
	for _, path := range []string{"gate", "registry"} {
		if _, err := os.Stat(filepath.Join(f.dir, path)); !os.IsNotExist(err) {
			t.Fatalf("validation created absent %s material", path)
		}
	}
}
