//go:build docker

package dbimport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

type harness struct {
	t      *testing.T
	rt     *docker.Runtime
	cli    *client.Client
	run    string
	runner *Runner
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Everything carries berth.test=1 and a per-run label; cleanup removes only those containers.
func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx := context.Background()
	run := randHex(4)
	rt, err := docker.New(ctx, docker.Options{BackendIP: "127.0.0.1", ExtraLabels: map[string]string{"berth.test": "1", "berth.test.run": run}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, rt: rt, cli: cli, run: run, runner: &Runner{Docker: cli}}
	t.Cleanup(func() {
		ctx := context.Background()
		f := client.Filters{}.Add("label", "berth.test.run="+run)
		list, _ := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
		for _, c := range list.Items {
			_, _ = cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		rt.Close()
		cli.Close()
	})
	return h
}

// start runs a database the way the agent runs user containers (berth.instance label).
func (h *harness) start(name, image string, env map[string]string, port int32) string {
	h.t.Helper()
	ctx := context.Background()
	if err := h.rt.PullImage(ctx, image, nil); err != nil {
		h.t.Skipf("pull %s: %v", image, err)
	}
	res, err := h.rt.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "ins_test" + name + h.run, Image: image, Name: "berth-test-" + name + "-" + h.run, Env: env,
		ContainerPort: port, MemoryMb: 1024, Labels: map[string]string{"berth.instance": "ins_test" + name + h.run},
	})
	if err != nil {
		h.t.Fatalf("run %s: %v", name, err)
	}
	h.t.Cleanup(func() { _ = h.rt.RemoveContainer(context.Background(), res.ContainerId) })
	return res.ContainerId
}

func (h *harness) exec(id string, env []string, argv ...string) (string, string, int) {
	h.t.Helper()
	ctx := context.Background()
	ex, err := h.cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, Env: env, AttachStdout: true, AttachStderr: true})
	if err != nil {
		h.t.Fatal(err)
	}
	att, err := h.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	var out, errb bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &errb, att.Reader)
	att.Close()
	code, err := h.runner.exitCode(ctx, ex.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

func (h *harness) retry(what string, f func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out: %s", what)
		}
		time.Sleep(time.Second)
	}
}

func (h *harness) apply(req *agentpb.RunImport, chunks []*agentpb.VolumeChunk) (*agentpb.ImportResult, string, error) {
	var log strings.Builder
	res, err := h.runner.Run(context.Background(), req, func(context.Context) (Source, error) { return &fakeSource{chunks: chunks}, nil },
		func(_ bool, line []byte) { log.Write(line) })
	return res, log.String(), err
}

