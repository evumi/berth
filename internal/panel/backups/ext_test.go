package backups

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

type extFakeAgents struct {
	mu      sync.Mutex
	onSend  func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	sent    []sentCmd
}

type sentCmd struct {
	node string
	msg  *agentpb.PanelMessage
}

func (f *extFakeAgents) Send(_ context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	f.sent = append(f.sent, sentCmd{node: node, msg: m})
	fn := f.onSend
	f.mu.Unlock()
	if fn != nil {
		return fn(node, m)
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

type extFakeS3 struct {
	mu      sync.Mutex
	data    map[string][]byte
	meta    map[string]Object
	removed []string
}

func newExtFakeS3() *extFakeS3 {
	return &extFakeS3{data: map[string][]byte{}, meta: map[string]Object{}}
}

func (f *extFakeS3) put(key string, b []byte, mod time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[key] = append([]byte(nil), b...)
	f.meta[key] = Object{Key: key, LastModified: mod, Size: int64(len(b))}
}

func (f *extFakeS3) List(_ context.Context, _, prefix string) ([]Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Object
	for k, o := range f.meta {
		if strings.HasPrefix(k, prefix) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (f *extFakeS3) Remove(_ context.Context, _, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, key)
	delete(f.meta, key)
	f.removed = append(f.removed, key)
	return nil
}

func (f *extFakeS3) PresignGet(_ context.Context, bucket, key string, expiry time.Duration, filename string) (string, error) {
	return "https://s3.example.test/" + bucket + "/" + key + "?signed=1&filename=" + filename, nil
}

func (f *extFakeS3) Get(_ context.Context, _, key string) (io.ReadCloser, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.data[key]
	if !ok {
		return nil, 0, errors.New("NoSuchKey")
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

type fakeLifecycle struct {
	mu          sync.Mutex
	events      []string
	quiesceErr  error
	swapErr     error
	swappedGen  int
	swappedNode string
}

func (l *fakeLifecycle) HoldQuiesce(_ context.Context, _, serviceID, _, _ string) (func(context.Context) error, error) {
	l.mu.Lock()
	l.events = append(l.events, "quiesce:"+serviceID)
	err := l.quiesceErr
	l.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return func(context.Context) error {
		l.mu.Lock()
		l.events = append(l.events, "resume:"+serviceID)
		l.mu.Unlock()
		return nil
	}, nil
}

func (l *fakeLifecycle) SwapVolumeGeneration(_ context.Context, _, serviceID, _ string, newGen int, targetNodeID, _ string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, "swap:"+serviceID)
	l.swappedGen = newGen
	l.swappedNode = targetNodeID
	return l.swapErr
}

type extEnv struct {
	ms        *memstore.Store
	box       *secrets.Box
	dbs       *databases.Manager
	org       string
	project   *core.Project
	prod      *core.Environment
	agents    *extFakeAgents
	s3        *extFakeS3
	lifecycle *fakeLifecycle
	m         *Manager
	now       time.Time
}

func newExtEnv(t *testing.T) *extEnv {
	t.Helper()
	ctx := context.Background()
	ms := memstore.New()
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, _ := secrets.New(kek, ms.System())
	org := newOrg(t, ms, box)
	// Add two online worker nodes.
	for _, id := range []string{"node1", "node2"} {
		if err := ms.System().UpsertNode(ctx, &core.Node{
			ID: id, Name: id, Status: core.NodeOnline, Worker: true, OfflineState: core.NodeInService,
		}); err != nil {
			t.Fatal(err)
		}
	}
	p := &core.Project{ID: ids.New(ids.Project), Name: "app"}
	prod, err := ms.Org(org).CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	dbs := &databases.Manager{Store: ms, Secrets: box}
	agents := &extFakeAgents{}
	s3 := newExtFakeS3()
	lc := &fakeLifecycle{}
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	m := New(Config{
		LookupIP:         publicDNS,
		Now:              func() time.Time { return now },
		S3:               func(*store.BackupTarget, string) (ObjectStore, error) { return s3, nil },
		PitrPoll:         10 * time.Millisecond,
		DownloadMaxBytes: 1 << 20, // 1 MiB for tests
		VolumeName: func(o, s, e, n string) string {
			return "berth-" + o + "-" + s + "-" + e + "-" + n
		},
		VolumeNameGen: func(o, s, e, n string, g int) string {
			base := "berth-" + o + "-" + s + "-" + e + "-" + n
			if g <= 0 {
				return base
			}
			return base + "-g" + string(rune('0'+g))
		},
		Lifecycle: lc,
	}, ms, box, dbs, agents, nil)
	return &extEnv{ms: ms, box: box, dbs: dbs, org: org, project: p, prod: prod, agents: agents, s3: s3, lifecycle: lc, m: m, now: now}
}

func (e *extEnv) configureTarget(t *testing.T, passphrase *string) {
	t.Helper()
	sec := "s3-secret-key-value-1234"
	if _, err := e.m.PutTarget(context.Background(), e.org, "u1", TargetInput{
		Endpoint:             "https://s3.example.test",
		Region:               "us-east-1",
		Bucket:               "berth-backups",
		AccessKey:            "AKIAEXAMPLE",
		SecretKey:            &sec,
		RetentionDays:        14,
		EncryptionPassphrase: passphrase,
	}); err != nil {
		t.Fatalf("PutTarget: %v", err)
	}
}

func TestEncryptionPassphraseRotationAndEncryptedBackup(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()

	// Short passphrase rejected.
	short := "too-short"
	sec := "s3-secret-key-value-1234"
	if _, err := e.m.PutTarget(ctx, e.org, "u1", TargetInput{
		Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "berth-backups",
		AccessKey: "AKIAEXAMPLE", SecretKey: &sec, EncryptionPassphrase: &short,
	}); err == nil {
		t.Fatal("expected short passphrase error")
	}

	pass1 := "correct-horse-battery-staple-v1!"
	e.configureTarget(t, &pass1)
	v, err := e.m.TargetView(ctx, e.org)
	if err != nil {
		t.Fatal(err)
	}
	if !v.EncryptionEnabled || v.EncryptionKeyVersion != 1 || v.EncryptionKeyUpdatedAt == nil {
		t.Fatalf("TargetView = %+v", v)
	}

	// Create Postgres service and mark live.
	db := &core.Service{ProjectID: e.project.ID, Name: "pg", Slug: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	db.Defaults()
	_ = databases.Normalize(db)
	if err := e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
		ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: db.ID, EnvironmentID: e.prod.ID,
		NodeID: "node1", ContainerID: "ctr-pg", State: core.InstanceHealthy,
	})

	var gotKeyV1 []byte
	e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		b := m.GetBackup()
		if b.GetEncryption() == nil {
			t.Error("expected RunBackup.Encryption to be set")
		} else {
			gotKeyV1 = append([]byte(nil), b.GetEncryption().GetKey()...)
			if b.GetEncryption().GetKeyVersion() != 1 || b.GetEncryption().GetOrgId() != e.org || b.GetEncryption().GetServiceId() != db.ID {
				t.Errorf("unexpected encryption metadata: %+v", b.GetEncryption())
			}
		}
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_Backup{Backup: &agentpb.BackupResult{
				ObjectKey:  b.GetObjectKey(),
				SizeBytes:  1234,
				Sha256:     "deadbeef",
				Encryption: backupcrypto.Algorithm,
				KeyVersion: b.GetEncryption().GetKeyVersion(),
			}},
		}, nil
	}

	bak1, err := e.m.Run(ctx, e.org, db.ID, RunOptions{By: "u1"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	e.m.Wait()
	if !strings.HasSuffix(bak1.ObjectKey, ".sql.gz.enc") {
		t.Fatalf("object key = %q, want .sql.gz.enc suffix", bak1.ObjectKey)
	}
	got, err := e.ms.Org(e.org).Backup(ctx, bak1.ID)
	if err != nil || got.Status != store.BackupSucceeded || got.Encryption != backupcrypto.Algorithm || got.KeyVersion != 1 || got.SHA256 != "deadbeef" {
		t.Fatalf("stored backup = %+v, err = %v", got, err)
	}

	// Rotate passphrase without re-sending secret_key: version becomes 2, version 1 remains active!
	pass2 := "second-rotated-passphrase-value-v2!"
	if _, err := e.m.PutTarget(ctx, e.org, "u1", TargetInput{
		Endpoint: "https://s3.example.test", Region: "us-east-1", Bucket: "berth-backups",
		AccessKey: "AKIAEXAMPLE", EncryptionPassphrase: &pass2,
	}); err != nil {
		t.Fatalf("rotate passphrase: %v", err)
	}
	v2, _ := e.m.TargetView(ctx, e.org)
	if v2.EncryptionKeyVersion != 2 {
		t.Fatalf("key version after rotate = %d, want 2", v2.EncryptionKeyVersion)
	}
	allDec, err := e.m.allDecryptionKeysForService(ctx, e.org, db.ID)
	if err != nil || len(allDec) != 2 {
		t.Fatalf("allDecryptionKeys = %d, err = %v", len(allDec), err)
	}
	defer clearEncs(allDec)
	if !bytes.Equal(allDec[0].Key, gotKeyV1) {
		t.Fatal("v1 key did not remain identical after rotating to v2")
	}
	if bytes.Equal(allDec[0].Key, allDec[1].Key) {
		t.Fatal("v2 key must differ from v1 key")
	}

	// Retention removes expired .gz.enc objects too.
	e.s3.put(bak1.ObjectKey, []byte("enc"), e.now.Add(-30*24*time.Hour))
	if err := e.m.retain(ctx, e.org, db.ID, e.prod, &store.BackupTarget{Bucket: "berth-backups", RetentionDays: 14}, "s3-secret-key-value-1234"); err != nil {
		t.Fatalf("retain: %v", err)
	}
	gotExpired, _ := e.ms.Org(e.org).Backup(ctx, bak1.ID)
	if gotExpired.Status != store.BackupExpired {
		t.Fatalf("encrypted backup status after retain = %s, want expired", gotExpired.Status)
	}
}

func TestPitrPlanEncryptedObjectsAndRestoreKeys(t *testing.T) {
	base := store.PitrBase{
		Timeline:   1,
		StartedAt:  time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
		FinishedAt: time.Date(2026, 11, 20, 10, 5, 0, 0, time.UTC),
		Status:     store.PitrBaseSucceeded,
	}
	objs := []Object{
		{Key: "o/s/e/pitr/wal/00000001/000000010000000000000001.gz.enc", LastModified: base.StartedAt.Add(-time.Hour)},
		{Key: "o/s/e/pitr/wal/00000001/000000010000000000000002.gz.enc", LastModified: base.StartedAt.Add(time.Minute)},
		{Key: "o/s/e/pitr/wal/00000001/000000010000000000000003.partial.gz.enc", LastModified: base.StartedAt.Add(2 * time.Minute)},
		{Key: "o/s/e/pitr/wal/00000002/00000002.history.enc", LastModified: base.StartedAt.Add(3 * time.Minute)},
	}
	wal := SelectWAL(objs, "o/s/e/pitr/wal/", base)
	if len(wal) != 3 {
		t.Fatalf("SelectWAL = %v, want 3 encrypted WAL/history objects", wal)
	}
	_, exp := Expendable([]store.PitrBase{base}, objs, "o/s/e/pitr/wal/", base)
	if len(exp) != 1 || exp[0] != objs[0].Key {
		t.Fatalf("Expendable = %v, want only old encrypted WAL", exp)
	}
	objKey, metaKey := baseKeysFor("o/s/e/pitr/", base.StartedAt, true)
	if !strings.HasSuffix(objKey, "/base.tar.gz.enc") || !strings.HasSuffix(metaKey, "/meta.json") {
		t.Fatalf("baseKeysFor = %q, %q", objKey, metaKey)
	}
}

func TestRestoreDatabaseAllEngines(t *testing.T) {
	for _, kind := range []string{"postgres", "mysql", "mongodb", "redis", "libsql"} {
		t.Run(kind, func(t *testing.T) {
			e := newExtEnv(t)
			ctx := context.Background()
			pass := "database-restore-encryption-key-123!"
			e.configureTarget(t, &pass)

			db := &core.Service{ProjectID: e.project.ID, Name: "src-" + kind, Slug: "src-" + kind,
				Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}}
			db.Defaults()
			_ = databases.Normalize(db)
			if err := e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
				ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: db.ID, EnvironmentID: e.prod.ID,
				NodeID: "node1", ContainerID: "ctr-src", State: core.InstanceHealthy,
			})

			bak := &store.Backup{
				ID: ids.New("bak"), ServiceID: db.ID, EnvironmentID: e.prod.ID,
				BackupType: store.BackupTypeLogical, Status: store.BackupSucceeded,
				ObjectKey:  e.org + "/" + db.ID + "/" + e.prod.ID + "/dump.gz.enc",
				Encryption: backupcrypto.Algorithm, KeyVersion: 1, SHA256: "abc123",
				At: e.now, FinishedAt: e.now,
			}
			if err := e.ms.Org(e.org).CreateBackup(ctx, bak); err != nil {
				t.Fatal(err)
			}

			var live atomic.Bool
			// Simulate deploy orchestrator making the new database service healthy on Kick.
			e.m.cfg.Kick = func() {
				svcs, _ := e.ms.Org(e.org).Services(ctx, e.project.ID)
				for _, s := range svcs {
					if s.ID == db.ID {
						continue
					}
					_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
						ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: s.ID, EnvironmentID: e.prod.ID,
						NodeID: "node1", ContainerID: "ctr-new-" + kind, State: core.InstanceHealthy,
					})
					e.liveSoon(s.ID, func() { live.Store(true) })
				}
			}

			var gotRestore *agentpb.RunRestore
			e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
				if rr := m.GetRunRestore(); rr != nil {
					if kind != "redis" && !live.Load() {
						t.Errorf("%s: restored before the deployment was live", kind)
					}
					gotRestore = rr
					return &agentpb.CommandResult{
						Ok:     true,
						Result: &agentpb.CommandResult_Restore{Restore: &agentpb.RestoreResult{AppliedBytes: 2048}},
					}, nil
				}
				return &agentpb.CommandResult{Ok: true}, nil
			}

			res, err := e.m.RestoreDatabase(ctx, e.org, db.ID, bak.ID, DBRestoreInput{Name: "restored-" + kind, By: "u1"})
			if err != nil {
				t.Fatalf("RestoreDatabase(%s): %v", kind, err)
			}
			e.m.Wait()

			final, err := e.m.GetBackupRestore(ctx, e.org, db.ID, bak.ID, res.ID)
			if err != nil || final.Status != store.BackupRestoreSucceeded {
				t.Fatalf("final restore = %+v, err = %v", final, err)
			}
			if final.TargetServiceID == "" || final.TargetServiceID == db.ID {
				t.Fatalf("expected brand-new target service, got %q", final.TargetServiceID)
			}
			if gotRestore == nil {
				t.Fatal("agent never received RunRestore")
			}
			if gotRestore.GetKind() != kind || gotRestore.GetExpectedSha256() != "abc123" {
				t.Fatalf("RunRestore = %+v", gotRestore)
			}
			// Encryption AAD MUST carry SOURCE service ID!
			if gotRestore.GetEncryption().GetServiceId() != db.ID {
				t.Fatalf("encryption service_id = %q, want source %q", gotRestore.GetEncryption().GetServiceId(), db.ID)
			}
			if kind == "redis" {
				if gotRestore.GetVolumeName() == "" || gotRestore.GetContainerId() != "" {
					t.Fatalf("redis restore should populate volume before start: %+v", gotRestore)
				}
				// P0-4: DBMember ordinal 0 must be pre-created on targetNodeID.
				members, err := e.ms.Org(e.org).DBMembers(ctx, final.TargetServiceID, e.prod.ID)
				if err != nil || len(members) != 1 || members[0].Ordinal != 0 || members[0].NodeID != final.TargetNodeID || members[0].Role != core.DBPrimary {
					t.Fatalf("redis DBMembers = %+v (err=%v), want primary ordinal 0 on %s", members, err, final.TargetNodeID)
				}
			} else {
				if gotRestore.GetContainerId() != "ctr-new-"+kind || len(gotRestore.GetDbEnv()) == 0 {
					t.Fatalf("%s restore should target running container with fresh credentials: %+v", kind, gotRestore)
				}
				if kind == "libsql" {
					// P0-2: libSQL restore MUST receive an "rw" JWT, never "ro"!
					k, err := e.ms.Org(e.org).DatabaseKey(ctx, final.TargetServiceID, e.prod.ID)
					if err != nil {
						t.Fatalf("DatabaseKey: %v", err)
					}
					claims, err := databases.VerifyToken(k.PublicKey, gotRestore.GetDbEnv()["BERTH_DB_TOKEN"])
					if err != nil || claims["a"] != "rw" {
						t.Fatalf("libsql restore token claims = %v (err=%v), want a=rw", claims, err)
					}
				}
			}
		})
	}
}

