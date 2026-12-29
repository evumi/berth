package objectstorage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/signer"
)

const (
	vaultTokenTTL   = 10 * time.Minute
	maxPooledS3     = 128
	maxPooledTrans  = 128
)

type batchDeleter interface {
	DeleteBatch(ctx context.Context, bucket string, keys []string) error
}

// primary is the member the panel talks to for administration and console data: the head of a
// single source, or for a cluster the first member that has a routable instance (the head first),
// since any member serves any request and the head may be down.
func (m *Manager) primary(ctx context.Context, os store.OrgStore, d *document) (Client, error) {
	if d.Cluster == nil {
		return m.localClient(ctx, os, d.ServiceID, d.SourceEnvironmentID, d.Admin)
	}
	var first error
	for _, id := range clusterOrder(d) {
		c, err := m.memberClient(ctx, os, d, id)
		if err == nil {
			return c, nil
		}
		if first == nil {
			first = err
		}
	}
	if first == nil {
		first = unavailable()
	}
	return nil, first
}

// verifiedPrimary is primary that also answers: the first member whose administrator login works.
func (m *Manager) verifiedPrimary(ctx context.Context, os store.OrgStore, d *document) (Client, error) {
	if d.Cluster == nil {
		c, err := m.primary(ctx, os, d)
		if err == nil {
			err = c.Verify(ctx)
		}
		return c, err
	}
	var first error
	for _, id := range clusterOrder(d) {
		c, err := m.memberClient(ctx, os, d, id)
		if err == nil {
			err = c.Verify(ctx)
		}
		if err == nil {
			return c, nil
		}
		if first == nil {
			first = err
		}
	}
	if first == nil {
		first = unavailable()
	}
	return nil, first
}

// clusterOrder lists a cluster's members that are in the configuration, the head first.
func clusterOrder(d *document) []string {
	out := []string{}
	if m := d.Cluster.member(d.ServiceID); m != nil && m.Joined && m.Status != memberLeaving {
		out = append(out, d.ServiceID)
	}
	for _, m := range d.Cluster.Members {
		if m.ServiceID != d.ServiceID && m.Joined && m.Status != memberLeaving {
			out = append(out, m.ServiceID)
		}
	}
	if len(out) == 0 {
		// Forming: the first member is the only one that exists as a cluster.
		for _, m := range d.Cluster.Members {
			out = append(out, m.ServiceID)
		}
	}
	return out
}
func (m *Manager) localClient(ctx context.Context, os store.OrgStore, service, env string, secret sealed) (Client, error) {
	cred, err := m.open(ctx, os.OrgID(), secret)
	if err != nil {
		return nil, err
	}
	return m.localClientAs(ctx, os, service, env, cred)
}

