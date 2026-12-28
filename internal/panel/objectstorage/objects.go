package objectstorage

import (
	"context"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/panel/ids"
)

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func timeSeconds(n int) time.Duration { return time.Duration(n) * time.Second }
func validBucket(s string) bool {
	return bucketName.MatchString(s) && !strings.Contains(s, "..") && !strings.Contains(s, ".-") && !strings.Contains(s, "-.") && net.ParseIP(s) == nil
}
func validKey(s string) bool {
	return s != "" && len(s) <= 1024 && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n")
}
func validateSettings(s BucketSettings) error {
	if len(s.CORS) > 100 {
		return invalid("cors", "At most 100 CORS rules are allowed.")
	}
	for _, r := range s.CORS {
		if len(r.AllowedOrigins) == 0 || len(r.AllowedMethods) == 0 {
			return invalid("cors", "Each rule needs origins and methods.")
		}
		if r.MaxAgeSeconds < 0 || r.MaxAgeSeconds > 86400 {
			return invalid("cors", "CORS max age must be between 0 and 86400 seconds.")
		}
		for _, origin := range r.AllowedOrigins {
			if origin == "*" {
				continue
			}
			u, err := url.Parse(origin)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(origin, "\r\n") {
				return invalid("cors", "Use complete HTTP origins, or *.")
			}
		}
		for _, method := range r.AllowedMethods {
			switch method {
			case "GET", "HEAD", "PUT", "POST", "DELETE":
			default:
				return invalid("cors", "Unsupported CORS method.")
			}
		}
		for _, h := range append(append([]string{}, r.AllowedHeaders...), r.ExposeHeaders...) {
			if strings.ContainsAny(h, "\r\n") || len(h) > 256 {
				return invalid("cors", "Invalid CORS header.")
			}
		}
	}
	return nil
}

