package dbimport

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const dbPassword = "db-pa55word-xyz"

type fakeCreds struct{}

func (fakeCreds) BackupCredentials(_ context.Context, _ store.OrgStore, db *core.Service, _ string) (map[string]string, error) {
	if db.Source.DatabaseKind == "mysql" {
		return map[string]string{"MYSQL_PWD": dbPassword, "BERTH_DB_USER": "root", "BERTH_DB_NAME": "app"}, nil
	}
	return map[string]string{"PGUSER": "app", "PGPASSWORD": dbPassword, "PGDATABASE": "app"}, nil
}

// fakeNode plays the agent: it fetches the offered bytes, sends a log line and answers. A
// StopStream for a running import ends it as the agent does: a canceled result once the
// "client" is gone (after confirm, when set).
type fakeNode struct {
	mu       sync.Mutex
	offers   map[string]func() (io.ReadCloser, error)
	subs     map[string]chan *agentpb.LogChunk
	stops    map[string]chan struct{}
	cmds     []*agentpb.RunImport
	stopped  []string
	got      []byte
	fail     string
	sendErr  error // returned after the dump was read (a lost session)
	capable  bool
	block    chan struct{} // when set, RunImport waits for it, a stop or ctx after reading the dump
	confirm  chan struct{} // when set, a stopped import answers only after it is closed
	stopErr  error         // StopStream delivery fails
	released int
}

func newFakeNode() *fakeNode {
	return &fakeNode{offers: map[string]func() (io.ReadCloser, error){}, subs: map[string]chan *agentpb.LogChunk{},
		stops: map[string]chan struct{}{}, capable: true}
}

func (f *fakeNode) OfferImport(_ context.Context, node string, open func() (io.ReadCloser, error)) (Offer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := ids.New("imp")
	f.offers[id] = open
	return Offer{ID: id, Token: "tok-" + id, Delivered: func() int64 { f.mu.Lock(); defer f.mu.Unlock(); return int64(len(f.got)) },
		Release: func() { f.mu.Lock(); f.released++; f.mu.Unlock() }}, nil
}

func (f *fakeNode) Subscribe(id string) (<-chan *agentpb.LogChunk, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan *agentpb.LogChunk, 8)
	f.subs[id] = ch
	return ch, func() {}
}

func (f *fakeNode) SupportsDatabaseImport(string) bool { return f.capable }

