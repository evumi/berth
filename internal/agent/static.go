package agent

import (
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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/staticbundle"
)

const (
	staticChunkSize      = 1 << 20   // 1 MiB
	staticWriteBufSize   = 256 << 10 // 256 KiB bufio.Writer for staged packfile writes
)

type verifiedStaticEntry struct {
	sha256  string
	size    int64
	modTime int64 // UnixNano
}

func (d *dispatcher) lookupVerifiedStatic(bid, destPath, wantSHA string) (int64, bool) {
	d.staticCacheMu.Lock()
	ent, ok := d.staticCache[bid]
	d.staticCacheMu.Unlock()
	if !ok || !strings.EqualFold(ent.sha256, wantSHA) {
		return 0, false
	}
	fi, err := os.Stat(destPath)
	if err != nil || fi.Size() != ent.size || fi.ModTime().UnixNano() != ent.modTime {
		d.evictVerifiedStatic(bid)
		return 0, false
	}
	return ent.size, true
}

func (d *dispatcher) recordVerifiedStatic(bid, destPath, sha string) {
	fi, err := os.Stat(destPath)
	if err != nil {
		return
	}
	d.staticCacheMu.Lock()
	if d.staticCache == nil {
		d.staticCache = map[string]verifiedStaticEntry{}
	}
	d.staticCache[bid] = verifiedStaticEntry{
		sha256:  strings.ToLower(sha),
		size:    fi.Size(),
		modTime: fi.ModTime().UnixNano(),
	}
	d.staticCacheMu.Unlock()
}

func (d *dispatcher) evictVerifiedStatic(bid string) {
	d.staticCacheMu.Lock()
	delete(d.staticCache, bid)
	d.staticCacheMu.Unlock()
}

var safeStaticBundleID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func (d *dispatcher) staticSitesDir() string {
	return filepath.Join(d.dataDir, "edge", "sites")
}

// uploadStaticBundle streams a built .site packfile from the builder node to the panel via
// AgentService.UploadStaticBundle.
func (d *dispatcher) uploadStaticBundle(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, expectedSHA string) error {
	f, err := os.Open(bundlePath)
	if err != nil {
		return err
	}
	defer f.Close()
	return d.streamStaticUpload(ctx, target, f, expectedSHA)
}

