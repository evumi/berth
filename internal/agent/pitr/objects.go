package pitr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"
	"github.com/minio/minio-go/v7"

	"github.com/evumi/berth/internal/agent/backup"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
)

// EncConfig holds the in-memory per-service subkey and BERTHBK1 header metadata for
// encrypting PITR base backups and WAL segments. Call Clear when done.
type EncConfig struct {
	Key       []byte
	Meta      backupcrypto.HeaderMeta
	OrgID     string
	ServiceID string
}

// Clear wipes key material from memory.
func (e *EncConfig) Clear() {
	if e == nil {
		return
	}
	clear(e.Key)
	e.Key = nil
}

func encConfigFromProto(p *agentpb.BackupEncryption) (*EncConfig, error) {
	if p == nil || len(p.GetKey()) == 0 {
		return nil, nil
	}
	if len(p.GetKey()) != backupcrypto.KeySize {
		return nil, backupcrypto.ErrInvalidKey
	}
	if len(p.GetOrgSalt()) != backupcrypto.SaltSize {
		return nil, errors.New("invalid backup encryption salt")
	}
	if p.GetKeyVersion() == 0 || p.GetKeyVersion() > 0xffff {
		return nil, errors.New("invalid backup encryption key version")
	}
	if p.GetOrgId() == "" || p.GetServiceId() == "" {
		return nil, backupcrypto.ErrInvalidScope
	}
	kdf := backupcrypto.KDFParams{
		MemMiB:  uint16(p.GetKdfMemMib()),
		Time:    uint8(p.GetKdfTime()),
		Threads: uint8(p.GetKdfThreads()),
	}
	if err := kdf.Validate(); err != nil {
		return nil, err
	}
	return &EncConfig{
		Key: slices.Clone(p.GetKey()),
		Meta: backupcrypto.HeaderMeta{
			KDF:        kdf,
			KeyVersion: uint16(p.GetKeyVersion()),
			OrgSalt:    slices.Clone(p.GetOrgSalt()),
		},
		OrgID:     p.GetOrgId(),
		ServiceID: p.GetServiceId(),
	}, nil
}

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
	_, err := o.c.PutObject(ctx, o.bucket, key, body, size, minio.PutObjectOptions{ContentType: "application/octet-stream", PartSize: partSize, NumThreads: 4})
	return err
}

func (o s3Objects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := backup.ValidateKey(key); err != nil {
		return nil, err
	}
	// GetObject issues the HTTP GET on the first Read (openObject immediately peeks the header),
	// avoiding an extra S3 HEAD round-trip per object.
	return o.c.GetObject(ctx, o.bucket, key, minio.GetObjectOptions{})
}

func (o s3Objects) Remove(ctx context.Context, key string) error {
	if err := backup.ValidateKey(key); err != nil {
		return err
	}
	return o.c.RemoveObject(ctx, o.bucket, key, minio.RemoveObjectOptions{})
}

var (
	gzipWriterPool = sync.Pool{
		New: func() any {
			zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return zw
		},
	}
	gzipBufPool = sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}
	gzipReaderPool sync.Pool
)

// putGzip compresses data and stores it at key.
func putGzip(ctx context.Context, o Objects, key string, data []byte) (int64, error) {
	return putGzipEnc(ctx, o, key, nil, data)
}

// putGzipEnc compresses data, optionally encrypts with BERTHBK1, and stores it at key.
func putGzipEnc(ctx context.Context, o Objects, key string, enc *EncConfig, data []byte) (int64, error) {
	buf := gzipBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		// Drop oversized buffers so spikes do not pin memory in the pool.
		if buf.Cap() <= 32<<20 {
			buf.Reset()
			gzipBufPool.Put(buf)
		}
	}()
	var dst io.Writer = buf
	var ew *backupcrypto.EncryptWriter
	if enc != nil {
		var err error
		ew, err = backupcrypto.NewEncryptWriter(buf, enc.Key, enc.Meta, backupcrypto.Scope{
			OrgID: enc.OrgID, ServiceID: enc.ServiceID, ObjectKey: key,
		})
		if err != nil {
			return 0, err
		}
		dst = ew
	}
	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(dst)
	defer func() {
		zw.Reset(io.Discard)
		gzipWriterPool.Put(zw)
	}()
	if _, err := zw.Write(data); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	if ew != nil {
		if err := ew.Close(); err != nil {
			return 0, err
		}
	}
	n := int64(buf.Len())
	if err := o.Put(ctx, key, bytes.NewReader(buf.Bytes()), n); err != nil {
		return 0, err
	}
	return n, nil
}

