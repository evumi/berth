package backup

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/gzip"
	"github.com/minio/minio-go/v7"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/backupcrypto"
)

// RestorePlan describes how to apply a logical dump for a database engine.
type RestorePlan struct {
	Argv          []string
	Env           map[string]string
	File          []byte // 0600 temp file copied before exec and removed after (mongodb)
	Path          string
	Prefix        []byte // written before dump (postgres BEGIN;)
	Suffix        []byte // written only after full stream + decrypt + sha256 verified (postgres COMMIT;)
	KeepGzip      bool   // mongodb mongorestore --archive --gzip reads gzipped stream directly
	HTTPPipeline  bool   // libsql replays SQL via sqld's /v2/pipeline
	RedisVolume   bool   // redis/valkey writes dump.rdb into fresh volume before start
	Token         string
	Secrets       []string
}

// PlanRestore builds the argv-only restore plan for kind. Credentials travel only via env or
// 0600 temp config file, never argv.
func PlanRestore(req *agentpb.RunRestore) (*RestorePlan, error) {
	dbEnv := req.GetDbEnv()
	p := &RestorePlan{Env: map[string]string{}}
	for _, v := range dbEnv {
		if v != "" {
			p.Secrets = append(p.Secrets, v)
		}
	}
	switch req.GetKind() {
	case "postgres":
		db := dbEnv["PGDATABASE"]
		if !identRe.MatchString(db) {
			return nil, errors.New("postgres restore: invalid database name")
		}
		for _, k := range []string{"PGUSER", "PGPASSWORD", "PGDATABASE"} {
			if v := dbEnv[k]; v != "" {
				p.Env[k] = v
			}
		}
		p.Argv = []string{"psql", "--no-password", "--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--dbname=" + db}
		p.Prefix = []byte("BEGIN;\n")
		p.Suffix = []byte("\nCOMMIT;\n")
	case "mysql":
		user := dbEnv["BERTH_DB_USER"]
		if user == "" {
			user = "root"
		}
		if !identRe.MatchString(user) {
			return nil, errors.New("mysql restore: invalid user name")
		}
		p.Env["MYSQL_PWD"] = dbEnv["MYSQL_PWD"]
		p.Argv = []string{"mysql", "--user=" + user, "--default-character-set=utf8mb4"}
	case "mongodb":
		user := dbEnv["BERTH_DB_USER"]
		if user == "" {
			user = "root"
		}
		if !identRe.MatchString(user) {
			return nil, errors.New("mongodb restore: invalid user name")
		}
		var suffix [8]byte
		_, _ = rand.Read(suffix[:])
		p.Path = "/tmp/berth-restore-" + hex.EncodeToString(suffix[:]) + ".yaml"
		pw := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(dbEnv["BERTH_DB_PASSWORD"])
		p.File = []byte("password: \"" + pw + "\"\n")
		// The dump holds the source's logins; with --drop they would replace the new database's own,
		// and the password the panel generated for it would stop working.
		p.Argv = []string{"mongorestore", "--archive", "--gzip", "--drop", "--nsExclude=admin.system.*", "--authenticationDatabase=admin", "--username=" + user, "--config=" + p.Path}
		p.KeepGzip = true
	case "redis":
		p.RedisVolume = true
	case "libsql":
		p.Token = dbEnv["BERTH_DB_TOKEN"]
		if p.Token == "" || strings.ContainsAny(p.Token, " \r\n") {
			return nil, errors.New("libsql restore: missing or invalid token")
		}
		p.HTTPPipeline = true
	default:
		return nil, fmt.Errorf("unsupported database kind %q", req.GetKind())
	}
	return p, nil
}

// s3PayloadReader wraps an S3 GetObject stream with optional BERTHBK1 decryption, download
// byte counting, and SHA-256 hashing of the decrypted payload (the .gz / .tar.gz stream).
type s3PayloadReader struct {
	raw        io.ReadCloser
	r          io.Reader
	hash       hash.Hash
	expected   string
	downloaded int64
	verified   bool
}

func (s *s3PayloadReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.hash.Write(p[:n])
		s.downloaded += int64(n)
	}
	if errors.Is(err, io.EOF) {
		if err := s.verify(); err != nil {
			return n, err
		}
	}
	return n, err
}

func (s *s3PayloadReader) verify() error {
	if s.verified {
		return nil
	}
	if s.expected != "" {
		got := hex.EncodeToString(s.hash.Sum(nil))
		if !strings.EqualFold(got, s.expected) {
			return errors.New("backup checksum mismatch")
		}
	}
	s.verified = true
	return nil
}

