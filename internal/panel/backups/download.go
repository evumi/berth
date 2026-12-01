package backups

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"

	"github.com/evumi/berth/internal/backupcrypto"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	// DownloadFormatRaw returns a short-lived presigned S3 URL for direct object download.
	DownloadFormatRaw = "raw"
	// DownloadFormatDecrypted streams the backup through the panel's decryptor via a single-use token.
	DownloadFormatDecrypted = "decrypted"

	defaultDownloadMaxBytes    = int64(4) << 30 // 4 GiB
	defaultDownloadConcurrency = 4
	downloadTTL                = 5 * time.Minute
)

// DownloadObjectStore extends ObjectStore with presigning and streaming reads used by backup
// downloads. Production minioObjects implements it; test doubles may optionally implement it.
type DownloadObjectStore interface {
	ObjectStore
	PresignGet(ctx context.Context, bucket, key string, expiry time.Duration, filename string) (string, error)
	Get(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error)
}

func (o minioObjects) PresignGet(ctx context.Context, bucket, key string, expiry time.Duration, filename string) (string, error) {
	reqParams := make(url.Values)
	if filename != "" {
		reqParams.Set("response-content-disposition", fmt.Sprintf(`attachment; filename="%s"`, sanitizeFilename(filename)))
	}
	u, err := o.c.PresignedGetObject(ctx, bucket, key, expiry, reqParams)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (o minioObjects) Get(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error) {
	obj, err := o.c.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, 0, err
	}
	info, err := obj.Stat()
	if err != nil {
		_ = obj.Close()
		return nil, 0, err
	}
	return obj, info.Size, nil
}

// DownloadInput is the POST body of /backups/{backup}/download.
type DownloadInput struct {
	Format string `json:"format"`           // "raw" | "decrypted"
	Volume string `json:"volume,omitempty"` // required when downloading from a multi-volume backup
}