// putRawEnc stores raw bytes (such as timeline history files), optionally encrypted.
func putRawEnc(ctx context.Context, o Objects, key string, enc *EncConfig, data []byte) error {
	if enc == nil {
		return o.Put(ctx, key, bytes.NewReader(data), int64(len(data)))
	}
	var buf bytes.Buffer
	ew, err := backupcrypto.NewEncryptWriter(&buf, enc.Key, enc.Meta, backupcrypto.Scope{
		OrgID: enc.OrgID, ServiceID: enc.ServiceID, ObjectKey: key,
	})
	if err != nil {
		return err
	}
	if _, err := ew.Write(data); err != nil {
		return err
	}
	if err := ew.Close(); err != nil {
		return err
	}
	return o.Put(ctx, key, &buf, int64(buf.Len()))
}

type readCloser struct {
	io.Reader
	io.Closer
}

// openObject opens key from storage, transparently decrypting BERTHBK1 streams using the
// matching key version in keys while staying backward compatible with legacy unencrypted objects.
func openObject(ctx context.Context, o Objects, key, orgID, serviceID string, keys map[uint16][]byte) (io.ReadCloser, error) {
	rc, err := o.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	isEnc, replay, err := backupcrypto.PeekEncrypted(rc)
	if err != nil {
		_ = rc.Close()
		return nil, err
	}
	if !isEnc {
		if strings.HasSuffix(key, ".enc") {
			_ = rc.Close()
			return nil, fmt.Errorf("%s: expected encrypted backup header", key)
		}
		return readCloser{Reader: replay, Closer: rc}, nil
	}
	if len(keys) == 0 || orgID == "" || serviceID == "" {
		_ = rc.Close()
		return nil, fmt.Errorf("%s: backup is encrypted but no decryption key is available", key)
	}
	dr, err := backupcrypto.NewDecryptReaderByVersion(replay, func(ver uint16) ([]byte, error) {
		k, ok := keys[ver]
		if !ok {
			return nil, fmt.Errorf("missing decryption key version %d", ver)
		}
		return k, nil
	}, backupcrypto.Scope{OrgID: orgID, ServiceID: serviceID, ObjectKey: key})
	if err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return readCloser{Reader: dr, Closer: rc}, nil
}

// getGzipDec reads, optionally decrypts, and decompresses the object at key, at most max bytes.
func getGzipDec(ctx context.Context, o Objects, key string, max int64, orgID, serviceID string, keys map[uint16][]byte) ([]byte, error) {
	r, err := openObject(ctx, o, key, orgID, serviceID, keys)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var zr *gzip.Reader
	if pooled := gzipReaderPool.Get(); pooled != nil {
		zr = pooled.(*gzip.Reader)
		if err := zr.Reset(r); err != nil {
			// Discard on Reset error so zr is never pooled holding a reference to r.
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	} else {
		zr, err = gzip.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	defer func() {
		_ = zr.Close()
		// Release reference to the underlying S3 response reader before pooling.
		_ = zr.Reset(bytes.NewReader(nil))
		gzipReaderPool.Put(zr)
	}()
	b, err := io.ReadAll(io.LimitReader(zr, max+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if int64(len(b)) > max {
		return nil, errors.New("object too large")
	}
	if err := zr.Close(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	// Drain trailing bytes so DecryptReader verifies the mandatory empty end frame.
	if n, err := io.Copy(io.Discard, r); err != nil || n != 0 {
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		return nil, fmt.Errorf("%s: unexpected trailing data", key)
	}
	return b, nil
}