// drainAndVerify drains any trailing bytes (which also verifies the DecryptReader's
// mandatory trailing authenticated 0-byte frame) and validates expected_sha256.
func (s *s3PayloadReader) drainAndVerify() error {
	n, err := io.Copy(io.Discard, s)
	if err != nil {
		return err
	}
	if n > 0 {
		return errors.New("unexpected trailing data after compressed backup")
	}
	return s.verify()
}

func (s *s3PayloadReader) sumHex() string { return hex.EncodeToString(s.hash.Sum(nil)) }

func (s *s3PayloadReader) Close() error { return s.raw.Close() }

// openS3Payload fetches objectKey from S3, validates/decrypts BERTHBK1 if encrypted, and
// returns a reader hashing the decrypted .gz stream.
func openS3Payload(ctx context.Context, s3 *minio.Client, bucket, objectKey, expectedSHA string, enc *agentpb.BackupEncryption) (*s3PayloadReader, error) {
	obj, err := s3.GetObject(ctx, bucket, objectKey, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("download from %s: %w", bucket, err)
	}
	if _, err := obj.Stat(); err != nil {
		_ = obj.Close()
		return nil, fmt.Errorf("download from %s: %w", bucket, err)
	}
	var reader io.Reader = obj
	if enc != nil && len(enc.GetKey()) > 0 {
		key := slices.Clone(enc.GetKey())
		defer clear(key)
		dr, err := backupcrypto.NewDecryptReader(obj, key, backupcrypto.Scope{
			OrgID:     enc.GetOrgId(),
			ServiceID: enc.GetServiceId(),
			ObjectKey: objectKey,
		})
		if err != nil {
			_ = obj.Close()
			return nil, fmt.Errorf("decrypt backup: %w", err)
		}
		reader = dr
	} else {
		isEnc, replay, err := backupcrypto.PeekEncrypted(obj)
		if err != nil {
			_ = obj.Close()
			return nil, fmt.Errorf("read backup header: %w", err)
		}
		if isEnc {
			_ = obj.Close()
			return nil, errors.New("backup is encrypted but no decryption key was provided")
		}
		reader = replay
	}
	return &s3PayloadReader{
		raw:      obj,
		r:        reader,
		hash:     sha256.New(),
		expected: expectedSHA,
	}, nil
}

