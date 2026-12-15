package pitr

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/backupcrypto"
)

// Exec is the part of the engine client a base backup needs (docker.ExecClient).
type Exec interface {
	ExecCreate(ctx context.Context, id string, opts client.ExecCreateOptions) (client.ExecCreateResult, error)
	ExecAttach(ctx context.Context, id string, opts client.ExecAttachOptions) (client.ExecAttachResult, error)
	ExecInspect(ctx context.Context, id string, opts client.ExecInspectOptions) (client.ExecInspectResult, error)
}

// BaseResult describes a finished base backup.
type BaseResult struct {
	Size          int64
	StartLSN      string
	EndLSN        string
	Timeline      uint32
	ServerVersion string
	WALSegmentMB  int
	Started       time.Time
	Finished      time.Time
}

// BaseMeta is the meta.json stored next to a base backup, so the archive can be understood
// without the panel's database.
type BaseMeta struct {
	StartLSN      string `json:"start_lsn"`
	EndLSN        string `json:"end_lsn,omitempty"`
	Timeline      uint32 `json:"timeline"`
	ServerVersion string `json:"server_version,omitempty"`
	WALSegmentMB  int    `json:"wal_segment_mb,omitempty"`
	Started       string `json:"started"`
	Finished      string `json:"finished"`
	SizeBytes     int64  `json:"size_bytes"`
	Object        string `json:"object"`
	Encryption    string `json:"encryption,omitempty"`
	KeyVersion    uint32 `json:"key_version,omitempty"`
}

// baseArgv is pg_basebackup as a fixed argv: a tar on stdout, the WAL it needs inside it (so
// the backup restores to a consistent state without the archive), an immediate checkpoint,
// and no password prompt (PGUSER and PGPASSWORD come in through the exec environment).
// --no-manifest: the manifest would only be verified by a tool the restore does not run.
func baseArgv() []string {
	return []string{"pg_basebackup", "-h", "127.0.0.1", "-p", "5432", "-D", "-", "-Ft", "-X", "fetch", "-c", "fast", "-w", "--no-manifest", "-v"}
}

var (
	startPointRe = regexp.MustCompile(`write-ahead log start point: ([0-9A-F]+/[0-9A-F]+) on timeline ([0-9]+)`)
	endPointRe   = regexp.MustCompile(`write-ahead log end point: ([0-9A-F]+/[0-9A-F]+)`)
)

// parseBaseStderr reads pg_basebackup -v's report of the WAL range.
func parseBaseStderr(s string) (start, end string, tli uint32) {
	if m := startPointRe.FindStringSubmatch(s); m != nil {
		start = m[1]
		n, _ := strconv.ParseUint(m[2], 10, 32)
		tli = uint32(n)
	}
	if m := endPointRe.FindStringSubmatch(s); m != nil {
		end = m[1]
	}
	return start, end, tli
}

var (
	labelStartRe = regexp.MustCompile(`(?m)^START WAL LOCATION: ([0-9A-F]+/[0-9A-F]+)`)
	labelTLIRe   = regexp.MustCompile(`(?m)^START TIMELINE: ([0-9]+)`)
)

// tarFacts reads what the backup says about itself as it streams past: backup_label (where
// the WAL range starts), PG_VERSION (the major version) and the size of a WAL segment file
// in pg_wal. It reads the whole stream so a writer into it never blocks.
type tarFacts struct {
	label        string
	version      string
	segmentBytes int64
}

func scanTar(r io.Reader) (tarFacts, error) {
	var f tarFacts
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return f, nil
		}
		if err != nil {
			// Keep draining so the sender is not blocked; the exec's exit status decides.
			_, _ = io.Copy(io.Discard, r)
			return f, err
		}
		name := strings.TrimPrefix(h.Name, "./")
		switch {
		case name == "backup_label" && h.Size < 4096:
			b, _ := io.ReadAll(tr)
			f.label = string(b)
		case name == "PG_VERSION" && h.Size < 64:
			b, _ := io.ReadAll(tr)
			f.version = strings.TrimSpace(string(b))
		case strings.HasPrefix(name, "pg_wal/") && h.Typeflag == tar.TypeReg && len(name) == len("pg_wal/")+24 && f.segmentBytes == 0:
			f.segmentBytes = h.Size
		}
	}
}

type tailBuf struct {
	b   bytes.Buffer
	max int
}

