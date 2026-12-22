package docker

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
)

const (
	snapshotPartSize       = 16 << 20
	snapshotMaxTarEntries  = 100_000
	snapshotExtractBufSize = 64 << 10
)

var snapshotKeyRE = regexp.MustCompile(`^[A-Za-z0-9!_.*'()/:+-]+$`)

func validateSnapshotKey(key string) error {
	if len(key) == 0 || len(key) > 1024 || !snapshotKeyRE.MatchString(key) ||
		strings.HasPrefix(key, "/") || strings.Contains(key, "..") || strings.Contains(key, "//") {
		return invalid("invalid snapshot object key")
	}
	return nil
}

func checkSnapshotEndpoint(ctx context.Context, t *agentpb.S3Target, pol netguard.Policy) error {
	u, err := url.Parse(t.GetEndpoint())
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
		return invalid("invalid S3 endpoint (want https://host[:port])")
	}
	if t.GetBucket() == "" {
		return invalid("S3 bucket is required")
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil {
		return fmt.Errorf("resolve S3 endpoint host: %w", err)
	}
	for _, ip := range ips {
		if pol.Check(ip) != nil {
			return fmt.Errorf("snapshot target: %w", netguard.ErrNotAllowed)
		}
	}
	return nil
}

func newSnapshotS3(t *agentpb.S3Target, pol netguard.Policy) (*minio.Client, error) {
	u, err := url.Parse(t.GetEndpoint())
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, invalid("invalid S3 endpoint (want https://host[:port])")
	}
	if t.GetBucket() == "" {
		return nil, invalid("S3 bucket is required")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // never bypass netguard via an environment proxy
	tr.DialContext = (&net.Dialer{
		Timeout:        30 * time.Second,
		KeepAlive:      30 * time.Second,
		ControlContext: pol.Control,
	}).DialContext
	return minio.New(u.Host, &minio.Options{
		Creds:     credentials.NewStaticV4(t.GetAccessKey(), t.GetSecretKey(), ""),
		Secure:    u.Scheme == "https",
		Region:    t.GetRegion(),
		Transport: tr,
	})
}

func validateSnapshotEncryption(enc *agentpb.BackupEncryption) error {
	if len(enc.GetKey()) != backupcrypto.KeySize {
		return backupcrypto.ErrInvalidKey
	}
	if len(enc.GetOrgSalt()) != backupcrypto.SaltSize {
		return errors.New("invalid snapshot encryption salt")
	}
	if enc.GetKeyVersion() == 0 || enc.GetKeyVersion() > 0xffff {
		return errors.New("invalid snapshot encryption key version")
	}
	if enc.GetOrgId() == "" || enc.GetServiceId() == "" {
		return backupcrypto.ErrInvalidScope
	}
	kdf := backupcrypto.KDFParams{
		MemMiB:  uint16(enc.GetKdfMemMib()),
		Time:    uint8(enc.GetKdfTime()),
		Threads: uint8(enc.GetKdfThreads()),
	}
	return kdf.Validate()
}

type snapshotCountingWriter struct {
	w io.Writer
	n int64
}

func (c *snapshotCountingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func scrubSnapshotErr(err error, secretKey string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, netguard.ErrNotAllowed) || strings.Contains(err.Error(), netguard.ErrNotAllowed.Error()) {
		return fmt.Errorf("snapshot target: %w", netguard.ErrNotAllowed)
	}
	if secretKey == "" {
		return err
	}
	return errors.New(redact.New([]string{secretKey}).String(err.Error()))
}

