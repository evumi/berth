package pitr

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/gzip"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
)

// RestoreDir is the directory next to PG_VERSION that carries what recovery needs: wal/ with
// the segments and target, the timestamp to recover to. The member script (databases
// postgresMemberScript) reads it; finish deletes it.
const RestoreDir = "berth-restore"

var (
	// targetRe is the only form of the recovery target that reaches the member script: a UTC
	// timestamp, nothing a shell or the PostgreSQL parser could read as anything else.
	targetRe  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,6})?\+00$`)
	subdirRe  = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.-]*(/[A-Za-z0-9_][A-Za-z0-9_.-]*)*)?$`)
	segNameRe = regexp.MustCompile(`^[0-9A-F]{24}$`)
	histRe    = regexp.MustCompile(`^[0-9A-F]{8}\.history$`)
)

// ValidTarget reports whether s is a recovery target the agent accepts.
func ValidTarget(s string) bool { return targetRe.MatchString(s) }

// RestoreSpec is what a restore volume is built from.
type RestoreSpec struct {
	BaseKey   string
	WALKeys   []string
	Target    string
	Subdir    string // where PG_VERSION lives inside the volume ("" = its root)
	OrgID     string
	ServiceID string
	Keys      map[uint16][]byte // optional key_version -> 32-byte per-service subkey
}

// RestoreStats reports what was written.
type RestoreStats struct {
	Segments int
}

func (s RestoreSpec) validate() error {
	if !ValidTarget(s.Target) {
		return errors.New("invalid recovery target")
	}
	if !subdirRe.MatchString(s.Subdir) || strings.Contains(s.Subdir, "..") {
		return errors.New("invalid data directory")
	}
	if s.BaseKey == "" || len(s.WALKeys) > 1<<20 {
		return errors.New("invalid restore request")
	}
	return nil
}

