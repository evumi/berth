package disaster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type Target struct {
	Endpoint     string
	Bucket       string
	Region       string
	Prefix       string
	AccessKey    string
	SecretKey    string
	SessionToken string
	AllowHTTP    bool // operator opt-in for a local development object store
}

type Object struct {
	Key      string
	Modified time.Time
}

type Remote interface {
	Upload(context.Context, string, string) error
	List(context.Context, string) ([]Object, error)
	Remove(context.Context, string) error
}

type s3Remote struct {
	client *minio.Client
	bucket string
}

func NewS3(t Target) (Remote, error) {
	u, err := url.Parse(t.Endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "https" && !(t.AllowHTTP && u.Scheme == "http")) {
		return nil, errors.New("DR endpoint must be an HTTPS origin (HTTP requires an explicit operator opt-in)")
	}
	if t.Bucket == "" || t.AccessKey == "" || t.SecretKey == "" {
		return nil, errors.New("DR bucket and dedicated S3 credentials are required")
	}
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(t.AccessKey, t.SecretKey, t.SessionToken), Secure: u.Scheme == "https", Region: t.Region})
	if err != nil {
		return nil, errors.New("invalid DR object-store configuration")
	}
	return &s3Remote{client: c, bucket: t.Bucket}, nil
}

func (s *s3Remote) Upload(ctx context.Context, key, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, s.bucket, key, f, st.Size(), minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil {
		return errors.New("DR object-store upload failed")
	}
	// Read the encrypted bytes back. A successful PUT alone is not a verified backup.
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return errors.New("DR object-store verification failed")
	}
	defer obj.Close()
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	a, b := make([]byte, 128<<10), make([]byte, 128<<10)
	for {
		na, ea := io.ReadFull(f, a)
		nb, eb := io.ReadFull(obj, b)
		if na != nb || string(a[:na]) != string(b[:nb]) {
			return errors.New("DR uploaded archive does not match the local archive")
		}
		if ea == io.EOF || ea == io.ErrUnexpectedEOF {
			if eb != ea {
				return errors.New("DR object-store verification failed")
			}
			break
		}
		if ea != nil || eb != nil {
			return errors.New("DR object-store verification failed")
		}
	}
	return nil
}

func (s *s3Remote) List(ctx context.Context, prefix string) ([]Object, error) {
	var out []Object
	for o := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, errors.New("DR object-store listing failed")
		}
		out = append(out, Object{o.Key, o.LastModified})
		if len(out) > 100000 {
			return nil, errors.New("DR retention listing limit exceeded")
		}
	}
	return out, nil
}

func (s *s3Remote) Remove(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return errors.New("DR object-store retention failed")
	}
	return nil
}

type Config struct {
	DataDir             string
	KeyFile             string
	Version             string
	Prefix              string
	Interval            time.Duration
	Retention           time.Duration
	ExcludeTelemetry    bool
	IncludeHotTelemetry bool
	IncludeColdArchive  bool
	// BeforeBackup optionally runs right before staging (e.g. flushing completed daily telemetry
	// rollups into warm shards and retrying pending cold-archive service purges). Errors are logged
	// and never abort the control-plane backup.
	BeforeBackup func(ctx context.Context) error
	Remote       Remote
	Log          *slog.Logger
}

type Status struct {
	LastAttempt time.Time `json:"last_attempt"`
	LastSuccess time.Time `json:"last_success,omitempty"`
	ObjectKey   string    `json:"object_key,omitempty"`
	Error       string    `json:"error,omitempty"`
}

func (c Config) Validate() error {
	if c.Remote == nil {
		return errors.New("DR remote is required")
	}
	if c.ExcludeTelemetry && c.IncludeHotTelemetry {
		return errors.New("cannot combine --dr-exclude-telemetry with --dr-include-hot-telemetry")
	}
	if c.Interval < time.Hour || c.Retention < c.Interval {
		return errors.New("DR interval must be at least one hour and retention at least one interval")
	}
	p := strings.Trim(c.Prefix, "/")
	if p == "" || p == "." || p == ".." || path.Clean(p) != p || strings.Contains(p, "\\") || strings.HasPrefix(p, "../") {
		return errors.New("invalid DR object prefix")
	}
	return ValidateKeyLocation(c.DataDir, c.KeyFile)
}

