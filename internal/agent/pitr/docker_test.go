//go:build docker

package pitr

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/backup"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agent/volcopy"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/databases"
)

// The whole feature against real containers, the way the panel drives it: a PostgreSQL member
// started by the platform's own script, a MinIO bucket, the runner's commands, and a second
// member started on the volume the agent built. Set BERTH_TEST_POSTGRES_IMAGE /
// BERTH_TEST_MINIO_IMAGE to use other images. Not part of `make test`; run with
// `make test-docker`.

func envImg(env, def string) string {
	if v := os.Getenv(env); v != "" {
		return v
	}
	return def
}

func rnd(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type dockerHarness struct {
	t   *testing.T
	rt  *docker.Runtime
	cli *client.Client
	run string
}

func newDockerHarness(t *testing.T) *dockerHarness {
	t.Helper()
	run := rnd(4)
	rt, err := docker.New(context.Background(), docker.Options{BackendIP: "127.0.0.1", ExtraLabels: map[string]string{"berth.test": "1", "berth.test.run": run}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	h := &dockerHarness{t: t, rt: rt, cli: cli, run: run}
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

func (h *dockerHarness) start(name, image string, env map[string]string, port int32, cmd []string, vols []*agentpb.VolumeMount) (id, addr string) {
	h.t.Helper()
	ctx := context.Background()
	if err := h.rt.PullImage(ctx, image, nil); err != nil {
		h.t.Skipf("pull %s: %v", image, err)
	}
	res, err := h.rt.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_test" + name + h.run, Image: image, Name: "berth-test-" + name + "-" + h.run, Env: env,
		ContainerPort: port, MemoryMb: 1024, Command: cmd, Volumes: vols, Labels: map[string]string{"berth.instance": "ins_test" + name + h.run}})
	if err != nil {
		h.t.Fatalf("run %s: %v", name, err)
	}
	h.t.Cleanup(func() { _ = h.rt.RemoveContainer(context.Background(), res.ContainerId) })
	return res.ContainerId, res.BackendAddr
}

// psql runs on the container's own socket, which the image trusts.
func (h *dockerHarness) psql(id, user, _, sql string) (string, int) {
	h.t.Helper()
	out, code, err := docker.ExecIO(context.Background(), h.cli, id, []string{"psql", "-X", "-U", user, "-d", "app", "-qtA", "-v", "ON_ERROR_STOP=1", "-c", sql}, nil, 1<<20)
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.TrimSpace(string(out)), code
}

func memberEnv(pass string) map[string]string {
	return map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": pass, "POSTGRES_DB": "app", "PGDATA": "/var/lib/postgresql/data",
		"BERTH_ROLE": "primary", "BERTH_MEMBER": "0", "BERTH_MEMBER_HOST": "pg--m0", "BERTH_START_TOKEN": rnd(8)}
}

func (h *dockerHarness) retry(what string, f func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for !f() {
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out: %s", what)
		}
		time.Sleep(time.Second)
	}
}