func TestDownloadRawAndDecryptedSingleUseToken(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	pass := "download-stream-passphrase-123456!"
	e.configureTarget(t, &pass)

	db := &core.Service{ProjectID: e.project.ID, Name: "pg", Slug: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	db.Defaults()
	_ = databases.Normalize(db)
	_ = e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{})

	objKey := e.org + "/" + db.ID + "/" + e.prod.ID + "/20261120.sql.gz.enc"
	plaintext := []byte("simulated-gzip-sql-payload-for-download-roundtrip")

	// Encrypt plaintext using the exact org/service derived key.
	enc, err := e.m.encryptionForService(ctx, e.org, db.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cipherBuf bytes.Buffer
	ew, err := backupcrypto.NewEncryptWriter(&cipherBuf, enc.Key, backupcrypto.HeaderMeta{
		KDF:        backupcrypto.KDFParams{MemMiB: uint16(enc.KdfMemMib), Time: uint8(enc.KdfTime), Threads: uint8(enc.KdfThreads)},
		KeyVersion: uint16(enc.KeyVersion),
		OrgSalt:    enc.OrgSalt,
	}, backupcrypto.Scope{OrgID: e.org, ServiceID: db.ID, ObjectKey: objKey})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ew.Write(plaintext)
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	clearEnc(enc)
	e.s3.put(objKey, cipherBuf.Bytes(), e.now)

	bak := &store.Backup{
		ID: ids.New("bak"), ServiceID: db.ID, EnvironmentID: e.prod.ID,
		BackupType: store.BackupTypeLogical, Status: store.BackupSucceeded,
		ObjectKey: objKey, SizeBytes: int64(cipherBuf.Len()),
		Encryption: backupcrypto.Algorithm, KeyVersion: 1, At: e.now, FinishedAt: e.now,
	}
	_ = e.ms.Org(e.org).CreateBackup(ctx, bak)

	// 1. Raw presigned URL
	rawResp, err := e.m.PrepareDownload(ctx, e.org, db.ID, bak.ID, "usr_owner", DownloadInput{Format: DownloadFormatRaw})
	if err != nil {
		t.Fatalf("PrepareDownload(raw): %v", err)
	}
	if !strings.Contains(rawResp.URL, "signed=1") || !rawResp.Encrypted || rawResp.Filename != "20261120.sql.gz.enc" {
		t.Fatalf("rawResp = %+v", rawResp)
	}

	// 2. Decrypted single-use token
	decResp, err := e.m.PrepareDownload(ctx, e.org, db.ID, bak.ID, "usr_owner", DownloadInput{Format: DownloadFormatDecrypted})
	if err != nil {
		t.Fatalf("PrepareDownload(decrypted): %v", err)
	}
	if decResp.Token == "" || decResp.Filename != "20261120.sql.gz" {
		t.Fatalf("decResp = %+v", decResp)
	}

	// Wrong user cannot redeem token (and token is burned).
	var out bytes.Buffer
	if err := e.m.StreamDecryptedDownload(ctx, e.org, db.ID, bak.ID, decResp.Token, "usr_other", func(string) io.Writer { return &out }); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("wrong user error = %v, want ErrNotFound", err)
	}

	// Issue fresh token and redeem as owner -> exact plaintext!
	decResp2, err := e.m.PrepareDownload(ctx, e.org, db.ID, bak.ID, "usr_owner", DownloadInput{Format: DownloadFormatDecrypted})
	if err != nil {
		t.Fatal(err)
	}
	var gotName string
	out.Reset()
	if err := e.m.StreamDecryptedDownload(ctx, e.org, db.ID, bak.ID, decResp2.Token, "usr_owner", func(fn string) io.Writer {
		gotName = fn
		return &out
	}); err != nil {
		t.Fatalf("StreamDecryptedDownload: %v", err)
	}
	if gotName != "20261120.sql.gz" || !bytes.Equal(out.Bytes(), plaintext) {
		t.Fatalf("decrypted stream = (%q, %q), want (%q, %q)", gotName, out.String(), "20261120.sql.gz", string(plaintext))
	}

	// Reusing single-use token must fail.
	if err := e.m.StreamDecryptedDownload(ctx, e.org, db.ID, bak.ID, decResp2.Token, "usr_owner", func(string) io.Writer { return &out }); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("reused token error = %v, want ErrNotFound", err)
	}
}