func (m *Manager) CreateBucket(ctx context.Context, org, project, env string, in BucketInput, by string) (*Bucket, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	if err := validateOwner(ctx, os, project, in.OwnerServiceID); err != nil {
		return nil, err
	}
	if in.Existing && in.OwnerServiceID != "" {
		return nil, invalid("existing", "Existing buckets cannot become service-owned.")
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	if err := validateOwner(ctx, os, project, d.OwnerServiceID); err != nil {
		return nil, err
	}
	if !validBucket(in.Name) {
		return nil, invalid("name", "Use a unique S3 bucket name: 3–63 lowercase letters, digits, dots or hyphens.")
	}
	for _, b := range d.Buckets {
		if b.Name == in.Name {
			if b.Retired {
				return nil, invalid("name", "This name belongs to retained data from an archived preview. Choose a new bucket name.")
			}
			if b.EnvironmentID == e.ID {
				return &b, nil
			}
			return nil, invalid("name", "This bucket name is already in use.")
		}
	}
	c, err := m.primary(ctx, os, d)
	if err != nil {
		return nil, err
	}
	existing, err := c.Buckets(ctx)
	if err != nil {
		return nil, upstreamError(err)
	}
	found := false
	for _, name := range existing {
		if name == in.Name {
			found = true
		}
	}
	settings := BucketSettings{CORS: []CORSRule{}}
	if in.Existing {
		if e.ID != d.SourceEnvironmentID {
			return nil, invalid("existing", "Only the source environment can adopt an existing bucket.")
		}
		if !found {
			return nil, invalid("name", "This bucket does not exist.")
		}
		settings, err = c.ReadSettings(ctx, in.Name)
		if err != nil {
			return nil, upstreamError(err)
		}
	} else if found {
		return nil, invalid("name", "This bucket already exists outside this environment.")
	}
	if !in.Existing {
		if err = c.CreateBucket(ctx, in.Name); err != nil {
			return nil, upstreamError(err)
		}
	}
	b := Bucket{OwnerServiceID: in.OwnerServiceID, ID: ids.New("bkt"), Name: in.Name, EnvironmentID: e.ID, CreatedAt: m.now(), BucketSettings: settings}
	d.Buckets = append(d.Buckets, b)
	if !in.Existing && m.CORSOrigins != nil {
		origins := m.CORSOrigins()
		if len(origins) > 0 {
			b.CORS = []CORSRule{{AllowedOrigins: origins, AllowedMethods: []string{"GET", "HEAD", "PUT", "POST", "DELETE"}, AllowedHeaders: []string{"*"}, ExposeHeaders: []string{"ETag", "x-amz-request-id", "x-amz-id-2"}, MaxAgeSeconds: 3600}}
			if err = c.Settings(ctx, b.Name, b.BucketSettings); err != nil {
				_ = m.save(ctx, os, p.ID, d)
				return nil, upstreamError(err)
			}
			d.Buckets[len(d.Buckets)-1] = b
		}
	}
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return &b, nil
}
func (m *Manager) SetBucketSettings(ctx context.Context, org, project, env, id string, in BucketSettings, by string) (*Bucket, error) {
	return m.PatchBucketSettings(ctx, org, project, env, id, &in.Public, &in.CORS, by)
}
func (m *Manager) PatchBucketSettings(ctx context.Context, org, project, env, id string, public *bool, cors *[]CORSRule, by string) (*Bucket, error) {
	unlock := m.lock(org, project)
	defer unlock()
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		return nil, err
	}
	if err = enabled(d); err != nil {
		return nil, err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		return nil, err
	}
	in := b.BucketSettings
	if public != nil {
		if *public && !b.Public {
			if bound, err := m.isStaticBoundBucket(ctx, os, org, p.ID, b.Name); err != nil {
				return nil, err
			} else if bound {
				return nil, conflict("Cannot make bucket public while static site bundles are bound to it.")
			}
		}
		in.Public = *public
	}
	if cors != nil {
		in.CORS = *cors
	}
	if err := validateSettings(in); err != nil {
		return nil, err
	}
	c, err := m.primary(ctx, os, d)
	if err != nil {
		return nil, err
	}
	if err = c.Settings(ctx, b.Name, in); err != nil {
		return nil, upstreamError(err)
	}
	if in.CORS == nil {
		in.CORS = []CORSRule{}
	}
	b.BucketSettings = in
	if err = m.save(ctx, os, p.ID, d); err != nil {
		return nil, err
	}
	return b, nil
}
func (m *Manager) ListObjects(ctx context.Context, org, project, env, id, prefix, cursor string, limit int) (*ObjectPage, error) {
	unlock := m.rlock(org, project)
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		unlock()
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		unlock()
		return nil, err
	}
	if err = enabled(d); err != nil {
		unlock()
		return nil, err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		unlock()
		return nil, err
	}
	bucketName := b.Name
	c, err := m.primary(ctx, os, d)
	unlock()
	if err != nil {
		return nil, err
	}
	v, err := c.List(ctx, bucketName, prefix, cursor, limit, false)
	if err != nil {
		return nil, upstreamError(err)
	}
	return v, nil
}
func (m *Manager) Presign(ctx context.Context, org, project, env, id string, in PresignInput) (*Presigned, error) {
	if !validKey(in.Key) {
		return nil, invalid("key", "Use a valid object key of at most 1024 UTF-8 bytes.")
	}
	if in.Method != "GET" && in.Method != "PUT" {
		return nil, invalid("method", "Choose GET or PUT.")
	}
	if in.ExpiresSeconds == 0 {
		in.ExpiresSeconds = 900
	}
	if in.ExpiresSeconds < 1 || in.ExpiresSeconds > 3600 {
		return nil, invalid("expires_seconds", "URL expiry must be between 1 and 3600 seconds.")
	}
	if strings.ContainsAny(in.ContentType, "\r\n") {
		return nil, invalid("content_type", "Invalid content type.")
	}
	var bucketName, endpoint string
	var c Client
	unlock := m.rlock(org, project)
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		unlock()
		return nil, err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		unlock()
		return nil, err
	}
	if err = enabled(d); err != nil {
		unlock()
		return nil, err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		unlock()
		return nil, err
	}
	needsEnsure := m.EnsureDomain != nil && (d.DefaultDomain == "" || d.PrimaryDomain == "")
	if !needsEnsure {
		bucketName = b.Name
		endpoint, err = m.endpointHost(ctx, os, d)
		if err == nil && endpoint != "" {
			c, err = m.primary(ctx, os, d)
		}
		unlock()
		if err != nil {
			return nil, err
		}
		if endpoint == "" {
			return nil, unavailable()
		}
	} else {
		unlock()
		wunlock := m.lock(org, project)
		os, p, e, err = m.scope(ctx, org, project, env)
		if err != nil {
			wunlock()
			return nil, err
		}
		d, err = load(ctx, os, p.ID)
		if err != nil {
			wunlock()
			return nil, err
		}
		if err = enabled(d); err != nil {
			wunlock()
			return nil, err
		}
		b, err = bucket(d, e.ID, id)
		if err != nil {
			wunlock()
			return nil, err
		}
		if err = m.ensureDomain(ctx, org, os, p, e, d); err != nil {
			wunlock()
			return nil, err
		}
		bucketName = b.Name
		endpoint, err = m.endpointHost(ctx, os, d)
		if err == nil && endpoint != "" {
			c, err = m.primary(ctx, os, d)
		}
		wunlock()
		if err != nil {
			return nil, err
		}
		if endpoint == "" {
			return nil, unavailable()
		}
	}
	u, err := c.Presign(ctx, "https://"+endpoint, bucketName, in)
	if err != nil {
		return nil, upstreamError(err)
	}
	headers := map[string]string{}
	if in.Method == "PUT" && in.ContentType != "" {
		headers["Content-Type"] = in.ContentType
	}
	return &Presigned{URL: u, Method: in.Method, Headers: headers, ExpiresAt: m.now().Add(timeSeconds(in.ExpiresSeconds))}, nil
}
func (m *Manager) DeleteObjects(ctx context.Context, org, project, env, id string, keys []string) error {
	if len(keys) == 0 || len(keys) > 1000 {
		return invalid("keys", "Choose between 1 and 1000 objects.")
	}
	for _, key := range keys {
		if !validKey(key) {
			return invalid("keys", "An object key is invalid.")
		}
	}
	unlock := m.rlock(org, project)
	os, p, e, err := m.scope(ctx, org, project, env)
	if err != nil {
		unlock()
		return err
	}
	d, err := load(ctx, os, p.ID)
	if err != nil {
		unlock()
		return err
	}
	if err = enabled(d); err != nil {
		unlock()
		return err
	}
	b, err := bucket(d, e.ID, id)
	if err != nil {
		unlock()
		return err
	}
	bucketName := b.Name
	c, err := m.primary(ctx, os, d)
	unlock()
	if err != nil {
		return err
	}
	if bd, ok := c.(batchDeleter); ok && len(keys) > 1 {
		if err = bd.DeleteBatch(ctx, bucketName, keys); err != nil {
			return upstreamError(err)
		}
		return nil
	}
	for _, key := range keys {
		if err = c.Delete(ctx, bucketName, key); err != nil {
			return upstreamError(err)
		}
	}
	return nil
}