func (f *fakeNode) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if st := m.GetStopStream(); st != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.stopErr != nil {
			return nil, f.stopErr
		}
		f.stopped = append(f.stopped, st.GetStreamId())
		if ch := f.stops[st.GetStreamId()]; ch != nil {
			close(ch)
			delete(f.stops, st.GetStreamId())
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	cmd := m.GetRunImport()
	stop := make(chan struct{})
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	f.stops[m.GetRequestId()] = stop
	open, sub := f.offers[cmd.GetTransferId()], f.subs[m.GetRequestId()]
	f.mu.Unlock()
	r, err := open()
	if err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(r)
	r.Close()
	f.mu.Lock()
	f.got = b
	f.mu.Unlock()
	sub <- &agentpb.LogChunk{StreamId: m.GetRequestId(), Data: []byte("pg_restore: processing data for table t (password " + dbPassword + ")\n")}
	if f.block != nil {
		select {
		case <-f.block:
		case <-stop:
			if f.confirm != nil {
				<-f.confirm
			}
			sub <- &agentpb.LogChunk{StreamId: m.GetRequestId(), Eof: true}
			return &agentpb.CommandResult{Error: "the import was stopped", Result: &agentpb.CommandResult_Import{Import: &agentpb.ImportResult{
				ReceivedBytes: int64(len(b)), AppliedBytes: int64(len(b)) / 2, Canceled: true}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	sub <- &agentpb.LogChunk{StreamId: m.GetRequestId(), Eof: true}
	if f.sendErr != nil {
		return nil, f.sendErr
	}
	if f.fail != "" {
		return &agentpb.CommandResult{Error: f.fail}, nil
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Import{Import: &agentpb.ImportResult{ReceivedBytes: int64(len(b)), AppliedBytes: int64(len(b))}}}, nil
}

type fakeBackups struct {
	ms     *memstore.Store
	org    string
	status store.BackupStatus
}

func (b *fakeBackups) Run(ctx context.Context, orgID, serviceID string, opt backups.RunOptions) (*store.Backup, error) {
	bk := &store.Backup{ServiceID: serviceID, EnvironmentID: opt.EnvironmentID, Trigger: opt.Trigger, Status: b.status, Error: "AccessDenied"}
	if err := b.ms.Org(orgID).CreateBackup(ctx, bk); err != nil {
		return nil, err
	}
	return bk, nil
}

type tenv struct {
	ms    *memstore.Store
	org   string
	other string
	prod  *core.Environment
	db    *core.Service
	node  *fakeNode
	bk    *fakeBackups
	m     *Manager
	dir   string
	free  atomic.Int64
}

func setup(t *testing.T, kind, version string) *tenv {
	t.Helper()
	ctx := context.Background()
	ms := memstore.New()
	e := &tenv{ms: ms, node: newFakeNode(), dir: t.TempDir()}
	for _, o := range []*string{&e.org, &e.other} {
		*o = ids.New(ids.Org)
		if err := ms.System().CreateOrg(ctx, &core.Org{ID: *o, Slug: *o}, "usr_x", nil); err != nil {
			t.Fatal(err)
		}
	}
	os := ms.Org(e.org)
	p := &core.Project{ID: ids.New(ids.Project), Name: "shop"}
	var err error
	if e.prod, err = os.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	e.db = &core.Service{ProjectID: p.ID, Name: "db", Slug: "db", Stateful: true,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind, DatabaseVersion: version, Image: kind + ":" + version}}
	if err := os.CreateService(ctx, e.db); err != nil {
		t.Fatal(err)
	}
	d := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: e.db.ID, EnvironmentID: e.prod.ID, Status: core.DeployLive}
	_ = os.CreateDeployment(ctx, d)
	if err := os.CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), DeploymentID: d.ID, ServiceID: e.db.ID, EnvironmentID: e.prod.ID,
		NodeID: "nod_db", ContainerID: "ctr_db", State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	e.bk = &fakeBackups{ms: ms, org: e.org, status: store.BackupSucceeded}
	e.free.Store(1 << 40)
	e.m = New(Config{Dir: e.dir, MaxBytes: 1 << 20, BackupPoll: time.Millisecond, FreeBytes: func(string) (int64, error) { return e.free.Load(), nil }},
		ms, fakeCreds{}, e.bk, e.node, e.node)
	return e
}

func (e *tenv) upload(t *testing.T, name string, data []byte, chunk int) *View {
	t.Helper()
	ctx := context.Background()
	v, err := e.m.Create(ctx, e.org, e.db.ID, "usr_owner", CreateInput{Source: "upload", Filename: name, SizeBytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off < len(data); off += chunk {
		end := min(off+chunk, len(data))
		if v, err = e.m.Append(ctx, e.org, e.db.ID, v.ID, int64(off), bytes.NewReader(data[off:end])); err != nil {
			t.Fatal(err)
		}
	}
	return v
}

func (e *tenv) await(t *testing.T, id string, want store.ImportStatus) *View {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		v, err := e.m.Get(context.Background(), e.org, e.db.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if v.Status == want {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %s (error %q), want %s", v.Status, v.Error, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

var pgDump = []byte("--\n-- PostgreSQL database dump\n--\n-- Dumped from database version 17.2\n-- Dumped by pg_dump version 17.2\nSET client_encoding = 'UTF8';\nCREATE TABLE t (id int);\n")

func TestUploadPreflightAndImport(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "16")
	data := gzipBytes(pgDump)
	v := e.upload(t, "app.sql.gz", data, 7)
	if v.Status != store.ImportReady || v.Format != "pg_plain" || v.Preflight.Compression != "gzip" || v.Preflight.SourceVersion != "17.2" ||
		v.Preflight.ServerVersion != "16" || v.Preflight.Database != "app" || !slices.Contains(v.Preflight.Warnings, WarnNewerMajor) ||
		v.SizeBytes != int64(len(data)) || !slices.Equal(v.Formats, []string{"pg_plain", "pg_custom", "pg_tar"}) {
		t.Fatalf("preflight = %+v", v)
	}
	// Restore options do not apply to plain SQL.
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "usr_owner", StartInput{Options: store.ImportOptions{NoOwner: true}}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("no_owner on plain SQL: %v", err)
	}
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "usr_owner", StartInput{Format: "mysql_sql"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("mysql format into postgres: %v", err)
	}
	// Another org sees nothing.
	if _, err := e.m.Start(ctx, e.other, e.db.ID, v.ID, "usr_evil", StartInput{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org start: %v", err)
	}
	if _, err := e.m.Get(ctx, e.other, e.db.ID, v.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org get: %v", err)
	}
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "usr_owner", StartInput{Options: store.ImportOptions{BackupFirst: true, Database: "other"}}); err != nil {
		t.Fatal(err)
	}
	done := e.await(t, v.ID, store.ImportSucceeded)
	e.m.Wait()
	cmd := e.node.cmds[0]
	if cmd.GetKind() != "postgres" || cmd.GetFormat() != "pg_plain" || cmd.GetCompression() != "gzip" || cmd.GetContainerId() != "ctr_db" ||
		cmd.GetOptions().GetDatabase() != "other" || cmd.GetDbEnv()["PGPASSWORD"] != dbPassword || cmd.GetSizeBytes() != int64(len(data)) {
		t.Fatalf("RunImport = %+v", cmd)
	}
	if !bytes.Equal(e.node.got, data) {
		t.Fatal("the node did not receive the staged bytes as uploaded (gzip stays compressed on the wire)")
	}
	if done.BackupID == "" || done.StartedBy != "usr_owner" || done.CreatedBy != "usr_owner" || done.AppliedBytes != int64(len(data)) || done.FinishedAt.IsZero() {
		t.Fatalf("history = %+v", done)
	}
	if strings.Contains(done.Log, dbPassword) || !strings.Contains(done.Log, "processing data") {
		t.Fatalf("log = %q", done.Log)
	}
	if _, err := os.Stat(filepath.Join(e.dir, e.org, v.ID+".dump")); !os.IsNotExist(err) {
		t.Fatal("the staged file outlived the import")
	}
	if e.node.released != 1 {
		t.Fatalf("offer released %d times", e.node.released)
	}
}

func TestUploadResume(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	v, err := e.m.Create(ctx, e.org, e.db.ID, "usr_owner", CreateInput{Source: "upload", Filename: "../../etc/x.sql", SizeBytes: int64(len(pgDump))})
	if err != nil {
		t.Fatal(err)
	}
	if v.Filename != "x.sql" {
		t.Fatalf("filename = %q", v.Filename)
	}
	if _, err := e.m.Append(ctx, e.org, e.db.ID, v.ID, 0, bytes.NewReader(pgDump[:10])); err != nil {
		t.Fatal(err)
	}
	// A retried or skipped chunk is refused with the offset to resume at.
	_, err = e.m.Append(ctx, e.org, e.db.ID, v.ID, 0, bytes.NewReader(pgDump[:10]))
	var oe *OffsetError
	if !errors.As(err, &oe) || oe.Expected != 10 || !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale offset: %v", err)
	}
	if _, err := e.m.Append(ctx, e.org, e.db.ID, v.ID, 15, bytes.NewReader(pgDump[15:])); !errors.As(err, &oe) {
		t.Fatalf("gap: %v", err)
	}
	g, _ := e.m.Get(ctx, e.org, e.db.ID, v.ID)
	if g.Progress == nil || g.Progress.ReceivedBytes != 10 || g.Progress.Phase != "upload" {
		t.Fatalf("progress = %+v", g.Progress)
	}
	// More than announced.
	if _, err := e.m.Append(ctx, e.org, e.db.ID, v.ID, 10, bytes.NewReader(append(pgDump[10:], 'x'))); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("oversize: %v", err)
	}
	if v, err = e.m.Append(ctx, e.org, e.db.ID, v.ID, 10, bytes.NewReader(pgDump[10:])); err != nil || v.Status != store.ImportReady {
		t.Fatalf("resume: %+v, %v", v, err)
	}
	if v.Preflight.Warnings != nil {
		t.Fatalf("warnings = %v", v.Preflight.Warnings)
	}
	// One pending import per database.
	if _, err := e.m.Create(ctx, e.org, e.db.ID, "usr_owner", CreateInput{Source: "upload", Filename: "y.sql", SizeBytes: 5}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second pending import: %v", err)
	}
	if v, err = e.m.Cancel(ctx, e.org, e.db.ID, v.ID); err != nil || v.Status != store.ImportCanceled {
		t.Fatalf("cancel: %+v %v", v, err)
	}
	if _, err := e.m.Create(ctx, e.org, e.db.ID, "usr_owner", CreateInput{Source: "upload", Filename: "y.sql", SizeBytes: 5}); err != nil {
		t.Fatalf("after cancel: %v", err)
	}
	if _, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "upload", SizeBytes: 2 << 20}); !errors.Is(err, core.ErrInvalid) && !errors.Is(err, core.ErrConflict) {
		t.Fatalf("too large: %v", err)
	}
}