func TestVolumeBackupOnlineQuiesceAndBlueGreenRestore(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	pass := "volume-backup-secret-passphrase-123!"
	e.configureTarget(t, &pass)

	// Ordinary stateful service with 2 named volumes!
	svc := &core.Service{
		ID: ids.New(ids.Service), ProjectID: e.project.ID, Name: "ghost-blog", Slug: "ghost-blog",
		Source:   core.Source{Type: core.SourceImage, Image: "ghost:5"},
		Port:     2368,
		Stateful: true,
		Volumes: []core.Volume{
			{Name: "content", MountPath: "/var/lib/ghost/content"},
			{Name: "uploads", MountPath: "/var/lib/ghost/uploads"},
		},
	}
	svc.Defaults()
	if err := e.ms.Org(e.org).CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	_ = e.ms.Org(e.org).SetVolumeNode(ctx, svc.ID, e.prod.ID, "node1")
	_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
		ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: svc.ID, EnvironmentID: e.prod.ID,
		NodeID: "node1", ContainerID: "ctr-ghost", State: core.InstanceHealthy,
	})

	// Default settings: online mode.
	settingsView, err := e.m.GetServiceBackupSettings(ctx, e.org, svc.ID, e.prod.ID)
	if err != nil || settingsView.ConsistencyMode != store.BackupConsistencyOnline || settingsView.BackupType != store.BackupTypeVolume {
		t.Fatalf("settingsView = %+v, err = %v", settingsView, err)
	}

	// Configure quiesce + exclude globs.
	if _, err := e.m.PutServiceBackupSettings(ctx, e.org, svc.ID, ServiceBackupSettingsInput{
		ConsistencyMode: store.BackupConsistencyQuiesce,
		ExcludeGlobs:    []string{"cache/**", "*.tmp"},
	}); err != nil {
		t.Fatalf("PutServiceBackupSettings: %v", err)
	}

	h1 := sha256.Sum256([]byte("content-tar"))
	h2 := sha256.Sum256([]byte("uploads-tar"))
	e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if vb := m.GetRunVolumeBackup(); vb != nil {
			if vb.GetConsistencyMode() != store.BackupConsistencyQuiesce || len(vb.GetExcludeGlobs()) != 2 || len(vb.GetVolumes()) != 2 {
				t.Errorf("unexpected RunVolumeBackup: %+v", vb)
			}
			items := make([]*agentpb.VolumeBackupItemResult, 0, len(vb.GetVolumes()))
			digests := []string{hex.EncodeToString(h1[:]), hex.EncodeToString(h2[:])}
			for i, v := range vb.GetVolumes() {
				e.s3.put(v.GetObjectKey(), []byte("vol-bytes"), e.now)
				items = append(items, &agentpb.VolumeBackupItemResult{
					Name: v.GetName(), ObjectKey: v.GetObjectKey(), SizeBytes: 500, Sha256: digests[i],
				})
			}
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_VolumeBackup{VolumeBackup: &agentpb.VolumeBackupResult{
					Items: items, TotalSizeBytes: 1000, Encryption: backupcrypto.Algorithm, KeyVersion: 1,
				}},
			}, nil
		}
		if vr := m.GetRunVolumeRestore(); vr != nil {
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_VolumeRestore{VolumeRestore: &agentpb.VolumeRestoreResult{
					TotalBytes: 1000, VolumesRestored: int32(len(vr.GetVolumes())),
				}},
			}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	bak, err := e.m.Run(ctx, e.org, svc.ID, RunOptions{By: "u1"})
	if err != nil {
		t.Fatalf("Run volume backup: %v", err)
	}
	e.m.Wait()

	stored, _ := e.ms.Org(e.org).Backup(ctx, bak.ID)
	if stored.Status != store.BackupSucceeded || stored.SizeBytes != 1000 || stored.ManifestJSON == "" {
		t.Fatalf("stored volume backup = %+v", stored)
	}
	var manifest VolumeBackupManifest
	if err := json.Unmarshal([]byte(stored.ManifestJSON), &manifest); err != nil || len(manifest.Volumes) != 2 {
		t.Fatalf("manifest = %+v, err = %v", manifest, err)
	}
	// Quiesce must have paused and resumed the service!
	if strings.Join(e.lifecycle.events, ",") != "quiesce:"+svc.ID+",resume:"+svc.ID {
		t.Fatalf("lifecycle events = %v", e.lifecycle.events)
	}

	// Wrong confirmation slug must be refused.
	if _, err := e.m.RestoreVolume(ctx, e.org, svc.ID, bak.ID, VolumeRestoreInput{
		Confirm: "wrong-slug", Mode: "in_place", By: "u1",
	}); err == nil {
		t.Fatal("expected confirm slug mismatch error")
	}

	// Blue-Green in_place restore (onto node2 for cross-node DR too!).
	rst, err := e.m.RestoreVolume(ctx, e.org, svc.ID, bak.ID, VolumeRestoreInput{
		Confirm: svc.Slug, Mode: "in_place", TargetNodeID: "node2", By: "u1",
	})
	if err != nil {
		t.Fatalf("RestoreVolume(in_place): %v", err)
	}
	e.m.Wait()
	finalRst, _ := e.m.GetBackupRestore(ctx, e.org, svc.ID, bak.ID, rst.ID)
	if finalRst.Status != store.BackupRestoreSucceeded || finalRst.NewGeneration != 1 || finalRst.Kind != store.RestoreKindVolumeInPlace {
		t.Fatalf("final in_place restore = %+v", finalRst)
	}
	if e.lifecycle.swappedGen != 1 || e.lifecycle.swappedNode != "node2" {
		t.Fatalf("lifecycle swap = (gen=%d, node=%q)", e.lifecycle.swappedGen, e.lifecycle.swappedNode)
	}

	// Clone restore into a new service on node2!
	e.m.cfg.Kick = func() {
		svcs, _ := e.ms.Org(e.org).Services(ctx, e.project.ID)
		for _, s := range svcs {
			if s.ID == svc.ID {
				continue
			}
			_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
				ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: s.ID, EnvironmentID: e.prod.ID,
				NodeID: "node2", ContainerID: "ctr-clone", State: core.InstanceHealthy,
			})
		}
	}
	cloneRst, err := e.m.RestoreVolume(ctx, e.org, svc.ID, bak.ID, VolumeRestoreInput{
		Confirm: svc.Slug, Mode: "clone", TargetNodeID: "node2", NewServiceName: "ghost-dr-clone", By: "u1",
	})
	if err != nil {
		t.Fatalf("RestoreVolume(clone): %v", err)
	}
	e.m.Wait()
	finalClone, _ := e.m.GetBackupRestore(ctx, e.org, svc.ID, bak.ID, cloneRst.ID)
	if finalClone.Status != store.BackupRestoreSucceeded || finalClone.TargetServiceID == svc.ID || finalClone.Kind != store.RestoreKindVolumeClone {
		t.Fatalf("final clone restore = %+v", finalClone)
	}
}


