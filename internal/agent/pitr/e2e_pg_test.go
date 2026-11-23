package pitr

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// localExec stands in for the engine's exec API: it runs the command on this machine, with
// the container's fixed ports pointed at a local cluster, and answers in the multiplexed
// attach format the agent reads.
type localExec struct {
	t     *testing.T
	port  int
	extra map[string]string // environment the "container" has on top of the request's

	mu    sync.Mutex
	argvs [][]string
	envs  [][]string
	last  client.ExecCreateOptions
	code  int
	stdin []byte
}

func (f *localExec) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = o
	f.argvs = append(f.argvs, slices.Clone(o.Cmd))
	f.envs = append(f.envs, slices.Clone(o.Env))
	return client.ExecCreateResult{ID: "ex"}, nil
}

func (f *localExec) ExecAttach(ctx context.Context, _ string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	f.mu.Lock()
	o := f.last
	f.mu.Unlock()
	argv := slices.Clone(o.Cmd)
	argv[0] = pgBin(f.t, argv[0])
	if argv[0] == "" {
		f.t.Fatal("no binary")
	}
	for i := range argv {
		if argv[i] == "-p" && i+1 < len(argv) && argv[i+1] == "5432" {
			argv[i+1] = strconv.Itoa(f.port)
		}
	}
	if filepath.Base(argv[0]) == "psql" {
		argv = append(argv[:1], append([]string{"-h", "127.0.0.1", "-p", strconv.Itoa(f.port)}, argv[1:]...)...)
	}
	if filepath.Base(argv[0]) != "psql" && filepath.Base(argv[0]) != "pg_basebackup" {
		if p, err := exec.LookPath(filepath.Base(argv[0])); err == nil {
			argv[0] = p
		}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	for k, v := range f.extra {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(cmd.Env, o.Env...)
	mine, theirs := tcpPair(f.t)
	if o.AttachStdin {
		cmd.Stdin = theirs // until the caller's CloseWrite
	}
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		f.t.Fatalf("start %v: %v", argv, err)
	}
	go func() {
		var wg sync.WaitGroup
		var wmu sync.Mutex
		pump := func(r io.Reader, stream byte) {
			defer wg.Done()
			buf := make([]byte, 32<<10)
			for {
				n, err := r.Read(buf)
				if n > 0 {
					wmu.Lock()
					h := []byte{stream, 0, 0, 0, 0, 0, 0, 0}
					binary.BigEndian.PutUint32(h[4:], uint32(n))
					_, werr := theirs.Write(append(h, buf[:n]...))
					wmu.Unlock()
					if werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}
		wg.Add(2)
		go pump(stdout, 1)
		go pump(stderr, 2)
		wg.Wait()
		err := cmd.Wait()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		f.mu.Lock()
		f.code = code
		f.mu.Unlock()
		theirs.Close()
	}()
	var res client.ExecAttachResult
	res.Conn, res.Reader = mine, bufio.NewReader(mine)
	return res, nil
}

func (f *localExec) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return client.ExecInspectResult{ExitCode: f.code}, nil
}

// extractTar unpacks a restore tar into dir, as the volume import does.
func extractTar(t *testing.T, dir string, r io.Reader) {
	t.Helper()
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, filepath.FromSlash(h.Name))
		if !strings.HasPrefix(p, dir) {
			t.Fatalf("tar entry %s escapes", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
		case tar.TypeSymlink:
			_ = os.MkdirAll(filepath.Dir(p), 0o700)
			if err := os.Symlink(h.Linkname, p); err != nil {
				t.Fatal(err)
			}
		case tar.TypeReg:
			_ = os.MkdirAll(filepath.Dir(p), 0o700)
			f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o700|0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(f, tr); err != nil {
				t.Fatal(err)
			}
			f.Close()
		}
	}
}

// TestPointInTimeRecoveryEndToEnd takes a base backup of a live primary through the exec path,
// archives WAL, builds the restore volume content, and starts a second server on it the way
// the member script does: it must hold exactly what existed at the target time, then accept
// the new password and lose its restore directory.
func TestPointInTimeRecoveryEndToEnd(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := newMemObjects()
	const prefix = "org_a/svc_a/env_a/pitr/"
	a := testArchiver(p, objs, prefix)
	a.Start(ctx)
	defer a.Stop()
	waitFor(t, "streaming", 20*time.Second, func() bool { return a.Snapshot().State == StateStreaming })

	p.exec(c, "CREATE TABLE orders(id int primary key, note text)")
	p.exec(c, "INSERT INTO orders SELECT g, 'before-base' FROM generate_series(1, 1000) g")

	ex := &localExec{t: t, port: p.port}
	baseKey, metaKey := prefix+"base/20261124T000000Z/base.tar.gz", prefix+"base/20261124T000000Z/meta.json"
	res, err := BaseBackup(ctx, ex, "c1", map[string]string{"PGUSER": p.user, "PGPASSWORD": p.pass}, objs, baseKey, metaKey, nil)
	if err != nil {
		t.Fatalf("base backup: %v", err)
	}
	if res.Timeline != 1 || res.ServerVersion == "" || res.StartLSN == "" || res.EndLSN == "" || res.WALSegmentMB != 1 || res.Size == 0 {
		t.Fatalf("base result = %+v", res)
	}
	// pg_basebackup ran as a fixed argv, with the password in the environment only.
	for i, argv := range ex.argvs {
		for _, a := range argv {
			if strings.Contains(a, p.pass) {
				t.Fatalf("password in argv of exec %d: %v", i, argv)
			}
		}
	}
	if !slices.Contains(ex.argvs[0], "-Ft") || !slices.Contains(ex.argvs[0], "fetch") || ex.argvs[0][0] != "pg_basebackup" {
		t.Fatalf("argv = %v", ex.argvs[0])
	}
	if !objs.has(metaKey) {
		t.Fatal("meta.json missing")
	}

	p.exec(c, "INSERT INTO orders SELECT g, 'after-base' FROM generate_series(1001, 2000) g")
	time.Sleep(1200 * time.Millisecond)
	target := time.Now().UTC()
	time.Sleep(1200 * time.Millisecond)
	p.exec(c, "INSERT INTO orders SELECT g, 'after-target' FROM generate_series(2001, 3000) g")
	p.exec(c, "DELETE FROM orders WHERE id <= 10")
	committed := time.Now().UTC()
	waitFor(t, "the archive to pass the commits", 60*time.Second, func() bool {
		return a.Snapshot().RecoverableUntil.After(committed)
	})
	// The target must be inside the recoverable range the archiver reports.
	if !target.Before(a.Snapshot().RecoverableUntil) {
		t.Fatal("target is not before the recoverable time")
	}

	// Which objects a restore needs: the base and everything under wal/.
	var walKeys []string
	for _, k := range objs.keys() {
		if strings.Contains(k, "/wal/") {
			walKeys = append(walKeys, k)
		}
	}
	slices.Sort(walKeys)
	targetStr := target.Format("2006-01-02 15:04:05.000000") + "+00"
	if !ValidTarget(targetStr) {
		t.Fatalf("target %q is not accepted", targetStr)
	}
	var tarBuf bytes.Buffer
	st, err := BuildRestoreTar(ctx, objs, RestoreSpec{BaseKey: baseKey, WALKeys: walKeys, Target: targetStr, Subdir: ""}, &tarBuf)
	if err != nil {
		t.Fatalf("restore tar: %v", err)
	}
	if st.Segments == 0 {
		t.Fatal("no WAL segments in the restore")
	}

	// "The volume": a fresh data directory on another port, started like the member script.
	vol := filepath.Join(t.TempDir(), "vol")
	if err := os.MkdirAll(vol, 0o700); err != nil {
		t.Fatal(err)
	}
	extractTar(t, vol, &tarBuf)
	if _, err := os.Stat(filepath.Join(vol, RestoreDir, "target")); err != nil {
		t.Fatalf("target file: %v", err)
	}
	restored := &localPG{t: t, dir: vol, port: freePort(t), user: p.user, pass: p.pass}
	for _, f := range []string{"recovery.signal"} {
		if err := os.WriteFile(filepath.Join(vol, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	restored.start("-c hot_standby=on", "-c recovery_target_timeline=latest", "-c recovery_target_action=promote",
		"-c recovery_target_inclusive=true",
		fmt.Sprintf("-c restore_command='cp %s/%%f %%p'", filepath.Join(vol, RestoreDir, "wal")),
		fmt.Sprintf("-c recovery_target_time='%s'", targetStr), "-c max_slot_wal_keep_size=512MB")
	rex := &localExec{t: t, port: restored.port, extra: map[string]string{"PGPASSWORD": p.pass}}
	waitFor(t, "recovery to finish", 90*time.Second, func() bool {
		s, err := RestoreStatus(ctx, rex, "c2", p.user)
		return err == nil && s.GetDone()
	})
	rc := restored.connect(ctx)
	got := func(where string) string {
		return restored.exec(rc, "SELECT count(*)::text FROM orders WHERE "+where)[0][0]
	}
	if got("note = 'before-base'") != "1000" || got("note = 'after-base'") != "1000" {
		t.Fatalf("data from before the target is missing: before=%s after-base=%s", got("note = 'before-base'"), got("note = 'after-base'"))
	}
	if got("note = 'after-target'") != "0" {
		t.Fatalf("rows committed after the target are present: %s", got("note = 'after-target'"))
	}
	if got("id <= 10") != "10" {
		t.Fatal("a delete after the target was replayed")
	}
	s, _ := RestoreStatus(ctx, rex, "c2", p.user)
	if s.GetReplayedUntilUnix() == 0 || s.GetReplayedUntilUnix() > target.Unix()+1 {
		t.Fatalf("replayed until %d, target %d", s.GetReplayedUntilUnix(), target.Unix())
	}

	// The source is untouched by all of this.
	if n := p.exec(c, "SELECT count(*)::text FROM orders")[0][0]; n != "2990" {
		t.Fatalf("source rows = %s", n)
	}

	// Finishing: the new password works, the old one does not, the restore directory is gone.
	if err := RestoreFinish(ctx, rex, "c2", p.user, "NewPassw0rdNewPassw0rd", vol); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vol, RestoreDir)); !os.IsNotExist(err) {
		t.Fatalf("restore directory still there: %v", err)
	}
	for _, argv := range rex.argvs {
		for _, a := range argv {
			if strings.Contains(a, "NewPassw0rd") {
				t.Fatalf("new password in argv: %v", argv)
			}
		}
	}
	login := func(pw string) error {
		cfg := fmt.Sprintf("host=127.0.0.1 port=%d user=%s password=%s dbname=postgres sslmode=disable", restored.port, p.user, pw)
		conn, err := pgconnConnect(ctx, cfg)
		if conn != nil {
			closeConn(conn)
		}
		return err
	}
	if err := login("NewPassw0rdNewPassw0rd"); err != nil {
		t.Fatalf("login with the new password: %v", err)
	}
	if err := login(p.pass); err == nil {
		t.Fatal("the source's password still works on the restored database")
	}
	_ = bufio.NewReader
}
