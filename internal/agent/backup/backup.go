// Package backup dumps a database container to S3-compatible storage (RunBackup). The dump
// tool runs inside the database container through the Docker exec API with an argv slice;
// credentials go in through the exec environment (or, for mongodump, a 0600 config file copied
// into the container and removed afterwards), never argv. stdout is gzip-compressed and
// streamed to the bucket as a multipart upload, so a dump is never held in memory or on disk.
//
// libSQL is the exception: its image has no dump tool, but sqld serves a consistent SQL dump at
// GET /dump. The agent fetches it over the container's backend port binding (the address it
// finds on the managed container itself, never one from the panel) with a short-lived
// read-only token, and streams it the same way.
package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/klauspost/compress/gzip"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
)

// LabelInstance marks containers the agent manages; backups only run in those.
const LabelInstance = "berth.instance"

// MaxDuration bounds one backup.
const MaxDuration = 6 * time.Hour

// partSize is the multipart chunk; memory use is about one part.
const partSize = 16 << 20

var (
	identRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	keyRe   = regexp.MustCompile(`^[A-Za-z0-9!_.*'()/:+-]+$`) // length checked separately
)

// execDocker is the subset of the container engine client Runner uses for database
// exec/inspect calls; *client.Client satisfies it.
type execDocker interface {
	Close() error
	ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error)
	ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error)
	ExecStart(context.Context, string, client.ExecStartOptions) (client.ExecStartResult, error)
}

// Runner runs backups, restores, and volume snapshots against the local container engine.
type Runner struct {
	cli     execDocker
	Volumes *volcopy.Runner
	// Dial limits the S3 endpoints the host connects to (the endpoint is tenant input). The
	// zero value allows public addresses only.
	Dial netguard.Policy
}

// New connects lazily to the selected container engine (zero value: Docker from the environment).
func New(ec engine.Config) (*Runner, error) {
	cli, err := ec.NewClient()
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Runner{cli: cli, Volumes: &volcopy.Runner{Docker: cli}}, nil
}

// NewWithClient uses an existing Docker client.
func NewWithClient(cli *client.Client) *Runner {
	var vr *volcopy.Runner
	if cli != nil {
		vr = &volcopy.Runner{Docker: cli}
	}
	return &Runner{cli: cli, Volumes: vr}
}

// Close releases the Docker client.
func (r *Runner) Close() error { return r.cli.Close() }

// plan is what runs in the container.
type plan struct {
	argv []string
	env  map[string]string // exec environment (secrets)
	// file, when set, is copied to path before the dump and removed after.
	file    []byte
	path    string
	secrets []string
	// httpDump: GET /dump from the container's HTTP port with token as the bearer (libSQL).
	httpDump bool
	token    string
}

// libsqlPort is sqld's HTTP port (databases.Kind.Port for libsql).
const libsqlPort = 8080

// Plan builds the dump command for a kind. dbEnv is RunBackup.db_env.
func Plan(kind string, dbEnv map[string]string) (*plan, error) {
	p := &plan{env: map[string]string{}}
	for _, v := range dbEnv {
		if v != "" {
			p.secrets = append(p.secrets, v)
		}
	}
	switch kind {
	case "postgres":
		for _, k := range []string{"PGUSER", "PGPASSWORD", "PGDATABASE"} {
			if v := dbEnv[k]; v != "" {
				p.env[k] = v
			}
		}
		p.argv = []string{"pg_dump", "--no-password", "--clean", "--if-exists"}
	case "mysql":
		user, db := dbEnv["BERTH_DB_USER"], dbEnv["BERTH_DB_NAME"]
		if user == "" {
			user = "root"
		}
		if !identRe.MatchString(user) || !identRe.MatchString(db) {
			return nil, errors.New("mysql backup: invalid user or database name")
		}
		p.env["MYSQL_PWD"] = dbEnv["MYSQL_PWD"]
		p.argv = []string{"mysqldump", "--single-transaction", "--routines", "--triggers", "--no-tablespaces",
			"--user=" + user, "--databases", "--", db}
	case "redis":
		if v := dbEnv["REDISCLI_AUTH"]; v != "" {
			p.env["REDISCLI_AUTH"] = v
		}
		p.argv = []string{"redis-cli", "--no-auth-warning", "--rdb", "-"}
	case "mongodb":
		user := dbEnv["BERTH_DB_USER"]
		if user == "" {
			user = "root"
		}
		if !identRe.MatchString(user) {
			return nil, errors.New("mongodb backup: invalid user name")
		}
		suffix := make([]byte, 8)
		_, _ = rand.Read(suffix)
		p.path = "/tmp/berth-backup-" + hex.EncodeToString(suffix) + ".yaml"
		// YAML double-quoted scalar; passwords are generated alphanumerics but escape anyway.
		pw := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(dbEnv["BERTH_DB_PASSWORD"])
		p.file = []byte("password: \"" + pw + "\"\n")
		// A replica set member is dumped where it runs (the panel picks a secondary).
		p.argv = []string{"mongodump", "--archive", "--quiet", "--readPreference=secondaryPreferred", "--authenticationDatabase=admin", "--username=" + user, "--config=" + p.path}
	case "libsql":
		p.token = dbEnv["BERTH_DB_TOKEN"]
		if p.token == "" || strings.ContainsAny(p.token, " \r\n") {
			return nil, errors.New("libsql backup: missing or invalid token")
		}
		p.httpDump = true
	default:
		return nil, fmt.Errorf("unsupported database kind %q", kind)
	}
	return p, nil
}