func TestUnknownFormatNeedsOverride(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	v := e.upload(t, "blob.bin", []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, 4)
	if v.Status != store.ImportReady || v.Format != "" || !slices.Contains(v.Preflight.Warnings, WarnUnknownFormat) {
		t.Fatalf("preflight = %+v", v)
	}
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("start without a format: %v", err)
	}
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{Format: "pg_custom", Options: store.ImportOptions{Clean: true, NoOwner: true, Schema: "public"}}); err != nil {
		t.Fatal(err)
	}
	e.await(t, v.ID, store.ImportSucceeded)
	e.m.Wait()
	if c := e.node.cmds[0]; c.GetFormat() != "pg_custom" || !c.GetOptions().GetClean() || c.GetOptions().GetSchema() != "public" {
		t.Fatalf("cmd = %+v", c)
	}
}

func TestFailedImportAndBackup(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	v := e.upload(t, "a.sql", pgDump, 1<<10)
	e.node.fail = "psql exited with code 3: ERROR: relation \"t\" already exists (password " + dbPassword + ")"
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{}); err != nil {
		t.Fatal(err)
	}
	f := e.await(t, v.ID, store.ImportFailed)
	e.m.Wait()
	if !strings.Contains(f.Error, "already exists") || strings.Contains(f.Error, dbPassword) {
		t.Fatalf("error = %q", f.Error)
	}

	e.bk.status = store.BackupFailed
	v = e.upload(t, "b.sql", pgDump, 1<<10)
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{Options: store.ImportOptions{BackupFirst: true}}); err != nil {
		t.Fatal(err)
	}
	f = e.await(t, v.ID, store.ImportFailed)
	e.m.Wait()
	if !strings.Contains(f.Error, "backup before the import failed") || len(e.node.cmds) != 1 {
		t.Fatalf("backup failure: %q, %d commands", f.Error, len(e.node.cmds))
	}
}