func TestPointInTimeRecoveryInContainers(t *testing.T) {
	h := newDockerHarness(t)
	ctx := context.Background()
	s3user, s3pass := "berthtest", rnd(16)
	_, s3addr := h.start("minio", envImg("BERTH_TEST_MINIO_IMAGE", "pgsty/minio:RELEASE.2026-08-04T00-00-00Z"),
		map[string]string{"MINIO_ROOT_USER": s3user, "MINIO_ROOT_PASSWORD": s3pass}, 9000, []string{"minio", "server", "/data"}, nil)
	target := &agentpb.S3Target{Endpoint: "http://" + s3addr, Region: "us-east-1", Bucket: "berth-pitr-" + h.run, AccessKey: s3user, SecretKey: s3pass}
	pol := netguard.Policy{AllowLocal: true}
	s3, err := NewObjects(ctx, target, pol)
	if err != nil {
		t.Fatal(err)
	}
	mc, err := backup.NewS3(target, pol)
	if err != nil {
		t.Fatal(err)
	}
	h.retry("minio is ready", func() bool {
		return mc.MakeBucket(ctx, target.Bucket, minio.MakeBucketOptions{Region: "us-east-1"}) == nil
	})
	_ = s3

	pass := "pw" + rnd(12)
	image := envImg("BERTH_TEST_POSTGRES_IMAGE", "postgres:17.11-alpine")
	src, _ := h.start("pg", image, memberEnv(pass), 5432, databases.MemberCommand("postgres"), nil)
	h.retry("the database accepts writes", func() bool {
		_, code := h.psql(src, "app", pass, "CREATE TABLE IF NOT EXISTS orders(id int primary key, note text)")
		return code == 0
	})

	r := NewRunner(h.cli, &volcopy.Runner{Docker: h.cli}, pol, nil)
	defer r.Close()
	creds := map[string]string{"PGUSER": "app", "PGPASSWORD": pass, "PGDATABASE": "app"}
	prefix := "org_test/svc_" + h.run + "/env_test/pitr/"
	ensure := &agentpb.PitrArchive{Op: "ensure", ContainerId: src, DbEnv: creds, Target: target, Prefix: prefix, PartialIntervalSeconds: 2}
	if _, err := r.Archive(ctx, ensure); err != nil {
		t.Fatal(err)
	}
	var st *agentpb.PitrArchiveStatus
	h.retry("the archiver streams", func() bool {
		st, _ = r.Archive(ctx, &agentpb.PitrArchive{Op: "status", ContainerId: src})
		if st.GetLastError() != "" {
			t.Fatalf("archiver: %s", st.GetLastError())
		}
		return st.GetState() == "streaming" && st.GetRecoverableUntilUnix() > 0
	})
	if st.GetMaxSlotWalKeepSizeMb() != databases.PitrMaxSlotWALKeepMB {
		t.Fatalf("the member runs with max_slot_wal_keep_size %d MB", st.GetMaxSlotWalKeepSizeMb())
	}

	h.psql(src, "app", pass, "INSERT INTO orders SELECT g, 'before' FROM generate_series(1, 500) g")
	baseKey, metaKey := prefix+"base/20261124T000000Z/base.tar.gz", prefix+"base/20261124T000000Z/meta.json"
	base, err := r.BaseBackup(ctx, &agentpb.PitrBaseBackup{ContainerId: src, DbEnv: creds, Target: target, ObjectKey: baseKey, MetaKey: metaKey})
	if err != nil {
		t.Fatalf("base backup: %v", err)
	}
	if base.GetStartLsn() == "" || base.GetTimeline() != 1 || base.GetServerVersion() == "" {
		t.Fatalf("base = %+v", base)
	}
	h.psql(src, "app", pass, "INSERT INTO orders SELECT g, 'kept' FROM generate_series(501, 1000) g")
	time.Sleep(1500 * time.Millisecond)
	targetTime := time.Now().UTC()
	time.Sleep(1500 * time.Millisecond)
	h.psql(src, "app", pass, "INSERT INTO orders SELECT g, 'after' FROM generate_series(1001, 1500) g")
	committed := time.Now().UTC()
	h.retry("the archive passes the commits", func() bool {
		s, _ := r.Archive(ctx, &agentpb.PitrArchive{Op: "status", ContainerId: src})
		return s.GetRecoverableUntilUnix() > committed.Unix()
	})

	// The panel would list the bucket; so does the test.
	var walKeys []string
	for obj := range mc.ListObjects(ctx, target.Bucket, minio.ListObjectsOptions{Prefix: prefix + "wal/", Recursive: true}) {
		if obj.Err != nil {
			t.Fatal(obj.Err)
		}
		walKeys = append(walKeys, obj.Key)
	}
	volume := "berth-org_test-svc_" + h.run + "-env_test-data"
	t.Cleanup(func() {
		_, _ = h.cli.VolumeRemove(context.Background(), volume, client.VolumeRemoveOptions{Force: true})
	})
	res, err := r.RestorePrepare(ctx, &agentpb.PitrRestorePrepare{Volume: volume, Labels: map[string]string{"berth.managed": "1"}, Target: target,
		BaseKey: baseKey, WalKeys: walKeys, TargetTime: targetTime.Format("2006-01-02 15:04:05.000000") + "+00"})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if res.GetWalSegments() == 0 {
		t.Fatal("no WAL in the volume")
	}

	newPass := "Np" + rnd(14)
	restored, _ := h.start("pgr", image, memberEnv(newPass), 5432, databases.MemberCommand("postgres"), []*agentpb.VolumeMount{{Name: volume, MountPath: "/var/lib/postgresql/data"}})
	fin := &agentpb.PitrRestoreFinish{ContainerId: restored, DbEnv: map[string]string{"PGUSER": "app", "PGPASSWORD": newPass}}
	h.retry("the restored database leaves recovery", func() bool {
		fin.Op = "status"
		s, err := r.RestoreFinish(ctx, fin)
		return err == nil && s.GetDone()
	})
	fin.Op = "finish"
	if _, err := r.RestoreFinish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
	count := func(where string) string {
		out, code := h.psql(restored, "app", newPass, "SELECT count(*) FROM orders WHERE "+where)
		if code != 0 {
			t.Fatalf("query on the restored database: %s", out)
		}
		return out
	}
	if count("note = 'before'") != "500" || count("note = 'kept'") != "500" || count("note = 'after'") != "0" {
		t.Fatalf("restored data: before=%s kept=%s after=%s", count("note = 'before'"), count("note = 'kept'"), count("note = 'after'"))
	}
	// Nothing is left behind in the data directory.
	if out, code, _ := docker.ExecIO(ctx, h.cli, restored, []string{"ls", "/var/lib/postgresql/data"}, nil, 1<<16); code != 0 || bytes.Contains(out, []byte(RestoreDir)) {
		t.Fatalf("restore directory still there: %s", out)
	}
	// The source is untouched.
	if out, _ := h.psql(src, "app", pass, "SELECT count(*) FROM orders"); out != "1500" {
		t.Fatalf("source rows = %s", out)
	}
}