func (t *tailBuf) Write(p []byte) (int, error) {
	if room := t.max - t.b.Len(); room > 0 {
		t.b.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// BaseBackup runs pg_basebackup in the container and streams its tar, gzip-compressed, to
// objectKey, then writes metaKey.
func BaseBackup(ctx context.Context, cli Exec, containerID string, env map[string]string, objs Objects, objectKey, metaKey string, now func() time.Time) (*BaseResult, error) {
	return BaseBackupEncrypted(ctx, cli, containerID, env, objs, objectKey, metaKey, nil, now)
}

// BaseBackupEncrypted runs pg_basebackup and streams its tar, gzip-compressed and optionally
// BERTHBK1-encrypted, to objectKey, then writes metaKey.
func BaseBackupEncrypted(ctx context.Context, cli Exec, containerID string, env map[string]string, objs Objects, objectKey, metaKey string, enc *EncConfig, now func() time.Time) (*BaseResult, error) {
	if now == nil {
		now = time.Now
	}
	argv := baseArgv()
	var envList []string
	for _, k := range []string{"PGUSER", "PGPASSWORD"} {
		if v := env[k]; v != "" {
			envList = append(envList, k+"="+v)
		}
	}
	res := &BaseResult{Started: now().UTC()}
	ex, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{Cmd: argv, Env: envList, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return nil, fmt.Errorf("start pg_basebackup: %w", err)
	}
	att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, fmt.Errorf("attach pg_basebackup: %w", err)
	}
	defer att.Close()

	// stdout -> tar scanner (facts) and gzip (-> optional BERTHBK1) -> object upload
	upR, upW := io.Pipe()
	scanR, scanW := io.Pipe()
	upload := make(chan error, 1)
	go func() {
		_, err := putStream(ctx, objs, objectKey, upR)
		_ = upR.CloseWithError(err)
		upload <- err
	}()
	scanned := make(chan tarFacts, 1)
	scanErr := make(chan error, 1)
	go func() {
		f, err := scanTar(scanR)
		// A tar ends with zero padding the sender still writes: read it out.
		_, _ = io.Copy(io.Discard, scanR)
		_ = scanR.CloseWithError(err)
		scanned <- f
		scanErr <- err
	}()
	counter := &countWriter{w: upW}
	var payloadDst io.Writer = counter
	var ew *backupcrypto.EncryptWriter
	if enc != nil {
		ew, err = backupcrypto.NewEncryptWriter(counter, enc.Key, enc.Meta, backupcrypto.Scope{
			OrgID: enc.OrgID, ServiceID: enc.ServiceID, ObjectKey: objectKey,
		})
		if err != nil {
			_ = scanW.Close()
			<-scanned
			<-scanErr
			_ = upW.CloseWithError(err)
			<-upload
			return nil, err
		}
		payloadDst = ew
	}
	gz, err := gzip.NewWriterLevel(payloadDst, gzip.BestSpeed)
	if err != nil {
		_ = scanW.Close()
		<-scanned
		<-scanErr
		_ = upW.CloseWithError(err)
		<-upload
		return nil, err
	}
	out := io.MultiWriter(gz, scanW)
	stderr := &tailBuf{max: 64 << 10}
	_, copyErr := stdcopy.StdCopy(out, stderr, att.Reader)
	_ = scanW.Close()
	facts := <-scanned
	<-scanErr
	exit, inspErr := waitExit(ctx, cli, ex.ID)
	fail := func(err error) (*BaseResult, error) {
		_ = upW.CloseWithError(err)
		<-upload
		_ = objs.Remove(context.WithoutCancel(ctx), objectKey)
		return nil, err
	}
	switch {
	case copyErr != nil:
		return fail(fmt.Errorf("read pg_basebackup output: %w", copyErr))
	case inspErr != nil:
		return fail(inspErr)
	case exit == 126 || exit == 127:
		return fail(errors.New("pg_basebackup is not available in the database image: point-in-time recovery needs the PostgreSQL client tools"))
	case exit != 0:
		msg := strings.TrimSpace(stderr.b.String())
		if msg == "" {
			msg = "no error output"
		}
		return fail(fmt.Errorf("pg_basebackup exited with code %d: %s", exit, lastLines(msg, 5)))
	}
	if err := gz.Close(); err != nil {
		return fail(err)
	}
	if ew != nil {
		if err := ew.Close(); err != nil {
			return fail(err)
		}
	}
	_ = upW.Close()
	if err := <-upload; err != nil {
		_ = objs.Remove(context.WithoutCancel(ctx), objectKey)
		return nil, fmt.Errorf("upload to the backup target: %w", err)
	}
	res.Finished = now().UTC()
	res.Size = counter.n
	res.StartLSN, res.EndLSN, res.Timeline = parseBaseStderr(stderr.b.String())
	if m := labelStartRe.FindStringSubmatch(facts.label); m != nil {
		res.StartLSN = m[1]
	}
	if m := labelTLIRe.FindStringSubmatch(facts.label); m != nil {
		n, _ := strconv.ParseUint(m[1], 10, 32)
		res.Timeline = uint32(n)
	}
	res.ServerVersion = facts.version
	res.WALSegmentMB = int(facts.segmentBytes >> 20)
	if res.StartLSN == "" || res.Timeline == 0 {
		_ = objs.Remove(context.WithoutCancel(ctx), objectKey)
		return nil, errors.New("pg_basebackup did not report where its WAL range starts")
	}
	if metaKey != "" {
		bm := BaseMeta{StartLSN: res.StartLSN, EndLSN: res.EndLSN, Timeline: res.Timeline, ServerVersion: res.ServerVersion,
			WALSegmentMB: res.WALSegmentMB, Started: res.Started.Format(time.RFC3339), Finished: res.Finished.Format(time.RFC3339), SizeBytes: res.Size, Object: objectKey}
		if enc != nil {
			bm.Encryption = backupcrypto.Algorithm
			bm.KeyVersion = uint32(enc.Meta.KeyVersion)
		}
		meta, _ := json.Marshal(bm)
		if err := objs.Put(ctx, metaKey, bytes.NewReader(meta), int64(len(meta))); err != nil {
			return nil, fmt.Errorf("write the backup description: %w", err)
		}
	}
	return res, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "; ")
}

// putStream uploads r (size unknown) as a multipart object.
func putStream(ctx context.Context, o Objects, key string, r io.Reader) (int64, error) {
	cr := &countWriter{}
	err := o.Put(ctx, key, io.TeeReader(r, cr), -1)
	return cr.n, err
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	if c.w == nil {
		c.n += int64(len(b))
		return len(b), nil
	}
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

func waitExit(ctx context.Context, cli Exec, execID string) (int, error) {
	for range 50 {
		res, err := cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if err != nil {
			return 0, fmt.Errorf("inspect pg_basebackup: %w", err)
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
	return 0, errors.New("pg_basebackup did not finish")
}
