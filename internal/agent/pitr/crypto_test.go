package pitr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
)

type cryptoMemObjects struct {
	data map[string][]byte
}

func (m *cryptoMemObjects) Put(_ context.Context, key string, body io.Reader, _ int64) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.data[key] = b
	return nil
}
func (m *cryptoMemObjects) Get(_ context.Context, key string) (io.ReadCloser, error) {
	b, ok := m.data[key]
	if !ok {
		return nil, errors.New("not found")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
func (m *cryptoMemObjects) Remove(_ context.Context, key string) error {
	delete(m.data, key)
	return nil
}

func TestPitrEncryptedBaseAndRotatedWALRestore(t *testing.T) {
	ctx := context.Background()
	objs := &cryptoMemObjects{data: map[string][]byte{}}

	kdf := backupcrypto.KDFParams{MemMiB: 1, Time: 1, Threads: 1}
	salt1, _ := backupcrypto.GenerateSalt()
	kek1, _ := backupcrypto.DeriveKEK([]byte("pitr-passphrase-version-1-abcd"), salt1, kdf)
	sub1, _ := backupcrypto.DeriveServiceKey(kek1, "org_p", "svc_pg")
	enc1 := &EncConfig{Key: sub1, Meta: backupcrypto.HeaderMeta{KDF: kdf, KeyVersion: 1, OrgSalt: salt1}, OrgID: "org_p", ServiceID: "svc_pg"}

	salt2, _ := backupcrypto.GenerateSalt()
	kek2, _ := backupcrypto.DeriveKEK([]byte("pitr-passphrase-version-2-efgh"), salt2, kdf)
	sub2, _ := backupcrypto.DeriveServiceKey(kek2, "org_p", "svc_pg")
	enc2 := &EncConfig{Key: sub2, Meta: backupcrypto.HeaderMeta{KDF: kdf, KeyVersion: 2, OrgSalt: salt2}, OrgID: "org_p", ServiceID: "svc_pg"}

	// Build a minimal base tar containing PG_VERSION and a 64-byte dummy WAL segment.
	var baseTar bytes.Buffer
	tw := tar.NewWriter(&baseTar)
	_ = tw.WriteHeader(&tar.Header{Name: "PG_VERSION", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3})
	_, _ = tw.Write([]byte("17\n"))
	_ = tw.WriteHeader(&tar.Header{Name: "pg_wal/000000010000000000000001", Typeflag: tar.TypeReg, Mode: 0o600, Size: 64})
	_, _ = tw.Write(bytes.Repeat([]byte("A"), 64))
	_ = tw.Close()

	// Encrypt base backup under key version 1.
	baseKey := "org_p/svc_pg/env_p/pitr/base/20261201T000000Z/base.tar.gz.enc"
	var baseEnc bytes.Buffer
	ew, err := backupcrypto.NewEncryptWriter(&baseEnc, enc1.Key, enc1.Meta, backupcrypto.Scope{OrgID: "org_p", ServiceID: "svc_pg", ObjectKey: baseKey})
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(ew)
	_, _ = gw.Write(baseTar.Bytes())
	_ = gw.Close()
	_ = ew.Close()
	objs.data[baseKey] = baseEnc.Bytes()

	// Store WAL segment 2 unencrypted (legacy), WAL segment 3 encrypted with v1, WAL segment 4 encrypted with v2, history encrypted with v2.
	wal2Key := "org_p/svc_pg/env_p/pitr/wal/00000001/000000010000000000000002.gz"
	wal3Key := "org_p/svc_pg/env_p/pitr/wal/00000001/000000010000000000000003.gz.enc"
	wal4Key := "org_p/svc_pg/env_p/pitr/wal/00000002/000000020000000000000004.partial.gz.enc"
	histKey := "org_p/svc_pg/env_p/pitr/wal/00000002/00000002.history.enc"

	if _, err := putGzipEnc(ctx, objs, wal2Key, nil, bytes.Repeat([]byte("2"), 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := putGzipEnc(ctx, objs, wal3Key, enc1, bytes.Repeat([]byte("3"), 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := putGzipEnc(ctx, objs, wal4Key, enc2, bytes.Repeat([]byte("4"), 16)); err != nil {
		t.Fatal(err)
	}
	if err := putRawEnc(ctx, objs, histKey, enc2, []byte("1\t0/4000000\tpromoted\n")); err != nil {
		t.Fatal(err)
	}

	// BuildRestoreTar with both keys succeeds and extracts all files decrypted & padded.
	var out bytes.Buffer
	stats, err := BuildRestoreTar(ctx, objs, RestoreSpec{
		BaseKey:   baseKey,
		WALKeys:   []string{wal2Key, wal3Key, wal4Key, histKey},
		Target:    "2026-12-01 01:00:00.000000+00",
		OrgID:     "org_p",
		ServiceID: "svc_pg",
		Keys:      map[uint16][]byte{1: sub1, 2: sub2},
	}, &out)
	if err != nil {
		t.Fatalf("BuildRestoreTar: %v", err)
	}
	if stats.Segments != 3 {
		t.Fatalf("segments = %d, want 3", stats.Segments)
	}
	got := map[string][]byte{}
	tr := tar.NewReader(&out)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = b
	}
	if string(got["PG_VERSION"]) != "17\n" {
		t.Fatalf("missing PG_VERSION")
	}
	if len(got["berth-restore/wal/000000020000000000000004"]) != 64 {
		t.Fatalf("partial encrypted WAL not padded to 64 bytes: len=%d", len(got["berth-restore/wal/000000020000000000000004"]))
	}
	if !strings.Contains(string(got["berth-restore/wal/00000002.history"]), "promoted") {
		t.Fatalf("encrypted history mismatch: %q", got["berth-restore/wal/00000002.history"])
	}

	// Missing key v2 must fail cleanly.
	out.Reset()
	if _, err := BuildRestoreTar(ctx, objs, RestoreSpec{
		BaseKey:   baseKey,
		WALKeys:   []string{wal4Key},
		Target:    "2026-12-01 01:00:00.000000+00",
		OrgID:     "org_p",
		ServiceID: "svc_pg",
		Keys:      map[uint16][]byte{1: sub1},
	}, &out); err == nil {
		t.Fatal("expected error when key version 2 is missing")
	}

	// Fingerprint changes on encryption key rotation.
	req1 := &agentpb.PitrArchive{ContainerId: "c1", Prefix: "p/", Encryption: &agentpb.BackupEncryption{Key: sub1, KeyVersion: 1, OrgId: "org_p", ServiceId: "svc_pg"}}
	req2 := &agentpb.PitrArchive{ContainerId: "c1", Prefix: "p/", Encryption: &agentpb.BackupEncryption{Key: sub2, KeyVersion: 2, OrgId: "org_p", ServiceId: "svc_pg"}}
	if fingerprint(req1) == fingerprint(req2) {
		t.Fatal("archiver fingerprint did not change on key rotation")
	}

	// Regression test (P1-8): when both plain and encrypted versions of the same WAL segment
	// or timeline history exist (encryption enabled mid-archive), BuildRestoreTar deduplicates
	// and never writes duplicate tar headers (preferring full > partial and .enc > plain).
	dupPlainPartial := "org_p/svc_pg/env_p/pitr/wal/00000001/000000010000000000000002.partial.gz"
	dupEncPartial := "org_p/svc_pg/env_p/pitr/wal/00000001/000000010000000000000002.partial.gz.enc"
	dupPlainFull := wal2Key
	dupEncFull := "org_p/svc_pg/env_p/pitr/wal/00000001/000000010000000000000002.gz.enc"
	dupPlainHist := "org_p/svc_pg/env_p/pitr/wal/00000002/00000002.history"
	dupEncHist := histKey
	if _, err := putGzipEnc(ctx, objs, dupPlainPartial, nil, bytes.Repeat([]byte{0x11}, 16)); err != nil {
		t.Fatal(err)
	}
	if _, err := putGzipEnc(ctx, objs, dupEncPartial, enc1, bytes.Repeat([]byte{0x22}, 16)); err != nil {
		t.Fatal(err)
	}
	if _, err := putGzipEnc(ctx, objs, dupEncFull, enc1, bytes.Repeat([]byte{0xEE}, 64)); err != nil {
		t.Fatal(err)
	}
	objs.data[dupPlainHist] = []byte("plain-history\n")

	out.Reset()
	stats2, err := BuildRestoreTar(ctx, objs, RestoreSpec{
		BaseKey:   baseKey,
		WALKeys:   []string{dupPlainPartial, dupEncPartial, dupPlainFull, dupEncFull, dupPlainHist, dupEncHist},
		Target:    "2026-12-01 01:00:00.000000+00",
		OrgID:     "org_p",
		ServiceID: "svc_pg",
		Keys:      map[uint16][]byte{1: sub1, 2: sub2},
	}, &out)
	if err != nil {
		t.Fatalf("BuildRestoreTar dedup: %v", err)
	}
	if stats2.Segments != 1 {
		t.Fatalf("dedup segments = %d, want 1", stats2.Segments)
	}
	seenEntries := map[string]int{}
	tr2 := tar.NewReader(&out)
	for {
		h, err := tr2.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seenEntries[h.Name]++
		body, _ := io.ReadAll(tr2)
		if h.Name == "berth-restore/wal/000000010000000000000002" && !bytes.Equal(body, bytes.Repeat([]byte{0xEE}, 64)) {
			t.Fatal("expected encrypted full segment to win over plain full segment")
		}
		if h.Name == "berth-restore/wal/00000002.history" && !strings.Contains(string(body), "promoted") {
			t.Fatalf("expected encrypted history to win over plain history, got %q", body)
		}
	}
	for name, count := range seenEntries {
		if count != 1 {
			t.Fatalf("duplicate tar entry %s appeared %d times", name, count)
		}
	}
}