func TestStartRefusals(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "mysql", "8.4")
	v := e.upload(t, "a.sql", []byte("-- MySQL dump 10.13\n-- Server version\t8.0.36\n/*!40101 SET NAMES utf8 */;\n"), 100)
	if v.Format != "mysql_sql" || v.Preflight.SourceVersion != "8.0.36" || len(v.Preflight.Warnings) != 0 {
		t.Fatalf("preflight = %+v", v)
	}
	for _, o := range []store.ImportOptions{{Schema: "x"}, {Clean: true}, {Database: "a b"}, {Database: "--x"}} {
		if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{Options: o}); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("options %+v: %v", o, err)
		}
	}
	e.node.capable = false
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{}); !errors.Is(err, core.ErrInvalid) || !strings.Contains(err.Error(), "update the node agent") {
		t.Fatalf("old agent: %v", err)
	}
	e.node.capable = true
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{Options: store.ImportOptions{DisableForeignKeys: true, Database: "shop"}}); err != nil {
		t.Fatal(err)
	}
	e.await(t, v.ID, store.ImportSucceeded)
	e.m.Wait()
	if c := e.node.cmds[0]; c.GetKind() != "mysql" || !c.GetOptions().GetDisableForeignKeys() || c.GetOptions().GetDatabase() != "shop" {
		t.Fatalf("cmd = %+v", c)
	}
}

