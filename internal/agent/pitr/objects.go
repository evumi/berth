package pitr

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/minio/minio-go/v7"

	"github.com/evumi/berth/internal/agent/backup"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

// Objects is the object storage the archiver and restore use (an S3 bucket in production, a
// fake in tests). Keys are checked with backup.ValidateKey before they get here.
type Objects interface {
	// Put stores body at key; size -1 when unknown (a multipart upload).
	Put(ctx context.Context, key string, body io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Remove(ctx context.Context, key string) error
}

// partSize is the multipart chunk of streamed uploads (base backups).
const partSize = 16 << 20

type s3Objects struct {
	c      *minio.Client
	bucket string
}

// NewObjects connects to the target the panel sent. The endpoint is tenant input: it is
// checked before use and every connection is checked again against pol, exactly as for
// backups (the same netguard policy; no exceptions for point-in-time recovery).
func NewObjects(ctx context.Context, t *agentpb.S3Target, pol netguard.Policy) (Objects, error) {
	if err := backup.CheckEndpoint(ctx, t, pol); err != nil {
		return nil, err
	}
	c, err := backup.NewS3(t, pol)
	if err != nil {
		return nil, err
	}
	return s3Objects{c: c, bucket: t.GetBucket()}, nil
}

func (o s3Objects) Put(ctx context.Context, key string, body io.Reader, size int64) error {
	if err := backup.ValidateKey(key); err != nil {
		return err
	}
	_, err := o.c.PutObject(ctx, o.bucket, key, body, size, minio.PutObjectOptions{ContentType: "application/octet-stream", PartSize: partSize})
	return err
}

func (o s3Objects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := backup.ValidateKey(key); err != nil {
		return nil, err
	}
	obj, err := o.c.GetObject(ctx, o.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	// GetObject is lazy; surface a missing key now.
	if _, err := obj.Stat(); err != nil {
		_ = obj.Close()
		return nil, err
	}
	return obj, nil
}

func (o s3Objects) Remove(ctx context.Context, key string) error {
	if err := backup.ValidateKey(key); err != nil {
		return err
	}
	return o.c.RemoveObject(ctx, o.bucket, key, minio.RemoveObjectOptions{})
}

// putGzip compresses data and stores it at key.
func putGzip(ctx context.Context, o Objects, key string, data []byte) (int64, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	n := int64(buf.Len())
	if err := o.Put(ctx, key, &buf, n); err != nil {
		return 0, err
	}
	return n, nil
}

// getGzip reads and decompresses the object at key, at most max bytes of it.
func getGzip(ctx context.Context, o Objects, key string, max int64) ([]byte, error) {
	r, err := o.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	defer zr.Close()
	b, err := io.ReadAll(io.LimitReader(zr, max+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if int64(len(b)) > max {
		return nil, errors.New("object too large")
	}
	return b, nil
}
