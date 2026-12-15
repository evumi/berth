package coldarchive

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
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

const s3ClientCacheMax = 16

type cachedS3Client struct {
	key       [32]byte
	client    *minio.Client
	transport *http.Transport
}

var (
	s3ClientCacheMu sync.Mutex
	s3ClientCache   []*cachedS3Client // MRU at tail
)

func s3ClientCacheKey(host string, secure bool, region string, lookup minio.BucketLookupType, allowHTTP bool, creds telemetry.ColdS3Credentials) [32]byte {
	h := sha256.New()
	writePart := func(s string) {
		var lenBuf [8]byte
		n := len(s)
		lenBuf[0] = byte(n >> 56)
		lenBuf[1] = byte(n >> 48)
		lenBuf[2] = byte(n >> 40)
		lenBuf[3] = byte(n >> 32)
		lenBuf[4] = byte(n >> 24)
		lenBuf[5] = byte(n >> 16)
		lenBuf[6] = byte(n >> 8)
		lenBuf[7] = byte(n)
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	writePart(host)
	if secure {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writePart(region)
	h.Write([]byte{byte(lookup)})
	if allowHTTP {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writePart(creds.AccessKey)
	writePart(creds.SecretKey)
	writePart(creds.SessionToken)
	var out [32]byte
	h.Sum(out[:0])
	return out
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
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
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
	secure := u.Scheme == "https"
	cacheKey := s3ClientCacheKey(u.Host, secure, cfg.Region, lookup, allowHTTP, creds)

	s3ClientCacheMu.Lock()
	for i, entry := range s3ClientCache {
		if entry.key == cacheKey {
			if i != len(s3ClientCache)-1 {
				copy(s3ClientCache[i:], s3ClientCache[i+1:])
				s3ClientCache[len(s3ClientCache)-1] = entry
			}
			c := entry.client
			s3ClientCacheMu.Unlock()
			return &s3Remote{client: c, bucket: cfg.Bucket}, nil
		}
	}
	s3ClientCacheMu.Unlock()

	tr := coldS3Transport(allowHTTP)
	c, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(creds.AccessKey, creds.SecretKey, creds.SessionToken),
		Secure:       secure,
		Region:       cfg.Region,
		BucketLookup: lookup,
		Transport:    tr,
	})
	if err != nil {
		tr.CloseIdleConnections()
		return nil, errors.New("invalid cold archive S3 client configuration")
	}

	s3ClientCacheMu.Lock()
	for i, entry := range s3ClientCache {
		if entry.key == cacheKey {
			if i != len(s3ClientCache)-1 {
				copy(s3ClientCache[i:], s3ClientCache[i+1:])
				s3ClientCache[len(s3ClientCache)-1] = entry
			}
			existing := entry.client
			s3ClientCacheMu.Unlock()
			tr.CloseIdleConnections()
			return &s3Remote{client: existing, bucket: cfg.Bucket}, nil
		}
	}
	var evicted *http.Transport
	if len(s3ClientCache) >= s3ClientCacheMax {
		evicted = s3ClientCache[0].transport
		copy(s3ClientCache, s3ClientCache[1:])
		s3ClientCache[len(s3ClientCache)-1] = &cachedS3Client{key: cacheKey, client: c, transport: tr}
	} else {
		s3ClientCache = append(s3ClientCache, &cachedS3Client{key: cacheKey, client: c, transport: tr})
	}
	s3ClientCacheMu.Unlock()
	if evicted != nil {
		evicted.CloseIdleConnections()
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

	var localMD5Hex string
	var localSHA256B64 string
	if expectedSHA256 != "" {
		// Hash locally once before upload so we fail fast on local corruption and verify
		// S3's response ETag/SHA-256 checksum without downloading the uploaded object back.
		h256 := sha256.New()
		hmd5 := md5.New()
		n, herr := io.Copy(io.MultiWriter(h256, hmd5), f)
		if herr != nil {
			return fmt.Errorf("cold archive local hash failed for %s: %w", key, herr)
		}
		if n != st.Size() {
			return fmt.Errorf("cold archive local file size changed during upload for %s: got %d want %d", key, n, st.Size())
		}
		sum256 := h256.Sum(nil)
		if hex.EncodeToString(sum256) != expectedSHA256 {
			return fmt.Errorf("cold archive local checksum mismatch before upload for %s", key)
		}
		localSHA256B64 = base64.StdEncoding.EncodeToString(sum256)
		localMD5Hex = hex.EncodeToString(hmd5.Sum(nil))
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}

	info, err := s.client.PutObject(ctx, s.bucket, key, f, st.Size(), minio.PutObjectOptions{
		ContentType:    "application/octet-stream",
		SendContentMd5: true,
	})
	if err != nil {
		return fmt.Errorf("cold archive upload failed for %s: %w", key, err)
	}
	if info.Size != st.Size() {
		return fmt.Errorf("cold archive uploaded object size mismatch for %s: got %d want %d", key, info.Size, st.Size())
	}
	if expectedSHA256 != "" {
		if info.ChecksumSHA256 != "" && info.ChecksumSHA256 != localSHA256B64 {
			return fmt.Errorf("cold archive uploaded object checksum mismatch for %s", key)
		}
		// Single-part S3/R2 ETags are the hex MD5 of the uploaded payload; multipart ETags contain '-'.
		etag := strings.Trim(strings.TrimSpace(info.ETag), "\"")
		if len(etag) == 32 && isHexString(etag) && !strings.EqualFold(etag, localMD5Hex) {
			return fmt.Errorf("cold archive uploaded object ETag mismatch for %s", key)
		}
	}
	return nil
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return len(s) > 0
}

type prefetchedReadCloser struct {
	rc     io.ReadCloser
	buf    [64]byte
	off    int
	end    int
	eof    bool
	closed bool
}

func (p *prefetchedReadCloser) Read(dst []byte) (int, error) {
	if p.off < p.end {
		n := copy(dst, p.buf[p.off:p.end])
		p.off += n
		if p.off == p.end && p.eof {
			return n, io.EOF
		}
		return n, nil
	}
	if p.eof {
		return 0, io.EOF
	}
	return p.rc.Read(dst)
}

func (p *prefetchedReadCloser) Close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	return p.rc.Close()
}

func (s *s3Remote) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("cold archive download failed for %s: %w", key, err)
	}
	// Issue a single GET via Read instead of an extra HEAD (obj.Stat) round-trip so missing
	// keys still surface immediately as core.ErrNotFound with half the S3 requests.
	pr := &prefetchedReadCloser{rc: obj}
	n, rerr := obj.Read(pr.buf[:])
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		_ = obj.Close()
		resp := minio.ToErrorResponse(rerr)
		if resp.Code == "NoSuchKey" || resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("cold archive object %s not found: %w", key, core.ErrNotFound)
		}
		return nil, fmt.Errorf("cold archive object %s unavailable: %w", key, rerr)
	}
	pr.end = n
	pr.eof = errors.Is(rerr, io.EOF)
	return pr, nil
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