// RunRestore restores a logical database backup directly from S3 into a new database
// container (or fresh Redis/Valkey volume) with zero panel disk staging.
func (r *Runner) RunRestore(ctx context.Context, req *agentpb.RunRestore) (*agentpb.RestoreResult, error) {
	ctx, cancel := context.WithTimeout(ctx, MaxDuration)
	defer cancel()
	p, err := PlanRestore(req)
	if err != nil {
		return nil, err
	}
	red := redact.New(append(p.Secrets, req.GetTarget().GetSecretKey()))
	scrub := func(err error) error {
		if errors.Is(err, netguard.ErrNotAllowed) || strings.Contains(err.Error(), netguard.ErrNotAllowed.Error()) {
			return fmt.Errorf("backup target: %w", netguard.ErrNotAllowed)
		}
		return errors.New(red.String(err.Error()))
	}
	if err := ValidateKey(req.GetObjectKey()); err != nil {
		return nil, err
	}
	if err := CheckEndpoint(ctx, req.GetTarget(), r.Dial); err != nil {
		return nil, err
	}
	s3, err := NewS3(req.GetTarget(), r.Dial)
	if err != nil {
		return nil, err
	}

	if p.RedisVolume {
		res, err := r.restoreRedisVolume(ctx, s3, req)
		if err != nil {
			return nil, scrub(err)
		}
		return res, nil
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

	payload, err := openS3Payload(ctx, s3, req.GetTarget().GetBucket(), req.GetObjectKey(), req.GetExpectedSha256(), req.GetEncryption())
	if err != nil {
		return nil, scrub(err)
	}
	defer payload.Close()

	if p.HTTPPipeline {
		addr, ok := httpAddr(c)
		if !ok {
			return nil, errors.New("the database container has no backend port binding")
		}
		applied, err := restoreLibSQL(ctx, "http://"+addr+"/v2/pipeline", p.Token, payload)
		if err != nil {
			return nil, scrub(err)
		}
		return &agentpb.RestoreResult{
			DownloadedBytes: payload.downloaded,
			AppliedBytes:    applied,
			Sha256:          payload.sumHex(),
		}, nil
	}

	applied, err := r.execRestore(ctx, c.ID, p, payload)
	if err != nil {
		return nil, scrub(err)
	}
	return &agentpb.RestoreResult{
		DownloadedBytes: payload.downloaded,
		AppliedBytes:    applied,
		Sha256:          payload.sumHex(),
	}, nil
}

// execRestore streams the decrypted (and decompressed unless KeepGzip) dump into the database
// container client's stdin, writing Suffix only after the entire stream + auth + sha256 verify.
func (r *Runner) execRestore(ctx context.Context, containerID string, p *RestorePlan, payload *s3PayloadReader) (int64, error) {
	if p.File != nil {
		if err := r.copyFile(ctx, containerID, p.Path, p.File); err != nil {
			return 0, fmt.Errorf("prepare restore credentials: %w", err)
		}
		defer r.removeFile(context.WithoutCancel(ctx), containerID, p.Path)
	}
	var src io.Reader = payload
	var gz *gzip.Reader
	if !p.KeepGzip {
		var err error
		gz, err = gzip.NewReader(payload)
		if err != nil {
			return 0, fmt.Errorf("decompress backup: %w", err)
		}
		defer gz.Close()
		src = gz
	}
	env := make([]string, 0, len(p.Env))
	for k, v := range p.Env {
		env = append(env, k+"="+v)
	}
	ex, err := r.cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		Cmd: p.Argv, Env: env, AttachStdin: true, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return 0, fmt.Errorf("start %s: %w", p.Argv[0], err)
	}
	att, err := r.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, fmt.Errorf("attach %s: %w", p.Argv[0], err)
	}
	defer att.Close()

	stdout := &limitedBuffer{n: 4096}
	stderr := &limitedBuffer{n: 4096}
	outDone := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(stdout, stderr, att.Reader)
		outDone <- err
	}()

	errStdin := errors.New("client closed stdin")
	copyToStdin := func(dst io.Writer, r io.Reader) error {
		buf := make([]byte, 32*1024)
		for {
			nr, rerr := r.Read(buf)
			if nr > 0 {
				if _, werr := dst.Write(buf[:nr]); werr != nil {
					return fmt.Errorf("%w: %v", errStdin, werr)
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					return nil
				}
				return fmt.Errorf("stream backup into %s: %w", p.Argv[0], rerr)
			}
		}
	}

	counter := &countingWriter{w: att.Conn}
	feedErr := func() error {
		if len(p.Prefix) > 0 {
			if _, err := counter.Write(p.Prefix); err != nil {
				return fmt.Errorf("%w: %v", errStdin, err)
			}
		}
		if err := copyToStdin(counter, src); err != nil {
			return err
		}
		if gz != nil {
			if err := gz.Close(); err != nil {
				return fmt.Errorf("verify gzip stream: %w", err)
			}
		}
		if err := payload.drainAndVerify(); err != nil {
			return err
		}
		if len(p.Suffix) > 0 {
			if _, err := counter.Write(p.Suffix); err != nil {
				return fmt.Errorf("%w: %v", errStdin, err)
			}
		}
		return nil
	}()
	applied := max(counter.n-int64(len(p.Prefix))-int64(len(p.Suffix)), 0)
	if feedErr != nil && !errors.Is(feedErr, errStdin) {
		// Close without Suffix so Postgres rolls back its open transaction cleanly.
		att.Close()
		<-outDone
		return applied, feedErr
	}
	_ = att.CloseWrite()
	copyErr := <-outDone
	exit, inspErr := r.exitCode(ctx, ex.ID)
	switch {
	case inspErr != nil:
		return applied, inspErr
	case exit != 0:
		msg := strings.TrimSpace(stderr.b.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.b.String())
		}
		if msg == "" {
			msg = "no error output"
		}
		return applied, fmt.Errorf("%s exited with code %d: %s", p.Argv[0], exit, msg)
	case feedErr != nil:
		return applied, fmt.Errorf("%s stopped reading the backup before its end", p.Argv[0])
	case copyErr != nil:
		return applied, fmt.Errorf("read %s output: %w", p.Argv[0], copyErr)
	}
	return applied, nil
}

