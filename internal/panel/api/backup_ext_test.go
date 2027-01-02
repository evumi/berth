package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

func TestProjectBackupSettings(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := t.Context()
	os := h.db.Org(w.orgA)
	project := &core.Project{Slug: "fresh", Name: "Fresh"}
	_, err := os.CreateProject(ctx, project)
	must(t, err)
	must(t, os.UpdateMember(ctx, w.member, core.RoleEng, core.ScopeSelectedProjects))
	must(t, os.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: project.ID, UserID: w.member, Role: core.RoleEng}))
	eng := h.login("member@example.com", "member password")
	path := func(org, id string) string { return "/orgs/" + org + "/projects/" + id + "/backup-settings" }
	check := func(c *client, want bool) {
		t.Helper()
		var result map[string]any
		r := c.must(200, "GET", path(w.orgA, project.ID), nil, &result)
		if len(result) != 1 || result["target_configured"] != want || r.header.Get("Cache-Control") != "no-store" {
			t.Fatalf("expected only target_configured=%t and no-store", want)
		}
	}
	check(eng, false)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	configureScheduleTarget(w.owner, other.ID)
	check(eng, false)
	w.owner.must(404, "GET", path(other.ID, project.ID), nil, nil)
	configureScheduleTarget(w.owner, w.orgA)
	check(eng, true)
	check(w.owner, true)
	eng.must(403, "GET", "/orgs/"+w.orgA+"/backup-target", nil, nil)
	eng.must(404, "GET", path(w.orgA, w.project), nil, nil)
	w.owner.must(204, "DELETE", "/orgs/"+w.orgA+"/backup-target", nil, nil)
	check(eng, false)
}

func TestProjectBackupSettingsBearerScope(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/backup-settings"
	reader := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeServicesRead)
	reader.must(200, "GET", path, nil, nil)
	deployer := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeDeploy)
	var e errorBody
	deployer.must(403, "GET", path, nil, &e)
	if e.Error.RequiredScope != oauth.ScopeServicesRead {
		t.Fatalf("required scope %q", e.Error.RequiredScope)
	}
}

type backupExtAgent struct {
	mu   sync.Mutex
	s3   *backupExtS3
	cmds []*agentpb.PanelMessage
}

func (a *backupExtAgent) Send(_ context.Context, _ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	a.cmds = append(a.cmds, m)
	a.mu.Unlock()
	switch {
	case m.GetBackup() != nil:
		b := m.GetBackup()
		payload := []byte("logical-db-gzip-bytes")
		if enc := b.GetEncryption(); enc != nil {
			var buf bytes.Buffer
			ew, err := backupcrypto.NewEncryptWriter(&buf, enc.GetKey(), backupcrypto.HeaderMeta{
				KDF:        backupcrypto.KDFParams{MemMiB: uint16(enc.GetKdfMemMib()), Time: uint8(enc.GetKdfTime()), Threads: uint8(enc.GetKdfThreads())},
				KeyVersion: uint16(enc.GetKeyVersion()),
				OrgSalt:    enc.GetOrgSalt(),
			}, backupcrypto.Scope{OrgID: enc.GetOrgId(), ServiceID: enc.GetServiceId(), ObjectKey: b.GetObjectKey()})
			if err != nil {
				return &agentpb.CommandResult{Error: err.Error()}, nil
			}
			_, _ = ew.Write(payload)
			_ = ew.Close()
			payload = buf.Bytes()
		}
		a.s3.put(b.GetObjectKey(), payload)
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Backup{Backup: &agentpb.BackupResult{
			ObjectKey: b.GetObjectKey(), SizeBytes: int64(len(payload)), Sha256: "abc123",
			Encryption: func() string {
				if b.GetEncryption() != nil {
					return backupcrypto.Algorithm
				}
				return ""
			}(),
			KeyVersion: b.GetEncryption().GetKeyVersion(),
		}}}, nil
	case m.GetRunRestore() != nil:
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Restore{Restore: &agentpb.RestoreResult{AppliedBytes: 1024}}}, nil
	case m.GetRunVolumeBackup() != nil:
		vb := m.GetRunVolumeBackup()
		var items []*agentpb.VolumeBackupItemResult
		for _, v := range vb.GetVolumes() {
			a.s3.put(v.GetObjectKey(), []byte("vol-archive"))
			items = append(items, &agentpb.VolumeBackupItemResult{Name: v.GetName(), ObjectKey: v.GetObjectKey(), SizeBytes: 11, Sha256: "deadbeef"})
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeBackup{VolumeBackup: &agentpb.VolumeBackupResult{
			Items: items, TotalSizeBytes: int64(len(items) * 11),
			Encryption: func() string {
				if vb.GetEncryption() != nil {
					return backupcrypto.Algorithm
				}
				return ""
			}(),
			KeyVersion: vb.GetEncryption().GetKeyVersion(),
		}}}, nil
	case m.GetRunVolumeRestore() != nil:
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_VolumeRestore{VolumeRestore: &agentpb.VolumeRestoreResult{TotalBytes: 11, VolumesRestored: 1}}}, nil
	}
	return &agentpb.CommandResult{Error: "unexpected"}, nil
}