// BuildRestoreTar writes the volume's content as a tar: the base backup's files under Subdir
// (owned by root; the image's entrypoint hands them to postgres), then RestoreDir with the
// WAL segments and the target. A partial segment is padded with zeros to the segment size,
// which is what PostgreSQL reads as the end of the WAL.
func BuildRestoreTar(ctx context.Context, objs Objects, spec RestoreSpec, w io.Writer) (RestoreStats, error) {
	var st RestoreStats
	if err := spec.validate(); err != nil {
		return st, err
	}
	tw := tar.NewWriter(w)
	now := time.Now().UTC()
	dir := func(name string) error {
		return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o700, ModTime: now})
	}
	// Parents of Subdir first (PostgreSQL 18 images keep the data below the mount).
	if spec.Subdir != "" {
		parts := strings.Split(spec.Subdir, "/")
		for i := range parts {
			if err := dir(path.Join(parts[:i+1]...)); err != nil {
				return st, err
			}
		}
	}
	in := func(name string) string { return path.Join(spec.Subdir, name) }

	r, err := openObject(ctx, objs, spec.BaseKey, spec.OrgID, spec.ServiceID, spec.Keys)
	if err != nil {
		return st, fmt.Errorf("read the base backup: %w", err)
	}
	defer r.Close()
	zr, err := gzip.NewReader(r)
	if err != nil {
		return st, fmt.Errorf("read the base backup: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	var segBytes int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return st, fmt.Errorf("read the base backup: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." {
			continue
		}
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") || strings.Contains(h.Name, "\\") {
			return st, errors.New("the base backup has an unsafe path")
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			continue // not portable volume data
		}
		if strings.HasPrefix(name, "pg_wal/") && h.Typeflag == tar.TypeReg && segNameRe.MatchString(path.Base(name)) && segBytes == 0 {
			segBytes = h.Size
		}
		nh := *h
		nh.Name = in(name)
		nh.Uid, nh.Gid, nh.Uname, nh.Gname = 0, 0, "", ""
		nh.PAXRecords = nil
		if h.Typeflag == tar.TypeLink {
			nh.Linkname = in(path.Clean(h.Linkname))
		}
		if err := tw.WriteHeader(&nh); err != nil {
			return st, err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return st, fmt.Errorf("read the base backup: %w", err)
		}
	}
	if err := zr.Close(); err != nil {
		return st, fmt.Errorf("read the base backup: %w", err)
	}
	// Drain underlying reader so BERTHBK1 verifies its mandatory trailing authenticated frame.
	if n, err := io.Copy(io.Discard, r); err != nil || n != 0 {
		if err != nil {
			return st, fmt.Errorf("read the base backup: %w", err)
		}
		return st, errors.New("read the base backup: unexpected trailing data")
	}

	if err := dir(in(RestoreDir)); err != nil {
		return st, err
	}
	if err := dir(in(RestoreDir + "/wal")); err != nil {
		return st, err
	}
	// Deduplicate WAL and history keys by canonical archive filename so toggling encryption
	// mid-archive never writes duplicate tar headers. Priority: full > partial, .enc > plain.
	stripEnc := func(s string) string { return strings.TrimSuffix(s, ".enc") }
	type walChoice struct {
		key      string
		base     string
		name     string
		priority int // bit 1: full/history (2) vs partial (0); bit 0: .enc (1) vs plain (0)
	}
	chosen := map[string]walChoice{}
	var order []string
	for _, key := range spec.WALKeys {
		rawBase := path.Base(key)
		isEnc := strings.HasSuffix(rawBase, ".enc")
		base := stripEnc(rawBase)
		var name string
		prio := 0
		if isEnc {
			prio |= 1
		}
		switch {
		case strings.HasSuffix(base, ".partial.gz"):
			name = strings.TrimSuffix(base, ".partial.gz")
			if !segNameRe.MatchString(name) {
				return st, fmt.Errorf("unexpected object %s", base)
			}
		case strings.HasSuffix(base, ".gz"):
			name = strings.TrimSuffix(base, ".gz")
			if !segNameRe.MatchString(name) {
				return st, fmt.Errorf("unexpected object %s", base)
			}
			prio |= 2
		case histRe.MatchString(base):
			name = base
			prio |= 2
		default:
			return st, fmt.Errorf("unexpected object %s", base)
		}
		if prev, exists := chosen[name]; !exists {
			order = append(order, name)
			chosen[name] = walChoice{key: key, base: base, name: name, priority: prio}
		} else if prio > prev.priority {
			chosen[name] = walChoice{key: key, base: base, name: name, priority: prio}
		}
	}
	fetchWAL := func(fctx context.Context, name string) ([]byte, error) {
		ch := chosen[name]
		key, base := ch.key, ch.base
		switch {
		case strings.HasSuffix(base, ".partial.gz"):
			if segBytes == 0 {
				return nil, errors.New("the base backup does not say how large a WAL segment is")
			}
			b, err := getGzipDec(fctx, objs, key, segBytes, spec.OrgID, spec.ServiceID, spec.Keys)
			if err != nil {
				return nil, fmt.Errorf("read WAL %s: %w", name, err)
			}
			return append(b, make([]byte, int(segBytes)-len(b))...), nil
		case strings.HasSuffix(base, ".gz"):
			limit := segBytes
			if limit == 0 {
				limit = 1 << 30
			}
			b, err := getGzipDec(fctx, objs, key, limit, spec.OrgID, spec.ServiceID, spec.Keys)
			if err != nil {
				return nil, fmt.Errorf("read WAL %s: %w", name, err)
			}
			if segBytes != 0 && int64(len(b)) != segBytes {
				return nil, fmt.Errorf("WAL segment %s is %d bytes, expected %d: the archive is damaged", name, len(b), segBytes)
			}
			return b, nil
		case histRe.MatchString(base):
			rc, err := openObject(fctx, objs, key, spec.OrgID, spec.ServiceID, spec.Keys)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", base, err)
			}
			b, err := io.ReadAll(io.LimitReader(rc, 1<<20))
			_ = rc.Close()
			if err != nil {
				return nil, err
			}
			return b, nil
		default:
			return nil, fmt.Errorf("unexpected object %s", base)
		}
	}
	writeWAL := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: in(RestoreDir + "/wal/" + name), Mode: 0o600, Size: int64(len(data)), ModTime: now}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
		if !histRe.MatchString(name) {
			st.Segments++
		}
		return nil
	}
	if len(order) <= 1 {
		for _, name := range order {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			data, err := fetchWAL(ctx, name)
			if err != nil {
				return st, err
			}
			if err := writeWAL(name, data); err != nil {
				return st, err
			}
		}
	} else {
		// Bounded prefetch pool: overlaps S3 downloads, decryption, and gunzip across WAL segments
		// while bounding peak in-flight memory and writing tar entries in exact order.
		const (
			walPrefetchWorkers = 4
			walPrefetchWindow  = 6
		)
		type walResult struct {
			data []byte
			err  error
		}
		type walJob struct {
			name string
			ch   chan walResult
		}
		pctx, pcancel := context.WithCancel(ctx)
		ready := make(chan chan walResult, walPrefetchWindow)
		jobs := make(chan walJob, walPrefetchWindow)
		var wg sync.WaitGroup
		workers := min(walPrefetchWorkers, len(order))
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range jobs {
					if pctx.Err() != nil {
						j.ch <- walResult{err: pctx.Err()}
						continue
					}
					data, err := fetchWAL(pctx, j.name)
					j.ch <- walResult{data: data, err: err}
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(jobs)
			defer close(ready)
			for _, name := range order {
				ch := make(chan walResult, 1)
				select {
				case jobs <- walJob{name: name, ch: ch}:
				case <-pctx.Done():
					return
				}
				select {
				case ready <- ch:
				case <-pctx.Done():
					return
				}
			}
		}()
		var walErr error
		for _, name := range order {
			if ctx.Err() != nil {
				walErr = ctx.Err()
				break
			}
			var ch chan walResult
			var ok bool
			select {
			case ch, ok = <-ready:
				if !ok {
					walErr = pctx.Err()
				}
			case <-ctx.Done():
				walErr = ctx.Err()
			}
			if walErr != nil {
				break
			}
			var res walResult
			select {
			case res = <-ch:
			case <-ctx.Done():
				walErr = ctx.Err()
			}
			if walErr != nil {
				break
			}
			if res.err != nil {
				walErr = res.err
				break
			}
			if err := writeWAL(name, res.data); err != nil {
				walErr = err
				break
			}
		}
		pcancel()
		wg.Wait()
		if walErr != nil {
			return st, walErr
		}
	}
	target := []byte(spec.Target + "\n")
	if err := tw.WriteHeader(&tar.Header{Name: in(RestoreDir + "/target"), Mode: 0o600, Size: int64(len(target)), ModTime: now}); err != nil {
		return st, err
	}
	if _, err := tw.Write(target); err != nil {
		return st, err
	}
	return st, tw.Close()
}