// SandboxSnapshot packs /home/user inside the running sandbox as UID 1000:1000 via
// ["tar", "-cz", "-f", "-", "-C", "/home/user", "."], enforces max_bytes, optionally encrypts
// with BERTHBK1, hashes SHA-256 of the tar.gz stream, and uploads to S3.
func (r *Runtime) SandboxSnapshot(ctx context.Context, req *agentpb.SandboxSnapshotOp) (*agentpb.SandboxSnapshotResult, error) {
	if !sandboxIDRE.MatchString(req.GetSandboxId()) || !sandboxIDRE.MatchString(req.GetOrgId()) {
		return nil, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	if err := validateSnapshotKey(req.GetObjectKey()); err != nil {
		return nil, err
	}
	maxBytes := req.GetMaxBytes()
	if maxBytes <= 0 || maxBytes > core.MaxSandboxSnapshotBytes {
		maxBytes = core.MaxSandboxSnapshotBytes
	}
	ins, err := r.runningSandboxContainer(ctx, req.GetSandboxId(), req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if err := checkSnapshotEndpoint(ctx, req.GetTarget(), r.snapshotDial); err != nil {
		return nil, scrubSnapshotErr(err, req.GetTarget().GetSecretKey())
	}
	s3, err := newSnapshotS3(req.GetTarget(), r.snapshotDial)
	if err != nil {
		return nil, scrubSnapshotErr(err, req.GetTarget().GetSecretKey())
	}
	return r.snapshotToS3(ctx, r.cli, ins.ID, s3, req, maxBytes)
}

func (r *Runtime) snapshotToS3(ctx context.Context, cli ExecClient, containerID string, s3 *minio.Client, req *agentpb.SandboxSnapshotOp, maxBytes int64) (*agentpb.SandboxSnapshotResult, error) {
	secretKey := req.GetTarget().GetSecretKey()
	enc := req.GetEncryption()
	var encKey []byte
	if enc != nil && len(enc.GetKey()) > 0 {
		encKey = slices.Clone(enc.GetKey())
		defer clear(encKey)
		if err := validateSnapshotEncryption(enc); err != nil {
			return nil, err
		}
	}

	pr, pw := io.Pipe()
	upload := make(chan error, 1)
	contentType := "application/gzip"
	if len(encKey) > 0 {
		contentType = "application/octet-stream"
	}
	go func() {
		_, err := s3.PutObject(ctx, req.GetTarget().GetBucket(), req.GetObjectKey(), pr, -1, minio.PutObjectOptions{
			ContentType: contentType,
			PartSize:    snapshotPartSize,
		})
		_ = pr.CloseWithError(err)
		upload <- err
	}()

	counter := &snapshotCountingWriter{w: pw}
	var dst io.Writer = counter
	var ew *backupcrypto.EncryptWriter
	var err error
	if len(encKey) > 0 {
		ew, err = backupcrypto.NewEncryptWriter(counter, encKey, backupcrypto.HeaderMeta{
			KDF: backupcrypto.KDFParams{
				MemMiB:  uint16(enc.GetKdfMemMib()),
				Time:    uint8(enc.GetKdfTime()),
				Threads: uint8(enc.GetKdfThreads()),
			},
			KeyVersion: uint16(enc.GetKeyVersion()),
			OrgSalt:    enc.GetOrgSalt(),
		}, backupcrypto.Scope{
			OrgID:     enc.GetOrgId(),
			ServiceID: enc.GetServiceId(),
			ObjectKey: req.GetObjectKey(),
		})
		if err != nil {
			_ = pw.CloseWithError(err)
			<-upload
			return nil, err
		}
		dst = ew
	}

	sum := sha256.New()
	lim := &limitWriter{w: io.MultiWriter(dst, sum), n: maxBytes}
	err = execTarStreamOut(ctx, cli, containerID, SandboxUser, []string{"tar", "-cz", "-f", "-", "-C", SandboxHomeDir, "."}, lim)
	if err == nil && ew != nil {
		err = ew.Close()
	}
	if err != nil {
		if errors.Is(err, errExecOutput) {
			err = fmt.Errorf("sandbox snapshot exceeds limit of %d bytes", maxBytes)
		}
		_ = pw.CloseWithError(err)
		<-upload
		_ = s3.RemoveObject(context.WithoutCancel(ctx), req.GetTarget().GetBucket(), req.GetObjectKey(), minio.RemoveObjectOptions{})
		return nil, scrubSnapshotErr(err, secretKey)
	}
	_ = pw.Close()
	if err := <-upload; err != nil {
		return nil, scrubSnapshotErr(fmt.Errorf("upload snapshot: %w", err), secretKey)
	}
	return &agentpb.SandboxSnapshotResult{
		SizeBytes: counter.n,
		Sha256:    hex.EncodeToString(sum.Sum(nil)),
	}, nil
}

func execTarStreamOut(ctx context.Context, cli ExecClient, containerID, user string, argv []string, dst io.Writer) error {
	ex, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         user,
		Env:          []string{systemExecPath},
		Cmd:          argv,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return fmt.Errorf("snapshot exec create: %w", err)
	}
	att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return fmt.Errorf("snapshot exec attach: %w", err)
	}
	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			att.Close()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-watchDone
		att.Close()
	}()

	_, copyErr := stdcopy.StdCopy(dst, io.Discard, att.Reader)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if copyErr != nil && !errors.Is(copyErr, io.EOF) {
		return copyErr
	}
	in, err := cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
	if err != nil {
		return fmt.Errorf("snapshot exec inspect: %w", err)
	}
	if in.ExitCode == 126 || in.ExitCode == 127 {
		return ErrSandboxUtilityMissing
	}
	if in.ExitCode != 0 {
		return fmt.Errorf("tar snapshot failed (exit %d)", in.ExitCode)
	}
	return nil
}