// DownloadResponse is returned by POST /backups/{backup}/download.
type DownloadResponse struct {
	Format     string    `json:"format"`
	URL        string    `json:"url"`
	Token      string    `json:"token,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
	Filename   string    `json:"filename"`
	ObjectKey  string    `json:"object_key"`
	OrgID      string    `json:"org_id"`
	ServiceID  string    `json:"service_id"`
	Encrypted  bool      `json:"encrypted"`
	KeyVersion int       `json:"key_version,omitempty"`
	SizeBytes  int64     `json:"size_bytes"`
}

type downloadToken struct {
	OrgID      string
	ServiceID  string
	BackupID   string
	UserID     string
	ObjectKey  string
	Filename   string
	Encrypted  bool
	KeyVersion int
	ExpiresAt  time.Time
}

func (m *Manager) downloadMaxBytes() int64 {
	if m.cfg.DownloadMaxBytes > 0 {
		return m.cfg.DownloadMaxBytes
	}
	return defaultDownloadMaxBytes
}

// PrepareDownload validates access and prepares either a 5-minute presigned S3 URL ("raw") or
// a 5-minute single-use panel decryption stream token ("decrypted").
func (m *Manager) PrepareDownload(ctx context.Context, orgID, serviceID, backupID, userID string, in DownloadInput) (*DownloadResponse, error) {
	os := m.store.Org(orgID)
	if _, err := os.Service(ctx, serviceID); err != nil {
		return nil, err
	}
	bak, err := os.Backup(ctx, backupID)
	if err != nil {
		return nil, err
	}
	if bak.ServiceID != serviceID {
		return nil, fmt.Errorf("backup %s: %w", backupID, core.ErrNotFound)
	}
	if bak.Status != store.BackupSucceeded {
		return nil, &InputError{Msg: "only succeeded backups can be downloaded"}
	}

	format := strings.TrimSpace(in.Format)
	if format == "" {
		format = DownloadFormatRaw
	}
	if format != DownloadFormatRaw && format != DownloadFormatDecrypted {
		return nil, &InputError{Field: "format", Msg: "format must be raw or decrypted"}
	}

	objectKey, sizeBytes, err := resolveBackupObject(bak, strings.TrimSpace(in.Volume))
	if err != nil {
		return nil, err
	}
	encrypted := bak.Encryption != ""
	filename := sanitizeFilename(path.Base(objectKey))
	if format == DownloadFormatDecrypted && encrypted {
		filename = strings.TrimSuffix(filename, ".enc")
	}

	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return nil, err
	}
	now := m.cfg.Now().UTC()
	exp := now.Add(downloadTTL)

	if format == DownloadFormatRaw {
		s3, err := m.cfg.S3(t, secret)
		if err != nil {
			return nil, err
		}
		dl, ok := s3.(DownloadObjectStore)
		if !ok {
			return nil, &InputError{Msg: "backup storage backend does not support presigned downloads"}
		}
		presigned, err := dl.PresignGet(ctx, t.Bucket, objectKey, downloadTTL, filename)
		if err != nil {
			return nil, fmt.Errorf("presign backup download: %w", err)
		}
		return &DownloadResponse{
			Format:     DownloadFormatRaw,
			URL:        presigned,
			ExpiresAt:  exp,
			Filename:   filename,
			ObjectKey:  objectKey,
			OrgID:      orgID,
			ServiceID:  serviceID,
			Encrypted:  encrypted,
			KeyVersion: bak.KeyVersion,
			SizeBytes:  sizeBytes,
		}, nil
	}

	// format == "decrypted"
	maxBytes := m.downloadMaxBytes()
	maxObjectBytes := maxBytes
	if encrypted {
		maxObjectBytes = backupcrypto.MaxEncryptedSize(maxBytes)
	}
	if sizeBytes > maxObjectBytes {
		return nil, &InputError{
			Field: "format",
			Msg:   fmt.Sprintf("backup exceeds the panel decrypted download limit (%d GiB); download raw and decrypt offline with 'berth backup decrypt'", maxBytes>>30),
		}
	}
	if encrypted {
		enc, err := m.decryptionKeyForVersion(ctx, orgID, serviceID, bak.KeyVersion)
		if err != nil {
			return nil, err
		}
		clearEnc(enc)
	}

	rawTok := make([]byte, 32)
	if _, err := rand.Read(rawTok); err != nil {
		return nil, fmt.Errorf("generate download token: %w", err)
	}
	tok := base64.RawURLEncoding.EncodeToString(rawTok)

	m.mu.Lock()
	for k, v := range m.downloadTokens {
		if now.After(v.ExpiresAt) {
			delete(m.downloadTokens, k)
		}
	}
	m.downloadTokens[tok] = downloadToken{
		OrgID:      orgID,
		ServiceID:  serviceID,
		BackupID:   backupID,
		UserID:     userID,
		ObjectKey:  objectKey,
		Filename:   filename,
		Encrypted:  encrypted,
		KeyVersion: bak.KeyVersion,
		ExpiresAt:  exp,
	}
	m.mu.Unlock()

	return &DownloadResponse{
		Format:     DownloadFormatDecrypted,
		URL:        fmt.Sprintf("/api/v1/orgs/%s/services/%s/backups/%s/download/%s", orgID, serviceID, backupID, tok),
		Token:      tok,
		ExpiresAt:  exp,
		Filename:   filename,
		ObjectKey:  objectKey,
		OrgID:      orgID,
		ServiceID:  serviceID,
		Encrypted:  encrypted,
		KeyVersion: bak.KeyVersion,
		SizeBytes:  sizeBytes,
	}, nil
}

// StreamDecryptedDownload consumes a single-use download token issued by PrepareDownload,
// fetches the S3 object, decrypts it in-memory if encrypted (validating the header before
// calling openStream), and streams the plaintext archive to the writer returned by openStream.
// Enforces bounded concurrency and maximum streamed byte size.
func (m *Manager) StreamDecryptedDownload(ctx context.Context, orgID, serviceID, backupID, token, userID string, openStream func(filename string) io.Writer) error {
	now := m.cfg.Now().UTC()
	m.mu.Lock()
	dt, ok := m.downloadTokens[token]
	if ok && (now.After(dt.ExpiresAt) || dt.OrgID != orgID || dt.ServiceID != serviceID || dt.BackupID != backupID || dt.UserID != userID) {
		delete(m.downloadTokens, token)
		ok = false
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("download token invalid or expired: %w", core.ErrNotFound)
	}

	// Acquire a concurrency slot BEFORE consuming the single-use token so a transient 409 does not burn it.
	select {
	case m.downloadSem <- struct{}{}:
		defer func() { <-m.downloadSem }()
	case <-ctx.Done():
		return ctx.Err()
	default:
		return fmt.Errorf("too many concurrent backup downloads in progress; try again shortly: %w", core.ErrConflict)
	}

	m.mu.Lock()
	dt, ok = m.downloadTokens[token]
	if ok {
		delete(m.downloadTokens, token) // single-use once slot is acquired
	}
	m.mu.Unlock()

	if !ok || m.cfg.Now().UTC().After(dt.ExpiresAt) || dt.OrgID != orgID || dt.ServiceID != serviceID || dt.BackupID != backupID || dt.UserID != userID {
		return fmt.Errorf("download token invalid or expired: %w", core.ErrNotFound)
	}

	t, secret, err := m.target(ctx, orgID)
	if err != nil {
		return err
	}
	s3, err := m.cfg.S3(t, secret)
	if err != nil {
		return err
	}
	dl, ok := s3.(DownloadObjectStore)
	if !ok {
		return &InputError{Msg: "backup storage backend does not support streaming downloads"}
	}
	rc, size, err := dl.Get(ctx, t.Bucket, dt.ObjectKey)
	if err != nil {
		return fmt.Errorf("read backup object: %w", err)
	}
	defer rc.Close()

	maxBytes := m.downloadMaxBytes()
	maxCipher := maxBytes
	if dt.Encrypted {
		maxCipher = backupcrypto.MaxEncryptedSize(maxBytes)
	}
	if size > maxCipher {
		return &InputError{Msg: "backup exceeds the panel decrypted download limit"}
	}

	var src io.Reader = io.LimitReader(rc, maxCipher+1)
	if dt.Encrypted {
		enc, err := m.decryptionKeyForVersion(ctx, orgID, serviceID, dt.KeyVersion)
		if err != nil {
			return err
		}
		defer clearEnc(enc)
		aad := backupcrypto.Scope{OrgID: orgID, ServiceID: serviceID, ObjectKey: dt.ObjectKey}
		dec, err := backupcrypto.NewDecryptReader(src, enc.Key, aad)
		if err != nil {
			return fmt.Errorf("decrypt backup header: %w", err)
		}
		src = dec
	}

	w := openStream(dt.Filename)
	n, err := io.Copy(w, io.LimitReader(src, maxBytes+1))
	if err != nil {
		return err
	}
	if n > maxBytes {
		return errors.New("backup stream exceeded maximum allowed download size")
	}
	return nil
}

func resolveBackupObject(bak *store.Backup, volume string) (key string, size int64, err error) {
	if bak.BackupType == store.BackupTypeVolume {
		m, err := parseVolumeManifest(bak)
		if err != nil {
			return "", 0, err
		}
		if volume == "" {
			if len(m.Volumes) == 1 {
				return m.Volumes[0].ObjectKey, m.Volumes[0].SizeBytes, nil
			}
			return "", 0, &InputError{Field: "volume", Msg: "this backup contains multiple volumes; specify volume"}
		}
		for _, v := range m.Volumes {
			if v.Name == volume {
				return v.ObjectKey, v.SizeBytes, nil
			}
		}
		return "", 0, &InputError{Field: "volume", Msg: fmt.Sprintf("volume %q not found in backup manifest", volume)}
	}
	if bak.ObjectKey == "" {
		return "", 0, &InputError{Msg: "backup has no storage object"}
	}
	return bak.ObjectKey, bak.SizeBytes, nil
}

func sanitizeFilename(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' || r == ':' {
			b.WriteRune(r)
		}
	}
	out := strings.TrimLeft(b.String(), ".")
	if out == "" {
		return "backup.gz"
	}
	return out
}
