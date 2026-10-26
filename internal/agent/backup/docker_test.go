//go:build docker

package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

// MinIO no longer publishes images on Docker Hub; pgsty/minio is a maintained build of the
// same server. Override with BERTH_TEST_MINIO_IMAGE.
func img(env, def string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return def
}

type harness struct {
	t      *testing.T
	rt     *docker.Runtime
	cli    *client.Client
	run    string
	s3     *minio.Client
	target *agentpb.S3Target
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
	h := &harness{t: t, rt: rt, cli: cli, run: run, runner: &Runner{cli: cli, Dial: netguard.Policy{AllowLocal: true}}}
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

	user, pass := "berthtest", randHex(16)
	addr := h.start("minio", img("BERTH_TEST_MINIO_IMAGE", "pgsty/minio:RELEASE.2026-08-04T00-00-00Z"),
		map[string]string{"MINIO_ROOT_USER": user, "MINIO_ROOT_PASSWORD": pass}, 9000, []string{"minio", "server", "/data"})
	h.target = &agentpb.S3Target{Endpoint: "http://" + addr, Region: "us-east-1", Bucket: "berth-test-" + run, AccessKey: user, SecretKey: pass}
	h.s3, err = NewS3(h.target, netguard.Policy{AllowLocal: true})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		err = h.s3.MakeBucket(ctx, h.target.Bucket, minio.MakeBucketOptions{Region: "us-east-1"})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("minio not ready: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	return h
}

// start runs a container the way the agent runs user containers (berth.instance label,
// dropped capabilities) and returns its published address.
func (h *harness) start(name, image string, env map[string]string, port int32, cmd []string) string {
	h.t.Helper()
	ctx := context.Background()
	if err := h.rt.PullImage(ctx, image, nil); err != nil {
		h.t.Skipf("pull %s: %v", image, err)
	}
	res, err := h.rt.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "ins_test" + name + h.run, Image: image, Name: "berth-test-" + name + "-" + h.run, Env: env,
		ContainerPort: port, MemoryMb: 1024, Command: cmd,
		Labels: map[string]string{"berth.instance": "ins_test" + name + h.run},
	})
	if err != nil {
		h.t.Fatalf("run %s: %v", name, err)
	}
	h.t.Cleanup(func() { _ = h.rt.RemoveContainer(context.Background(), res.ContainerId) })
	if name != "minio" {
		return res.ContainerId
	}
	return res.BackendAddr
}

// exec runs argv in a container and returns stdout and the exit code.
func (h *harness) exec(id string, env []string, argv ...string) (string, int) {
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
	return out.String() + errb.String(), code
}

func (h *harness) retry(what string, f func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out: %s", what)
		}
		time.Sleep(time.Second)
	}
}

// fetch downloads and gunzips an object.
func (h *harness) fetch(key string) ([]byte, int64) {
	h.t.Helper()
	ctx := context.Background()
	obj, err := h.s3.GetObject(ctx, h.target.Bucket, key, minio.GetObjectOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	defer obj.Close()
	st, err := obj.Stat()
	if err != nil {
		h.t.Fatalf("object %s: %v", key, err)
	}
	raw, err := io.ReadAll(obj)
	if err != nil {
		h.t.Fatal(err)
	}
	if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		h.t.Fatalf("object is not gzip (starts %x)", raw[:min(4, len(raw))])
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		h.t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		h.t.Fatalf("gunzip: %v", err)
	}
	return plain, st.Size
}

func (h *harness) key(ext string) string {
	return "org_test/svc_" + h.run + "/" + time.Now().UTC().Format(time.RFC3339) + "." + ext + ".gz"
}