func TestRestoreRedisFailsClosedOnNodeMismatch(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	e.configureTarget(t, nil)

	db := &core.Service{ProjectID: e.project.ID, Name: "src-redis", Slug: "src-redis",
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "redis"}}
	db.Defaults()
	_ = databases.Normalize(db)
	if err := e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	bak := &store.Backup{
		ID: ids.New("bak"), ServiceID: db.ID, EnvironmentID: e.prod.ID,
		BackupType: store.BackupTypeLogical, Status: store.BackupSucceeded,
		ObjectKey: e.org + "/" + db.ID + "/" + e.prod.ID + "/dump.rdb.gz",
		At:        e.now, FinishedAt: e.now,
	}
	_ = e.ms.Org(e.org).CreateBackup(ctx, bak)

	// Another project once had index 1 of the source.
	other := &core.Project{Slug: "other", Name: "Other"}
	if _, err := e.ms.Org(e.org).CreateProject(ctx, other); err != nil {
		t.Fatal(err)
	}
	app := &core.Service{ProjectID: other.ID, Slug: "app", Name: "app", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := e.ms.Org(e.org).CreateService(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := e.ms.Org(e.org).ShareDatabase(ctx, &store.SharedDatabase{ServiceID: db.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ms.Org(e.org).AddServiceLink(ctx, &store.ServiceLink{DatabaseID: db.ID, ServiceID: app.ID, RedisDB: 1}); err != nil {
		t.Fatal(err)
	}

	// Simulate orchestrator mistakenly placing the restored Redis on node2 instead of pinned node1.
	e.m.cfg.Kick = func() {
		svcs, _ := e.ms.Org(e.org).Services(ctx, e.project.ID)
		for _, s := range svcs {
			if s.ID == db.ID {
				continue
			}
			_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
				ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: s.ID, EnvironmentID: e.prod.ID,
				NodeID: "node2", ContainerID: "ctr-wrong-node", State: core.InstanceHealthy,
			})
			e.liveSoon(s.ID, nil)
		}
	}
	e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Restore{Restore: &agentpb.RestoreResult{AppliedBytes: 128}}}, nil
	}

	res, err := e.m.RestoreDatabase(ctx, e.org, db.ID, bak.ID, DBRestoreInput{Name: "restored-redis-mismatch", TargetNodeID: "node1", By: "u1"})
	if err != nil {
		t.Fatalf("RestoreDatabase: %v", err)
	}
	e.m.Wait()
	final, err := e.m.GetBackupRestore(ctx, e.org, db.ID, bak.ID, res.ID)
	if err != nil || final.Status != store.BackupRestoreFailed || !strings.Contains(final.Error, "instead of pinned node") {
		t.Fatalf("expected fail-closed node mismatch error, got %+v (err=%v)", final, err)
	}
	if got, err := e.ms.Org(e.org).ForeignRedisIndexes(ctx, final.TargetServiceID); err != nil || got[1] != other.ID {
		t.Fatalf("the restored copy lost the owner of index 1: %v %v", got, err)
	}
}