type backupExtS3 struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *backupExtS3) put(key string, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = append([]byte(nil), b...)
}

func (s *backupExtS3) List(context.Context, string, string) ([]backups.Object, error) {
	return nil, nil
}
func (s *backupExtS3) Remove(context.Context, string, string) error { return nil }
func (s *backupExtS3) PresignGet(_ context.Context, bucket, key string, _ time.Duration, filename string) (string, error) {
	return "https://s3.example.test/" + bucket + "/" + key + "?presigned=1&filename=" + filename, nil
}
func (s *backupExtS3) Get(_ context.Context, _, key string) (io.ReadCloser, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[key]
	if !ok {
		return nil, 0, errors.New("not found")
	}
	return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
}

type noopLifecycle struct{}

func (noopLifecycle) HoldQuiesce(context.Context, string, string, string, string) (func(context.Context) error, error) {
	return func(context.Context) error { return nil }, nil
}
func (noopLifecycle) SwapVolumeGeneration(context.Context, string, string, string, int, string, string) error {
	return nil
}

func TestBackupEncryptionRestoreDownloadAndVolumesAPI(t *testing.T) {
	h := newHarness(t)
	dbs := &databases.Manager{Store: h.db, Secrets: h.box}
	s3 := &backupExtS3{data: map[string][]byte{}}
	ag := &backupExtAgent{s3: s3}
	mgr := backups.New(backups.Config{
		LookupIP:  publicDNS,
		S3:        func(*store.BackupTarget, string) (backups.ObjectStore, error) { return s3, nil },
		PitrPoll:  10 * time.Millisecond,
		Lifecycle: noopLifecycle{},
	}, h.db, h.box, dbs, ag, nil)
	h.s.d.P2 = P2Deps{Databases: dbs, Backups: mgr}
	w := setupWorld(t, h)
	ctx := context.Background()

	// Ensure a schedulable online worker node exists.
	must(t, h.db.System().UpsertNode(ctx, &core.Node{
		ID: "nod_1", Name: "nod_1", Status: core.NodeOnline, Worker: true, OfflineState: core.NodeInService,
	}))

	owner := w.owner
	member := h.login("member@example.com", "member password")
	h.createUser("b-owner@example.com", "b owner password!")
	otherOwner := h.login("b-owner@example.com", "b owner password!")
	var orgB core.Org
	otherOwner.must(201, "POST", "/orgs", map[string]any{"name": "Org B"}, &orgB)
	oa := "/orgs/" + w.orgA

	// 1. Target setup with encryption passphrase (owner-only, Cache-Control: no-store, audited without passphrase).
	pass1 := "super-secret-backup-passphrase-v1!"
	member.must(403, "POST", oa+"/backup-target/encryption", map[string]any{"passphrase": pass1}, nil)

	var tv backups.View
	res := owner.must(200, "PUT", oa+"/backup-target", map[string]any{
		"endpoint": "https://s3.example.com", "bucket": "acme-backups",
		"access_key": "AKIA", "secret_key": "s3-very-secret-key-1234",
		"encryption_passphrase": pass1,
	}, &tv)
	if res.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("PUT backup-target Cache-Control = %q", res.header.Get("Cache-Control"))
	}
	if !tv.EncryptionEnabled || tv.EncryptionKeyVersion != 1 {
		t.Fatalf("TargetView = %+v", tv)
	}
	if strings.Contains(string(res.body), pass1) {
		t.Fatal("passphrase leaked in response body")
	}

	// Rotate via POST /backup-target/encryption.
	pass2 := "rotated-secret-backup-passphrase-v2!"
	res = owner.must(200, "POST", oa+"/backup-target/encryption", map[string]any{"passphrase": pass2}, &tv)
	if res.header.Get("Cache-Control") != "no-store" || tv.EncryptionKeyVersion != 2 {
		t.Fatalf("rotate = %+v, cache=%q", tv, res.header.Get("Cache-Control"))
	}
	// P1-10: Passphrase rotation is rate-limited per user & org (PUT with passphrase + POST share the bucket).
	for i := 2; i < backupKeyRotationsPerMinute; i++ {
		owner.must(200, "POST", oa+"/backup-target/encryption", map[string]any{"passphrase": pass2}, nil)
	}
	owner.must(429, "POST", oa+"/backup-target/encryption", map[string]any{"passphrase": pass2}, nil)
	owner.must(429, "PUT", oa+"/backup-target", map[string]any{
		"endpoint": "https://s3.example.com", "bucket": "acme-backups",
		"access_key": "AKIA", "encryption_passphrase": pass2,
	}, nil)

	// 2. Database encrypted backup + One-Click Restore + Download (raw & decrypted) + RBAC + Rate Limit.
	var db databaseView
	owner.must(201, "POST", oa+"/projects/"+w.project+"/services", map[string]any{
		"name": "main-pg", "source": map[string]any{"type": "database", "database_kind": "postgres"},
	}, &db)
	osA := h.db.Org(w.orgA)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual"}
	must(t, osA.CreateDeployment(ctx, dep))
	must(t, osA.CreateInstance(ctx, &core.Instance{
		DeploymentID: dep.ID, ServiceID: db.ID, EnvironmentID: w.prod,
		NodeID: "nod_1", ContainerID: "ctr_pg", State: core.InstanceHealthy,
	}))

	var bak store.Backup
	member.must(201, "POST", oa+"/services/"+db.ID+"/backups", nil, &bak)
	mgr.Wait()

	// Member cannot restore or download (owner only!).
	member.must(403, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/restore", map[string]any{"name": "pg-copy"}, nil)
	member.must(403, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download", map[string]any{"format": "raw"}, nil)

	// Cross-org access returns 404 (hard rule 2).
	otherOwner.must(404, "POST", "/orgs/"+orgB.ID+"/services/"+db.ID+"/backups/"+bak.ID+"/restore", map[string]any{"name": "steal"}, nil)
	otherOwner.must(404, "POST", "/orgs/"+orgB.ID+"/services/"+db.ID+"/backups/"+bak.ID+"/download", map[string]any{"format": "raw"}, nil)

	// Owner prepares decrypted download & streams exact decrypted bytes!
	var dl backups.DownloadResponse
	dlRes := owner.must(200, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download", map[string]any{"format": "decrypted"}, &dl)
	if dlRes.header.Get("Cache-Control") != "no-store" || dl.Token == "" || !dl.Encrypted {
		t.Fatalf("download resp = %+v, cache=%q", dl, dlRes.header.Get("Cache-Control"))
	}
	streamRes := owner.do("GET", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download/"+dl.Token, nil)
	if streamRes.status != 200 || streamRes.header.Get("Cache-Control") != "no-store" || string(streamRes.body) != "logical-db-gzip-bytes" {
		t.Fatalf("decrypted stream: status=%d cache=%q body=%q", streamRes.status, streamRes.header.Get("Cache-Control"), string(streamRes.body))
	}
	// Single-use token: second download fails with 404!
	owner.must(404, "GET", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download/"+dl.Token, nil, nil)

	// Rate limiting on download prepare: after backupDownloadsPerMinute requests, hits 429!
	for i := 1; i < backupDownloadsPerMinute; i++ {
		owner.must(200, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download", map[string]any{"format": "raw"}, nil)
	}
	owner.must(429, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download", map[string]any{"format": "raw"}, nil)

	// Database one-click restore -> creates new DB service!
	mgr.SetPitrHooks(func(o, s, e, n string) string { return "berth-" + o + "-" + s + "-" + e + "-" + n }, func() {
		svcs, _ := osA.Services(ctx, w.project)
		for _, s := range svcs {
			if s.ID == db.ID {
				continue
			}
			deps, _ := osA.Deployments(ctx, s.ID, w.prod, 1)
			if len(deps) == 0 {
				continue
			}
			_ = osA.CreateInstance(ctx, &core.Instance{
				DeploymentID: deps[0].ID, ServiceID: s.ID, EnvironmentID: w.prod, NodeID: "nod_1", ContainerID: "ctr_restored", State: core.InstanceHealthy,
			})
			// The restore waits for the deployment, not only for the instance.
			_ = osA.UpdateDeploymentStatus(ctx, deps[0].ID, deps[0].Status, core.DeployLive, "", time.Now())
		}
	}, nil)
	var rst backups.BackupRestoreView
	owner.must(202, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/restore", map[string]any{"name": "pg-restored"}, &rst)
	mgr.Wait()
	owner.must(200, "GET", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/restores/"+rst.ID, nil, &rst)
	if rst.Status != store.BackupRestoreSucceeded {
		t.Fatalf("db restore status = %+v", rst)
	}

	// 3. Ordinary stateful volume service: backup settings, schedule, manual backup, Blue-Green restore!
	var appSvc core.Service
	owner.must(201, "POST", oa+"/projects/"+w.project+"/services", map[string]any{
		"name": "wiki", "port": 3000,
		"source":  map[string]any{"type": "image", "image": "requarks/wiki:2"},
		"volumes": []map[string]any{{"name": "uploads", "mount_path": "/uploads"}},
	}, &appSvc)
	must(t, osA.SetVolumeNode(ctx, appSvc.ID, w.prod, "nod_1"))
	appDep := &core.Deployment{ServiceID: appSvc.ID, EnvironmentID: w.prod, Trigger: "manual"}
	must(t, osA.CreateDeployment(ctx, appDep))
	must(t, osA.CreateInstance(ctx, &core.Instance{
		DeploymentID: appDep.ID, ServiceID: appSvc.ID, EnvironmentID: w.prod, NodeID: "nod_1", ContainerID: "ctr_wiki", State: core.InstanceHealthy,
	}))

	var bs backups.ServiceBackupSettingsView
	member.must(200, "GET", oa+"/services/"+appSvc.ID+"/backup-settings", nil, &bs)
	if bs.ConsistencyMode != store.BackupConsistencyOnline || bs.BackupType != store.BackupTypeVolume {
		t.Fatalf("initial backup-settings = %+v", bs)
	}
	member.must(200, "PUT", oa+"/services/"+appSvc.ID+"/backup-settings", map[string]any{
		"consistency_mode": "quiesce", "exclude_globs": []string{"cache/**"},
	}, &bs)
	if bs.ConsistencyMode != store.BackupConsistencyQuiesce || len(bs.ExcludeGlobs) != 1 {
		t.Fatalf("updated backup-settings = %+v", bs)
	}
	// Schedule works on volume services too!
	member.must(200, "PUT", oa+"/services/"+appSvc.ID+"/backup-schedule", map[string]any{"hour": 3}, nil)

	var volBak store.Backup
	member.must(201, "POST", oa+"/services/"+appSvc.ID+"/backups", nil, &volBak)
	mgr.Wait()

	// Volume restore requires exact slug confirm.
	owner.must(422, "POST", oa+"/services/"+appSvc.ID+"/backups/"+volBak.ID+"/restore", map[string]any{"confirm": "wrong", "mode": "in_place"}, nil)
	var volRst backups.BackupRestoreView
	owner.must(202, "POST", oa+"/services/"+appSvc.ID+"/backups/"+volBak.ID+"/restore", map[string]any{"confirm": appSvc.Slug, "mode": "in_place"}, &volRst)
	mgr.Wait()
	owner.must(200, "GET", oa+"/services/"+appSvc.ID+"/backups/"+volBak.ID+"/restores/"+volRst.ID, nil, &volRst)
	if volRst.Status != store.BackupRestoreSucceeded || volRst.NewGeneration != 1 {
		t.Fatalf("vol restore = %+v", volRst)
	}

	// Verify audit trail contains all expected events and NEVER leaks passphrases, tokens, or presigned URLs!
	logs, err := osA.AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	auditJSON, _ := json.Marshal(logs)
	for _, secret := range []string{pass1, pass2, dl.Token, "presigned=1", "s3-very-secret-key"} {
		if strings.Contains(string(auditJSON), secret) {
			t.Fatalf("secret %q leaked into audit log!", secret)
		}
	}
	seenActions := map[string]bool{}
	for _, e := range logs {
		seenActions[e.Action] = true
	}
	for _, want := range []string{"backup_encryption.set", "backup.download", "backup.restore", "backup.settings"} {
		if !seenActions[want] {
			t.Errorf("missing audit action %q (seen: %v)", want, seenActions)
		}
	}
}

func TestBackupDecryptedDownloadTamperAbortsStream(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	dbs := &databases.Manager{Store: h.db, Secrets: h.box}
	s3 := &backupExtS3{data: map[string][]byte{}}
	ag := &backupExtAgent{s3: s3}
	mgr := backups.New(backups.Config{
		LookupIP:  publicDNS,
		S3:        func(*store.BackupTarget, string) (backups.ObjectStore, error) { return s3, nil },
		PitrPoll:  10 * time.Millisecond,
		Lifecycle: noopLifecycle{},
	}, h.db, h.box, dbs, ag, nil)
	h.s.d.P2 = P2Deps{Databases: dbs, Backups: mgr}
	w := setupWorld(t, h)
	must(t, h.db.System().UpsertNode(ctx, &core.Node{
		ID: "nod_1", Name: "node-1", Worker: true, Status: core.NodeOnline, OfflineState: core.NodeInService,
	}))
	owner := w.owner
	oa := "/orgs/" + w.orgA

	pass := "tamper-abort-stream-passphrase-123!"
	owner.must(200, "PUT", oa+"/backup-target", map[string]any{
		"endpoint": "https://s3.example.com", "bucket": "acme-backups",
		"access_key": "AKIA", "secret_key": "s3-very-secret-key-1234",
		"encryption_passphrase": pass,
	}, nil)

	var db databaseView
	owner.must(201, "POST", oa+"/projects/"+w.project+"/services", map[string]any{
		"name": "tamper-pg", "source": map[string]any{"type": "database", "database_kind": "postgres"},
	}, &db)
	osA := h.db.Org(w.orgA)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual"}
	must(t, osA.CreateDeployment(ctx, dep))
	must(t, osA.CreateInstance(ctx, &core.Instance{
		DeploymentID: dep.ID, ServiceID: db.ID, EnvironmentID: w.prod,
		NodeID: "nod_1", ContainerID: "ctr_pg", State: core.InstanceHealthy,
	}))

	var bak store.Backup
	owner.must(201, "POST", oa+"/services/"+db.ID+"/backups", nil, &bak)
	mgr.Wait()

	// Tamper the ciphertext body (last byte, preserving the 50-byte BERTHBK1 header so
	// NewDecryptReader validates the header and openStream sends 200 OK before AEAD fails!).
	s3.mu.Lock()
	raw := append([]byte(nil), s3.data[bak.ObjectKey]...)
	raw[len(raw)-1] ^= 0xFF
	s3.data[bak.ObjectKey] = raw
	s3.mu.Unlock()

	// 1. Direct ServeHTTP invocation must panic with http.ErrAbortHandler (not return cleanly).
	var dl1 backups.DownloadResponse
	owner.must(200, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download", map[string]any{"format": "decrypted"}, &dl1)
	u, _ := url.Parse(h.srv.URL)
	func() {
		defer func() {
			rvr := recover()
			if rvr != http.ErrAbortHandler {
				t.Fatalf("expected panic(http.ErrAbortHandler) on mid-stream tamper, got %v", rvr)
			}
		}()
		req := httptest.NewRequest("GET", "/api/v1"+oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download/"+dl1.Token, nil)
		for _, c := range owner.hc.Jar.Cookies(u) {
			req.AddCookie(c)
		}
		h.srv.Config.Handler.ServeHTTP(httptest.NewRecorder(), req)
	}()

	// 2. Over the live HTTP/1.1 httptest.Server connection, net/http aborts the chunked stream
	// without writing the terminating 0\r\n\r\n chunk, so clients see unexpected EOF / reset!
	var dl2 backups.DownloadResponse
	owner.must(200, "POST", oa+"/services/"+db.ID+"/backups/"+bak.ID+"/download", map[string]any{"format": "decrypted"}, &dl2)
	resp, err := owner.hc.Get(h.srv.URL + "/api/v1" + oa + "/services/" + db.ID + "/backups/" + bak.ID + "/download/" + dl2.Token)
	if err != nil {
		return // connection reset before headers is also a clean abort
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(resp.Body)
	if rerr == nil {
		t.Fatalf("tampered decrypted download returned clean EOF instead of aborting the HTTP stream! status=%d hdr=%v body=%q", resp.StatusCode, resp.Header, string(body))
	}
}