// restoreSandboxSnapshot downloads (and decrypts if encrypted) a tar.gz workspace snapshot from S3
// and extracts sanitized entries into /home/user inside the running sandbox as UID 1000:1000.
func (r *Runtime) restoreSandboxSnapshot(ctx context.Context, containerID string, req *agentpb.CreateSandbox, diskMB int) error {
	if err := validateSnapshotKey(req.GetSnapshotKey()); err != nil {
		return err
	}
	secretKey := req.GetSnapshotS3().GetSecretKey()
	if err := checkSnapshotEndpoint(ctx, req.GetSnapshotS3(), r.snapshotDial); err != nil {
		return scrubSnapshotErr(err, secretKey)
	}
	s3, err := newSnapshotS3(req.GetSnapshotS3(), r.snapshotDial)
	if err != nil {
		return scrubSnapshotErr(err, secretKey)
	}
	obj, err := s3.GetObject(ctx, req.GetSnapshotS3().GetBucket(), req.GetSnapshotKey(), minio.GetObjectOptions{})
	if err != nil {
		return scrubSnapshotErr(fmt.Errorf("download snapshot: %w", err), secretKey)
	}
	defer obj.Close()
	if _, err := obj.Stat(); err != nil {
		return scrubSnapshotErr(fmt.Errorf("download snapshot: %w", err), secretKey)
	}

	err = restoreSnapshotStream(ctx, r.cli, containerID, obj, req, diskMB, core.MaxSandboxSnapshotBytes)
	return scrubSnapshotErr(err, secretKey)
}