func (d *dispatcher) streamStaticUpload(ctx context.Context, target *agentpb.StaticBundleTarget, f io.Reader, expectedSHA string) error {
	if target == nil || target.GetTransferId() == "" || target.GetToken() == "" {
		return errors.New("static upload: transfer_id and token required")
	}
	if d.staticClient == nil {
		return errors.New("static upload: panel client unavailable")
	}
	cli, err := d.staticClient()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := cli.UploadStaticBundle(ctx)
	if err != nil {
		return err
	}
	buf := make([]byte, staticChunkSize)
	h := sha256.New()
	first := true
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			chunk := &agentpb.StaticBundleChunk{Data: buf[:n]}
			if first {
				chunk.TransferId = target.GetTransferId()
				chunk.Token = target.GetToken()
				first = false
			}
			if err := stream.Send(chunk); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			sum := hex.EncodeToString(h.Sum(nil))
			if expectedSHA != "" && !strings.EqualFold(sum, expectedSHA) {
				return fmt.Errorf("static upload: local bundle hash changed (%s != %s)", sum, expectedSHA)
			}
			eofChunk := &agentpb.StaticBundleChunk{Eof: true, Sha256: sum}
			if first {
				eofChunk.TransferId = target.GetTransferId()
				eofChunk.Token = target.GetToken()
			}
			if err := stream.Send(eofChunk); err != nil {
				return err
			}
			ack, err := stream.CloseAndRecv()
			if err != nil {
				return err
			}
			if ack.GetSha256() != "" && !strings.EqualFold(ack.GetSha256(), sum) {
				return fmt.Errorf("static upload: panel sha256 mismatch (%s != %s)", ack.GetSha256(), sum)
			}
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

type sandboxArtifactRuntime interface {
	SandboxPublishStatic(ctx context.Context, sandboxID, orgID, name string, dst io.Writer) (archive bool, err error)
}

func (d *dispatcher) publishSandboxStatic(ctx context.Context, req *agentpb.SandboxFileOp) *agentpb.CommandResult {
	rt, ok := d.sandboxes.rt.(sandboxArtifactRuntime)
	if !ok || req.GetToken() == "" || req.GetTransferId() == "" {
		return &agentpb.CommandResult{Error: "sandbox export unavailable"}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	release, err := d.sandboxes.transfers.acquire(ctx, req.GetOrgId(), req.GetSandboxId())
	if err != nil {
		return &agentpb.CommandResult{Error: "sandbox export busy"}
	}
	defer release()
	reader, writer := io.Pipe()
	archive := make(chan bool, 1)
	go func() {
		buf := bufio.NewWriterSize(writer, staticChunkSize)
		dir, err := rt.SandboxPublishStatic(ctx, req.GetSandboxId(), req.GetOrgId(), req.GetPath(), buf)
		if err == nil {
			err = buf.Flush()
		}
		if err != nil {
			// Never forward a sandbox error or send an EOF for a partial export.
			err = errors.New("sandbox export failed")
		}
		_ = writer.CloseWithError(err)
		archive <- dir
	}()
	target := &agentpb.StaticBundleTarget{TransferId: req.GetTransferId(), Token: req.GetToken()}
	err = d.streamStaticUpload(ctx, target, reader, "")
	_ = reader.Close()
	cancel()
	dir := <-archive
	if err != nil {
		return &agentpb.CommandResult{Error: "sandbox export failed"}
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxFile{SandboxFile: &agentpb.SandboxFileResult{Archive: dir}}}
}

// stageStaticBundle downloads (or confirms locally cached), SHA-256 verifies, validates, and
// atomically places <dataDir>/edge/sites/<bundle_id>.site on an ingress node.
func (d *dispatcher) stageStaticBundle(ctx context.Context, req *agentpb.StageStaticBundle) *agentpb.CommandResult {
	vals := []string{req.GetToken()}
	if s3t := req.GetS3(); s3t != nil {
		vals = append(vals, s3t.GetSecretKey())
	}
	red := redact.New(vals)

	bid := strings.TrimSpace(req.GetBundleId())
	if !safeStaticBundleID.MatchString(bid) {
		return &agentpb.CommandResult{Error: "stage static bundle: invalid bundle_id"}
	}
	wantSHA := strings.ToLower(strings.TrimSpace(req.GetSha256()))
	if wantSHA == "" {
		return &agentpb.CommandResult{Error: "stage static bundle: sha256 required"}
	}

	sitesDir := d.staticSitesDir()
	if err := os.MkdirAll(sitesDir, 0o700); err != nil {
		return fail(err, red)
	}
	destPath := filepath.Join(sitesDir, bid+".site")

	// Sub-ms fast path: verified in-memory metadata matches current file (size, mtime, sha256).
	if size, ok := d.lookupVerifiedStatic(bid, destPath, wantSHA); ok {
		return &agentpb.CommandResult{
			Ok: true,
			Result: &agentpb.CommandResult_StageStaticBundle{
				StageStaticBundle: &agentpb.StageStaticBundleResult{
					BundleId:  bid,
					Sha256:    wantSHA,
					SizeBytes: size,
					Cached:    true,
				},
			},
		}
	}

	// Cold disk fast path: already staged on disk with matching SHA-256 and valid packfile structure.
	if gotSHA, size, err := staticbundle.VerifyFileSHA256(destPath, wantSHA); err == nil {
		if b, oerr := staticbundle.Open(destPath); oerr == nil {
			_ = b.Close()
			d.recordVerifiedStatic(bid, destPath, gotSHA)
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_StageStaticBundle{
					StageStaticBundle: &agentpb.StageStaticBundleResult{
						BundleId:  bid,
						Sha256:    gotSHA,
						SizeBytes: size,
						Cached:    true,
					},
				},
			}
		}
	}

	var fetchErr error
	// Try direct external S3 fetch first if supplied (with netguard dial policy), then fall back
	// to panel FetchStaticBundle when a transfer offer is present.
	if req.GetS3() != nil && req.GetObjectKey() != "" {
		size, gotSHA, err := d.downloadStaticFromS3(ctx, req.GetS3(), req.GetObjectKey(), destPath, wantSHA)
		if err == nil {
			d.recordVerifiedStatic(bid, destPath, gotSHA)
			return &agentpb.CommandResult{
				Ok: true,
				Result: &agentpb.CommandResult_StageStaticBundle{
					StageStaticBundle: &agentpb.StageStaticBundleResult{
						BundleId:  bid,
						Sha256:    gotSHA,
						SizeBytes: size,
						Cached:    false,
					},
				},
			}
		}
		fetchErr = err
		if req.GetTransferId() == "" {
			return fail(fetchErr, red)
		}
	}

	size, gotSHA, err := d.downloadStaticFromPanel(ctx, &agentpb.FetchStaticBundleRequest{
		TransferId: req.GetTransferId(),
		Token:      req.GetToken(),
	}, destPath, wantSHA)
	if err != nil {
		if fetchErr != nil {
			return fail(fmt.Errorf("s3 (%v) and panel fetch (%w)", fetchErr, err), red)
		}
		return fail(err, red)
	}
	d.recordVerifiedStatic(bid, destPath, gotSHA)

	return &agentpb.CommandResult{
		Ok: true,
		Result: &agentpb.CommandResult_StageStaticBundle{
			StageStaticBundle: &agentpb.StageStaticBundleResult{
				BundleId:  bid,
				Sha256:    gotSHA,
				SizeBytes: size,
				Cached:    false,
			},
		},
	}
}

// fetchStaticBundleByID recovers a missing local .site bundle on demand from the panel.
func (d *dispatcher) fetchStaticBundleByID(ctx context.Context, bundleID, expectedSHA, destPath string) error {
	if !safeStaticBundleID.MatchString(bundleID) {
		return errors.New("invalid static bundle id")
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return err
	}
	_, _, err := d.downloadStaticFromPanel(ctx, &agentpb.FetchStaticBundleRequest{BundleId: bundleID}, destPath, expectedSHA)
	return err
}

func (d *dispatcher) downloadStaticFromPanel(ctx context.Context, req *agentpb.FetchStaticBundleRequest, destPath, wantSHA string) (int64, string, error) {
	if d.staticClient == nil {
		return 0, "", errors.New("panel connection unavailable")
	}
	cli, err := d.staticClient()
	if err != nil {
		return 0, "", err
	}
	stream, err := cli.FetchStaticBundle(ctx, req)
	if err != nil {
		return 0, "", err
	}
	return writeVerifiedStaticBundle(destPath, wantSHA, func(w io.Writer) error {
		for {
			ch, rerr := stream.Recv()
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil {
				return rerr
			}
			if len(ch.GetData()) > 0 {
				if _, err := w.Write(ch.GetData()); err != nil {
					return err
				}
			}
			if ch.GetEof() {
				return nil
			}
		}
	})
}

func (d *dispatcher) downloadStaticFromS3(ctx context.Context, target *agentpb.S3Target, objectKey, destPath, wantSHA string) (int64, string, error) {
	u, err := url.Parse(target.GetEndpoint())
	if err != nil || u.Host == "" {
		return 0, "", errors.New("invalid S3 endpoint")
	}
	if u.Scheme != "https" && !d.staticDial.AllowLocal {
		return 0, "", errors.New("S3 endpoint must use https")
	}
	dial := &net.Dialer{
		Timeout:        30 * time.Second,
		KeepAlive:      30 * time.Second,
		ControlContext: d.staticDial.Control,
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dial.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
	}
	defer tr.CloseIdleConnections()
	region := target.GetRegion()
	if region == "" {
		region = "us-east-1"
	}
	cli, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(target.GetAccessKey(), target.GetSecretKey(), ""),
		Secure:       u.Scheme == "https",
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    tr,
	})
	if err != nil {
		return 0, "", err
	}
	obj, err := cli.GetObject(ctx, target.GetBucket(), objectKey, minio.GetObjectOptions{})
	if err != nil {
		return 0, "", err
	}
	defer obj.Close()
	return writeVerifiedStaticBundle(destPath, wantSHA, func(w io.Writer) error {
		_, err := io.Copy(w, io.LimitReader(obj, staticbundle.MaxBundleBytes+1))
		return err
	})
}

