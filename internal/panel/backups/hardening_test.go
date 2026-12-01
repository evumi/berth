package backups

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// publicDNS resolves every name to a public address (example.com's), except names starting
// with "internal" (10.0.0.5) and "meta" (169.254.169.254), and fails for "nxdomain".
func publicDNS(_ context.Context, host string) ([]netip.Addr, error) {
	switch {
	case strings.HasPrefix(host, "internal"):
		return []netip.Addr{netip.MustParseAddr("93.184.215.14"), netip.MustParseAddr("10.0.0.5")}, nil
	case strings.HasPrefix(host, "meta"):
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	case strings.HasPrefix(host, "nxdomain"):
		return nil, errors.New("lookup nxdomain: no such host")
	}
	return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
}

func TestTargetRefusesInternalEndpoints(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	var logs bytes.Buffer
	e.m.cfg.Log = slog.New(slog.NewTextHandler(&logs, nil))
	e.m.cfg.LocalAddrs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("93.184.215.77")} }
	for _, ep := range []string{
		"https://127.0.0.1", "https://[::1]:9000", "https://10.1.2.3", "https://172.16.0.1", "https://192.168.1.1",
		"https://100.64.0.1", "https://100.127.255.254", "https://169.254.169.254", "https://[fe80::1]", "https://[fd7a:115c::1]",
		"https://[::ffff:127.0.0.1]", "https://0.0.0.0", "https://93.184.215.77", // the panel host itself
		"https://[64:ff9b:1::10.0.0.1]", "https://[2002:0a00:0001::1]", "https://[2001::1]", "https://[fec0::1]",
		"https://internal.example.com", "https://metadata.example.com", "https://nxdomain.example.com",
	} {
		_, err := e.m.PutTarget(ctx, e.org, "", TargetInput{Endpoint: ep, Bucket: "b-1", AccessKey: "a", SecretKey: new("s3-secret-key-0123456789")})
		var ie *InputError
		if !errors.As(err, &ie) || ie.Code != CodeUnreachable || ie.Field != "endpoint" || ie.Msg != "backup storage is not reachable" {
			t.Errorf("%s: %v", ep, err)
		}
	}
	if !strings.Contains(logs.String(), "backup target refused") {
		t.Fatal("refusal details not logged")
	}
	if _, err := e.m.PutTarget(ctx, e.org, "", TargetInput{Endpoint: "https://s3.example.com", Bucket: "b-1", AccessKey: "a", SecretKey: new("x")}); err != nil {
		t.Fatalf("public endpoint: %v", err)
	}
	e.m.cfg.AllowPrivate = true
	// Changing endpoint host without re-entering secret_key must be refused.
	if _, err := e.m.PutTarget(ctx, e.org, "", TargetInput{Endpoint: "https://10.1.2.3:9000", Bucket: "b-1", AccessKey: "a"}); err == nil {
		t.Fatal("expected endpoint change without secret_key to fail")
	}
	if _, err := e.m.PutTarget(ctx, e.org, "", TargetInput{Endpoint: "https://10.1.2.3:9000", Bucket: "b-1", AccessKey: "a", SecretKey: new("x")}); err != nil {
		t.Fatalf("--backup-allow-private: %v", err)
	}
}