// ValidateKey checks an object key from the panel.
func ValidateKey(key string) error {
	if len(key) > 1024 || !keyRe.MatchString(key) || strings.HasPrefix(key, "/") || strings.Contains(key, "..") || strings.Contains(key, "//") {
		return errors.New("invalid object key")
	}
	return nil
}

// NewS3 builds a client for a target. Plain http endpoints are accepted (the panel decides
// whether to allow them). Every connection, redirects included, is checked against pol.
func NewS3(t *agentpb.S3Target, pol netguard.Policy) (*minio.Client, error) {
	u, err := url.Parse(t.GetEndpoint())
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" && u.Path != "/" {
		return nil, errors.New("invalid S3 endpoint (want https://host[:port])")
	}
	if t.GetBucket() == "" {
		return nil, errors.New("bucket required")
	}
	return minio.New(u.Host, &minio.Options{
		Creds:     credentials.NewStaticV4(t.GetAccessKey(), t.GetSecretKey(), ""),
		Secure:    u.Scheme == "https",
		Region:    t.GetRegion(),
		Transport: guardedTransport(pol),
	})
}

// guardedTransport checks every connection against pol (the endpoint's name may resolve to
// anything, and S3 redirects).
func guardedTransport(pol netguard.Policy) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // a proxy would bypass the address check
	tr.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, ControlContext: pol.Control}).DialContext
	return tr
}