// streamReceiver presents a byte stream as the chunk protocol volcopy's Import reads.
type streamReceiver struct {
	r      io.Reader
	h      hash.Hash
	eof    bool
	closed bool
}

func (s *streamReceiver) Recv() (*agentpb.VolumeChunk, error) {
	if s.closed {
		return nil, io.EOF
	}
	if s.eof {
		s.closed = true
		return nil, io.EOF
	}
	buf := make([]byte, volcopy.MaxChunk)
	n, err := io.ReadFull(s.r, buf)
	if n > 0 {
		s.h.Write(buf[:n])
		return &agentpb.VolumeChunk{Data: buf[:n]}, nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		s.eof = true
		return &agentpb.VolumeChunk{Eof: true, Sha256: hex.EncodeToString(s.h.Sum(nil))}, nil
	}
	return nil, err
}

var errRestoreStopped = errors.New("restore stopped")

// Prepare creates the volume (which must not exist) and fills it with BuildRestoreTar's
// content through the volume import path, the same one a node move uses. Storage credentials
// stay in this process.
func Prepare(ctx context.Context, vr *volcopy.Runner, objs Objects, req *agentpb.PitrRestorePrepare) (*agentpb.PitrRestoreResult, error) {
	spec := RestoreSpec{BaseKey: req.GetBaseKey(), WALKeys: req.GetWalKeys(), Target: req.GetTargetTime(), Subdir: req.GetDataSubdir()}
	keys := map[uint16][]byte{}
	addKey := func(p *agentpb.BackupEncryption) error {
		if p == nil || len(p.GetKey()) == 0 {
			return nil
		}
		ec, err := encConfigFromProto(p)
		if err != nil {
			return err
		}
		keys[ec.Meta.KeyVersion] = ec.Key
		if spec.OrgID == "" {
			spec.OrgID, spec.ServiceID = ec.OrgID, ec.ServiceID
		}
		return nil
	}
	defer func() {
		for _, k := range keys {
			clear(k)
		}
	}()
	if err := addKey(req.GetEncryption()); err != nil {
		return nil, err
	}
	for _, dk := range req.GetDecryptionKeys() {
		if err := addKey(dk); err != nil {
			return nil, err
		}
	}
	if len(keys) > 0 {
		spec.Keys = keys
	}
	if err := spec.validate(); err != nil {
		return nil, err
	}
	var id, tok [16]byte
	_, _ = rand.Read(id[:])
	_, _ = rand.Read(tok[:])
	pr, pw := io.Pipe()
	var stats RestoreStats
	built := make(chan error, 1)
	go func() {
		var err error
		stats, err = BuildRestoreTar(ctx, objs, spec, pw)
		_ = pw.CloseWithError(err)
		built <- err
	}()
	res, err := vr.Import(ctx, &agentpb.ImportVolume{TransferId: hex.EncodeToString(id[:]), Token: hex.EncodeToString(tok[:]), Volume: req.GetVolume(), Labels: req.GetLabels()},
		func(context.Context) (volcopy.Receiver, error) { return &streamReceiver{r: pr, h: sha256.New()}, nil })
	_ = pr.CloseWithError(errRestoreStopped)
	// The producer's error is the root cause when it has one (a missing object, a damaged
	// archive); the import only saw its stream end.
	if berr := <-built; berr != nil && !errors.Is(berr, errRestoreStopped) {
		return nil, berr
	}
	if err != nil {
		return nil, err
	}
	return &agentpb.PitrRestoreResult{SizeBytes: res.GetSizeBytes(), WalSegments: int32(stats.Segments), Done: true}, nil
}