func TestCancelRunning(t *testing.T) {
	for _, tc := range []struct {
		kind, version string
		dump          []byte
		kept          bool // a non-transactional engine keeps what was applied
	}{
		{"postgres", "17", pgDump, false},
		{"mysql", "8.4", []byte("-- MySQL dump 10.13\n/*!40101 SET NAMES utf8 */;\nCREATE TABLE t (id int);\n"), true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := context.Background()
			e := setup(t, tc.kind, tc.version)
			e.node.block, e.node.confirm = make(chan struct{}), make(chan struct{})
			v := e.upload(t, "a.sql", tc.dump, 1<<10)
			if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{}); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("second start: %v", err)
			}
			waitFor(t, func() bool { e.node.mu.Lock(); defer e.node.mu.Unlock(); return len(e.node.got) > 0 })
			// The stop must reach the node; until it confirms, the database stays locked.
			e.node.stopErr = errors.New("node offline")
			if _, err := e.m.Cancel(ctx, e.org, e.db.ID, v.ID); !errors.Is(err, core.ErrInvalid) || !strings.Contains(err.Error(), "could not reach") {
				t.Fatalf("undelivered stop: %v", err)
			}
			e.node.stopErr = nil
			c, err := e.m.Cancel(ctx, e.org, e.db.ID, v.ID)
			if err != nil {
				t.Fatal(err)
			}
			if c.Status != store.ImportRunning || c.Progress == nil || c.Progress.Phase != "canceling" {
				t.Fatalf("after cancel = %+v", c)
			}
			if len(e.node.stopped) != 1 {
				t.Fatalf("stops sent: %v", e.node.stopped)
			}
			time.Sleep(20 * time.Millisecond)
			if g, _ := e.m.Get(ctx, e.org, e.db.ID, v.ID); g.Status != store.ImportRunning {
				t.Fatalf("recorded %s before the agent confirmed", g.Status)
			}
			if _, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "upload", Filename: "b.sql", SizeBytes: 5}); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("a second import while the first may still run: %v", err)
			}
			close(e.node.confirm)
			done := e.await(t, v.ID, store.ImportCanceled)
			e.m.Wait()
			if tc.kept != strings.Contains(done.Error, "kept") {
				t.Fatalf("canceled message = %q", done.Error)
			}
			if _, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "upload", Filename: "b.sql", SizeBytes: 5}); err != nil {
				t.Fatalf("after the confirmed stop: %v", err)
			}
		})
	}
}