// localClientAs reaches a storage service on its node with the given credential: the
// administrator's for management, a binding's key to check what that key may do.
func (m *Manager) localClientAs(ctx context.Context, os store.OrgStore, service, env string, cred credential) (Client, error) {
	s, err := os.Service(ctx, service)
	if err != nil {
		return nil, err
	}
	e, err := os.Environment(ctx, env)
	if err != nil {
		return nil, err
	}
	if e.ProjectID != s.ProjectID || e.Status.RemovesData() {
		return nil, core.ErrNotFound
	}
	insts, err := os.ServiceInstances(ctx, service, env)
	if err != nil {
		return nil, err
	}
	for _, i := range insts {
		if i.State != core.InstanceHealthy || i.Weight <= 0 || i.BackendAddr == "" {
			continue
		}
		n, err := m.Store.System().Node(ctx, i.NodeID)
		if err != nil || n.Status != core.NodeOnline {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().String() != n.BackendIP {
			continue
		}
		endpoint := "http://" + ap.String()
		tr := m.pooledLocalTransport(ap.String())
		return m.newClient(ctx, Connection{endpoint, Region, cred.AccessKey, cred.SecretKey, tr})
	}
	return nil, unavailable()
}

func (m *Manager) pooledLocalTransport(address string) *http.Transport {
	m.clientMu.RLock()
	tr := m.transports[address]
	m.clientMu.RUnlock()
	if tr != nil {
		return tr
	}
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	if tr = m.transports[address]; tr != nil {
		return tr
	}
	if m.transports == nil {
		m.transports = make(map[string]*http.Transport)
	}
	if len(m.transports) >= maxPooledTrans {
		for k, old := range m.transports {
			old.CloseIdleConnections()
			delete(m.transports, k)
		}
	}
	tr = fixedTransport(address)
	m.transports[address] = tr
	return tr
}

func (m *Manager) pooledExternalTransport() *http.Transport {
	m.clientMu.RLock()
	tr := m.extTr
	m.clientMu.RUnlock()
	if tr != nil {
		return tr
	}
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	if m.extTr == nil {
		m.extTr = newExternalTransport()
	}
	return m.extTr
}

func (m *Manager) externalConnection(endpoint, region string, c credential) (Connection, error) {
	conn, err := validateExternalEndpoint(endpoint, region, c)
	if err != nil {
		return Connection{}, err
	}
	conn.Transport = m.pooledExternalTransport()
	return conn, nil
}

func clientCacheKey(c Connection) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(c.Endpoint))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(c.Region))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(c.AccessKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(c.SecretKey))
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func (m *Manager) newClient(ctx context.Context, c Connection) (Client, error) {
	if m.Client != nil {
		return m.Client(ctx, c)
	}
	if c.Region == "" {
		c.Region = Region
	}
	key := clientCacheKey(c)
	m.clientMu.RLock()
	cached := m.s3Pool[key]
	m.clientMu.RUnlock()
	if cached != nil {
		return cached, nil
	}
	created, err := newS3Client(c)
	if err != nil {
		return nil, err
	}
	sc, ok := created.(*s3Client)
	if !ok {
		return created, nil
	}
	m.clientMu.Lock()
	if m.s3Pool == nil {
		m.s3Pool = make(map[[32]byte]*s3Client)
	}
	if len(m.s3Pool) >= maxPooledS3 {
		clear(m.s3Pool)
	}
	m.s3Pool[key] = sc
	m.clientMu.Unlock()
	return sc, nil
}

func fixedTransport(address string) *http.Transport {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != address {
			return nil, errors.New("unexpected storage backend")
		}
		return d.DialContext(ctx, network, address)
	}, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 60 * time.Second, MaxIdleConns: 64, MaxIdleConnsPerHost: 32}
}

func publicAddress(ip netip.Addr) bool {
	return outbound.PublicGuard{}.Allowed(ip, 443)
}

func validateExternalEndpoint(endpoint, region string, c credential) (Connection, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return Connection{}, invalid("endpoint", "Use an HTTPS S3 endpoint without a path, query or credentials.")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !publicAddress(ip) {
		return Connection{}, invalid("endpoint", "External storage must use a public address.")
	}
	if region == "" {
		region = Region
	}
	return Connection{Endpoint: strings.TrimRight(endpoint, "/"), Region: region, AccessKey: c.AccessKey, SecretKey: c.SecretKey}, nil
}

func newExternalTransport() *http.Transport {
	dial := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: time.Minute, IdleConnTimeout: 60 * time.Second, MaxIdleConns: 64, MaxIdleConnsPerHost: 16}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, errors.New("no storage addresses")
		}
		for _, ip := range ips {
			if !publicAddress(ip) {
				return nil, errors.New("private storage destination refused")
			}
		}
		var last error
		for _, ip := range ips {
			c, err := dial.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return c, nil
			}
			last = err
		}
		return nil, last
	}
	return tr
}

func externalConnection(endpoint, region string, c credential) (Connection, error) {
	conn, err := validateExternalEndpoint(endpoint, region, c)
	if err != nil {
		return Connection{}, err
	}
	conn.Transport = newExternalTransport()
	return conn, nil
}

type s3Client struct {
	s3       *minio.Client
	conn     Connection
	http     *http.Client
	tokenMu  sync.Mutex
	token    string
	tokenExp time.Time
	// noMultiDelete is set once the server refuses multi-object deletes.
	noMultiDelete atomic.Bool
}