// ExecIOClient is the engine exec client (docker.ExecClient).
type ExecIOClient = docker.ExecClient

var (
	pgUserRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,63}$`)
	pgPassRe = regexp.MustCompile(`^[A-Za-z0-9]{8,128}$`)
	pgdataRe = regexp.MustCompile(`^/[A-Za-z0-9_./-]{1,200}$`)
)

func psqlArgv(user string) []string {
	// The container's own socket: the image trusts local connections, and the restored
	// roles' passwords are the source's, which this service does not know.
	return []string{"psql", "-X", "--no-password", "-U", user, "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-qtA"}
}

// RestoreStatus reports whether the restored server still replays WAL and how far it got. A
// server that does not accept connections yet counts as still replaying.
func RestoreStatus(ctx context.Context, cli ExecIOClient, containerID, user string) (*agentpb.PitrRestoreResult, error) {
	if !pgUserRe.MatchString(user) {
		return nil, errors.New("invalid database user")
	}
	sql := "SELECT pg_is_in_recovery()::text || '|' || coalesce(extract(epoch FROM pg_last_xact_replay_timestamp())::bigint, 0)::text"
	out, code, err := docker.ExecIO(ctx, cli, containerID, append(psqlArgv(user), "-c", sql), nil, 4<<10)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return &agentpb.PitrRestoreResult{InRecovery: true}, nil
	}
	rec, ts, ok := strings.Cut(strings.TrimSpace(string(out)), "|")
	if !ok || (rec != "true" && rec != "false") {
		return nil, errors.New("unexpected answer from the restored database")
	}
	n, _ := strconv.ParseInt(ts, 10, 64)
	return &agentpb.PitrRestoreResult{InRecovery: rec == "true", ReplayedUntilUnix: n, Done: rec == "false"}, nil
}

// RestoreFinish sets the new password of the service's role (the restored data carries the
// source's) and removes RestoreDir. The server must have left recovery.
func RestoreFinish(ctx context.Context, cli ExecIOClient, containerID, user, password, pgdata string) error {
	if !pgUserRe.MatchString(user) || !pgPassRe.MatchString(password) {
		return errors.New("invalid database credentials")
	}
	if !pgdataRe.MatchString(pgdata) || strings.Contains(pgdata, "..") {
		return errors.New("invalid data directory")
	}
	st, err := RestoreStatus(ctx, cli, containerID, user)
	if err != nil {
		return err
	}
	if !st.GetDone() {
		return errors.New("the restored database is still replaying WAL")
	}
	// Statement on stdin: the password never appears in argv. Both values are checked above,
	// so quoting them is safe.
	stmt := fmt.Sprintf("ALTER ROLE \"%s\" WITH PASSWORD '%s';\n", user, password)
	if _, code, err := docker.ExecIO(ctx, cli, containerID, psqlArgv(user), strings.NewReader(stmt), 4<<10); err != nil || code != 0 {
		if err == nil {
			err = fmt.Errorf("psql exited with %d", code)
		}
		return fmt.Errorf("set the new password: %w", err)
	}
	if _, code, err := docker.ExecIO(ctx, cli, containerID, []string{"rm", "-rf", "--", path.Join(pgdata, RestoreDir)}, nil, 4<<10); err != nil || code != 0 {
		if err == nil {
			err = fmt.Errorf("rm exited with %d", code)
		}
		return fmt.Errorf("remove the restore files: %w", err)
	}
	return nil
}

var _ = bytes.NewReader
