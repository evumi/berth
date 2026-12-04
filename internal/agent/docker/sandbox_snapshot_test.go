package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
)

type tarSpec struct {
	hdr  tar.Header
	body []byte
}

func buildTarGz(t *testing.T, specs []tarSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, s := range specs {
		h := s.hdr
		if h.Typeflag == 0 || h.Typeflag == tar.TypeReg {
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(s.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if len(s.body) > 0 {
			if _, err := tw.Write(s.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encryptSnapshotBytes(t *testing.T, plain []byte, key, salt []byte, orgID, svcID, objKey string) []byte {
	t.Helper()
	var buf bytes.Buffer
	ew, err := backupcrypto.NewEncryptWriter(&buf, key, backupcrypto.HeaderMeta{
		KDF:        backupcrypto.KDFParams{MemMiB: 1, Time: 1, Threads: 1},
		KeyVersion: 1,
		OrgSalt:    salt,
	}, backupcrypto.Scope{
		OrgID:     orgID,
		ServiceID: svcID,
		ObjectKey: objKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ew.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := ew.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRestoreSnapshotRejectsPlaintextDowngrade(t *testing.T) {
	// H3: When SnapshotEncryption or SnapshotDecryptionKeys is supplied, a plaintext
	// snapshot object MUST be rejected without ever executing tar in the container.
	plain := buildTarGz(t, []tarSpec{{
		hdr:  tar.Header{Name: "hello.txt", Mode: 0o644},
		body: []byte("plaintext"),
	}})
	key := bytes.Repeat([]byte{0x42}, backupcrypto.KeySize)
	salt := bytes.Repeat([]byte{0x11}, backupcrypto.SaltSize)
	encCfg := &agentpb.BackupEncryption{
		Key:        key,
		KeyVersion: 1,
		OrgSalt:    salt,
		OrgId:      "org_a",
		ServiceId:  "svc_sbx",
		KdfMemMib:  1,
		KdfTime:    1,
		KdfThreads: 1,
	}

	for _, tc := range []struct {
		name string
		req  *agentpb.CreateSandbox
	}{
		{"primary encryption key set", &agentpb.CreateSandbox{SnapshotKey: "org_a/snap.tar.gz.enc", SnapshotEncryption: encCfg}},
		{"decryption keys set", &agentpb.CreateSandbox{SnapshotKey: "org_a/snap.tar.gz.enc", SnapshotDecryptionKeys: []*agentpb.BackupEncryption{encCfg}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := &scriptedExec{t: t}
			err := restoreSnapshotStream(context.Background(), se, "c1", bytes.NewReader(plain), tc.req, 64, 1<<20)
			if err == nil || !strings.Contains(err.Error(), "not encrypted") {
				t.Fatalf("expected plaintext downgrade refusal, got err=%v", err)
			}
			if len(se.calls) != 0 {
				t.Fatalf("tar exec must not run on rejected plaintext downgrade; calls=%d", len(se.calls))
			}
		})
	}
}

func TestRestoreSnapshotEncryptedRoundTripAndTamperRejection(t *testing.T) {
	plain := buildTarGz(t, []tarSpec{
		{hdr: tar.Header{Name: "app/main.py", Mode: 0o6755}, body: []byte("print('ok')\n")},
		{hdr: tar.Header{Name: "app/link.py", Typeflag: tar.TypeSymlink, Linkname: "main.py"}},
	})
	key := bytes.Repeat([]byte{0x5a}, backupcrypto.KeySize)
	salt := bytes.Repeat([]byte{0x22}, backupcrypto.SaltSize)
	objKey := "org_a/sandboxes/snap_1.tar.gz.enc"
	enc := encryptSnapshotBytes(t, plain, key, salt, "org_a", "svc_sbx", objKey)

	req := &agentpb.CreateSandbox{
		SnapshotKey: objKey,
		SnapshotEncryption: &agentpb.BackupEncryption{
			Key:        key,
			KeyVersion: 1,
			OrgSalt:    salt,
			OrgId:      "org_a",
			ServiceId:  "svc_sbx",
			KdfMemMib:  1,
			KdfTime:    1,
			KdfThreads: 1,
		},
	}

	se := &scriptedExec{t: t, steps: []scriptedStep{{code: 0}}}
	if err := restoreSnapshotStream(context.Background(), se, "c1", bytes.NewReader(enc), req, 64, 1<<20); err != nil {
		t.Fatalf("encrypted restore failed: %v", err)
	}
	if len(se.calls) != 1 || se.calls[0].User != SandboxUser {
		t.Fatalf("unexpected exec calls: %+v", se.calls)
	}
	if !slices.Contains(se.calls[0].Env, systemExecPath) {
		t.Fatalf("execTarExtract missing fixed system PATH: %v", se.calls[0].Env)
	}

	// Verify execTarStreamOut also pins system PATH to prevent user PATH shadowing.
	seOut := &scriptedExec{t: t, steps: []scriptedStep{{stdout: []byte("tar-stream"), code: 0}}}
	var outBuf bytes.Buffer
	if err := execTarStreamOut(context.Background(), seOut, "c1", SandboxUser, []string{"tar", "-cz", "-f", "-", "-C", SandboxHomeDir, "."}, &outBuf); err != nil {
		t.Fatalf("execTarStreamOut err = %v", err)
	}
	if len(seOut.calls) != 1 || !slices.Contains(seOut.calls[0].Env, systemExecPath) {
		t.Fatalf("execTarStreamOut missing fixed system PATH: %+v", seOut.calls)
	}

	// Verify sanitized tar stream sent to container: SUID/SGID stripped, UID/GID 1000, safe symlink kept.
	tr := tar.NewReader(bytes.NewReader(se.stdin[0]))
	h1, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if h1.Name != "app/main.py" || h1.Mode != 0o755 || h1.Uid != 1000 || h1.Gid != 1000 {
		t.Fatalf("h1 = %+v (want mode 0755, uid/gid 1000)", h1)
	}
	b1, _ := io.ReadAll(tr)
	if string(b1) != "print('ok')\n" {
		t.Fatalf("body = %q", b1)
	}
	h2, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if h2.Name != "app/link.py" || h2.Typeflag != tar.TypeSymlink || h2.Linkname != "main.py" {
		t.Fatalf("h2 = %+v", h2)
	}

	// Tampered ciphertext (flip last byte in auth tag) MUST fail!
	tampered := append([]byte(nil), enc...)
	tampered[len(tampered)-1] ^= 0xff
	seTamper := &scriptedExec{t: t, steps: []scriptedStep{{code: 0}}}
	if err := restoreSnapshotStream(context.Background(), seTamper, "c1", bytes.NewReader(tampered), req, 64, 1<<20); err == nil {
		t.Fatal("expected tampered ciphertext to fail authentication")
	}

	// Truncated ciphertext MUST fail!
	seTrunc := &scriptedExec{t: t, steps: []scriptedStep{{code: 0}}}
	if err := restoreSnapshotStream(context.Background(), seTrunc, "c1", bytes.NewReader(enc[:len(enc)-8]), req, 64, 1<<20); err == nil {
		t.Fatal("expected truncated ciphertext to fail authentication")
	}
}

func TestRestoreSnapshotTrailingDataAndMaxUncompMin(t *testing.T) {
	// Trailing bytes after gzip stream MUST be caught (Multistream(false) + bufio.Reader drain).
	plain := buildTarGz(t, []tarSpec{{
		hdr:  tar.Header{Name: "a.txt", Mode: 0o644},
		body: []byte("ok"),
	}})
	withTrailing := append(append([]byte(nil), plain...), []byte("EXTRA_GARBAGE")...)
	se := &scriptedExec{t: t, steps: []scriptedStep{{code: 0}}}
	if err := restoreSnapshotStream(context.Background(), se, "c1", bytes.NewReader(withTrailing), &agentpb.CreateSandbox{SnapshotKey: "k"}, 64, 1<<20); err == nil {
		t.Fatal("expected trailing data after gzip stream to fail")
	}

	// H3: maxUncomp = min(diskBytes, hardMax) — a 1 MiB disk limit MUST reject a 2 MiB
	// uncompressed file even when maxCompBytes (10 MiB) * 4 = 40 MiB is larger!
	bigPlain := buildTarGz(t, []tarSpec{{
		hdr:  tar.Header{Name: "bomb.bin", Mode: 0o644},
		body: bytes.Repeat([]byte("A"), 2<<20),
	}})
	seBomb := &scriptedExec{t: t, steps: []scriptedStep{{code: 0}}}
	err := restoreSnapshotStream(context.Background(), seBomb, "c1", bytes.NewReader(bigPlain), &agentpb.CreateSandbox{SnapshotKey: "k"}, 1, 10<<20)
	if err == nil || !strings.Contains(err.Error(), "uncompressed") {
		t.Fatalf("expected diskMB=1 cap to reject 2MiB payload, got err=%v", err)
	}
}

func TestRestoreSnapshotSanitizesMaliciousTarEntries(t *testing.T) {
	cases := []struct {
		name  string
		specs []tarSpec
	}{
		{
			name:  "absolute path",
			specs: []tarSpec{{hdr: tar.Header{Name: "/etc/passwd", Mode: 0o644}, body: []byte("x")}},
		},
		{
			name:  "dotdot traversal",
			specs: []tarSpec{{hdr: tar.Header{Name: "../escape.txt", Mode: 0o644}, body: []byte("x")}},
		},
		{
			name:  "nested dotdot traversal",
			specs: []tarSpec{{hdr: tar.Header{Name: "a/../../escape.txt", Mode: 0o644}, body: []byte("x")}},
		},
		{
			name:  "hardlink rejected",
			specs: []tarSpec{{hdr: tar.Header{Name: "hl", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}}},
		},
		{
			name:  "fifo rejected",
			specs: []tarSpec{{hdr: tar.Header{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o644}}},
		},
		{
			name:  "char device rejected",
			specs: []tarSpec{{hdr: tar.Header{Name: "null", Typeflag: tar.TypeChar, Mode: 0o644, Devmajor: 1, Devminor: 3}}},
		},
		{
			name:  "block device rejected",
			specs: []tarSpec{{hdr: tar.Header{Name: "sda", Typeflag: tar.TypeBlock, Mode: 0o644, Devmajor: 8, Devminor: 0}}},
		},
		{
			name:  "absolute symlink rejected",
			specs: []tarSpec{{hdr: tar.Header{Name: "lnk", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}},
		},
		{
			name:  "escaping relative symlink rejected",
			specs: []tarSpec{{hdr: tar.Header{Name: "sub/lnk", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}}},
		},
		{
			name: "write through symlink parent rejected",
			specs: []tarSpec{
				{hdr: tar.Header{Name: "sub/up", Typeflag: tar.TypeSymlink, Linkname: ".."}},
				{hdr: tar.Header{Name: "sub/up/pwn.txt", Mode: 0o644}, body: []byte("x")},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gz := buildTarGz(t, tc.specs)
			se := &scriptedExec{t: t, steps: []scriptedStep{{code: 0}}}
			err := restoreSnapshotStream(context.Background(), se, "c1", bytes.NewReader(gz), &agentpb.CreateSandbox{SnapshotKey: "k"}, 64, 1<<20)
			if err == nil {
				t.Fatalf("%s: malicious tar entry was accepted", tc.name)
			}
		})
	}
}

// earlyCloseTarExec simulates GNU/BusyBox tar closing stdin as soon as it finishes extracting
// the final entry (before the trailing 1024-byte EOF zero blocks are flushed), exiting 0.
type earlyCloseTarExec struct {
	t *testing.T
}

func (e *earlyCloseTarExec) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	return client.ExecCreateResult{ID: "early"}, nil
}

func (e *earlyCloseTarExec) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	toConn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "sock")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			panic(err)
		}
		return c
	}
	mine, theirs := toConn(fds[0]), toConn(fds[1])
	go func() {
		defer theirs.Close()
		// Read ONLY the single tar entry (header + content) and close immediately before
		// reading the trailing 1024-byte EOF zero blocks, simulating real GNU/BusyBox tar.
		tr := tar.NewReader(theirs)
		if _, err := tr.Next(); err == nil {
			_, _ = io.Copy(io.Discard, tr)
		}
	}()
	var res client.ExecAttachResult
	res.Conn, res.Reader = mine, bufio.NewReader(mine)
	return res, nil
}

func (e *earlyCloseTarExec) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{ExitCode: 0}, nil
}

type econnresetReadTarExec struct {
	t *testing.T
}

func (e *econnresetReadTarExec) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	return client.ExecCreateResult{ID: "exec_econnreset_read"}, nil
}

type econnresetConn struct {
	net.Conn
}

func (c *econnresetConn) Read(p []byte) (int, error) {
	return 0, syscall.ECONNRESET
}

func (e *econnresetReadTarExec) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	clientConn, serverConn := net.Pipe()
	go func() {
		defer serverConn.Close()
		tr := tar.NewReader(serverConn)
		if _, err := tr.Next(); err == nil {
			_, _ = io.Copy(io.Discard, tr)
		}
	}()
	wrapped := &econnresetConn{Conn: clientConn}
	var res client.ExecAttachResult
	res.Conn, res.Reader = wrapped, bufio.NewReader(wrapped)
	return res, nil
}

func (e *econnresetReadTarExec) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{ExitCode: 0}, nil
}

func TestRestoreSnapshotBenignBrokenPipeAfterEntries(t *testing.T) {
	// H3: When container tar closes stdin immediately after the last entry and exits 0,
	// EPIPE/ECONNRESET on trailing EOF zero-blocks (or peer read reset on Linux Unix sockets)
	// must NOT fail a valid restore.
	plain := buildTarGz(t, []tarSpec{{
		hdr:  tar.Header{Name: "data.txt", Mode: 0o644},
		body: bytes.Repeat([]byte("hello"), 1024),
	}})
	err := restoreSnapshotStream(context.Background(), &earlyCloseTarExec{t: t}, "c1", bytes.NewReader(plain), &agentpb.CreateSandbox{SnapshotKey: "k"}, 64, 1<<20)
	if err != nil {
		t.Fatalf("benign early tar close after entries failed: %v", err)
	}
	err = restoreSnapshotStream(context.Background(), &econnresetReadTarExec{t: t}, "c1", bytes.NewReader(plain), &agentpb.CreateSandbox{SnapshotKey: "k"}, 64, 1<<20)
	if err != nil {
		t.Fatalf("benign Linux ECONNRESET on stdout read after entries failed: %v", err)
	}
}

func TestExecTarStreamOutCancelUnblocks(t *testing.T) {
	// H5: Context cancellation unblocks execTarStreamOut immediately by closing the hijacked conn.
	h := &hangingExec{t: t, unpacked: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	err := execTarStreamOut(ctx, h, "c1", SandboxUser, []string{"tar", "-cz", "-f", "-", "-C", "/home/user", "."}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("execTarStreamOut err = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-h.unpacked:
	case <-time.After(time.Second):
		t.Fatal("execTarStreamOut did not close hijacked connection on cancel")
	}
}