func TestCancelDuringBackup(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	e.bk.status = store.BackupRunning
	v := e.upload(t, "a.sql", pgDump, 1<<10)
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{Options: store.ImportOptions{BackupFirst: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Cancel(ctx, e.org, e.db.ID, v.ID); err != nil {
		t.Fatal(err)
	}
	e.await(t, v.ID, store.ImportCanceled)
	e.m.Wait()
	if len(e.node.cmds) != 0 {
		t.Fatal("RunImport sent after a cancel during the backup")
	}
}

func TestOutcomeUnknown(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	e.node.sendErr = errors.New("the node disconnected during the database import: outcome unknown")
	v := e.upload(t, "a.sql", pgDump, 1<<10)
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{}); err != nil {
		t.Fatal(err)
	}
	f := e.await(t, v.ID, store.ImportFailed)
	e.m.Wait()
	if !strings.Contains(f.Error, "outcome of the import is unknown") {
		t.Fatalf("error = %q", f.Error)
	}
}

func TestConcurrentCreates(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	var wg sync.WaitGroup
	var ok atomic.Int32
	for range 16 {
		wg.Go(func() {
			if _, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "upload", Filename: "a.sql", SizeBytes: 10}); err == nil {
				ok.Add(1)
			} else if !errors.Is(err, core.ErrConflict) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d concurrent creates succeeded", ok.Load())
	}
}

// addDB adds another database service to the org's project.
func (e *tenv) addDB(t *testing.T) *core.Service {
	t.Helper()
	db := &core.Service{ProjectID: e.db.ProjectID, Name: "db2", Slug: "db2-" + ids.New("x")[2:8], Stateful: true, Source: e.db.Source}
	if err := e.ms.Org(e.org).CreateService(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestStagingLimits(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	db2 := e.addDB(t)
	create := func(svc string, n int64) error {
		_, err := e.m.Create(ctx, e.org, svc, "u", CreateInput{Source: "upload", Filename: "a.sql", SizeBytes: n})
		return err
	}
	code := func(err error) string {
		var ie *InputError
		if errors.As(err, &ie) {
			return ie.Code
		}
		return fmt.Sprint(err)
	}
	e.m.cfg.OrgMaxBytes = 100
	if err := create(e.db.ID, 60); err != nil {
		t.Fatal(err)
	}
	if err := create(db2.ID, 60); code(err) != CodeOrgQuota {
		t.Fatalf("over the org quota: %v", err)
	}
	if err := create(db2.ID, 40); err != nil {
		t.Fatalf("within the org quota: %v", err)
	}
	e.m.cfg.OrgMaxBytes, e.m.cfg.TotalMaxBytes = 1<<30, 150
	db3 := e.addDB(t)
	if err := create(db3.ID, 60); code(err) != CodeStagingFull {
		t.Fatalf("over the panel cap: %v", err)
	}
	e.m.cfg.TotalMaxBytes = 1 << 30
	// The declared sizes not yet written count against the free space.
	e.free.Store(e.m.cfg.MinFreeBytes + 120)
	if err := create(db3.ID, 30); code(err) != CodeDiskSpace {
		t.Fatalf("the disk would fall below the floor: %v", err)
	}
	e.free.Store(e.m.cfg.MinFreeBytes + 200)
	if err := create(db3.ID, 30); err != nil {
		t.Fatal(err)
	}
	// The disk fills while uploading: chunks are refused, the upload can resume later.
	list, _ := e.m.List(ctx, e.org, db3.ID, 5)
	e.free.Store(e.m.cfg.MinFreeBytes)
	if _, err := e.m.Append(ctx, e.org, db3.ID, list[0].ID, 0, strings.NewReader("abc")); code(err) != CodeDiskSpace {
		t.Fatalf("chunk on a full disk: %v", err)
	}
	e.free.Store(1 << 40)
	if _, err := e.m.Append(ctx, e.org, db3.ID, list[0].ID, 0, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadLimits(t *testing.T) {
	ctx := context.Background()
	body := bytes.Repeat([]byte("x"), 300<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			for i := 0; i < len(body); i += 16 << 10 {
				_, _ = w.Write(body[i : i+16<<10])
				w.(http.Flusher).Flush()
			}
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	old := spaceCheckEvery
	spaceCheckEvery = 32 << 10
	defer func() { spaceCheckEvery = old }()
	e := setup(t, "postgres", "17")
	e.m.guard = portGuard(portOf(t, srv))
	e.m.cfg.OrgMaxBytes = 200 << 10
	for _, path := range []string{"/announced", "/chunked"} {
		v, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "url", URL: srv.URL + path})
		if err != nil {
			t.Fatal(err)
		}
		f := e.await(t, v.ID, store.ImportFailed)
		if !strings.Contains(f.Error, "200 KiB staging quota") {
			t.Fatalf("%s: error %q", path, f.Error)
		}
	}
	e.m.Wait()
}

// releaseCheckStore runs check each time an import's end (failed, canceled, succeeded) is
// published, the moment a client can see it and retry.
type releaseCheckStore struct {
	store.Store
	check func(st store.ImportStatus)
}

func (s releaseCheckStore) Org(id string) store.OrgStore {
	return releaseCheckOrg{OrgStore: s.Store.Org(id), check: s.check}
}

type releaseCheckOrg struct {
	store.OrgStore
	check func(st store.ImportStatus)
}

func (o releaseCheckOrg) UpdateDatabaseImport(ctx context.Context, im *store.DatabaseImport) error {
	if im.Status.Finished() {
		o.check(im.Status)
	}
	return o.OrgStore.UpdateDatabaseImport(ctx, im)
}

// A failed import must already have released its staged bytes and size claim when the failure
// becomes visible: a client that retries as soon as it sees "failed" is not refused by the
// quota the dead import still held.
func TestFinishReleasesStagingBeforePublishing(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 300<<10))
	}))
	defer srv.Close()
	old := spaceCheckEvery
	spaceCheckEvery = 32 << 10
	defer func() { spaceCheckEvery = old }()
	e := setup(t, "postgres", "17")
	e.m.guard = portGuard(portOf(t, srv))
	e.m.cfg.OrgMaxBytes = 200 << 10
	var seen atomic.Int32
	e.m.store = releaseCheckStore{Store: e.ms, check: func(st store.ImportStatus) {
		seen.Add(1)
		if u := e.m.usage(e.org, ""); u.org != 0 || u.total != 0 {
			t.Errorf("%s published while %d staged bytes still count against the org", st, u.org)
		}
		e.m.mu.Lock()
		claims := len(e.m.claims)
		e.m.mu.Unlock()
		if claims != 0 {
			t.Errorf("%s published while %d size claims are held", st, claims)
		}
	}}
	v, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "url", URL: srv.URL + "/dump.sql"})
	if err != nil {
		t.Fatal(err)
	}
	e.await(t, v.ID, store.ImportFailed)
	e.m.Wait()
	if seen.Load() == 0 {
		t.Fatal("the failed state was never published through the store")
	}
}