func restoreSnapshotStream(
	ctx context.Context,
	cli ExecClient,
	containerID string,
	src io.Reader,
	req *agentpb.CreateSandbox,
	diskMB int,
	maxCompBytes int64,
) error {
	if maxCompBytes <= 0 {
		maxCompBytes = core.MaxSandboxSnapshotBytes
	}
	keys := map[uint16][]byte{}
	var scopeOrg, scopeSvc string
	addKey := func(e *agentpb.BackupEncryption) {
		if e == nil || len(e.GetKey()) == 0 || e.GetKeyVersion() == 0 || e.GetKeyVersion() > 0xffff {
			return
		}
		k := slices.Clone(e.GetKey())
		keys[uint16(e.GetKeyVersion())] = k
		if scopeOrg == "" {
			scopeOrg = e.GetOrgId()
		}
		if scopeSvc == "" {
			scopeSvc = e.GetServiceId()
		}
	}
	addKey(req.GetSnapshotEncryption())
	for _, dk := range req.GetSnapshotDecryptionKeys() {
		addKey(dk)
	}
	defer func() {
		for _, k := range keys {
			clear(k)
		}
	}()

	requireEnc := req.GetSnapshotEncryption() != nil || len(req.GetSnapshotDecryptionKeys()) > 0
	isEnc, replay, err := backupcrypto.PeekEncrypted(src)
	if err != nil {
		return fmt.Errorf("read snapshot header: %w", err)
	}
	if requireEnc && !isEnc {
		return errors.New("snapshot encryption is required but object is not encrypted")
	}
	var payload io.Reader = replay
	if isEnc {
		if len(keys) == 0 || scopeOrg == "" || scopeSvc == "" {
			return errors.New("snapshot is encrypted but no decryption key was provided")
		}
		dr, err := backupcrypto.NewDecryptReaderByVersion(replay, func(ver uint16) ([]byte, error) {
			k, ok := keys[ver]
			if !ok {
				return nil, fmt.Errorf("missing snapshot decryption key version %d", ver)
			}
			return k, nil
		}, backupcrypto.Scope{
			OrgID:     scopeOrg,
			ServiceID: scopeSvc,
			ObjectKey: req.GetSnapshotKey(),
		})
		if err != nil {
			return fmt.Errorf("decrypt snapshot: %w", err)
		}
		payload = dr
	}

	// Use our own bufio.Reader around limComp so gzip.NewReader (which takes an io.ByteReader)
	// never hides trailing bytes in a private buffer; disable multistream so trailing garbage
	// after the single gzip stream is always caught.
	limComp := &io.LimitedReader{R: payload, N: maxCompBytes + 1}
	br := bufio.NewReader(limComp)
	gz, err := gzip.NewReader(br)
	if err != nil {
		return fmt.Errorf("decompress snapshot: %w", err)
	}
	gz.Multistream(false)
	defer gz.Close()

	diskBytes := int64(diskMB) << 20
	hardMax := maxCompBytes * 4
	maxUncomp := min(diskBytes, hardMax)
	if maxUncomp <= 0 {
		maxUncomp = hardMax
	}
	uncomp := &boundReader{r: gz, rem: maxUncomp}

	pr, pw := io.Pipe()
	var entriesDone atomic.Bool
	var benignClosePipe atomic.Bool
	sanErrCh := make(chan error, 1)
	go func() {
		serr := sanitizeTarStream(uncomp, pw, maxUncomp, &entriesDone, &benignClosePipe)
		if serr != nil {
			_ = pw.CloseWithError(serr)
		} else {
			_ = pw.Close()
		}
		sanErrCh <- serr
	}()

	code, execErr := execTarExtract(ctx, cli, containerID, SandboxUser, SandboxHomeDir, pr, &entriesDone)
	_ = pr.Close()
	sanErr := <-sanErrCh

	if sanErr != nil && !(benignClosePipe.Load() && execErr == nil && code == 0) {
		return sanErr
	}
	if execErr != nil {
		return execErr
	}
	if code == 126 || code == 127 {
		return ErrSandboxUtilityMissing
	}
	if code != 0 {
		return fmt.Errorf("extract snapshot failed (exit %d)", code)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("verify snapshot gzip: %w", err)
	}
	// Drain br -> limComp -> payload so DecryptReader authenticates its mandatory trailing
	// 0-byte auth frame and any trailing data or compressed size overflow is caught.
	n, err := io.Copy(io.Discard, br)
	if err != nil {
		return fmt.Errorf("verify snapshot authentication: %w", err)
	}
	if limComp.N == 0 {
		return fmt.Errorf("compressed snapshot exceeds limit of %d bytes", maxCompBytes)
	}
	if n != 0 {
		return errors.New("unexpected trailing data after sandbox snapshot")
	}
	return nil
}