func TestImportPostgres(t *testing.T) {
	h := newHarness(t)
	pw := "pg-" + randHex(8)
	id := h.start("pg", "postgres:17.11-alpine", map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": pw, "POSTGRES_DB": "app"}, 5432)
	env := map[string]string{"PGUSER": "app", "PGPASSWORD": pw, "PGDATABASE": "app"}
	psql := func(sql string) (string, int) {
		out, errOut, code := h.exec(id, []string{"PGPASSWORD=" + pw}, "psql", "-h", "127.0.0.1", "-U", "app", "-d", "app", "-tAc", sql)
		return strings.TrimSpace(out + errOut), code
	}
	h.retry("postgres ready", func() bool { _, code := psql("SELECT 1"); return code == 0 })
	base := func(format, comp string, o *agentpb.ImportOptions) *agentpb.RunImport {
		return &agentpb.RunImport{ContainerId: id, Kind: "postgres", Format: format, Compression: comp, DbEnv: env, Options: o, TimeoutSeconds: 300}
	}

	t.Run("plain sql, gzip", func(t *testing.T) {
		dump := []byte("SET client_encoding = 'UTF8';\nCREATE TABLE plain_t (id int PRIMARY KEY, name text);\nINSERT INTO plain_t VALUES (1, 'a'), (2, 'b');\n")
		res, _, err := h.apply(base("pg_plain", "gzip", nil), stream(gz(dump), 64))
		if err != nil {
			t.Fatal(err)
		}
		if out, _ := psql("SELECT count(*) FROM plain_t"); out != "2" || res.GetAppliedBytes() != int64(len(dump)) {
			t.Fatalf("rows = %q, result %+v", out, res)
		}
	})
	t.Run("an error rolls everything back", func(t *testing.T) {
		dump := []byte("CREATE TABLE half_t (id int);\nINSERT INTO half_t VALUES (1);\nINSERT INTO missing_table VALUES (1);\n")
		_, _, err := h.apply(base("pg_plain", "none", nil), stream(dump, 1024))
		if err == nil || !strings.Contains(err.Error(), "missing_table") || strings.Contains(err.Error(), pw) {
			t.Fatalf("err = %v", err)
		}
		if out, _ := psql("SELECT to_regclass('half_t') IS NULL"); out != "t" {
			t.Fatal("a failed plain import left half_t behind")
		}
	})
	t.Run("a cut stream commits nothing", func(t *testing.T) {
		dump := []byte(strings.Repeat("INSERT INTO plain_t VALUES (nextval('s'), 'x');\n", 2000))
		dump = append([]byte("CREATE SEQUENCE s START 100;\nCREATE TABLE cut_t (id int);\n"), dump...)
		chunks := stream(dump, 4096)
		_, _, err := h.apply(base("pg_plain", "none", nil), chunks[:len(chunks)/2])
		if err == nil {
			t.Fatal("a truncated stream succeeded")
		}
		if out, _ := psql("SELECT to_regclass('cut_t') IS NULL"); out != "t" {
			t.Fatal("a truncated import committed")
		}
	})
	t.Run("a stop while streaming commits nothing", func(t *testing.T) {
		dump := []byte("CREATE TABLE stop_t (id int);\n" + strings.Repeat("INSERT INTO stop_t VALUES (1);\n", 4000))
		chunks := stream(dump, 4096)
		stop, cancel := context.WithCancel(context.Background())
		defer cancel()
		src := &blockingSource{chunks: chunks[:len(chunks)/2], stop: stop, served: make(chan struct{})}
		go func() { <-src.served; time.Sleep(200 * time.Millisecond); cancel() }()
		r := &Runner{Docker: h.cli, Kill: func(ctx context.Context, execID, containerID string) error {
			_, err := docker.KillExecTree(ctx, h.cli, execID, containerID)
			return err // fails off Linux (no host /proc): the closed stdin ends psql anyway
		}}
		res, err := r.Run(stop, base("pg_plain", "none", nil), func(context.Context) (Source, error) { return src, nil }, nil)
		if !errors.Is(err, ErrCanceled) || res == nil {
			t.Fatalf("err = %v, result %+v", err, res)
		}
		if out, _ := psql("SELECT to_regclass('stop_t') IS NULL"); out != "t" {
			t.Fatal("a stopped import committed")
		}
	})
	t.Run("custom format with clean and no-owner", func(t *testing.T) {
		if _, code := psql("CREATE TABLE src_t (id int); INSERT INTO src_t SELECT generate_series(1, 500)"); code != 0 {
			t.Fatal("seed")
		}
		var dump bytes.Buffer
		ex, _ := h.cli.ExecCreate(context.Background(), id, client.ExecCreateOptions{Cmd: []string{"pg_dump", "-Fc", "-h", "127.0.0.1", "-U", "app", "-t", "src_t", "app"},
			Env: []string{"PGPASSWORD=" + pw}, AttachStdout: true, AttachStderr: true})
		att, _ := h.cli.ExecAttach(context.Background(), ex.ID, client.ExecAttachOptions{})
		_, _ = stdcopy.StdCopy(&dump, &bytes.Buffer{}, att.Reader)
		att.Close()
		if !bytes.HasPrefix(dump.Bytes(), []byte("PGDMP")) {
			t.Fatalf("pg_dump output %q", dump.Bytes()[:min(20, dump.Len())])
		}
		if _, code := psql("DELETE FROM src_t WHERE id > 10"); code != 0 {
			t.Fatal("trim")
		}
		_, log, err := h.apply(base("pg_custom", "none", &agentpb.ImportOptions{Clean: true, NoOwner: true, NoPrivileges: true}), stream(dump.Bytes(), 1<<20))
		if err != nil {
			t.Fatalf("%v\n%s", err, log)
		}
		if out, _ := psql("SELECT count(*) FROM src_t"); out != "500" {
			t.Fatalf("rows after restore = %q", out)
		}
		if !strings.Contains(log, "pg_restore") {
			t.Fatalf("no client output streamed: %q", log)
		}
	})
}

func TestImportMySQL(t *testing.T) {
	h := newHarness(t)
	pw := "my-" + randHex(8)
	id := h.start("mysql", "mysql:8.4.13", map[string]string{"MYSQL_ROOT_PASSWORD": pw, "MYSQL_DATABASE": "app"}, 3306)
	env := map[string]string{"MYSQL_PWD": pw, "BERTH_DB_USER": "root", "BERTH_DB_NAME": "app"}
	q := func(sql string) (string, int) {
		out, _, code := h.exec(id, []string{"MYSQL_PWD=" + pw}, "mysql", "-uroot", "-N", "-B", "-e", sql, "app")
		return strings.TrimSpace(out), code
	}
	h.retry("mysql ready", func() bool { _, code := q("SELECT 1"); return code == 0 })
	// Child rows before their parent: only works with foreign key checks off.
	dump := []byte("CREATE TABLE parent (id INT PRIMARY KEY) ENGINE=InnoDB;\n" +
		"CREATE TABLE child (id INT PRIMARY KEY, parent_id INT, FOREIGN KEY (parent_id) REFERENCES parent(id)) ENGINE=InnoDB;\n" +
		"INSERT INTO child VALUES (1, 7);\nINSERT INTO parent VALUES (7);\n")
	req := &agentpb.RunImport{ContainerId: id, Kind: "mysql", Format: "mysql_sql", Compression: "gzip", DbEnv: env, TimeoutSeconds: 300}
	_, _, err := h.apply(req, stream(gz(dump), 100))
	if err == nil || strings.Contains(err.Error(), pw) {
		t.Fatalf("import with foreign key checks on: %v", err)
	}
	if _, code := q("DROP TABLE IF EXISTS child, parent"); code != 0 {
		t.Fatal("reset")
	}
	req.Options = &agentpb.ImportOptions{DisableForeignKeys: true}
	if _, log, err := h.apply(req, stream(gz(dump), 100)); err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if out, _ := q("SELECT COUNT(*) FROM child"); out != "1" {
		t.Fatalf("child rows = %q", out)
	}
	if _, _, err := h.apply(&agentpb.RunImport{ContainerId: id, Kind: "mysql", Format: "mysql_sql", DbEnv: env,
		Options: &agentpb.ImportOptions{Database: "nope"}}, stream(dump, 100)); err == nil || strings.Contains(err.Error(), pw) {
		t.Fatal("import into a missing database succeeded")
	}
}