// TestS3DialRefusesInternal: retention's S3 client checks the resolved address on every
// dial, so a target saved while public that now resolves to loopback is refused.
func TestS3DialRefusesInternal(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>b-1</Name><IsTruncated>false</IsTruncated></ListBucketResult>`))
	}))
	defer srv.Close()
	m := New(Config{AllowHTTP: true}, nil, nil, nil, nil, nil)
	tgt := &store.BackupTarget{Endpoint: srv.URL, Bucket: "b-1", Region: "us-east-1", AccessKey: "a"}
	s3, err := m.cfg.S3(tgt, "secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	short, cancelShort := context.WithTimeout(ctx, time.Second) // minio-go retries refused dials
	defer cancelShort()
	if _, err := s3.List(short, "b-1", "x/"); err == nil || hits.Load() != 0 {
		t.Fatalf("dialed a loopback endpoint: err=%v hits=%d", err, hits.Load())
	}
	m = New(Config{AllowHTTP: true, AllowPrivate: true}, nil, nil, nil, nil, nil)
	s3, _ = m.cfg.S3(tgt, "secret")
	if _, err := s3.List(ctx, "b-1", "x/"); err != nil || hits.Load() == 0 {
		t.Fatalf("allow-private: err=%v hits=%d", err, hits.Load())
	}
	// An environment proxy would dial on the panel's behalf, past the check.
	if m.transport().Proxy != nil {
		t.Fatal("transport uses a proxy")
	}
}

func TestUnreachableStorageErrorIsGeneric(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	for _, fail := range []string{
		"upload to backups: Put \"https://s3.example.com/backups/x\": dial tcp 10.0.0.5:9000: connect: connection refused",
		"upload to backups: Put \"https://s3.example.com/backups/x\": tls: failed to verify certificate: x509: certificate is valid for internal.corp",
	} {
		e.agents.fail = fail
		b, err := e.m.Run(ctx, e.org, e.db.ID, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		e.m.Wait()
		<-e.events
		got, _ := e.ms.Org(e.org).Backup(ctx, b.ID)
		if got.Error != "storage_unreachable: backup storage is not reachable" {
			t.Fatalf("error leaks details: %q", got.Error)
		}
	}
	// S3 API errors stay visible.
	e.agents.fail = "upload to backups: Access Denied."
	b, _ := e.m.Run(ctx, e.org, e.db.ID, RunOptions{})
	e.m.Wait()
	got, _ := e.ms.Org(e.org).Backup(ctx, b.ID)
	if got.Error != "upload to backups: Access Denied." {
		t.Fatalf("S3 error: %q", got.Error)
	}
}

// TestObjectKeyPerEnvironment: keys carry the environment and nanoseconds, and retention of
// one environment never touches another's objects.
func TestObjectKeyPerEnvironment(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	e.liveIn(t, e.preview)
	e.now = e.now.Add(123456789 * time.Nanosecond)
	svc := "berth/" + e.org + "/" + e.db.ID + "/"
	old := e.now.Add(-30 * 24 * time.Hour)
	e.s3.objs = []Object{
		{Key: svc + e.prod.ID + "/2026-09-01T03:00:00Z.sql.gz", LastModified: old},
		{Key: svc + e.preview.ID + "/2026-09-01T03:00:00Z.sql.gz", LastModified: old},
		{Key: svc + "2026-09-01T03:00:00Z.sql.gz", LastModified: old}, // before environments were in the key
	}
	b, err := e.m.Run(ctx, e.org, e.db.ID, RunOptions{EnvironmentID: e.preview.ID})
	if err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	if b.ObjectKey != svc+e.preview.ID+"/2026-10-26T03:30:00.123456789Z.sql.gz" {
		t.Fatalf("key %s", b.ObjectKey)
	}
	if len(e.s3.removed) != 1 || e.s3.removed[0] != svc+e.preview.ID+"/2026-09-01T03:00:00Z.sql.gz" {
		t.Fatalf("preview retention removed %v", e.s3.removed)
	}
	e.s3.removed = nil
	b, err = e.m.Run(ctx, e.org, e.db.ID, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	if !strings.HasPrefix(b.ObjectKey, svc+e.prod.ID+"/") {
		t.Fatalf("key %s", b.ObjectKey)
	}
	if len(e.s3.removed) != 2 || e.s3.removed[0] != svc+e.prod.ID+"/2026-09-01T03:00:00Z.sql.gz" || e.s3.removed[1] != svc+"2026-09-01T03:00:00Z.sql.gz" {
		t.Fatalf("production retention removed %v", e.s3.removed)
	}
}
