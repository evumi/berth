package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
)

func TestPlanRestoreAllEngines(t *testing.T) {
	// Postgres: single transaction, password in env only.
	pg, err := PlanRestore(&agentpb.RunRestore{
		Kind:  "postgres",
		DbEnv: map[string]string{"PGUSER": "app", "PGPASSWORD": "secret-pg", "PGDATABASE": "app"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pg.Env["PGPASSWORD"] != "secret-pg" || string(pg.Prefix) != "BEGIN;\n" || string(pg.Suffix) != "\nCOMMIT;\n" {
		t.Fatalf("pg plan: %+v", pg)
	}
	for _, a := range pg.Argv {
		if strings.Contains(a, "secret-pg") {
			t.Fatal("password leaked into pg argv")
		}
	}

	// MySQL: MYSQL_PWD in env only.
	my, err := PlanRestore(&agentpb.RunRestore{
		Kind:  "mysql",
		DbEnv: map[string]string{"BERTH_DB_USER": "root", "MYSQL_PWD": "secret-my"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if my.Env["MYSQL_PWD"] != "secret-my" {
		t.Fatalf("mysql env missing password")
	}

	// MongoDB: 0600 temp config file, --archive --gzip.
	mg, err := PlanRestore(&agentpb.RunRestore{
		Kind:  "mongodb",
		DbEnv: map[string]string{"BERTH_DB_USER": "root", "BERTH_DB_PASSWORD": "secret-mg"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !mg.KeepGzip || !strings.HasPrefix(mg.Path, "/tmp/berth-restore-") || !bytes.Contains(mg.File, []byte("secret-mg")) {
		t.Fatalf("mongo plan: %+v", mg)
	}

	// Redis: volume restore.
	rd, err := PlanRestore(&agentpb.RunRestore{Kind: "redis"})
	if err != nil || !rd.RedisVolume {
		t.Fatalf("redis plan: %+v err=%v", rd, err)
	}

	// libSQL: HTTP pipeline.
	ls, err := PlanRestore(&agentpb.RunRestore{Kind: "libsql", DbEnv: map[string]string{"BERTH_DB_TOKEN": "tok-123"}})
	if err != nil || !ls.HTTPPipeline || ls.Token != "tok-123" {
		t.Fatalf("libsql plan: %+v err=%v", ls, err)
	}

	// Bad identifiers rejected.
	if _, err := PlanRestore(&agentpb.RunRestore{Kind: "postgres", DbEnv: map[string]string{"PGDATABASE": "a;rm -rf /"}}); err == nil {
		t.Fatal("expected error for invalid postgres db name")
	}
	if _, err := PlanRestore(&agentpb.RunRestore{Kind: "libsql"}); err == nil {
		t.Fatal("expected error for missing libsql token")
	}
}

func TestWriteRedisRestoreTar(t *testing.T) {
	rdb := []byte("REDIS0011\xfa\x09redis-ver\x057.4.0\xff12345678")
	var buf bytes.Buffer
	if err := writeRedisRestoreTar(&buf, bytes.NewReader(rdb), int64(len(rdb))); err != nil {
		t.Fatal(err)
	}
	entries := map[string]*tar.Header{}
	bodies := map[string][]byte{}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		entries[h.Name] = h
		bodies[h.Name] = b
	}
	if !bytes.Equal(bodies["dump.rdb"], rdb) {
		t.Fatalf("dump.rdb mismatch")
	}
	if h := entries["appendonlydir/appendonly.aof.1.base.rdb"]; h == nil || h.Typeflag != tar.TypeLink || h.Linkname != "dump.rdb" {
		t.Fatalf("unexpected base hardlink header: %+v", h)
	}
	if !strings.Contains(string(bodies["appendonlydir/appendonly.aof.manifest"]), "appendonly.aof.1.base.rdb seq 1 type b") {
		t.Fatalf("unexpected manifest: %q", bodies["appendonlydir/appendonly.aof.manifest"])
	}
}

// redis-cli --rdb - leaves the end mark of the replication stream behind the RDB.
func TestRDBLength(t *testing.T) {
	rdb := "REDIS0011" + strings.Repeat("v", 60) + "\xff\x01\x02\x03\x04\x05\x06\x07\x08"
	mark := strings.Repeat("0123456789abcdef", 3)[:40]
	for name, tc := range map[string]struct {
		in   string
		want int
	}{
		"with the mark":         {rdb + mark, len(rdb)},
		"without it":            {rdb, len(rdb)},
		"something else behind": {rdb + strings.Repeat("Z", 40), len(rdb) + 40},
		"no end before it":      {"REDIS0011" + strings.Repeat("v", 60) + mark, 109},
		"shorter than a mark":   {"REDIS0011\xff12345678", 18},
	} {
		got, err := rdbLength(strings.NewReader(tc.in), int64(len(tc.in)))
		if err != nil || got != int64(tc.want) {
			t.Errorf("%s: %d, %v; want %d", name, got, err, tc.want)
		}
	}
}

func TestRestoreLibSQLHTTPPipeline(t *testing.T) {
	var gotSQL string
	var gotAuth string
	var failSQL bool
	var emptyResults bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var req struct {
			Requests []struct {
				Type string `json:"type"`
				SQL  string `json:"sql"`
			} `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if len(req.Requests) > 0 {
			gotSQL = req.Requests[0].SQL
		}
		if failSQL {
			_, _ = w.Write([]byte(`{"results":[{"type":"error","error":{"message":"syntax error"}}]}`))
			return
		}
		if emptyResults {
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"type":"ok"},{"type":"ok"}]}`))
	}))
	defer srv.Close()

	makePayload := func(sql string) (*s3PayloadReader, string) {
		var gz bytes.Buffer
		gw := gzip.NewWriter(&gz)
		_, _ = gw.Write([]byte(sql))
		_ = gw.Close()
		sum := sha256.Sum256(gz.Bytes())
		hexSum := hex.EncodeToString(sum[:])
		return &s3PayloadReader{
			raw:      io.NopCloser(bytes.NewReader(nil)),
			r:        bytes.NewReader(gz.Bytes()),
			hash:     sha256.New(),
			expected: hexSum,
		}, hexSum
	}

	p, _ := makePayload("CREATE TABLE t(id INT); INSERT INTO t VALUES (1);")
	applied, err := restoreLibSQL(context.Background(), srv.URL, "my-token", p)
	if err != nil {
		t.Fatalf("restoreLibSQL: %v", err)
	}
	if applied == 0 || gotAuth != "Bearer my-token" || !strings.Contains(gotSQL, "CREATE TABLE t") {
		t.Fatalf("unexpected restore result: applied=%d auth=%q sql=%q", applied, gotAuth, gotSQL)
	}

	// Server SQL error surfaces cleanly.
	failSQL = true
	p2, _ := makePayload("BAD SQL;")
	if _, err := restoreLibSQL(context.Background(), srv.URL, "my-token", p2); err == nil || !strings.Contains(err.Error(), "syntax error") {
		t.Fatalf("expected syntax error, got %v", err)
	}

	// Empty pipeline results (no "ok") must fail instead of silently succeeding.
	failSQL = false
	emptyResults = true
	pEmpty, _ := makePayload("SELECT 1;")
	if _, err := restoreLibSQL(context.Background(), srv.URL, "my-token", pEmpty); err == nil || !strings.Contains(err.Error(), "no ok results") {
		t.Fatalf("expected error on empty pipeline results, got %v", err)
	}
	emptyResults = false

	// Bad checksum fails before calling sqld.
	p3, _ := makePayload("SELECT 1;")
	p3.expected = strings.Repeat("0", 64)
	if _, err := restoreLibSQL(context.Background(), srv.URL, "my-token", p3); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
}

// minimalS3 implements S3 path-style GET/HEAD/PUT/DELETE plus multipart upload for minio-go tests.
type minimalS3 struct {
	mu    sync.Mutex
	objs  map[string][]byte
	parts map[string][]byte
}

func newMinimalS3(t *testing.T) (*minimalS3, *httptest.Server) {
	t.Helper()
	m := &minimalS3{objs: map[string][]byte{}, parts: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		q := r.URL.Query()
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			if q.Has("uploads") {
				m.parts[key] = nil
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>bkt</Bucket><Key>` + key + `</Key><UploadId>up1</UploadId></InitiateMultipartUploadResult>`))
				return
			}
			if q.Get("uploadId") != "" {
				m.objs[key] = m.parts[key]
				delete(m.parts, key)
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult><Bucket>bkt</Bucket><Key>` + key + `</Key><ETag>"deadbeef"</ETag></CompleteMultipartUploadResult>`))
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodPut:
			body := readS3Body(r)
			if q.Get("uploadId") != "" {
				m.parts[key] = append(m.parts[key], body...)
			} else {
				m.objs[key] = body
			}
			w.Header().Set("ETag", `"deadbeef"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			b, ok := m.objs[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", itoa(len(b)))
			w.Header().Set("ETag", `"deadbeef"`)
			w.Header().Set("Last-Modified", "Mon, 01 Dec 2026 00:00:00 GMT")
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			b, ok := m.objs[key]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", itoa(len(b)))
			w.Header().Set("ETag", `"deadbeef"`)
			w.Header().Set("Last-Modified", "Mon, 01 Dec 2026 00:00:00 GMT")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
		case http.MethodDelete:
			delete(m.objs, key)
			delete(m.parts, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return m, srv
}

func readS3Body(r *http.Request) []byte {
	raw, _ := io.ReadAll(r.Body)
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return raw
	}
	// Strip AWS SigV4 streaming chunk framing: "<hex>[;chunk-signature=...]\r\n<payload>\r\n".
	var out []byte
	for len(raw) > 0 {
		idx := bytes.Index(raw, []byte("\r\n"))
		if idx < 0 {
			break
		}
		hdr := string(raw[:idx])
		if semi := strings.IndexByte(hdr, ';'); semi >= 0 {
			hdr = hdr[:semi]
		}
		var n int
		for _, ch := range hdr {
			n <<= 4
			switch {
			case ch >= '0' && ch <= '9':
				n |= int(ch - '0')
			case ch >= 'a' && ch <= 'f':
				n |= int(ch-'a') + 10
			case ch >= 'A' && ch <= 'F':
				n |= int(ch-'A') + 10
			}
		}
		raw = raw[idx+2:]
		if n == 0 {
			break
		}
		if n > len(raw) {
			n = len(raw)
		}
		out = append(out, raw[:n]...)
		raw = raw[n:]
		if bytes.HasPrefix(raw, []byte("\r\n")) {
			raw = raw[2:]
		}
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

type fakeVolDocker struct {
	mu      sync.Mutex
	volumes map[string]volume.Volume
	data    map[string][]byte
	helpers map[string]string // container ID -> volume name
}

func newFakeVolDocker() *fakeVolDocker {
	return &fakeVolDocker{
		volumes: map[string]volume.Volume{},
		data:    map[string][]byte{},
		helpers: map[string]string{},
	}
}

func (f *fakeVolDocker) ImageImport(context.Context, client.ImageImportSource, string, client.ImageImportOptions) (client.ImageImportResult, error) {
	return io.NopCloser(strings.NewReader(`{"status":"sha256:1111111111111111111111111111111111111111111111111111111111111111"}`)), nil
}
func (f *fakeVolDocker) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	var out client.ImageInspectResult
	_ = json.Unmarshal([]byte(`{"Id":"sha256:1111111111111111111111111111111111111111111111111111111111111111","Config":{"Labels":{"berth.system":"volume-helper","berth.volume-helper":"1"}}}`), &out)
	return out, nil
}
func (f *fakeVolDocker) VolumeInspect(_ context.Context, name string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.volumes[name]
	if !ok {
		return client.VolumeInspectResult{}, errdefs.ErrNotFound
	}
	return client.VolumeInspectResult{Volume: v}, nil
}
func (f *fakeVolDocker) VolumeCreate(_ context.Context, o client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := volume.Volume{Name: o.Name, Driver: o.Driver, Labels: o.Labels}
	f.volumes[o.Name] = v
	return client.VolumeCreateResult{Volume: v}, nil
}
func (f *fakeVolDocker) VolumeRemove(_ context.Context, name string, _ client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.volumes, name)
	delete(f.data, name)
	return client.VolumeRemoveResult{}, nil
}
func (f *fakeVolDocker) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	return client.ContainerListResult{}, nil
}
func (f *fakeVolDocker) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{}, nil
}
func (f *fakeVolDocker) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := "h-" + o.Name
	f.helpers[id] = o.HostConfig.Mounts[0].Source
	return client.ContainerCreateResult{ID: id}, nil
}
func (f *fakeVolDocker) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.helpers, id)
	return client.ContainerRemoveResult{}, nil
}
func (f *fakeVolDocker) CopyFromContainer(_ context.Context, id string, _ client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	f.mu.Lock()
	vol := f.helpers[id]
	b := f.data[vol]
	f.mu.Unlock()
	if b == nil {
		var empty bytes.Buffer
		_ = tar.NewWriter(&empty).Close()
		b = empty.Bytes()
	}
	return client.CopyFromContainerResult{Content: io.NopCloser(bytes.NewReader(b))}, nil
}
func (f *fakeVolDocker) CopyToContainer(_ context.Context, id string, o client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	body, err := io.ReadAll(o.Content)
	if err != nil {
		return client.CopyToContainerResult{}, err
	}
	f.mu.Lock()
	vol := f.helpers[id]
	f.data[vol] = body
	f.mu.Unlock()
	return client.CopyToContainerResult{}, nil
}

func makeSampleTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "data", Typeflag: tar.TypeDir, Mode: 0o755})
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: "data/" + name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	return buf.Bytes()
}

func TestVolumeBackupAndRestoreEncryptedRoundTripAndRollback(t *testing.T) {
	s3Store, srv := newMinimalS3(t)
	fd := newFakeVolDocker()
	srcVol1 := "berth-org_a-svc_app-env_p-data"
	srcVol2 := "berth-org_a-svc_app-env_p-uploads"
	fd.volumes[srcVol1] = volume.Volume{Name: srcVol1, Driver: "local"}
	fd.volumes[srcVol2] = volume.Volume{Name: srcVol2, Driver: "local"}
	fd.data[srcVol1] = makeSampleTar(t, map[string]string{"app.db": "sqlite-bytes", "tmp.tmp": "drop-me"})
	fd.data[srcVol2] = makeSampleTar(t, map[string]string{"img.png": "png-bytes"})

	salt, _ := backupcrypto.GenerateSalt()
	kdf := backupcrypto.KDFParams{MemMiB: 1, Time: 1, Threads: 1}
	kek, _ := backupcrypto.DeriveKEK([]byte("strong-volume-passphrase-12345"), salt, kdf)
	subkey, _ := backupcrypto.DeriveServiceKey(kek, "org_a", "svc_app")
	enc := &agentpb.BackupEncryption{
		Key: subkey, OrgSalt: salt, KdfMemMib: uint32(kdf.MemMiB), KdfTime: uint32(kdf.Time),
		KdfThreads: uint32(kdf.Threads), KeyVersion: 1, OrgId: "org_a", ServiceId: "svc_app",
	}

	runner := &Runner{
		Volumes: &volcopy.Runner{Docker: fd},
		Dial:    netguard.Policy{AllowLocal: true},
	}
	target := &agentpb.S3Target{Endpoint: srv.URL, Bucket: "bkt", AccessKey: "ak", SecretKey: "sk", Region: "us-east-1"}

	bRes, err := runner.RunVolumeBackup(context.Background(), &agentpb.RunVolumeBackup{
		ConsistencyMode: "online",
		ExcludeGlobs:    []string{"*.tmp"},
		Target:          target,
		Encryption:      enc,
		Volumes: []*agentpb.VolumeBackupEntry{
			{Name: "data", DockerVolume: srcVol1, ObjectKey: "org_a/svc_app/env_p/volumes/bak_1/data.tar.gz.enc"},
			{Name: "uploads", DockerVolume: srcVol2, ObjectKey: "org_a/svc_app/env_p/volumes/bak_1/uploads.tar.gz.enc"},
		},
	})
	if err != nil {
		t.Fatalf("RunVolumeBackup: %v", err)
	}
	if len(bRes.Items) != 2 || bRes.Encryption != backupcrypto.Algorithm || bRes.KeyVersion != 1 {
		t.Fatalf("unexpected backup result: %+v", bRes)
	}
	// Verify S3 objects are encrypted with BERTHBK1 magic.
	rawObj := s3Store.objs["bkt/org_a/svc_app/env_p/volumes/bak_1/data.tar.gz.enc"]
	if !bytes.HasPrefix(rawObj, []byte(backupcrypto.Magic)) {
		t.Fatal("uploaded volume backup is not encrypted with BERTHBK1")
	}

	// Restore into g1 generation volumes.
	dstVol1 := "berth-org_a-svc_app-env_p-data-g1"
	dstVol2 := "berth-org_a-svc_app-env_p-uploads-g1"
	rRes, err := runner.RunVolumeRestore(context.Background(), &agentpb.RunVolumeRestore{
		Target:     target,
		Encryption: enc,
		Labels:     map[string]string{"berth.managed": "1"},
		Volumes: []*agentpb.VolumeRestoreEntry{
			{Name: "data", DockerVolume: dstVol1, ObjectKey: bRes.Items[0].ObjectKey, ExpectedSha256: bRes.Items[0].Sha256},
			{Name: "uploads", DockerVolume: dstVol2, ObjectKey: bRes.Items[1].ObjectKey, ExpectedSha256: bRes.Items[1].Sha256},
		},
	})
	if err != nil {
		t.Fatalf("RunVolumeRestore: %v", err)
	}
	if rRes.VolumesRestored != 2 {
		t.Fatalf("restored %d volumes, want 2", rRes.VolumesRestored)
	}
	// Check restored tar contains app.db and NOT tmp.tmp!
	tr := tar.NewReader(bytes.NewReader(fd.data[dstVol1]))
	restoredFiles := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		restoredFiles[h.Name] = string(b)
	}
	if restoredFiles["app.db"] != "sqlite-bytes" {
		t.Fatalf("missing app.db in restored volume: %v", restoredFiles)
	}
	if _, ok := restoredFiles["tmp.tmp"]; ok {
		t.Fatalf("excluded file tmp.tmp leaked into backup/restore")
	}

	// Multi-volume rollback: if volume #2 has wrong SHA-256, volume #1 (g2) MUST be removed too!
	dstG2_1 := "berth-org_a-svc_app-env_p-data-g2"
	dstG2_2 := "berth-org_a-svc_app-env_p-uploads-g2"
	_, err = runner.RunVolumeRestore(context.Background(), &agentpb.RunVolumeRestore{
		Target:     target,
		Encryption: enc,
		Volumes: []*agentpb.VolumeRestoreEntry{
			{Name: "data", DockerVolume: dstG2_1, ObjectKey: bRes.Items[0].ObjectKey, ExpectedSha256: bRes.Items[0].Sha256},
			{Name: "uploads", DockerVolume: dstG2_2, ObjectKey: bRes.Items[1].ObjectKey, ExpectedSha256: strings.Repeat("f", 64)},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch on volume 2, got %v", err)
	}
	if _, exists := fd.volumes[dstG2_1]; exists {
		t.Fatal("rollback failed: g2 volume 1 was left behind after volume 2 checksum failure")
	}
	if _, exists := fd.volumes[dstG2_2]; exists {
		t.Fatal("rollback failed: g2 volume 2 was left behind after checksum failure")
	}
}


type fakeEarlyExitExecDocker struct {
	stderr string
	code   int
	done   chan struct{}
}

func (f *fakeEarlyExitExecDocker) Close() error { return nil }
func (f *fakeEarlyExitExecDocker) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{}, nil
}
func (f *fakeEarlyExitExecDocker) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	return client.ExecCreateResult{ID: "e1"}, nil
}
func (f *fakeEarlyExitExecDocker) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return client.ExecAttachResult{}, err
	}
	f.done = make(chan struct{})
	go func() {
		defer close(f.done)
		srv, err := ln.Accept()
		_ = ln.Close()
		if err != nil {
			return
		}
		// Simulate psql exiting immediately on the first statement without draining stdin:
		// write stderr frame, then close connection so subsequent stdin writes get broken pipe.
		var buf [64]byte
		_, _ = srv.Read(buf[:])
		hdr := []byte{byte(stdcopy.Stderr), 0, 0, 0, 0, 0, 0, byte(len(f.stderr))}
		_, _ = srv.Write(append(hdr, f.stderr...))
		_ = srv.Close()
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		return client.ExecAttachResult{}, err
	}
	return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(conn, "")}, nil
}
func (f *fakeEarlyExitExecDocker) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	<-f.done
	return client.ExecInspectResult{Running: false, ExitCode: f.code}, nil
}
func (f *fakeEarlyExitExecDocker) ExecStart(context.Context, string, client.ExecStartOptions) (client.ExecStartResult, error) {
	return client.ExecStartResult{}, nil
}

func TestExecRestoreSurfacesClientErrorOnBrokenPipe(t *testing.T) {
	// Write a large gzipped SQL payload (>2 MiB) so writing to stdin hits broken pipe when
	// the client closes the connection immediately after writing its SQL error to stderr.
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	line := strings.Repeat("INSERT INTO t VALUES (1);\n", 1024)
	for i := 0; i < 80; i++ {
		_, _ = gw.Write([]byte(line))
	}
	_ = gw.Close()
	sum := sha256.Sum256(gz.Bytes())
	payload := &s3PayloadReader{
		raw:      io.NopCloser(bytes.NewReader(nil)),
		r:        bytes.NewReader(gz.Bytes()),
		hash:     sha256.New(),
		expected: hex.EncodeToString(sum[:]),
	}
	fd := &fakeEarlyExitExecDocker{
		stderr: "ERROR: syntax error at or near \"BADSQL\"",
		code:   3,
	}
	r := &Runner{cli: fd}
	plan := &RestorePlan{
		Argv:   []string{"psql", "-v", "ON_ERROR_STOP=1"},
		Prefix: []byte("BEGIN;\n"),
		Suffix: []byte("\nCOMMIT;\n"),
	}
	_, err := r.execRestore(context.Background(), "cid", plan, payload)
	if err == nil {
		t.Fatal("expected error from execRestore")
	}
	if !strings.Contains(err.Error(), "exited with code 3") || !strings.Contains(err.Error(), "syntax error") {
		t.Fatalf("expected psql exit code + stderr (not broken pipe), got: %v", err)
	}
}