func TestRestoreDatabaseFromPreviewTargetsProductionAndPreservesCredentials(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	e.configureTarget(t, nil)

	preview := &core.Environment{ID: ids.New(ids.Environment), OrgID: e.org, ProjectID: e.project.ID, Kind: core.EnvPreview, Name: "pr-42", Status: core.EnvActive}
	if err := e.ms.Org(e.org).CreateEnvironment(ctx, preview); err != nil {
		t.Fatal(err)
	}
	db := &core.Service{ProjectID: e.project.ID, Name: "pg-prev", Slug: "pg-prev",
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	db.Defaults()
	_ = databases.Normalize(db)
	if err := e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{PerEnvironmentPreviews: true}); err != nil {
		t.Fatal(err)
	}
	// Customize PGUSER/PGDATABASE in preview to confirm they are preserved onto the new service's production env.
	for k, v := range map[string]string{"POSTGRES_USER": "custom_user", "POSTGRES_DB": "custom_db"} {
		vr := &core.Variable{
			ID: ids.New(ids.Variable), OrgID: e.org, ProjectID: e.project.ID, EnvironmentID: preview.ID, ServiceID: db.ID,
			Key: k, UpdatedAt: e.now,
		}
		if err := e.box.EncryptVariable(ctx, vr, []byte(v)); err != nil {
			t.Fatal(err)
		}
		if err := e.ms.Org(e.org).SetVariable(ctx, vr); err != nil {
			t.Fatal(err)
		}
	}
	bak := &store.Backup{
		ID: ids.New("bak"), ServiceID: db.ID, EnvironmentID: preview.ID,
		BackupType: store.BackupTypeLogical, Status: store.BackupSucceeded,
		ObjectKey: e.org + "/" + db.ID + "/" + preview.ID + "/dump.sql.gz",
		At:        e.now, FinishedAt: e.now,
	}
	_ = e.ms.Org(e.org).CreateBackup(ctx, bak)

	e.m.cfg.Kick = func() {
		svcs, _ := e.ms.Org(e.org).Services(ctx, e.project.ID)
		for _, s := range svcs {
			if s.ID == db.ID {
				continue
			}
			// Orchestrator deploys the new standalone DB into production!
			_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
				ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: s.ID, EnvironmentID: e.prod.ID,
				NodeID: "node1", ContainerID: "ctr-restored-prod", State: core.InstanceHealthy,
			})
			e.liveSoon(s.ID, nil)
		}
	}
	var gotEnv map[string]string
	e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if rr := m.GetRunRestore(); rr != nil {
			gotEnv = rr.GetDbEnv()
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Restore{Restore: &agentpb.RestoreResult{AppliedBytes: 64}}}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}

	res, err := e.m.RestoreDatabase(ctx, e.org, db.ID, bak.ID, DBRestoreInput{Name: "from-preview", By: "u1"})
	if err != nil {
		t.Fatalf("RestoreDatabase(preview): %v", err)
	}
	e.m.Wait()
	final, _ := e.m.GetBackupRestore(ctx, e.org, db.ID, bak.ID, res.ID)
	if final.Status != store.BackupRestoreSucceeded {
		t.Fatalf("restore from preview failed: %+v", final)
	}
	if final.SourceEnvironmentID != preview.ID || final.TargetEnvironmentID != e.prod.ID {
		t.Fatalf("envs = (src=%s, tgt=%s), want (%s, %s)", final.SourceEnvironmentID, final.TargetEnvironmentID, preview.ID, e.prod.ID)
	}
	if gotEnv["PGUSER"] != "custom_user" || gotEnv["PGDATABASE"] != "custom_db" {
		t.Fatalf("custom credentials lost on preview restore: %+v", gotEnv)
	}
}