// stageValidatedSnapshotTar downloads, decrypts, AEAD-authenticates, decompresses, and sanitizes a
// workspace snapshot stream into dst BEFORE mutating a live workspace (used by RevertSandbox so a
// failed or corrupted snapshot download never wipes /home/user).
func stageValidatedSnapshotTar(
	src io.Reader,
	req *agentpb.CreateSandbox,
	diskMB int,
	maxCompBytes int64,
	dst io.Writer,
) error {
	if maxCompBytes <= 0 {
		maxCompBytes = core.MaxSandboxSnapshotBytes
	}
	keys := map[uint16][]byte{}
	var scopeOrg, scopeSvc string
	addKey := func(e *agentpb.BackupEncryption) {
		if e == nil || len(e.GetKey()) == 0 || e.GetKeyVersion() == 0 || e.GetKeyVersion() > 0xffff {
			return
		}
		k := slices.Clone(e.GetKey())
		keys[uint16(e.GetKeyVersion())] = k
		if scopeOrg == "" {
			scopeOrg = e.GetOrgId()
		}
		if scopeSvc == "" {
			scopeSvc = e.GetServiceId()
		}
	}
	addKey(req.GetSnapshotEncryption())
	for _, dk := range req.GetSnapshotDecryptionKeys() {
		addKey(dk)
	}
	defer func() {
		for _, k := range keys {
			clear(k)
		}
	}()

	requireEnc := req.GetSnapshotEncryption() != nil || len(req.GetSnapshotDecryptionKeys()) > 0
	isEnc, replay, err := backupcrypto.PeekEncrypted(src)
	if err != nil {
		return fmt.Errorf("read snapshot header: %w", err)
	}
	if requireEnc && !isEnc {
		return errors.New("snapshot encryption is required but object is not encrypted")
	}
	var payload io.Reader = replay
	if isEnc {
		if len(keys) == 0 || scopeOrg == "" || scopeSvc == "" {
			return errors.New("snapshot is encrypted but no decryption key was provided")
		}
		dr, err := backupcrypto.NewDecryptReaderByVersion(replay, func(ver uint16) ([]byte, error) {
			k, ok := keys[ver]
			if !ok {
				return nil, fmt.Errorf("missing snapshot decryption key version %d", ver)
			}
			return k, nil
		}, backupcrypto.Scope{
			OrgID:     scopeOrg,
			ServiceID: scopeSvc,
			ObjectKey: req.GetSnapshotKey(),
		})
		if err != nil {
			return fmt.Errorf("decrypt snapshot: %w", err)
		}
		payload = dr
	}

	limComp := &io.LimitedReader{R: payload, N: maxCompBytes + 1}
	br := bufio.NewReader(limComp)
	gz, err := gzip.NewReader(br)
	if err != nil {
		return fmt.Errorf("decompress snapshot: %w", err)
	}
	gz.Multistream(false)
	defer gz.Close()

	diskBytes := int64(diskMB) << 20
	hardMax := maxCompBytes * 4
	maxUncomp := min(diskBytes, hardMax)
	if maxUncomp <= 0 {
		maxUncomp = hardMax
	}
	uncomp := &boundReader{r: gz, rem: maxUncomp}

	var entriesDone, benignClosePipe atomic.Bool
	if err := sanitizeTarStream(uncomp, dst, maxUncomp, &entriesDone, &benignClosePipe); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("verify snapshot gzip: %w", err)
	}
	n, err := io.Copy(io.Discard, br)
	if err != nil {
		return fmt.Errorf("verify snapshot authentication: %w", err)
	}
	if limComp.N == 0 {
		return fmt.Errorf("compressed snapshot exceeds limit of %d bytes", maxCompBytes)
	}
	if n != 0 {
		return errors.New("unexpected trailing data after sandbox snapshot")
	}
	return nil
}

func isBenignBrokenPipe(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ENOTCONN) || // macOS, when the peer has just closed
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed)
}