// restoreRedisVolume downloads, decrypts, verifies, and gunzips a Redis/Valkey RDB dump into
// an ephemeral 0600 file on the agent, verifies the "REDIS" header, and extracts dump.rdb
// (plus Redis 7/Valkey 8 multi-part AOF manifest hardlinking dump.rdb so appendonly=yes
// boots directly from the restored RDB) into a fresh named volume via volcopy's helper.
func (r *Runner) restoreRedisVolume(ctx context.Context, s3 *minio.Client, req *agentpb.RunRestore) (*agentpb.RestoreResult, error) {
	if r.Volumes == nil {
		return nil, errors.New("volume restore is not available on this node")
	}
	if req.GetVolumeName() == "" {
		return nil, errors.New("redis restore requires volume_name")
	}
	payload, err := openS3Payload(ctx, s3, req.GetTarget().GetBucket(), req.GetObjectKey(), req.GetExpectedSha256(), req.GetEncryption())
	if err != nil {
		return nil, err
	}
	defer payload.Close()

	gz, err := gzip.NewReader(payload)
	if err != nil {
		return nil, fmt.Errorf("decompress redis backup: %w", err)
	}
	defer gz.Close()

	tmp, err := os.CreateTemp("", "berth-redis-restore-*.rdb")
	if err != nil {
		return nil, fmt.Errorf("prepare redis restore file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return nil, err
	}
	rdbSize, err := io.Copy(tmp, gz)
	if err != nil {
		return nil, fmt.Errorf("decompress redis backup: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("verify redis gzip: %w", err)
	}
	if err := payload.drainAndVerify(); err != nil {
		return nil, err
	}
	if rdbSize < 9 {
		return nil, errors.New("redis backup is not a valid RDB file")
	}
	var magic [5]byte
	if _, err := tmp.ReadAt(magic[:], 0); err != nil || string(magic[:]) != "REDIS" {
		return nil, errors.New("redis backup does not start with REDIS RDB magic")
	}
	if rdbSize, err = rdbLength(tmp, rdbSize); err != nil {
		return nil, fmt.Errorf("read redis backup: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	pr, pw := io.Pipe()
	tarErr := make(chan error, 1)
	go func() {
		err := writeRedisRestoreTar(pw, tmp, rdbSize)
		_ = pw.CloseWithError(err)
		tarErr <- err
	}()
	_, _, importErr := r.Volumes.ImportFromReader(ctx, req.GetVolumeName(), req.GetVolumeLabels(), pr)
	_ = pr.Close()
	tErr := <-tarErr
	if tErr != nil {
		return nil, tErr
	}
	if importErr != nil {
		return nil, importErr
	}
	return &agentpb.RestoreResult{
		DownloadedBytes: payload.downloaded,
		AppliedBytes:    rdbSize,
		Sha256:          payload.sumHex(),
	}, nil
}

// rdbMarkSize is the length of the end mark of a diskless replication stream.
const rdbMarkSize = 40

// rdbLength is the length of the RDB in f without the end mark. redis-cli --rdb cuts the mark
// off a file but not off its standard output, which is what a backup stores. Redis ignores it
// behind a dump.rdb, but reads it as a broken command behind the base file of an append-only
// database and refuses to start. The mark is 40 hex digits; an RDB ends with 0xff and 8 bytes
// of checksum, so it can not be taken for one.
func rdbLength(f io.ReaderAt, size int64) (int64, error) {
	const eof = 0xff
	end := size - rdbMarkSize
	if end < 9 {
		return size, nil
	}
	var tail [9 + rdbMarkSize]byte
	if _, err := f.ReadAt(tail[:], end-9); err != nil {
		return 0, err
	}
	if tail[0] != eof {
		return size, nil
	}
	for _, c := range tail[9:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return size, nil
		}
	}
	return end, nil
}

// writeRedisRestoreTar writes a canonical tar containing dump.rdb and the Redis 7+/Valkey 8+
// multi-part AOF manifest hardlinked to dump.rdb so databases running with appendonly=yes
// load the restored RDB dataset immediately on boot without duplicating bytes on disk.
func writeRedisRestoreTar(w io.Writer, rdb io.Reader, size int64) error {
	now := time.Now().UTC()
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now}); err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "dump.rdb", Typeflag: tar.TypeReg, Mode: 0o644, Size: size, ModTime: now}); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, rdb, size); err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "appendonlydir", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: now}); err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "appendonlydir/appendonly.aof.1.base.rdb", Typeflag: tar.TypeLink, Linkname: "dump.rdb", Mode: 0o644, ModTime: now}); err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "appendonlydir/appendonly.aof.1.incr.aof", Typeflag: tar.TypeReg, Mode: 0o644, Size: 0, ModTime: now}); err != nil {
		return err
	}
	manifest := []byte("file appendonly.aof.1.base.rdb seq 1 type b\nfile appendonly.aof.1.incr.aof seq 1 type i\n")
	if err := tw.WriteHeader(&tar.Header{Name: "appendonlydir/appendonly.aof.manifest", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifest)), ModTime: now}); err != nil {
		return err
	}
	if _, err := tw.Write(manifest); err != nil {
		return err
	}
	return tw.Close()
}