func TestVolumeBackupAndInPlaceRestoreMutuallyExclusiveAndCloneFields(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	e.configureTarget(t, nil)

	svc := &core.Service{
		ID: ids.New(ids.Service), ProjectID: e.project.ID, Name: "duck-app", Slug: "duck-app",
		Source: core.Source{Type: core.SourceImage, Image: "duck:1"},
		Kind:   core.ServiceGRPC,
		Build: core.Build{
			Executor: core.BuildExecutorActions,
			Actions:  &core.ActionsBuild{Trigger: "workflow_dispatch", Workflow: "build.yml", RunsOn: core.RunsOn{Labels: []string{"ubuntu-latest"}}},
		},
		Port:               50051,
		DrainSecs:          45,
		Stateful:           true,
		VolumeOverlap:      true,
		InstanceAddressing: true,
		DuckDB: &core.DuckDB{
			MountPath: "/data", Storage: "local", Writer: "handoff-v1",
			R2: &core.DuckDBR2{Bucket: "b", Endpoint: "e", Region: "auto", Prefix: "p/"},
		},
		Volumes: []core.Volume{{Name: "data", MountPath: "/data"}},
	}
	svc.Defaults()
	_ = e.ms.Org(e.org).CreateService(ctx, svc)
	_ = e.ms.Org(e.org).SetVolumeNode(ctx, svc.ID, e.prod.ID, "node1")
	_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
		ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: svc.ID, EnvironmentID: e.prod.ID,
		NodeID: "node1", ContainerID: "ctr-duck", State: core.InstanceHealthy,
	})
	manifest, _ := json.Marshal(VolumeBackupManifest{
		ConsistencyMode: store.BackupConsistencyOnline,
		NodeID:          "node1",
		Volumes:         []VolumeBackupItem{{Name: "data", MountPath: "/data", ObjectKey: "k/data.tar.gz", SizeBytes: 100}},
	})
	bak := &store.Backup{
		ID: ids.New("bak"), ServiceID: svc.ID, EnvironmentID: e.prod.ID,
		BackupType: store.BackupTypeVolume, Status: store.BackupSucceeded,
		ObjectKey: "k/", ManifestJSON: string(manifest), At: e.now, FinishedAt: e.now,
	}
	_ = e.ms.Org(e.org).CreateBackup(ctx, bak)

	// P1-2a: Running backup blocks concurrent in-place volume restore.
	bk := svc.ID + "|" + e.prod.ID
	e.m.mu.Lock()
	e.m.running[bk] = true
	e.m.mu.Unlock()
	if _, err := e.m.RestoreVolume(ctx, e.org, svc.ID, bak.ID, VolumeRestoreInput{Confirm: svc.Slug, Mode: "in_place", By: "u1"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict when backup running, got %v", err)
	}
	e.m.done(bk)

	// P1-2b: Running in-place volume restore blocks concurrent volume backup.
	rk := "volrestore|" + bk
	e.m.mu.Lock()
	e.m.running[rk] = true
	e.m.mu.Unlock()
	if _, err := e.m.Run(ctx, e.org, svc.ID, RunOptions{By: "u1"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict when in-place restore running, got %v", err)
	}
	e.m.done(rk)

	// P1-9: Clone copies Kind, Build, DrainSecs, VolumeOverlap, deep-cloned DuckDB, InstanceAddressing.
	e.agents.onSend = func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeRestore{VolumeRestore: &agentpb.VolumeRestoreResult{TotalBytes: 100, VolumesRestored: 1}}}, nil
	}
	e.m.cfg.Kick = func() {
		svcs, _ := e.ms.Org(e.org).Services(ctx, e.project.ID)
		for _, s := range svcs {
			if s.ID == svc.ID {
				continue
			}
			_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{
				ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: s.ID, EnvironmentID: e.prod.ID,
				NodeID: "node1", ContainerID: "ctr-duck-clone", State: core.InstanceHealthy,
			})
		}
	}
	cr, err := e.m.RestoreVolume(ctx, e.org, svc.ID, bak.ID, VolumeRestoreInput{Confirm: svc.Slug, Mode: "clone", NewServiceName: "duck-clone", By: "u1"})
	if err != nil {
		t.Fatalf("RestoreVolume(clone): %v", err)
	}
	e.m.Wait()
	cloned, err := e.ms.Org(e.org).Service(ctx, cr.TargetServiceID)
	if err != nil {
		t.Fatal(err)
	}
	if cloned.Kind != core.ServiceGRPC || cloned.DrainSecs != 45 || !cloned.VolumeOverlap || !cloned.InstanceAddressing {
		t.Fatalf("cloned scalar fields missing: %+v", cloned)
	}
	if cloned.Build.Executor != core.BuildExecutorActions || cloned.Build.Actions == nil || cloned.Build.Actions == svc.Build.Actions {
		t.Fatalf("cloned Build not deep-copied: %+v", cloned.Build)
	}
	if cloned.DuckDB == nil || cloned.DuckDB == svc.DuckDB || cloned.DuckDB.R2 == nil || cloned.DuckDB.R2 == svc.DuckDB.R2 || cloned.DuckDB.Writer != "handoff-v1" {
		t.Fatalf("cloned DuckDB not deep-copied: %+v", cloned.DuckDB)
	}

	// P2-22: Owned service must NOT be treated as a volume backup service.
	owned := *svc
	owned.OwnerServiceID = "svc_parent"
	if IsVolumeBackupService(&owned) || IsBackupable(&owned) {
		t.Fatal("owned service must not be eligible for volume backups")
	}
}