func execTarExtract(ctx context.Context, cli ExecClient, containerID, user, dir string, stdin io.Reader, entriesDone *atomic.Bool) (int, error) {
	ex, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		User:         user,
		Env:          []string{systemExecPath},
		Cmd:          []string{"tar", "-x", "-f", "-", "-C", dir},
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return -1, fmt.Errorf("exec create: %w", err)
	}
	att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return -1, fmt.Errorf("exec attach: %w", err)
	}
	done := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			att.Close()
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-watchDone
		att.Close()
	}()

	werrCh := make(chan error, 1)
	go func() {
		_, werr := io.Copy(att.Conn, stdin)
		_ = att.CloseWrite()
		werrCh <- werr
	}()

	lim := &limitWriter{w: io.Discard, n: snapshotExtractBufSize}
	_, copyErr := stdcopy.StdCopy(lim, io.Discard, att.Reader)
	if lim.over {
		att.Close()
		<-werrCh
		return -1, errExecOutput
	}
	if ctx.Err() != nil {
		att.Close()
		<-werrCh
		return -1, ctx.Err()
	}
	if copyErr != nil && !errors.Is(copyErr, io.EOF) && !isBenignBrokenPipe(copyErr) {
		att.Close()
		<-werrCh
		return -1, fmt.Errorf("exec output: %w", copyErr)
	}
	werr := <-werrCh
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	in, err := cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
	if err != nil {
		return -1, fmt.Errorf("exec inspect: %w", err)
	}
	if copyErr != nil && !errors.Is(copyErr, io.EOF) {
		// On Linux, when tar exits 0 immediately after the first 512-byte EOF zero block while
		// stdin still has unread bytes, closing the peer end of the Unix socket can reset the
		// read half with ECONNRESET in addition to EPIPE/ECONNRESET on the write half.
		if !(in.ExitCode == 0 && entriesDone.Load() && isBenignBrokenPipe(copyErr)) {
			return in.ExitCode, fmt.Errorf("exec output: %w", copyErr)
		}
	}
	if werr != nil {
		// BusyBox tar may exit 0 immediately after reading the first 512-byte EOF zero block,
		// closing stdin while the second EOF zero block is still being flushed.
		if !(in.ExitCode == 0 && entriesDone.Load() && isBenignBrokenPipe(werr)) {
			return in.ExitCode, fmt.Errorf("exec input: %w", werr)
		}
	}
	return in.ExitCode, nil
}

// sanitizeTarStream reads a tar archive from r, validates every entry against traversal, special
// files, escaping/chained symlinks, SUID/SGID/sticky bits and uncompressed size bounds, and writes
// a clean tar stream to w. It always drains r to EOF so gzip checksums and byte bounds are verified.
func sanitizeTarStream(r io.Reader, w io.Writer, maxUncomp int64, entriesDone, benignClosePipe *atomic.Bool) error {
	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	symlinks := map[string]bool{}
	seenDirs := map[string]bool{}
	var totalBytes int64
	entries := 0

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read snapshot tar: %w", err)
		}
		entries++
		if entries > snapshotMaxTarEntries {
			return fmt.Errorf("snapshot exceeds maximum of %d tar entries", snapshotMaxTarEntries)
		}
		clean, err := sanitizeTarPath(h.Name, h.Typeflag)
		if err != nil {
			return err
		}
		// Reject any entry whose parent directory traverses a previously seen symlink,
		// and record ancestor directories so symlink subtree conflicts are checked in O(1).
		if clean != "." {
			for anc := path.Dir(clean); anc != "." && anc != "/"; anc = path.Dir(anc) {
				if symlinks[anc] {
					return fmt.Errorf("snapshot tar entry %q traverses symlink directory %q", h.Name, anc)
				}
				seenDirs[anc] = true
			}
		}

		// Strip SUID, SGID, and sticky bits; force UID/GID 1000.
		cleanMode := h.Mode & 0o777
		if clean == "." && h.Typeflag == tar.TypeDir && cleanMode == 0 {
			cleanMode = 0o755
		}

		outHdr := &tar.Header{
			Name:     clean,
			Mode:     cleanMode,
			Uid:      1000,
			Gid:      1000,
			ModTime:  h.ModTime,
			Typeflag: h.Typeflag,
		}

		switch h.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			if h.Size < 0 || h.Size > maxUncomp-totalBytes {
				return errors.New("uncompressed snapshot exceeds sandbox limit")
			}
			outHdr.Typeflag = tar.TypeReg
			outHdr.Size = h.Size
			if err := tw.WriteHeader(outHdr); err != nil {
				return fmt.Errorf("write snapshot tar header: %w", err)
			}
			if h.Size > 0 {
				n, err := io.CopyN(tw, tr, h.Size)
				totalBytes += n
				if err != nil {
					return fmt.Errorf("copy snapshot entry %q: %w", clean, err)
				}
				if totalBytes > maxUncomp {
					return errors.New("uncompressed snapshot exceeds sandbox limit")
				}
			}
		case tar.TypeDir:
			seenDirs[clean] = true
			if err := tw.WriteHeader(outHdr); err != nil {
				return fmt.Errorf("write snapshot tar header: %w", err)
			}
		case tar.TypeSymlink:
			if err := validateTarSymlinkTarget(clean, h.Linkname); err != nil {
				return err
			}
			// Reject replacing an existing directory subtree with a symlink in O(1).
			if seenDirs[clean] {
				return fmt.Errorf("snapshot tar symlink %q conflicts with existing directory subtree", clean)
			}
			symlinks[clean] = true
			outHdr.Linkname = h.Linkname
			if err := tw.WriteHeader(outHdr); err != nil {
				return fmt.Errorf("write snapshot tar header: %w", err)
			}
		case tar.TypeLink:
			return fmt.Errorf("snapshot tar hardlink %q is not allowed", h.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return fmt.Errorf("snapshot tar special file %q (type %q) is not allowed", h.Name, h.Typeflag)
		default:
			return fmt.Errorf("snapshot tar unsupported entry type %q for %q", h.Typeflag, h.Name)
		}
	}

	entriesDone.Store(true)
	twErr := tw.Close()
	if twErr != nil && isBenignBrokenPipe(twErr) {
		benignClosePipe.Store(true)
		twErr = nil
	}
	// Drain remaining trailing zero-blocks from the decompressed tar stream so gzip verifies
	// its CRC32/ISIZE footer and boundReader caps trailing padding against gzip bombs.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	if twErr != nil {
		return fmt.Errorf("finalize snapshot tar: %w", twErr)
	}
	return nil
}

