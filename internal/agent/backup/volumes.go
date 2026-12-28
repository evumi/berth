package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/klauspost/compress/gzip"
	"github.com/minio/minio-go/v7"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
)

// RunVolumeBackup archives one or more named volumes of a service directly to S3 with
// optional pure-Go exclude globs and BERTHBK1 streaming encryption.
func (r *Runner) RunVolumeBackup(ctx context.Context, req *agentpb.RunVolumeBackup) (*agentpb.VolumeBackupResult, error) {
	ctx, cancel := context.WithTimeout(ctx, MaxDuration)
	defer cancel()
	if r.Volumes == nil {
		return nil, errors.New("volume backups are not available on this node")
	}
	if len(req.GetVolumes()) == 0 {
		return nil, errors.New("at least one volume is required")
	}
	mode := req.GetConsistencyMode()
	if mode == "" {
		mode = "online"
	}
	if mode != "online" && mode != "quiesce" {
		return nil, fmt.Errorf("invalid consistency mode %q", mode)
	}
	if err := volcopy.ValidateExcludeGlobs(req.GetExcludeGlobs()); err != nil {
		return nil, err
	}
	for _, v := range req.GetVolumes() {
		if err := volcopy.ValidVolumeName(v.GetDockerVolume()); err != nil {
			return nil, fmt.Errorf("volume %s: %w", v.GetName(), err)
		}
		if err := ValidateKey(v.GetObjectKey()); err != nil {
			return nil, fmt.Errorf("volume %s: %w", v.GetName(), err)
		}
	}
	red := redact.New([]string{req.GetTarget().GetSecretKey()})
	scrub := func(err error) error {
		if errors.Is(err, netguard.ErrNotAllowed) || strings.Contains(err.Error(), netguard.ErrNotAllowed.Error()) {
			return fmt.Errorf("backup target: %w", netguard.ErrNotAllowed)
		}
		return errors.New(red.String(err.Error()))
	}
	if err := CheckEndpoint(ctx, req.GetTarget(), r.Dial); err != nil {
		return nil, err
	}
	s3, err := NewS3(req.GetTarget(), r.Dial)
	if err != nil {
		return nil, err
	}

	enc := req.GetEncryption()
	var encKey []byte
	if enc != nil && len(enc.GetKey()) > 0 {
		encKey = slices.Clone(enc.GetKey())
		defer clear(encKey)
		if err := validateEncryptionProto(enc); err != nil {
			return nil, err
		}
	}

	out := &agentpb.VolumeBackupResult{}
	if len(encKey) > 0 {
		out.Encryption = backupcrypto.Algorithm
		out.KeyVersion = enc.GetKeyVersion()
	}
	var uploadedKeys []string
	cleanupUploads := func() {
		bg := context.WithoutCancel(ctx)
		for _, k := range uploadedKeys {
			_ = s3.RemoveObject(bg, req.GetTarget().GetBucket(), k, minio.RemoveObjectOptions{})
		}
	}

	exportOpts := volcopy.ExportOptions{
		SkipUnusedCheck: mode == "online",
		ExcludeGlobs:    req.GetExcludeGlobs(),
	}
	contentType := "application/gzip"
	if len(encKey) > 0 {
		contentType = "application/octet-stream"
	}

	for _, entry := range req.GetVolumes() {
		pr, pw := io.Pipe()
		upload := make(chan error, 1)
		go func(key string) {
			_, err := s3.PutObject(ctx, req.GetTarget().GetBucket(), key, pr, -1, minio.PutObjectOptions{
				ContentType: contentType, PartSize: partSize, NumThreads: 4,
			})
			_ = pr.CloseWithError(err)
			upload <- err
		}(entry.GetObjectKey())

		counter := &countingWriter{w: pw}
		var payloadDst io.Writer = counter
		var ew *backupcrypto.EncryptWriter
		if len(encKey) > 0 {
			ew, err = backupcrypto.NewEncryptWriter(counter, encKey, protoHeaderMeta(enc), backupcrypto.Scope{
				OrgID:     enc.GetOrgId(),
				ServiceID: enc.GetServiceId(),
				ObjectKey: entry.GetObjectKey(),
			})
			if err != nil {
				_ = pw.CloseWithError(err)
				<-upload
				cleanupUploads()
				return nil, err
			}
			payloadDst = ew
		}
		sum := sha256.New()
		gz, err := gzip.NewWriterLevel(io.MultiWriter(payloadDst, sum), gzip.BestSpeed)
		if err != nil {
			_ = pw.CloseWithError(err)
			<-upload
			cleanupUploads()
			return nil, err
		}
		_, err = r.Volumes.ExportToWriter(ctx, entry.GetDockerVolume(), exportOpts, gz)
		if err == nil {
			err = gz.Close()
		}
		if err == nil && ew != nil {
			err = ew.Close()
		}
		if err != nil {
			_ = pw.CloseWithError(err)
			<-upload
			uploadedKeys = append(uploadedKeys, entry.GetObjectKey())
			cleanupUploads()
			return nil, scrub(fmt.Errorf("volume %s: %w", entry.GetName(), err))
		}
		_ = pw.Close()
		if err := <-upload; err != nil {
			uploadedKeys = append(uploadedKeys, entry.GetObjectKey())
			cleanupUploads()
			return nil, scrub(fmt.Errorf("upload to %s: %w", req.GetTarget().GetBucket(), err))
		}
		uploadedKeys = append(uploadedKeys, entry.GetObjectKey())
		out.Items = append(out.Items, &agentpb.VolumeBackupItemResult{
			Name:      entry.GetName(),
			ObjectKey: entry.GetObjectKey(),
			SizeBytes: counter.n,
			Sha256:    hex.EncodeToString(sum.Sum(nil)),
		})
		out.TotalSizeBytes += counter.n
	}
	return out, nil
}