func TestDownloadOverheadAndSemaphoreDoesNotBurnToken(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	pass := "download-overhead-passphrase-12345!"
	e.configureTarget(t, &pass)

	db := &core.Service{ProjectID: e.project.ID, Name: "pg-ov", Slug: "pg-ov", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	db.Defaults()
	_ = databases.Normalize(db)
	_ = e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{})

	// Plaintext is EXACTLY DownloadMaxBytes; encrypted ciphertext is slightly larger due to BERTHBK1 framing!
	plaintext := bytes.Repeat([]byte("A"), 256)
	e.m.cfg.DownloadMaxBytes = int64(len(plaintext))

	objKey := e.org + "/" + db.ID + "/" + e.prod.ID + "/exact.sql.gz.enc"
	enc, err := e.m.encryptionForService(ctx, e.org, db.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cipherBuf bytes.Buffer
	ew, _ := backupcrypto.NewEncryptWriter(&cipherBuf, enc.Key, backupcrypto.HeaderMeta{
		KDF:        backupcrypto.KDFParams{MemMiB: uint16(enc.KdfMemMib), Time: uint8(enc.KdfTime), Threads: uint8(enc.KdfThreads)},
		KeyVersion: uint16(enc.KeyVersion),
		OrgSalt:    enc.OrgSalt,
	}, backupcrypto.Scope{OrgID: e.org, ServiceID: db.ID, ObjectKey: objKey})
	_, _ = ew.Write(plaintext)
	_ = ew.Close()
	clearEnc(enc)
	e.s3.put(objKey, cipherBuf.Bytes(), e.now)

	bak := &store.Backup{
		ID: ids.New("bak"), ServiceID: db.ID, EnvironmentID: e.prod.ID,
		BackupType: store.BackupTypeLogical, Status: store.BackupSucceeded,
		ObjectKey: objKey, SizeBytes: int64(cipherBuf.Len()),
		Encryption: backupcrypto.Algorithm, KeyVersion: 1, At: e.now, FinishedAt: e.now,
	}
	_ = e.ms.Org(e.org).CreateBackup(ctx, bak)

	// P0-1: PrepareDownload + StreamDecryptedDownload must succeed at exact maxBytes plaintext!
	dl, err := e.m.PrepareDownload(ctx, e.org, db.ID, bak.ID, "u1", DownloadInput{Format: DownloadFormatDecrypted})
	if err != nil {
		t.Fatalf("PrepareDownload failed on exact maxBytes encrypted object: %v", err)
	}

	// P2-18: Fill downloadSem; attempting download returns ErrConflict WITHOUT burning token!
	for i := 0; i < cap(e.m.downloadSem); i++ {
		e.m.downloadSem <- struct{}{}
	}
	var out bytes.Buffer
	if err := e.m.StreamDecryptedDownload(ctx, e.org, db.ID, bak.ID, dl.Token, "u1", func(string) io.Writer { return &out }); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("expected ErrConflict when sem full, got %v", err)
	}
	for i := 0; i < cap(e.m.downloadSem); i++ {
		<-e.m.downloadSem
	}

	// Same token must still work now that a slot is free!
	if err := e.m.StreamDecryptedDownload(ctx, e.org, db.ID, bak.ID, dl.Token, "u1", func(string) io.Writer { return &out }); err != nil {
		t.Fatalf("token was burned by 409 concurrency rejection: %v", err)
	}
	if !bytes.Equal(out.Bytes(), plaintext) {
		t.Fatal("plaintext mismatch")
	}
}

func TestKeyVersionUint16CapAndRecoverInterruptedManualBackup(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()

	// P1-10: Reject passphrase rotation once KeyVersion reaches math.MaxUint16.
	_ = e.ms.Org(e.org).AddOrgBackupKey(ctx, &store.OrgBackupKey{
		KeyVersion: math.MaxUint16,
		Salt:       bytes.Repeat([]byte{1}, 16),
		KDFMemMiB:  64, KDFTime: 3, KDFThreads: 1,
		Cipher: bytes.Repeat([]byte{2}, 32), Nonce: bytes.Repeat([]byte{3}, 12),
		Active: true, CreatedAt: e.now,
	})
	if _, err := e.m.SetEncryptionPassphrase(ctx, e.org, "u1", "brand-new-passphrase-over-limit!"); err == nil || !strings.Contains(err.Error(), "maximum backup encryption key version") {
		t.Fatalf("expected uint16 key version cap error, got %v", err)
	}

	// P2-23: recoverInterrupted marks interrupted MANUAL backups (no schedule!) as failed.
	db := &core.Service{ProjectID: e.project.ID, Name: "pg-man", Slug: "pg-man", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	db.Defaults()
	_ = databases.Normalize(db)
	_ = e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{})
	manualBak := &store.Backup{
		ID: ids.New("bak"), ServiceID: db.ID, EnvironmentID: e.prod.ID,
		BackupType: store.BackupTypeLogical, Status: store.BackupRunning, Trigger: "manual",
		At: e.now.Add(-2 * time.Minute),
	}
	_ = e.ms.Org(e.org).CreateBackup(ctx, manualBak)
	e.m.recoverInterrupted(ctx)
	got, err := e.ms.Org(e.org).Backup(ctx, manualBak.ID)
	if err != nil || got.Status != store.BackupFailed || !strings.Contains(got.Error, "interrupted") {
		t.Fatalf("expected interrupted manual backup to be marked failed, got %+v (err=%v)", got, err)
	}
}