func newS3Client(c Connection) (Client, error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Host == "" {
		return nil, invalid("endpoint", "Invalid storage endpoint.")
	}
	if c.Region == "" {
		c.Region = Region
	}
	s, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(c.AccessKey, c.SecretKey, ""), Secure: u.Scheme == "https", Region: c.Region, BucketLookup: minio.BucketLookupPath, Transport: c.Transport})
	if err != nil {
		return nil, err
	}
	return &s3Client{s3: s, conn: c, http: &http.Client{Transport: c.Transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *s3Client) currentToken() string {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.token != "" && time.Now().Before(c.tokenExp) {
		return c.token
	}
	return ""
}

func (c *s3Client) clearToken(prev string) {
	c.tokenMu.Lock()
	if c.token == prev {
		c.token = ""
		c.tokenExp = time.Time{}
	}
	c.tokenMu.Unlock()
}

func (c *s3Client) admin(ctx context.Context, method, path string, in, out any) error {
	return c.adminWithToken(ctx, method, path, in, out, path != "/api/v1/auth/login")
}

func (c *s3Client) adminWithToken(ctx context.Context, method, path string, in, out any, useAuth bool) error {
	var b []byte
	var err error
	if in != nil {
		b, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	send := func(tok string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, c.conn.Endpoint+path, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return c.http.Do(req)
	}
	tok := ""
	if useAuth {
		tok = c.currentToken()
	}
	resp, err := send(tok)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized && useAuth && tok != "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		c.clearToken(tok)
		if err := c.login(ctx); err != nil {
			return err
		}
		resp, err = send(c.currentToken())
		if err != nil {
			return err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// VaultS3 answers {"error": "..."}. The text only classifies the failure (see clusterError);
		// Error() stays free of it so a message can never reach a log through a wrapped error.
		var body struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body)
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &adminError{status: resp.StatusCode, message: body.Error}
	}
	if out == nil {
		_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return err
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

type adminError struct {
	status  int
	message string
}

func (e *adminError) Error() string {
	return fmt.Sprintf("storage administration returned HTTP %d", e.status)
}
func (c *s3Client) login(ctx context.Context) error {
	if c.currentToken() != "" {
		return nil
	}
	return c.authenticate(ctx)
}

// authenticate always asks the server for a new token.
func (c *s3Client) authenticate(ctx context.Context) error {
	var res struct {
		Token string `json:"token"`
	}
	if err := c.adminWithToken(ctx, "POST", "/api/v1/auth/login", map[string]string{"accessKey": c.conn.AccessKey, "secretKey": c.conn.SecretKey}, &res, false); err != nil {
		return err
	}
	if res.Token == "" {
		return errors.New("storage authentication returned no token")
	}
	c.tokenMu.Lock()
	c.token = res.Token
	c.tokenExp = time.Now().Add(vaultTokenTTL)
	c.tokenMu.Unlock()
	return nil
}

// Verify proves the storage answers now, so it must not trust a cached token.
func (c *s3Client) Verify(ctx context.Context) error { return c.authenticate(ctx) }
func (c *s3Client) Buckets(ctx context.Context) ([]string, error) {
	bs, err := c.s3.ListBuckets(ctx)
	out := []string{}
	for _, b := range bs {
		out = append(out, b.Name)
	}
	return out, err
}
func (c *s3Client) CreateBucket(ctx context.Context, b string) error {
	exists, err := c.s3.BucketExists(ctx, b)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	return c.s3.MakeBucket(ctx, b, minio.MakeBucketOptions{Region: c.conn.Region})
}
func (c *s3Client) DeleteBucket(ctx context.Context, b string) error {
	return c.s3.RemoveBucket(ctx, b)
}
func (c *s3Client) Settings(ctx context.Context, b string, s BucketSettings) error {
	if err := c.login(ctx); err != nil {
		return err
	}
	rules := []map[string]any{}
	for _, r := range s.CORS {
		rules = append(rules, map[string]any{"allowed_origins": r.AllowedOrigins, "allowed_methods": r.AllowedMethods, "allowed_headers": r.AllowedHeaders, "expose_headers": r.ExposeHeaders, "max_age_secs": r.MaxAgeSeconds})
	}
	if err := c.admin(ctx, "PUT", "/api/v1/buckets/"+url.PathEscape(b)+"/cors", map[string]any{"rules": rules}, nil); err != nil {
		return err
	}
	policy := ""
	if s.Public {
		p := map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Principal": "*", "Action": []string{"s3:GetObject"}, "Resource": []string{"arn:aws:s3:::" + b + "/*"}}}}
		raw, _ := json.Marshal(p)
		policy = string(raw)
		if _, err := c.publicAccessBlock(ctx, http.MethodDelete, b); err != nil {
			return err
		}
	}
	return c.s3.SetBucketPolicy(ctx, b, policy)
}

func (c *s3Client) ReadSettings(ctx context.Context, b string) (BucketSettings, error) {
	s := BucketSettings{CORS: []CORSRule{}}
	cfg, err := c.s3.GetBucketCors(ctx, b)
	if err != nil && minio.ToErrorResponse(err).Code != "NoSuchCORSConfiguration" {
		return s, err
	}
	if cfg != nil {
		for _, r := range cfg.CORSRules {
			s.CORS = append(s.CORS, CORSRule{AllowedOrigins: r.AllowedOrigin, AllowedMethods: r.AllowedMethod, AllowedHeaders: r.AllowedHeader, ExposeHeaders: r.ExposeHeader, MaxAgeSeconds: r.MaxAgeSeconds})
		}
	}
	p, err := c.s3.GetBucketPolicy(ctx, b)
	if err != nil && minio.ToErrorResponse(err).Code != "NoSuchBucketPolicy" {
		return s, err
	}
	if p == "" {
		return s, nil
	}
	var policy struct {
		Statement []struct {
			Effect    string
			Principal any
			Action    any
		}
	}
	if err = json.Unmarshal([]byte(p), &policy); err != nil {
		return s, err
	}
	contains := func(v any, target string) bool {
		if text, ok := v.(string); ok {
			return text == target || text == "s3:*" || text == "*"
		}
		if values, ok := v.([]any); ok {
			for _, x := range values {
				if x == target || x == "s3:*" || x == "*" {
					return true
				}
			}
		}
		return false
	}
	for _, st := range policy.Statement {
		principal := st.Principal
		if v, ok := principal.(map[string]any); ok {
			principal = v["AWS"]
		}
		if st.Effect == "Allow" && contains(principal, "*") && contains(st.Action, "s3:GetObject") {
			s.Public = true
		}
	}
	if s.Public {
		blocked, err := c.publicAccessBlock(ctx, http.MethodGet, b)
		if err != nil {
			return s, err
		}
		if blocked {
			s.Public = false
		}
	}
	return s, nil
}

// minio-go has no public access block helper. Sign this standard S3 control operation with
// its signer; all data calls still use the SDK and the verified backend transport.
func (c *s3Client) publicAccessBlock(ctx context.Context, method, bucket string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.conn.Endpoint+"/"+url.PathEscape(bucket)+"?publicAccessBlock=", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("X-Amz-Content-Sha256", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	req = signer.SignV4(*req, c.conn.AccessKey, c.conn.SecretKey, "", c.conn.Region)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, &adminError{status: resp.StatusCode}
	}
	if method != http.MethodGet {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, nil
	}
	var block struct {
		BlockPublicPolicy     bool
		RestrictPublicBuckets bool
	}
	if err = xml.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&block); err != nil {
		return false, err
	}
	return block.BlockPublicPolicy || block.RestrictPublicBuckets, nil
}
func (c *s3Client) List(ctx context.Context, b, prefix, cursor string, limit int, recursive bool) (*ObjectPage, error) {
	after := ""
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, invalid("cursor", "Invalid object cursor.")
		}
		after = string(raw)
	}
	if limit < 1 || limit > 1000 {
		limit = 100
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := &ObjectPage{Items: []Object{}, Prefixes: []string{}}
	count := 0
	// Request limit+1 keys so checking whether a next page exists fits in 1 S3 round-trip.
	maxKeys := min(limit+1, 1000)
	for x := range c.s3.ListObjects(ctx, b, minio.ListObjectsOptions{Prefix: prefix, StartAfter: after, Recursive: recursive, MaxKeys: maxKeys}) {
		if x.Err != nil {
			return nil, x.Err
		}
		// S3's empty-object directory marker is not a child of itself.
		if !recursive && x.Key == prefix && strings.HasSuffix(x.Key, "/") && x.Size == 0 {
			continue
		}
		if count == limit {
			out.Next = base64.RawURLEncoding.EncodeToString([]byte(after))
			return out, nil
		}
		if !recursive && strings.HasSuffix(x.Key, "/") && x.Size == 0 {
			out.Prefixes = append(out.Prefixes, x.Key)
		} else {
			out.Items = append(out.Items, objectInfo(x))
		}
		after = x.Key
		count++
	}
	return out, nil
}
func objectInfo(x minio.ObjectInfo) Object {
	metadata := map[string]string{}
	for k, v := range x.UserMetadata {
		metadata[strings.ToLower(k)] = v
	}
	return Object{Key: x.Key, Size: x.Size, ETag: strings.Trim(x.ETag, "\""), LastModified: x.LastModified, ContentType: x.ContentType, Metadata: metadata, CacheControl: x.Metadata.Get("Cache-Control"), ContentDisposition: x.Metadata.Get("Content-Disposition"), ContentEncoding: x.Metadata.Get("Content-Encoding")}
}
func (c *s3Client) Stat(ctx context.Context, b, k string) (Object, error) {
	x, err := c.s3.StatObject(ctx, b, k, minio.StatObjectOptions{})
	return objectInfo(x), err
}
func (c *s3Client) Read(ctx context.Context, b, k string) (io.ReadCloser, error) {
	return c.s3.GetObject(ctx, b, k, minio.GetObjectOptions{})
}
func (c *s3Client) Write(ctx context.Context, b string, o Object, r io.Reader) error {
	_, err := c.s3.PutObject(ctx, b, o.Key, r, o.Size, minio.PutObjectOptions{ContentType: o.ContentType, UserMetadata: o.Metadata, CacheControl: o.CacheControl, ContentDisposition: o.ContentDisposition, ContentEncoding: o.ContentEncoding})
	return err
}
func (c *s3Client) Delete(ctx context.Context, b, k string) error {
	return c.s3.RemoveObject(ctx, b, k, minio.RemoveObjectOptions{})
}

// DeleteBatch deletes keys with one multi-object request. Keys the server did not confirm, and
// all keys on a server without that API, are deleted one by one.
func (c *s3Client) DeleteBatch(ctx context.Context, b string, keys []string) error {
	pending := keys
	var errs []error
	if !c.noMultiDelete.Load() {
		objects := make(chan minio.ObjectInfo, len(keys))
		for _, k := range keys {
			objects <- minio.ObjectInfo{Key: k}
		}
		close(objects)
		settled := make(map[string]bool, len(keys))
		var failed error
		for r := range c.s3.RemoveObjectsWithResult(ctx, b, objects, minio.RemoveObjectsOptions{}) {
			var resp minio.ErrorResponse
			switch {
			case r.Err == nil:
				settled[r.ObjectName] = true
			case r.ObjectName == "":
				// an unreadable answer: nothing is confirmed
			case !errors.As(r.Err, &resp):
				failed = r.Err // the request never got an answer
			case resp.StatusCode == 0 && resp.Code != "NotImplemented" && resp.Code != "MethodNotAllowed":
				// an error for this key alone, inside an accepted request
				settled[r.ObjectName] = true
				if resp.Code != "NoSuchKey" && resp.Code != "NoSuchObject" {
					errs = append(errs, fmt.Errorf("delete %q: %w", r.ObjectName, r.Err))
				}
			case resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented:
				c.noMultiDelete.Store(true)
			case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode >= 500:
				failed = r.Err
			}
		}
		if failed != nil {
			return failed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		pending = nil
		for _, k := range keys {
			if !settled[k] {
				pending = append(pending, k)
			}
		}
	}
	for _, k := range pending {
		if err := c.Delete(ctx, b, k); err != nil {
			errs = append(errs, fmt.Errorf("delete %q: %w", k, err))
			var resp minio.ErrorResponse
			if ctx.Err() != nil || !errors.As(err, &resp) {
				break // no answer from the server: the other keys would fail the same way
			}
		}
	}
	return errors.Join(errs...)
}
func (c *s3Client) Presign(ctx context.Context, endpoint, b string, in PresignInput) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return "", invalid("endpoint", "No public endpoint is configured.")
	}
	signer, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(c.conn.AccessKey, c.conn.SecretKey, ""), Secure: u.Scheme == "https", Region: c.conn.Region, BucketLookup: minio.BucketLookupPath})
	if err != nil {
		return "", err
	}
	duration := time.Duration(in.ExpiresSeconds) * time.Second
	var signed *url.URL
	if in.Method == "PUT" {
		signed, err = signer.PresignedPutObject(ctx, b, in.Key, duration)
	} else {
		signed, err = signer.PresignedGetObject(ctx, b, in.Key, duration, nil)
	}
	if err != nil {
		return "", err
	}
	return signed.String(), nil
}

// Exact bucket/object ARNs and enumerated actions deliberately exclude bucket policies,
// identities, CORS and other administration, including for write-capable applications.
func accessPolicy(bucket, permission string) string {
	actions := []string{"s3:GetObject"}
	if permission == "write" {
		actions = append(actions, "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts")
	}
	p := map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": []string{"s3:ListBucket", "s3:GetBucketLocation"}, "Resource": []string{"arn:aws:s3:::" + bucket}}, map[string]any{"Effect": "Allow", "Action": actions, "Resource": []string{"arn:aws:s3:::" + bucket + "/*"}}}}
	raw, _ := json.Marshal(p)
	return string(raw)
}
func (c *s3Client) Grant(ctx context.Context, user, policy, bucket, permission string) (credential, error) {
	if err := c.login(ctx); err != nil {
		return credential{}, err
	}
	if err := c.admin(ctx, "POST", "/api/v1/iam/users", map[string]string{"name": user}, nil); err != nil {
		return credential{}, err
	}
	cleanup := func() { _ = c.Revoke(context.WithoutCancel(ctx), user, policy, "") }
	if err := c.admin(ctx, "POST", "/api/v1/iam/policies", map[string]string{"name": policy, "document": accessPolicy(bucket, permission)}, nil); err != nil {
		cleanup()
		return credential{}, err
	}
	if err := c.admin(ctx, "POST", "/api/v1/iam/users/"+url.PathEscape(user)+"/policies", map[string]string{"policyName": policy}, nil); err != nil {
		cleanup()
		return credential{}, err
	}
	var key struct {
		AccessKey string `json:"accessKey"`
		SecretKey string `json:"secretKey"`
		Access    string `json:"access"`
	}
	if err := c.admin(ctx, "POST", "/api/v1/keys", map[string]any{"userId": user, "userPoliciesOnly": true}, &key); err != nil {
		cleanup()
		return credential{}, err
	}
	if key.Access != "user" || key.AccessKey == "" || key.SecretKey == "" {
		_ = c.Revoke(context.WithoutCancel(ctx), user, policy, key.AccessKey)
		return credential{}, errors.New("storage did not issue a policy-scoped key")
	}
	return credential{key.AccessKey, key.SecretKey}, nil
}
func (c *s3Client) Revoke(ctx context.Context, user, policy, key string) error {
	if err := c.login(ctx); err != nil {
		return err
	}
	paths := []string{}
	if key != "" {
		paths = append(paths, "/api/v1/keys/"+url.PathEscape(key))
	}
	if user != "" {
		paths = append(paths, "/api/v1/iam/users/"+url.PathEscape(user))
	}
	if policy != "" {
		paths = append(paths, "/api/v1/iam/policies/"+url.PathEscape(policy))
	}
	for _, p := range paths {
		err := c.admin(ctx, "DELETE", p, nil, nil)
		var ae *adminError
		if errors.As(err, &ae) && ae.status == 404 {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}