func TestBackupPostgresToMinIO(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pw := "pg-" + randHex(12)
	id := h.start("pg", img("BERTH_TEST_POSTGRES_IMAGE", "postgres:17.11-alpine"),
		map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": pw, "POSTGRES_DB": "app"}, 5432, nil)
	marker := "hello-berth-" + h.run
	h.retry("postgres accepts writes", func() bool {
		_, code := h.exec(id, []string{"PGPASSWORD=" + pw}, "psql", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-U", "app", "-d", "app",
			"-c", "CREATE TABLE IF NOT EXISTS notes (body text); INSERT INTO notes VALUES ('"+marker+"')")
		return code == 0
	})

	key := h.key("sql")
	res, err := h.runner.Run(ctx, &agentpb.RunBackup{ContainerId: id, Kind: "postgres", ObjectKey: key, Target: h.target,
		DbEnv: map[string]string{"PGUSER": "app", "PGPASSWORD": pw, "PGDATABASE": "app"}})
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	dump, size := h.fetch(key)
	if res.GetSizeBytes() != size || size == 0 {
		t.Fatalf("reported size %d, object size %d", res.GetSizeBytes(), size)
	}
	if !bytes.Contains(dump, []byte("CREATE TABLE public.notes")) || !bytes.Contains(dump, []byte(marker)) {
		t.Fatalf("dump lacks the data:\n%s", dump[:min(2000, len(dump))])
	}
	if bytes.Contains(dump, []byte(pw)) {
		t.Fatal("dump contains the password")
	}

	t.Run("failed dump leaves no object and no secret", func(t *testing.T) {
		bad := h.key("sql")
		_, err := h.runner.Run(ctx, &agentpb.RunBackup{ContainerId: id, Kind: "postgres", ObjectKey: bad, Target: h.target,
			DbEnv: map[string]string{"PGUSER": "app", "PGPASSWORD": pw, "PGDATABASE": "nope_" + pw}})
		if err == nil || !strings.Contains(err.Error(), "exited with code") || strings.Contains(err.Error(), pw) {
			t.Fatalf("err = %v", err)
		}
		if _, err := h.s3.StatObject(ctx, h.target.Bucket, bad, minio.StatObjectOptions{}); err == nil {
			t.Fatal("a failed dump left an object")
		}
	})
	t.Run("unmanaged container refused", func(t *testing.T) {
		// A container without the berth.instance label (created directly, labelled for cleanup).
		c, err := h.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Name:   "berth-test-unmanaged-" + h.run,
			Config: &container.Config{Image: "busybox:latest", Cmd: []string{"sleep", "60"}, Labels: map[string]string{"berth.test": "1", "berth.test.run": h.run}},
		})
		if err != nil {
			t.Skipf("create: %v", err)
		}
		if _, err := h.cli.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		_, err = h.runner.Run(ctx, &agentpb.RunBackup{ContainerId: c.ID, Kind: "postgres", ObjectKey: h.key("sql"), Target: h.target})
		if err == nil || !strings.Contains(err.Error(), "not managed") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestBackupRedisToMinIO(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pw := "rd-" + randHex(12)
	id := h.start("redis", img("BERTH_TEST_REDIS_IMAGE", "redis:7.4.11-alpine"), map[string]string{"REDIS_PASSWORD": pw}, 6379,
		[]string{"sh", "-c", `exec docker-entrypoint.sh redis-server --appendonly yes --requirepass "$REDIS_PASSWORD"`})
	marker := "hello-berth-" + h.run
	h.retry("redis accepts writes", func() bool {
		out, code := h.exec(id, []string{"REDISCLI_AUTH=" + pw}, "redis-cli", "--no-auth-warning", "SET", "greeting", marker)
		return code == 0 && strings.Contains(out, "OK")
	})
	if out, _ := h.exec(id, nil, "redis-cli", "GET", "greeting"); !strings.Contains(out, "NOAUTH") {
		t.Fatalf("redis must require the password: %q", out)
	}
	key := h.key("rdb")
	if _, err := h.runner.Run(ctx, &agentpb.RunBackup{ContainerId: id, Kind: "redis", ObjectKey: key, Target: h.target,
		DbEnv: map[string]string{"REDISCLI_AUTH": pw}}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dump, _ := h.fetch(key)
	if !bytes.HasPrefix(dump, []byte("REDIS")) || !bytes.Contains(dump, []byte(marker)) {
		t.Fatalf("not an RDB with the data: %q", dump[:min(64, len(dump))])
	}
}

func TestBackupMongoToMinIO(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	pw := "mg-" + randHex(12)
	id := h.start("mongo", img("BERTH_TEST_MONGO_IMAGE", "mongo:8.0.34"),
		map[string]string{"MONGO_INITDB_ROOT_USERNAME": "root", "MONGO_INITDB_ROOT_PASSWORD": pw}, 27017, nil)
	marker := "hello-berth-" + h.run
	h.retry("mongo accepts writes", func() bool {
		_, code := h.exec(id, nil, "mongosh", "--quiet", "-u", "root", "-p", pw, "--authenticationDatabase", "admin", "app",
			"--eval", "db.notes.insertOne({body: '"+marker+"'})")
		return code == 0
	})
	key := h.key("archive")
	if _, err := h.runner.Run(ctx, &agentpb.RunBackup{ContainerId: id, Kind: "mongodb", ObjectKey: key, Target: h.target,
		DbEnv: map[string]string{"BERTH_DB_USER": "root", "BERTH_DB_PASSWORD": pw}}); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dump, _ := h.fetch(key)
	if !bytes.Contains(dump, []byte(marker)) || !bytes.Contains(dump, []byte("notes")) {
		t.Fatalf("archive lacks the data (%d bytes)", len(dump))
	}
	// The credentials file is gone afterwards.
	if out, _ := h.exec(id, nil, "ls", "/tmp"); strings.Contains(out, "berth-backup-") {
		time.Sleep(time.Second)
		if out, _ := h.exec(id, nil, "ls", "/tmp"); strings.Contains(out, "berth-backup-") {
			t.Fatalf("credentials file left behind: %s", out)
		}
	}
}