// Cancel and a download finishing at the same moment: the import ends canceled, never failed
// or ready without its file.
func TestCancelRacesDownload(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(pgDump) }))
	defer srv.Close()
	e := setup(t, "postgres", "17")
	e.m.guard = portGuard(portOf(t, srv))
	for i := range 40 {
		v, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "url", URL: srv.URL + "/dump.sql"})
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			time.Sleep(time.Duration(i%5) * time.Millisecond)
		}
		if _, err := e.m.Cancel(ctx, e.org, e.db.ID, v.ID); err != nil {
			t.Fatalf("cancel %d: %v", i, err)
		}
		e.m.Wait()
		g, _ := e.m.Get(ctx, e.org, e.db.ID, v.ID)
		if g.Status != store.ImportCanceled {
			t.Fatalf("round %d: %s (%q)", i, g.Status, g.Error)
		}
		if _, err := os.Stat(filepath.Join(e.dir, e.org, v.ID+".dump")); !os.IsNotExist(err) {
			t.Fatalf("round %d: staged file kept", i)
		}
	}
}

func TestZipWithCompressedMember(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	gz := gzipBytes(pgDump)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.CreateHeader(&zip.FileHeader{Name: "app.sql.gz", Method: zip.Store})
	_, _ = w.Write(gz)
	_ = zw.Close()
	v := e.upload(t, "app.zip", buf.Bytes(), 1<<10)
	if v.Status != store.ImportReady || v.Format != "pg_plain" || v.Preflight.Compression != "zip+gzip" || v.Preflight.InnerName != "app.sql.gz" {
		t.Fatalf("preflight = %+v", v)
	}
	if _, err := e.m.Start(ctx, e.org, e.db.ID, v.ID, "u", StartInput{}); err != nil {
		t.Fatal(err)
	}
	e.await(t, v.ID, store.ImportSucceeded)
	e.m.Wait()
	if c := e.node.cmds[0]; c.GetCompression() != "gzip" || !bytes.Equal(e.node.got, gz) || c.GetSizeBytes() != int64(len(gz)) {
		t.Fatalf("RunImport compression %q, %d bytes sent", c.GetCompression(), len(e.node.got))
	}
	var nested bytes.Buffer
	zw = zip.NewWriter(&nested)
	w, _ = zw.Create("inner.zip")
	_, _ = w.Write(buf.Bytes())
	_ = zw.Close()
	f := e.upload(t, "outer.zip", nested.Bytes(), 1<<10)
	if f.Status != store.ImportFailed || !strings.Contains(f.Error, "another zip") {
		t.Fatalf("nested zip = %+v", f)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestURLSource(t *testing.T) {
	ctx := context.Background()
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/dump.sql":
			_, _ = w.Write(pgDump)
		case "/big":
			_, _ = w.Write(make([]byte, 2<<20))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	e := setup(t, "postgres", "17")
	e.m.guard = portGuard(portOf(t, srv))
	e.m.cfg.LookupIP = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no DNS in tests") }
	const token = "Bearer url-s3cr3t"
	v, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "url", URL: srv.URL + "/dump.sql?sig=querysecret", HeaderValue: token})
	if err != nil {
		t.Fatal(err)
	}
	r := e.await(t, v.ID, store.ImportReady)
	if auth != token || r.Format != "pg_plain" || r.SourceURL != srv.URL+"/dump.sql" || r.Filename != "dump.sql" {
		t.Fatalf("download = %+v (auth %q)", r, auth)
	}
	for _, im := range []*View{v, r} {
		if s := strings.Join([]string{im.SourceURL, im.Error, im.Log, im.Filename}, " "); strings.Contains(s, "url-s3cr3t") || strings.Contains(s, "querysecret") {
			t.Fatalf("secret stored: %+v", im)
		}
	}
	if _, err := e.m.Cancel(ctx, e.org, e.db.ID, v.ID); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/missing": "HTTP 404", "/big": "larger than"} {
		v, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "url", URL: srv.URL + path})
		if err != nil {
			t.Fatal(err)
		}
		f := e.await(t, v.ID, store.ImportFailed)
		if !strings.Contains(f.Error, want) {
			t.Fatalf("%s: error %q", path, f.Error)
		}
	}
	// The real guard refuses loopback before any staging.
	e.m.guard = guard{}
	if _, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "url", URL: srv.URL + "/dump.sql"}); !errors.Is(err, ErrPrivateURL) {
		t.Fatalf("loopback URL: %v", err)
	}
	if _, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "url", URL: "http://169.254.169.254/latest/"}); !errors.Is(err, ErrPrivateURL) {
		t.Fatalf("metadata URL: %v", err)
	}
	e.m.Wait()
}