// verifiedGzipReader decompresses a verified S3 payload stream and enforces that the
// underlying DecryptReader reached its authenticated trailing frame AND the expected SHA-256
// matched BEFORE returning io.EOF to the tar extractor.
type verifiedGzipReader struct {
	payload *s3PayloadReader
	gz      *gzip.Reader
	done    bool
}

func newVerifiedGzipReader(payload *s3PayloadReader) (*verifiedGzipReader, error) {
	gz, err := gzip.NewReader(payload)
	if err != nil {
		return nil, fmt.Errorf("decompress volume backup: %w", err)
	}
	return &verifiedGzipReader{payload: payload, gz: gz}, nil
}

func (v *verifiedGzipReader) Read(p []byte) (int, error) {
	if v.done {
		return 0, io.EOF
	}
	n, err := v.gz.Read(p)
	if errors.Is(err, io.EOF) {
		if cerr := v.gz.Close(); cerr != nil {
			return n, fmt.Errorf("verify volume gzip: %w", cerr)
		}
		if derr := v.payload.drainAndVerify(); derr != nil {
			return n, derr
		}
		v.done = true
		return n, io.EOF
	}
	return n, err
}

func (v *verifiedGzipReader) Close() error {
	return v.gz.Close()
}

// RunVolumeRestore streams one or more backed-up volumes from S3 into brand-new target
// volumes (never overwriting preexisting volumes), verifying encryption auth and SHA-256 of
// EVERY volume. On any error, all volumes created by this command are removed atomically.
func (r *Runner) RunVolumeRestore(ctx context.Context, req *agentpb.RunVolumeRestore) (*agentpb.VolumeRestoreResult, error) {
	ctx, cancel := context.WithTimeout(ctx, MaxDuration)
	defer cancel()
	if r.Volumes == nil {
		return nil, errors.New("volume restore is not available on this node")
	}
	if len(req.GetVolumes()) == 0 {
		return nil, errors.New("at least one volume is required")
	}
	for _, v := range req.GetVolumes() {
		if err := volcopy.ValidVolumeName(v.GetDockerVolume()); err != nil {
			return nil, fmt.Errorf("volume %s: %w", v.GetName(), err)
		}
		if err := ValidateKey(v.GetObjectKey()); err != nil {
			return nil, fmt.Errorf("volume %s: %w", v.GetName(), err)
		}
	}
	red := redact.New([]string{req.GetTarget().GetSecretKey()})
	scrub := func(err error) error {
		if errors.Is(err, netguard.ErrNotAllowed) || strings.Contains(err.Error(), netguard.ErrNotAllowed.Error()) {
			return fmt.Errorf("backup target: %w", netguard.ErrNotAllowed)
		}
		return errors.New(red.String(err.Error()))
	}
	if err := CheckEndpoint(ctx, req.GetTarget(), r.Dial); err != nil {
		return nil, err
	}
	s3, err := NewS3(req.GetTarget(), r.Dial)
	if err != nil {
		return nil, err
	}

	type createdVol struct {
		name  string
		owner string
	}
	var created []createdVol
	rollback := func() {
		for _, c := range created {
			_ = r.Volumes.RemoveOwnedVolume(c.name, c.owner)
		}
	}

	var totalBytes int64
	for _, entry := range req.GetVolumes() {
		payload, err := openS3Payload(ctx, s3, req.GetTarget().GetBucket(), entry.GetObjectKey(), entry.GetExpectedSha256(), req.GetEncryption())
		if err != nil {
			rollback()
			return nil, scrub(fmt.Errorf("volume %s: %w", entry.GetName(), err))
		}
		vgz, err := newVerifiedGzipReader(payload)
		if err != nil {
			_ = payload.Close()
			rollback()
			return nil, scrub(fmt.Errorf("volume %s: %w", entry.GetName(), err))
		}
		owner, _, err := r.Volumes.ImportFromReader(ctx, entry.GetDockerVolume(), req.GetLabels(), vgz)
		_ = vgz.Close()
		_ = payload.Close()
		if err != nil {
			rollback()
			return nil, scrub(fmt.Errorf("volume %s: %w", entry.GetName(), err))
		}
		created = append(created, createdVol{name: entry.GetDockerVolume(), owner: owner})
		totalBytes += payload.downloaded
	}
	return &agentpb.VolumeRestoreResult{
		TotalBytes:      totalBytes,
		VolumesRestored: int32(len(created)),
	}, nil
}
