package coldarchive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

// Remote abstracts S3/R2 object storage for incremental cold archive sync.
type Remote interface {
	UploadFile(ctx context.Context, key, localPath, expectedSHA256 string) error
	Download(ctx context.Context, key string) (io.ReadCloser, error)
	Remove(ctx context.Context, key string) error
}

type s3Remote struct {
	client *minio.Client
	bucket string
}

// NewS3Remote constructs an S3/R2 client for cold archive uploads. Only HTTPS origins are
// allowed unless allowHTTP is explicitly set (for local test/dev object stores).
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
	if _, err := io.Copy(h, obj); err != nil {
		return fmt.Errorf("cold archive upload read-back failed for %s: %w", key, err)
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
		return nil, fmt.Errorf("cold archive object %s unavailable: %w", key, err)
	}
	return obj, nil
}

func (s *s3Remote) Remove(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("cold archive delete failed for %s: %w", key, err)
	}
	return nil
}