// CheckEndpoint refuses an endpoint whose host resolves to an address pol does not allow,
// before any dump starts (minio retries refused dials until its deadline). The dialer checks
// again on connect, so a name that changes its answer later is still caught.
func CheckEndpoint(ctx context.Context, t *agentpb.S3Target, pol netguard.Policy) error {
	u, err := url.Parse(t.GetEndpoint())
	if err != nil || u.Hostname() == "" {
		return errors.New("invalid S3 endpoint (want https://host[:port])")
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil {
		return fmt.Errorf("resolve S3 endpoint host: %w", err)
	}
	for _, ip := range ips {
		if pol.Check(ip) != nil {
			return fmt.Errorf("backup target: %w", netguard.ErrNotAllowed)
		}
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

type limitedBuffer struct {
	b bytes.Buffer
	n int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		if len(p) > room {
			l.b.Write(p[:room])
		} else {
			l.b.Write(p)
		}
	}
	return len(p), nil
}

// Run performs one backup and returns the object key and the compressed size.
func (r *Runner) Run(ctx context.Context, req *agentpb.RunBackup) (*agentpb.BackupResult, error) {
	ctx, cancel := context.WithTimeout(ctx, MaxDuration)
	defer cancel()
	p, err := Plan(req.GetKind(), req.GetDbEnv())
	if err != nil {
		return nil, err
	}
	red := redact.New(append(p.secrets, req.GetTarget().GetSecretKey()))
	scrub := func(err error) error {
		if errors.Is(err, netguard.ErrNotAllowed) || strings.Contains(err.Error(), netguard.ErrNotAllowed.Error()) {
			// the dial error names the resolved address
			return fmt.Errorf("backup target: %w", netguard.ErrNotAllowed)
		}
		return errors.New(red.String(err.Error()))
	}
	if err := ValidateKey(req.GetObjectKey()); err != nil {
		return nil, err
	}
	ins, err := r.cli.ContainerInspect(ctx, req.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("database container: %w", err)
	}
	c := ins.Container
	if c.Config == nil || c.Config.Labels[LabelInstance] == "" {
		return nil, errors.New("the container is not managed by Berth")
	}
	if c.State == nil || !c.State.Running {
		return nil, errors.New("the database container is not running")
	}
	if err := CheckEndpoint(ctx, req.GetTarget(), r.Dial); err != nil {
		return nil, err
	}
	s3, err := NewS3(req.GetTarget(), r.Dial)
	if err != nil {
		return nil, err
	}

	var dumpURL string
	if p.httpDump {
		addr, ok := httpAddr(c)
		if !ok {
			return nil, errors.New("the database container has no backend port binding")
		}
		dumpURL = "http://" + addr + "/dump"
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

	pr, pw := io.Pipe()
	upload := make(chan error, 1)
	contentType := "application/gzip"
	if len(encKey) > 0 {
		contentType = "application/octet-stream"
	}
	go func() {
		_, err := s3.PutObject(ctx, req.GetTarget().GetBucket(), req.GetObjectKey(), pr, -1, minio.PutObjectOptions{
			ContentType: contentType, PartSize: partSize,
		})
		_ = pr.CloseWithError(err) // unblock the writer if the upload stops early
		upload <- err
	}()
	counter := &countingWriter{w: pw}
	var payloadDst io.Writer = counter
	var ew *backupcrypto.EncryptWriter
	if len(encKey) > 0 {
		ew, err = backupcrypto.NewEncryptWriter(counter, encKey, protoHeaderMeta(enc), backupcrypto.Scope{
			OrgID:     enc.GetOrgId(),
			ServiceID: enc.GetServiceId(),
			ObjectKey: req.GetObjectKey(),
		})
		if err != nil {
			_ = pw.CloseWithError(err)
			<-upload
			return nil, err
		}
		payloadDst = ew
	}
	sum := sha256.New()
	gz, err := gzip.NewWriterLevel(io.MultiWriter(payloadDst, sum), gzip.BestSpeed)
	if err != nil {
		_ = pw.CloseWithError(err)
		<-upload
		return nil, err
	}
	if p.httpDump {
		err = fetchDump(ctx, dumpURL, p.token, gz)
	} else {
		err = r.execDump(ctx, c.ID, p, gz)
	}
	if err == nil {
		err = gz.Close()
	}
	if err == nil && ew != nil {
		err = ew.Close()
	}
	if err != nil {
		// Closing the pipe with an error makes PutObject abort without completing an object.
		_ = pw.CloseWithError(err)
		<-upload
		_ = s3.RemoveObject(context.WithoutCancel(ctx), req.GetTarget().GetBucket(), req.GetObjectKey(), minio.RemoveObjectOptions{})
		return nil, scrub(err)
	}
	_ = pw.Close()
	if err := <-upload; err != nil {
		return nil, scrub(fmt.Errorf("upload to %s: %w", req.GetTarget().GetBucket(), err))
	}
	res := &agentpb.BackupResult{
		ObjectKey: req.GetObjectKey(),
		SizeBytes: counter.n,
		Sha256:    hex.EncodeToString(sum.Sum(nil)),
	}
	if len(encKey) > 0 {
		res.Encryption = backupcrypto.Algorithm
		res.KeyVersion = enc.GetKeyVersion()
	}
	return res, nil
}

func validateEncryptionProto(enc *agentpb.BackupEncryption) error {
	if len(enc.GetKey()) != backupcrypto.KeySize {
		return backupcrypto.ErrInvalidKey
	}
	if len(enc.GetOrgSalt()) != backupcrypto.SaltSize {
		return errors.New("invalid backup encryption salt")
	}
	if enc.GetKeyVersion() == 0 || enc.GetKeyVersion() > 0xffff {
		return errors.New("invalid backup encryption key version")
	}
	if enc.GetOrgId() == "" || enc.GetServiceId() == "" {
		return backupcrypto.ErrInvalidScope
	}
	p := backupcrypto.KDFParams{
		MemMiB:  uint16(enc.GetKdfMemMib()),
		Time:    uint8(enc.GetKdfTime()),
		Threads: uint8(enc.GetKdfThreads()),
	}
	return p.Validate()
}

func protoHeaderMeta(enc *agentpb.BackupEncryption) backupcrypto.HeaderMeta {
	return backupcrypto.HeaderMeta{
		KDF: backupcrypto.KDFParams{
			MemMiB:  uint16(enc.GetKdfMemMib()),
			Time:    uint8(enc.GetKdfTime()),
			Threads: uint8(enc.GetKdfThreads()),
		},
		KeyVersion: uint16(enc.GetKeyVersion()),
		OrgSalt:    enc.GetOrgSalt(),
	}
}

// execDump runs the plan's dump tool in the container and copies its stdout to w.
func (r *Runner) execDump(ctx context.Context, containerID string, p *plan, w io.Writer) error {
	if p.file != nil {
		if err := r.copyFile(ctx, containerID, p.path, p.file); err != nil {
			return fmt.Errorf("prepare dump credentials: %w", err)
		}
		defer r.removeFile(context.WithoutCancel(ctx), containerID, p.path)
	}
	env := make([]string, 0, len(p.env))
	for k, v := range p.env {
		env = append(env, k+"="+v)
	}
	ex, err := r.cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{Cmd: p.argv, Env: env, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return fmt.Errorf("start %s: %w", p.argv[0], err)
	}
	att, err := r.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return fmt.Errorf("attach %s: %w", p.argv[0], err)
	}
	defer att.Close()
	stderr := &limitedBuffer{n: 4096}
	_, copyErr := stdcopy.StdCopy(w, stderr, att.Reader)
	exit, inspErr := r.exitCode(ctx, ex.ID)
	switch {
	case copyErr != nil:
		return fmt.Errorf("read dump output: %w", copyErr)
	case inspErr != nil:
		return inspErr
	case exit != 0:
		msg := strings.TrimSpace(stderr.b.String())
		if msg == "" {
			msg = "no error output"
		}
		return fmt.Errorf("%s exited with code %d: %s", p.argv[0], exit, msg)
	}
	return nil
}

// httpAddr is the host address of the container's sqld port: the backend binding, which has
// a specific host IP (127.0.0.1 or the mesh IP). External-access bindings use the unspecified
// address and are skipped, so the dump never leaves the host.
func httpAddr(c container.InspectResponse) (string, bool) {
	if c.NetworkSettings == nil {
		return "", false
	}
	port, _ := network.PortFrom(libsqlPort, network.TCP)
	for _, b := range c.NetworkSettings.Ports[port] {
		if !b.HostIP.IsValid() || b.HostIP.IsUnspecified() {
			continue
		}
		hp, err := strconv.Atoi(b.HostPort)
		if err != nil || hp <= 0 || hp > 65535 {
			continue
		}
		return netip.AddrPortFrom(b.HostIP, uint16(hp)).String(), true
	}
	return "", false
}

// dumpTail is how the dump of a complete transaction ends; a stream cut short (server error
// mid-dump, connection reset) does not, and must not become a "successful" backup.
var dumpTail = []byte("COMMIT;\n")

// fetchDump streams GET url (sqld's /dump) into w.
func fetchDump(ctx context.Context, url, token string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	cl := &http.Client{
		// a local backend binding: no proxy, no redirects
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, ResponseHeaderTimeout: 5 * time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := cl.Do(req)
	if err != nil {
		return fmt.Errorf("dump request: %w", stripURL(err))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("dump request: HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	tail := &tailWriter{n: len(dumpTail)}
	if _, err := io.Copy(io.MultiWriter(w, tail), res.Body); err != nil {
		return fmt.Errorf("read dump: %w", stripURL(err))
	}
	if !bytes.Equal(tail.b, dumpTail) {
		return errors.New("the dump is incomplete (it does not end with COMMIT)")
	}
	return nil
}

// stripURL drops the request URL and the dialed address (a local address and port) from a
// client error.
func stripURL(err error) error {
	if oe, ok := errors.AsType[*net.OpError](err); ok {
		return fmt.Errorf("%s: %w", oe.Op, oe.Err)
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}

// tailWriter keeps the last n bytes written.
type tailWriter struct {
	b []byte
	n int
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.n {
		t.b = append(t.b[:0], t.b[len(t.b)-t.n:]...)
	}
	return len(p), nil
}

// exitCode waits briefly for the exec to be reported finished.
func (r *Runner) exitCode(ctx context.Context, execID string) (int, error) {
	for range 50 {
		res, err := r.cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			// The engine forgets its execs when it or the container restarts.
			return 0, errors.New("interrupted: the database or the container engine restarted during the backup")
		}
		if err != nil {
			return 0, fmt.Errorf("inspect dump: %w", err)
		}
		if !res.Running {
			return res.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return 0, errors.New("the dump did not finish")
}

func (r *Runner) copyFile(ctx context.Context, containerID, path string, body []byte) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	name := path[strings.LastIndex(path, "/")+1:]
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), ModTime: time.Now()}); err != nil {
		return err
	}
	if _, err := tw.Write(body); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	// Through exec, not the archive API: under gVisor a /tmp file copied in that way is not
	// visible inside the container (docker.ExecWriteTar).
	return docker.ExecWriteTar(ctx, r.cli, containerID, path[:strings.LastIndex(path, "/")], &buf)
}

func (r *Runner) removeFile(ctx context.Context, containerID, path string) {
	ex, err := r.cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{Cmd: []string{"rm", "-f", "--", path}})
	if err != nil {
		return
	}
	_, _ = r.cli.ExecStart(ctx, ex.ID, client.ExecStartOptions{})
}