func TestSweep(t *testing.T) {
	ctx := context.Background()
	e := setup(t, "postgres", "17")
	now := time.Now()
	e.m.cfg.Now = func() time.Time { return now }
	stale, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "upload", Filename: "a.sql", SizeBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	// A running import from a previous process.
	os := e.ms.Org(e.org)
	im, _ := os.DatabaseImport(ctx, stale.ID)
	im.Status = store.ImportRunning
	_ = os.UpdateDatabaseImport(ctx, im)
	orphan := filepath.Join(e.dir, e.org, ids.New("imp")+".dump")
	_ = writeFile(orphan)
	e.m.sweep(ctx, true)
	if g, _ := e.m.Get(ctx, e.org, e.db.ID, stale.ID); g.Status != store.ImportFailed || !strings.Contains(g.Error, "restarted") {
		t.Fatalf("interrupted import = %+v", g)
	}
	if _, err := statFile(orphan); err == nil {
		t.Fatal("orphan staged file kept")
	}
	up, err := e.m.Create(ctx, e.org, e.db.ID, "u", CreateInput{Source: "upload", Filename: "b.sql", SizeBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Append(ctx, e.org, e.db.ID, up.ID, 0, strings.NewReader("abcd")); err != nil {
		t.Fatal(err)
	}
	// A new panel process: no live state, the staged file tells where to resume.
	e.m.live = map[string]*live{}
	e.m.sweep(ctx, true)
	if g, _ := e.m.Get(ctx, e.org, e.db.ID, up.ID); g.Status != store.ImportUploading || g.Progress == nil || g.Progress.ReceivedBytes != 4 {
		t.Fatalf("an upload survives a restart: %+v", g)
	}
	now = now.Add(25 * time.Hour)
	e.m.sweep(ctx, false)
	if g, _ := e.m.Get(ctx, e.org, e.db.ID, up.ID); g.Status != store.ImportCanceled {
		t.Fatalf("stale upload = %+v", g)
	}
}

func writeFile(p string) error { return os.WriteFile(p, []byte("x"), 0o600) }

func statFile(p string) (os.FileInfo, error) { return os.Stat(p) }