func ValidateKeyLocation(dataDir, keyFile string) error {
	d, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	d, err = filepath.EvalSymlinks(d)
	if err != nil {
		return err
	}
	k, err := filepath.Abs(keyFile)
	if err != nil {
		return err
	}
	k, err = filepath.EvalSymlinks(k)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(d, k)
	if err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return errors.New("DR recovery key must be stored outside the panel data directory")
	}
	key, err := ReadKey(keyFile)
	clear(key)
	return err
}

// BackupOnce uploads a verified encrypted archive. Retention only touches this CA identity's
// prefix and runs after success, so a temporary failure cannot delete the last good backup.
func (c Config) BackupOnce(ctx context.Context) (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	key, err := ReadKey(c.KeyFile)
	if err != nil {
		return "", err
	}
	defer clear(key)
	id, err := digestFile(filepath.Join(c.DataDir, "ca", "ca.crt"))
	if err != nil {
		return "", err
	}
	var random [12]byte
	if _, err = rand.Read(random[:]); err != nil {
		return "", err
	}
	prefix := strings.Trim(c.Prefix, "/") + "/" + id.SHA256[:24] + "/"
	object := prefix + time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(random[:]) + ".bdr"
	tmp, err := os.MkdirTemp("", "berth-upload-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if c.BeforeBackup != nil && (!c.ExcludeTelemetry || c.IncludeColdArchive) {
		if err := c.BeforeBackup(ctx); err != nil && c.Log != nil {
			c.Log.Warn("pre-backup telemetry flush completed with warnings", "err", err)
		}
	}
	file := filepath.Join(tmp, "control-plane.bdr")
	opts := CreateOptions{
		ExcludeTelemetry:    c.ExcludeTelemetry,
		IncludeHotTelemetry: c.IncludeHotTelemetry,
		IncludeColdArchive:  c.IncludeColdArchive,
	}
	if _, err = CreateWithOptions(ctx, c.DataDir, file, key, c.Version, opts); err != nil {
		return "", err
	}
	// The exact uploaded artifact must pass a full restore before it becomes a successful backup.
	if _, err = Restore(ctx, file, filepath.Join(tmp, "verified"), key); err != nil {
		return "", fmt.Errorf("verify DR archive: %w", err)
	}
	if err = c.Remote.Upload(ctx, object, file); err != nil {
		return "", err
	}
	objects, err := c.Remote.List(ctx, prefix)
	if err == nil {
		cutoff := time.Now().Add(-c.Retention)
		for _, o := range objects {
			if o.Key != object && strings.HasPrefix(o.Key, prefix) && !strings.Contains(strings.TrimPrefix(o.Key, prefix), "/") && strings.HasSuffix(o.Key, ".bdr") && o.Modified.Before(cutoff) {
				if e := c.Remote.Remove(ctx, o.Key); e != nil {
					err = e
					break
				}
			}
		}
	}
	if err != nil && c.Log != nil {
		c.Log.Warn("control-plane backup verified; retention did not finish")
	}
	return object, nil
}

func writeStatus(dir string, s Status) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".dr-status-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	cerr := f.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, "dr-status.json")); err != nil {
		return err
	}
	return syncDir(dir)
}

// Run serializes periodic backups and retries a failed attempt in five minutes. Status holds
// only safe operational facts, never credentials, archive contents, or raw transport errors.
func (c Config) Run(ctx context.Context) error {
	if err := c.Validate(); err != nil {
		return err
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	var status Status
	if b, err := os.ReadFile(filepath.Join(c.DataDir, "dr-status.json")); err == nil {
		_ = json.Unmarshal(b, &status)
	}
	for {
		wait := min(time.Until(status.LastSuccess.Add(c.Interval)), c.Interval)
		if status.Error != "" {
			wait = 5 * time.Minute
		}
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		status.LastAttempt = time.Now().UTC()
		bctx, cancel := context.WithTimeout(ctx, time.Hour)
		object, err := c.BackupOnce(bctx)
		cancel()
		if err != nil {
			status.Error = "control-plane backup failed; check key, source files and object-store access"
			log.Error(status.Error)
		} else {
			status.LastSuccess = time.Now().UTC()
			status.ObjectKey = object
			status.Error = ""
			log.Info("control-plane backup verified", "object", object)
		}
		if err := writeStatus(c.DataDir, status); err != nil {
			log.Error("could not persist control-plane backup status")
		}
	}
}
