package coldarchive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/telemetry"
)

var errBlockedS3Endpoint = errors.New("cold archive S3 endpoint resolves to a private or panel-local address")

// Remote abstracts S3/R2 object storage for incremental cold archive sync.
type Remote interface {
	UploadFile(ctx context.Context, key, localPath, expectedSHA256 string) error
	Download(ctx context.Context, key string) (io.ReadCloser, error)
	Remove(ctx context.Context, key string) error
}

// PresignRemote is optionally implemented by S3/R2 Remotes that support short-lived presigned
// PUT URLs so ingress nodes can stream Zstd Parquet micro-batches directly to object storage
// without ever receiving S3 credentials (Hard Rule 3).
type PresignRemote interface {
	PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error)
	StatObject(ctx context.Context, key string) (size int64, err error)
}

type s3Remote struct {
	client *minio.Client
	bucket string
}

func blockedColdS3IP(ip netip.Addr, local []netip.Addr) bool {
	if outbound.NonPublic(ip) {
		return true
	}
	ip = ip.Unmap().WithZone("")
	for _, l := range local {
		if l.Unmap().WithZone("") == ip {
			return true
		}
	}
	return false
}

func coldS3Transport(allowPrivate bool) *http.Transport {
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if !allowPrivate {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || blockedColdS3IP(ap.Addr(), outbound.HostAddrs()) {
				return errBlockedS3Endpoint
			}
			return nil
		}
	}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
	}
}

// NewS3Remote constructs an S3/R2 client for cold archive uploads. Only HTTPS origins to
// public hosts are allowed unless allowHTTP is explicitly set (for local test/dev object stores).
func NewS3Remote(cfg core.TelemetryColdS3Config, creds telemetry.ColdS3Credentials, allowHTTP bool) (Remote, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || (u.Scheme != "https" && !(allowHTTP && u.Scheme == "http")) {
		return nil, errors.New("cold archive S3 endpoint must be an HTTPS origin")
	}
	if cfg.Bucket == "" || creds.AccessKey == "" || creds.SecretKey == "" {
		return nil, errors.New("cold archive S3 bucket and credentials are required")
	}
	lookup := minio.BucketLookupAuto
	if cfg.ForcePathStyle {
		lookup = minio.BucketLookupPath
	}
	c, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(creds.AccessKey, creds.SecretKey, creds.SessionToken),
		Secure:       u.Scheme == "https",
		Region:       cfg.Region,
		BucketLookup: lookup,
		Transport:    coldS3Transport(allowHTTP),
	})
	if err != nil {
		return nil, errors.New("invalid cold archive S3 client configuration")
	}
	return &s3Remote{client: c, bucket: cfg.Bucket}, nil
}

func (s *s3Remote) UploadFile(ctx context.Context, key, localPath, expectedSHA256 string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if _, err := s.client.PutObject(ctx, s.bucket, key, f, st.Size(), minio.PutObjectOptions{
		ContentType: "application/octet-stream",
	}); err != nil {
		return fmt.Errorf("cold archive upload failed for %s: %w", key, err)
	}
	if expectedSHA256 == "" {
		return nil
	}
	// Verify uploaded object integrity by streaming SHA-256 read-back before marking RemoteSynced.
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return fmt.Errorf("cold archive upload verify failed for %s: %w", key, err)
	}
	defer obj.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(obj, st.Size()+1))
	if err != nil {
		return fmt.Errorf("cold archive upload read-back failed for %s: %w", key, err)
	}
	if n != st.Size() {
		return fmt.Errorf("cold archive uploaded object size mismatch for %s: got %d want %d", key, n, st.Size())
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != expectedSHA256 {
		return fmt.Errorf("cold archive uploaded object checksum mismatch for %s", key)
	}
	return nil
}

func (s *s3Remote) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("cold archive download failed for %s: %w", key, err)
	}
	// Trigger header fetch so missing keys surface immediately.
	if _, err := obj.Stat(); err != nil {
		_ = obj.Close()
		resp := minio.ToErrorResponse(err)
		if resp.Code == "NoSuchKey" || resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("cold archive object %s not found: %w", key, core.ErrNotFound)
		}
		return nil, fmt.Errorf("cold archive object %s unavailable: %w", key, err)
	}
	return obj, nil
}

func (s *s3Remote) Remove(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == "NoSuchKey" || resp.StatusCode == http.StatusNotFound {
			return nil
		}
		return fmt.Errorf("cold archive delete failed for %s: %w", key, err)
	}
	return nil
}

func (s *s3Remote) PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error) {
	if expiry <= 0 || expiry > 15*time.Minute {
		expiry = 5 * time.Minute
	}
	u, err := s.client.PresignedPutObject(ctx, s.bucket, key, expiry)
	if err != nil {
		return "", fmt.Errorf("cold archive presign put failed for %s: %w", key, err)
	}
	return u.String(), nil
}

func (s *s3Remote) StatObject(ctx context.Context, key string) (int64, error) {
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		resp := minio.ToErrorResponse(err)
		if resp.Code == "NoSuchKey" || resp.StatusCode == http.StatusNotFound {
			return 0, fmt.Errorf("cold archive object %s not found: %w", key, core.ErrNotFound)
		}
		return 0, fmt.Errorf("cold archive stat failed for %s: %w", key, err)
	}
	return info.Size, nil
}