func writeVerifiedStaticBundle(destPath, wantSHA string, copyFn func(io.Writer) error) (int64, string, error) {
	dir := filepath.Dir(destPath)
	tmp, err := os.CreateTemp(dir, ".stage-*.site.tmp")
	if err != nil {
		return 0, "", err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	bw := bufio.NewWriterSize(tmp, staticWriteBufSize)
	lim := &cappedWriter{w: io.MultiWriter(bw, h), max: staticbundle.MaxBundleBytes}
	if err := copyFn(lim); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if err := tmp.Close(); err != nil {
		return 0, "", err
	}

	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		return 0, "", fmt.Errorf("static bundle sha256 mismatch (got %s, want %s)", gotSHA, wantSHA)
	}
	// Verify valid store-mode .site structure before making it visible to edge.
	b, err := staticbundle.Open(tmpPath)
	if err != nil {
		return 0, "", fmt.Errorf("invalid static bundle: %w", err)
	}
	_ = b.Close()

	if err := os.Rename(tmpPath, destPath); err != nil {
		return 0, "", err
	}
	ok = true
	return lim.n, gotSHA, nil
}

type cappedWriter struct {
	w   io.Writer
	n   int64
	max int64
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > c.max {
		return 0, fmt.Errorf("static bundle exceeds maximum size (%d bytes)", c.max)
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// pruneStaticBundles evicts handles from edge and deletes unneeded .site packfiles on disk.
func (d *dispatcher) pruneStaticBundles(req *agentpb.PruneStaticBundles) *agentpb.CommandResult {
	sitesDir := d.staticSitesDir()
	evictor, _ := d.edge.(interface{ EvictStaticBundle(string) })

	var removed int32
	var freed int64
	removeOne := func(bid string) {
		if !safeStaticBundleID.MatchString(bid) {
			return
		}
		if evictor != nil {
			evictor.EvictStaticBundle(bid)
		}
		d.evictVerifiedStatic(bid)
		p := filepath.Join(sitesDir, bid+".site")
		if fi, err := os.Stat(p); err == nil {
			if os.Remove(p) == nil {
				removed++
				freed += fi.Size()
			}
		}
	}

	for _, bid := range req.GetRemoveBundleIds() {
		removeOne(bid)
	}

	if req.GetPruneUnlisted() {
		keep := make(map[string]bool, len(req.GetKeepBundleIds()))
		for _, bid := range req.GetKeepBundleIds() {
			keep[bid] = true
		}
		entries, err := os.ReadDir(sitesDir)
		if err == nil {
			for _, ent := range entries {
				if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".site") {
					continue
				}
				bid := strings.TrimSuffix(ent.Name(), ".site")
				if !keep[bid] {
					removeOne(bid)
				}
			}
		}
	}

	return &agentpb.CommandResult{
		Ok: true,
		Result: &agentpb.CommandResult_PruneStaticBundles{
			PruneStaticBundles: &agentpb.PruneStaticBundlesResult{
				Removed:    removed,
				FreedBytes: freed,
			},
		},
	}
}