// A restored MongoDB keeps the source's naming: the marker and its value come over, and a source
// from before the marker restores without one (its applications' URL names no database).
func TestRestoreMongoKeepsApplicationDatabaseNaming(t *testing.T) {
	for _, tc := range []struct{ name, marker, want string }{
		{"marker", "shop", "shop"},
		{"legacy", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newExtEnv(t)
			ctx := context.Background()
			e.configureTarget(t, nil)
			db := &core.Service{ProjectID: e.project.ID, Name: "mg", Slug: "mg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "mongodb"}}
			db.Defaults()
			_ = databases.Normalize(db)
			if err := e.dbs.Create(ctx, e.ms, e.org, db, databases.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			vars, _ := e.ms.Org(e.org).Variables(ctx, e.prod.ID)
			for _, v := range vars {
				if v.ServiceID != db.ID || v.Key != databases.MongoDatabaseKey {
					continue
				}
				if tc.marker == "" {
					if err := e.ms.Org(e.org).DeleteVariable(ctx, v.ID); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := e.box.EncryptVariable(ctx, &v, []byte(tc.marker)); err != nil {
					t.Fatal(err)
				}
				if err := e.ms.Org(e.org).SetVariable(ctx, &v); err != nil {
					t.Fatal(err)
				}
			}
			bak := &store.Backup{ID: ids.New("bak"), ServiceID: db.ID, EnvironmentID: e.prod.ID,
				BackupType: store.BackupTypeLogical, Status: store.BackupSucceeded,
				ObjectKey: e.org + "/" + db.ID + "/" + e.prod.ID + "/dump.gz", At: e.now, FinishedAt: e.now}
			_ = e.ms.Org(e.org).CreateBackup(ctx, bak)
			e.m.cfg.Kick = func() {
				svcs, _ := e.ms.Org(e.org).Services(ctx, e.project.ID)
				for _, s := range svcs {
					if s.ID != db.ID {
						_ = e.ms.Org(e.org).CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), OrgID: e.org, ServiceID: s.ID,
							EnvironmentID: e.prod.ID, NodeID: "node1", ContainerID: "ctr-new", State: core.InstanceHealthy})
						e.liveSoon(s.ID, nil)
					}
				}
			}
			e.agents.onSend = func(string, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
				return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Restore{Restore: &agentpb.RestoreResult{AppliedBytes: 1}}}, nil
			}
			res, err := e.m.RestoreDatabase(ctx, e.org, db.ID, bak.ID, DBRestoreInput{Name: "mg-copy", By: "u1"})
			if err != nil {
				t.Fatal(err)
			}
			e.m.Wait()
			final, _ := e.m.GetBackupRestore(ctx, e.org, db.ID, bak.ID, res.ID)
			if final.TargetServiceID == "" {
				t.Fatalf("no target: %+v", final)
			}
			got, _, err := e.box.Resolve(ctx, e.ms.Org(e.org), e.prod.ID, final.TargetServiceID)
			if err != nil {
				t.Fatal(err)
			}
			v, has := got[databases.MongoDatabaseKey]
			if v != tc.want || has != (tc.want != "") {
				t.Fatalf("restored %s = %q (present %v), want %q", databases.MongoDatabaseKey, v, has, tc.want)
			}
		})
	}
}

// Restored data would be deleted with a temporary cloud machine.
func TestRestoreAvoidsTemporaryNodes(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	os := e.ms.Org(e.org)
	svc := &core.Service{ID: "svc_files", ProjectID: e.project.ID, Slug: "files"}
	for _, n := range []core.Node{
		{ID: "node1", Status: core.NodeOnline, Worker: true, Ephemeral: true},
		{ID: "node2", Status: core.NodeOnline, Worker: true},
	} {
		if err := e.ms.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := e.m.pickRestoreNode(ctx, os, svc, e.prod.ID, "", true); err != nil || got != "node2" {
		t.Errorf("restored on %q (%v), want node2", got, err)
	}
	var input *InputError
	if _, err := e.m.pickRestoreNode(ctx, os, svc, e.prod.ID, "node1", true); !errors.As(err, &input) || input.Field != "target_node_id" {
		t.Errorf("a temporary machine chosen by hand: %v", err)
	}
}

func TestGetServiceBackupSettingsFiltersEphemeralNodes(t *testing.T) {
	e := newExtEnv(t)
	ctx := context.Background()
	os := e.ms.Org(e.org)
	svc := &core.Service{
		ID:        "svc_vol_settings",
		ProjectID: e.project.ID,
		Name:      "files",
		Slug:      "files",
		Volumes:   []core.Volume{{Name: "data", MountPath: "/data"}},
	}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	for _, n := range []core.Node{
		{ID: "node_ephem", Name: "ephemeral-vm", Status: core.NodeOnline, Worker: true, Ephemeral: true, OfflineState: core.NodeInService},
		{ID: "node_perm", Name: "persistent-worker", Status: core.NodeOnline, Worker: true, Ephemeral: false, OfflineState: core.NodeInService},
		{ID: "node_cordoned", Name: "cordoned-worker", Status: core.NodeOnline, Worker: true, Cordoned: true, OfflineState: core.NodeInService},
	} {
		if err := e.ms.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	view, err := e.m.GetServiceBackupSettings(ctx, e.org, svc.ID, e.prod.ID)
	if err != nil {
		t.Fatalf("GetServiceBackupSettings: %v", err)
	}
	for _, n := range view.AvailableNodes {
		if n.ID == "node_ephem" || n.ID == "node_cordoned" {
			t.Fatalf("ineligible node %q included in AvailableNodes: %+v", n.ID, view.AvailableNodes)
		}
	}
	foundPerm := false
	for _, n := range view.AvailableNodes {
		if n.ID == "node_perm" {
			foundPerm = true
		}
	}
	if !foundPerm {
		t.Fatalf("persistent worker missing from AvailableNodes: %+v", view.AvailableNodes)
	}
}

// liveSoon makes the service's deployment live after its instance was healthy for a moment;
// before is called first.
func (e *extEnv) liveSoon(serviceID string, before func()) {
	ctx := context.Background()
	e.m.wg.Go(func() {
		time.Sleep(20 * time.Millisecond)
		if before != nil {
			before()
		}
		os := e.ms.Org(e.org)
		deps, _ := os.Deployments(ctx, serviceID, e.prod.ID, 1)
		for _, d := range deps {
			_ = os.UpdateDeploymentStatus(ctx, d.ID, d.Status, core.DeployLive, "", time.Now())
		}
	})
}