// maxLibSQLRestoreBytes bounds the dump replayed in one /v2/pipeline request. A backup has no
// such limit, so this is only a guard: whether a large dump fits is up to the memory of the
// database's container, which parses it.
const maxLibSQLRestoreBytes = 8 << 30

// writeLibSQLPipeline writes the pipeline request for the dump in payload to w and returns the
// SQL's size. The request is closed only after the dump decompressed and verified: sqld cannot
// parse an unfinished one, so nothing of a damaged dump runs, and the dump is never in memory.
func writeLibSQLPipeline(w io.Writer, payload *s3PayloadReader) (int64, error) {
	gz, err := gzip.NewReader(payload)
	if err != nil {
		return 0, fmt.Errorf("decompress libsql backup: %w", err)
	}
	defer gz.Close()
	if _, err := io.WriteString(w, `{"requests":[{"type":"sequence","sql":"`); err != nil {
		return 0, err
	}
	var size int64
	buf := make([]byte, 64<<10)
	held := 0 // the start of a character that the last read cut
	for {
		n, rerr := gz.Read(buf[held:])
		size += int64(n)
		if size > maxLibSQLRestoreBytes {
			return 0, errors.New("the libsql backup is larger than the 8 GiB a restore replays")
		}
		end := held + n
		cut := end
		if rerr == nil {
			for i := end - 1; i >= 0 && i >= end-utf8.UTFMax; i-- {
				if utf8.RuneStart(buf[i]) {
					if !utf8.FullRune(buf[i:end]) {
						cut = i
					}
					break
				}
			}
		}
		if cut > 0 {
			quoted, err := json.Marshal(string(buf[:cut]))
			if err != nil {
				return 0, err
			}
			if _, err := w.Write(quoted[1 : len(quoted)-1]); err != nil {
				return 0, err
			}
		}
		held = copy(buf, buf[cut:end])
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, fmt.Errorf("decompress libsql backup: %w", rerr)
		}
	}
	if err := gz.Close(); err != nil {
		return 0, fmt.Errorf("verify libsql gzip: %w", err)
	}
	if err := payload.drainAndVerify(); err != nil {
		return 0, err
	}
	_, err = io.WriteString(w, `"},{"type":"close"}]}`)
	return size, err
}

// restoreLibSQL replays a decompressed & verified SQL dump into sqld's /v2/pipeline endpoint.
func restoreLibSQL(ctx context.Context, endpoint, token string, payload *s3PayloadReader) (int64, error) {
	body, pw := io.Pipe()
	var (
		size int64
		werr error
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		size, werr = writeLibSQLPipeline(pw, payload)
		_ = pw.CloseWithError(werr)
	}()
	// Before returning: the writer reads payload, which the caller closes.
	stop := func() {
		_ = body.Close()
		<-done
	}
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, ResponseHeaderTimeout: 10 * time.Minute},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := cl.Do(req)
	if err != nil {
		stop()
		// A damaged dump ends the request; report it rather than the broken connection.
		if werr != nil && !errors.Is(werr, io.ErrClosedPipe) {
			return 0, werr
		}
		return 0, fmt.Errorf("libsql restore request: %w", stripURL(err))
	}
	defer res.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	stop()
	if werr != nil && !errors.Is(werr, io.ErrClosedPipe) {
		return 0, werr
	}
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("libsql restore: HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var parsed struct {
		Results []struct {
			Type  string `json:"type"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return 0, fmt.Errorf("libsql restore: invalid pipeline response: %w", err)
	}
	okCount := 0
	for _, r := range parsed.Results {
		switch r.Type {
		case "error":
			msg := "SQL execution failed"
			if r.Error != nil && r.Error.Message != "" {
				msg = r.Error.Message
			}
			return 0, fmt.Errorf("libsql restore: %s", msg)
		case "ok":
			okCount++
		}
	}
	if okCount == 0 {
		return 0, errors.New("libsql restore: pipeline returned no ok results")
	}
	return size, nil
}