func sanitizeTarPath(name string, typeflag byte) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) {
		return "", errors.New("snapshot tar contains empty or NUL path")
	}
	if strings.HasPrefix(name, "/") || path.IsAbs(name) {
		return "", fmt.Errorf("snapshot tar absolute path %q is not allowed", name)
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == ".." {
			return "", fmt.Errorf("snapshot tar path traversal %q is not allowed", name)
		}
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("snapshot tar path traversal %q is not allowed", name)
	}
	if clean == "." && typeflag != tar.TypeDir {
		return "", fmt.Errorf("snapshot tar non-directory root entry %q is not allowed", name)
	}
	return clean, nil
}

func validateTarSymlinkTarget(cleanEntry, linkname string) error {
	if linkname == "" || strings.ContainsRune(linkname, 0) {
		return fmt.Errorf("snapshot tar symlink %q has invalid target", cleanEntry)
	}
	if strings.HasPrefix(linkname, "/") {
		resolved := path.Clean(linkname)
		if resolved != SandboxHomeDir && !strings.HasPrefix(resolved, SandboxHomeDir+"/") {
			return fmt.Errorf("snapshot tar symlink %q -> %q escapes %s", cleanEntry, linkname, SandboxHomeDir)
		}
		return nil
	}
	resolved := path.Clean(path.Join(path.Dir(cleanEntry), linkname))
	if resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return fmt.Errorf("snapshot tar symlink %q -> %q escapes %s", cleanEntry, linkname, SandboxHomeDir)
	}
	return nil
}

type boundReader struct {
	r   io.Reader
	rem int64
}

func (b *boundReader) Read(p []byte) (int, error) {
	if b.rem <= 0 {
		var probe [1]byte
		n, err := b.r.Read(probe[:])
		if n > 0 {
			return 0, errors.New("uncompressed snapshot exceeds sandbox limit")
		}
		return 0, err
	}
	if int64(len(p)) > b.rem {
		p = p[:b.rem]
	}
	n, err := b.r.Read(p)
	b.rem -= int64(n)
	return n, err
}
