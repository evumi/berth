//go:build docker

package backups_test

// End to end on a real Docker host: a real agent (over mTLS gRPC) runs a Postgres database
// service created through internal/panel/databases and deployed by the real orchestrator; a
// row is written; the backup manager sends RunBackup to the node; the dump lands gzip'ed in a
// real MinIO. Every container carries berth.test=1 and a per-run label, and the agent only
// sees containers of this run, so nothing else on the host is touched.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent"
	"github.com/evumi/berth/internal/agent/backup"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// scoped hides every container that is not of this test run from the agent, so the panel's
// reconciliation can never act on the host's other containers.
type scoped struct {
	*docker.Runtime
	run string
}

func (s scoped) mine(ctx context.Context) map[string]bool {
	list, _ := s.Client().ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "berth.test.run="+s.run)})
	out := map[string]bool{}
	for _, c := range list.Items {
		out[c.ID] = true
		out[c.Labels["berth.instance"]] = true
	}
	return out
}

func (s scoped) ListManaged(ctx context.Context) ([]*agentpb.RunningContainer, error) {
	all, err := s.Runtime.ListManaged(ctx)
	mine := s.mine(ctx)
	var out []*agentpb.RunningContainer
	for _, c := range all {
		if mine[c.GetContainerId()] {
			out = append(out, c)
		}
	}
	return out, err
}

func (s scoped) Stats(ctx context.Context) ([]*agentpb.ContainerStats, error) {
	all, err := s.Runtime.Stats(ctx)
	mine := s.mine(ctx)
	var out []*agentpb.ContainerStats
	for _, c := range all {
		if mine[c.GetInstanceId()] {
			out = append(out, c)
		}
	}
	return out, err
}

func (s scoped) Events(ctx context.Context, emit func(*agentpb.ContainerEvent)) error {
	return s.Runtime.Events(ctx, func(ev *agentpb.ContainerEvent) {
		if s.mine(ctx)[ev.GetContainerId()] {
			emit(ev)
		}
	})
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func execIn(t *testing.T, cli *client.Client, id string, envs []string, argv ...string) (string, int) {
	ctx := context.Background()
	ex, err := cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, Env: envs, AttachStdout: true, AttachStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, att.Reader)
	att.Close()
	for i := 0; i < 50; i++ {
		r, err := cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
		if err == nil && !r.Running {
			return out.String(), r.ExitCode
		}
		time.Sleep(100 * time.Millisecond)
	}
	return out.String(), -1
}

// e2e is a running panel (store, secrets, orchestrator, backup target) with one real agent.
type e2e struct {
	ctx       context.Context
	run       string
	rt        *docker.Runtime
	cli       *client.Client
	db        *sqlite.DB
	box       *secrets.Box
	dbs       *databases.Manager
	orch      *deploy.Orchestrator
	m         *backups.Manager
	mcl       *minio.Client
	bucket    string
	orgID     string
	os        store.OrgStore
	prod      *core.Environment
	volumes   *[]string
	quiet     *slog.Logger
	minioAddr string
}

func newE2E(t *testing.T, images ...string) *e2e {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	rt, err := docker.New(ctx, docker.Options{BackendIP: "127.0.0.1", ExtraLabels: map[string]string{docker.LabelTest: "1", "berth.test.run": run}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	cli := rt.Client()
	volumes := &[]string{}
	t.Cleanup(func() {
		c := context.Background()
		list, _ := cli.ContainerList(c, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "berth.test.run="+run)})
		for _, it := range list.Items {
			_, _ = cli.ContainerRemove(c, it.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		nets, _ := cli.NetworkList(c, client.NetworkListOptions{Filters: client.Filters{}.Add("label", "berth.test.run="+run)})
		for _, n := range nets.Items {
			_, _ = cli.NetworkRemove(c, n.ID, client.NetworkRemoveOptions{})
		}
		for _, v := range *volumes {
			_, _ = cli.VolumeRemove(c, v, client.VolumeRemoveOptions{Force: true})
		}
		rt.Close()
	})
	minioImage := env("BERTH_TEST_MINIO_IMAGE", "pgsty/minio:RELEASE.2026-08-04T00-00-00Z")
	for _, img := range append([]string{minioImage}, images...) {
		if err := rt.PullImage(ctx, img, nil); err != nil {
			t.Skipf("pull %s: %v", img, err)
		}
	}

	// MinIO, not managed by Berth (no berth.instance label), on a random loopback port.
	s3user, s3pass := "berthtest", hex.EncodeToString(b)+"-minio-secret"
	port, _ := network.PortFrom(9000, network.TCP)
	mc, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: "berth-test-minio-" + run,
		Config: &container.Config{Image: minioImage, Cmd: []string{"minio", "server", "/data"}, ExposedPorts: network.PortSet{port: {}},
			Env: []string{"MINIO_ROOT_USER=" + s3user, "MINIO_ROOT_PASSWORD=" + s3pass}, Labels: map[string]string{"berth.test": "1", "berth.test.run": run}},
		HostConfig: &container.HostConfig{PortBindings: network.PortMap{port: {{HostIP: netipLoopback(), HostPort: ""}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, mc.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, mc.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	minioAddr := "127.0.0.1:" + ins.Container.NetworkSettings.Ports[port][0].HostPort
	mcl, _ := minio.New(minioAddr, &minio.Options{Creds: credentials.NewStaticV4(s3user, s3pass, "")})
	bucket := "berth-e2e-" + run
	deadline := time.Now().Add(60 * time.Second)
	for mcl.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}) != nil {
		if time.Now().After(deadline) {
			t.Fatal("minio not ready")
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Panel side, as cmd/berth-panel builds it.
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	box, err := secrets.Open(filepath.Join(dir, "master.key"), db.System())
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := agentsrv.NewServer(agentsrv.Config{DataDir: dir, PanelURL: "http://127.0.0.1", AdvertiseAddr: lis.Addr().String(),
		ServerNames: []string{"127.0.0.1"}, Logger: quiet}, db)
	if err != nil {
		t.Fatal(err)
	}
	reg := srv.Registry()
	sched := scheduler.New(db.System(), reg)
	router := routing.NewRefresher(db, reg, sched, box, routing.Options{}, quiet)
	dbs := &databases.Manager{Store: db, Secrets: box}
	orch, err := deploy.New(deploy.Config{DataDir: dir, PollInterval: 100 * time.Millisecond, Log: quiet}, deploy.Deps{
		Store: db, Agents: reg, Placer: sched, Router: router, Secrets: box, Hooks: deploy.Hooks{Prepare: dbs.PrepareDeploy},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetHooks(agentsrv.Hooks{OnHello: orch.OnHello, OnEvent: orch.OnEvent, OnNodeRemoved: orch.NodeRemoved})
	go func() { _ = srv.Serve(ctx, lis) }()
	go func() { _ = orch.Run(ctx) }()

	// A real agent joins and connects.
	token, _, _, err := srv.CreateJoinToken(ctx, false, "usr_e2e")
	if err != nil {
		t.Fatal(err)
	}
	adir := t.TempDir()
	if err := agent.Enroll(ctx, lis.Addr().String(), token, srv.Fingerprint(), adir, "e2e-"+run); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = agent.Run(ctx, agent.Config{PanelAddr: lis.Addr().String(), DataDir: adir, TraefikAPI: "http://127.0.0.1:1", TraefikMetrics: "off", Logger: quiet},
			agent.Deps{Runtime: scoped{rt, run}, Backup: localBackup(cli)})
	}()
	deadline = time.Now().Add(30 * time.Second)
	for {
		nodes, _ := db.System().ListNodes(ctx)
		if len(nodes) == 1 && nodes[0].Status == core.NodeOnline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent did not come online: %+v", nodes)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Tenant data: a project with a Postgres database service.
	_ = db.System().CreateUser(ctx, &core.User{ID: "usr_e2e", Email: "e2e@example.org", Name: "e2e", PasswordHash: "x"})
	orgID := "org_e2e" + run
	key, _ := box.NewOrgKey(orgID)
	if err := db.System().CreateOrg(ctx, &core.Org{ID: orgID, Slug: "e2e-" + run, Name: "e2e"}, "usr_e2e", key); err != nil {
		t.Fatal(err)
	}
	os := db.Org(orgID)
	prod, err := os.CreateProject(ctx, &core.Project{Slug: "shop", Name: "Shop"})
	if err != nil {
		t.Fatal(err)
	}
	m := backups.New(backups.Config{AllowHTTP: true, AllowPrivate: true, Log: quiet}, db, box, dbs, reg, nil)
	if _, err := m.PutTarget(ctx, orgID, "usr_e2e", backups.TargetInput{Endpoint: "http://" + minioAddr, Bucket: bucket, Region: "us-east-1",
		AccessKey: s3user, SecretKey: &s3pass, Prefix: "berth"}); err != nil {
		t.Fatal(err)
	}
	return &e2e{ctx: ctx, run: run, rt: rt, cli: cli, db: db, box: box, dbs: dbs, orch: orch, m: m, mcl: mcl, bucket: bucket, orgID: orgID,
		os: os, prod: prod, volumes: volumes, quiet: quiet, minioAddr: minioAddr}
}

// deployDatabase creates a database service of kind through internal/panel/databases, deploys
// it with the real orchestrator and returns it with its healthy instance.
func (e *e2e) deployDatabase(t *testing.T, kind, name, image string) (*core.Service, *core.Instance) {
	ctx, os, prod := e.ctx, e.os, e.prod
	svc := &core.Service{ProjectID: prod.ProjectID, Name: name, Slug: name, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}}
	svc.Defaults()
	if err := databases.Normalize(svc); err != nil {
		t.Fatal(err)
	}
	svc.Source.Image = image
	if err := e.dbs.Create(ctx, e.db, e.orgID, svc, databases.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dep := &core.Deployment{ServiceID: svc.ID, EnvironmentID: prod.ID, Trigger: "manual"}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	e.orch.Kick()
	deadline := time.Now().Add(4 * time.Minute)
	for {
		d, _ := os.Deployment(ctx, dep.ID)
		if d.Status == core.DeployLive {
			break
		}
		if d.Status.Terminal() || time.Now().After(deadline) {
			evs, _ := os.DeployEvents(ctx, dep.ID)
			t.Fatalf("deployment %s: %s %+v", d.Status, d.Error, evs)
		}
		time.Sleep(200 * time.Millisecond)
	}
	insts, _ := os.ServiceInstances(ctx, svc.ID, prod.ID)
	var inst *core.Instance
	for i := range insts {
		if insts[i].State == core.InstanceHealthy {
			inst = &insts[i]
		}
	}
	if inst == nil {
		t.Fatal("no healthy instance")
	}
	// The data volume is named from server-side ids only.
	cins, err := e.cli.ContainerInspect(ctx, inst.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	k, _ := databases.Lookup(kind)
	wantVol := "berth-" + strings.ToLower(e.orgID) + "-" + svc.ID + "-" + prod.ID + "-data"
	gotVol := ""
	for _, m := range cins.Container.Mounts {
		if m.Destination == k.Mount {
			gotVol = m.Name
		}
	}
	*e.volumes = append(*e.volumes, wantVol)
	if gotVol != wantVol {
		t.Fatalf("data volume %q, want %q", gotVol, wantVol)
	}
	return svc, inst
}

// backup runs a backup through the panel and returns the record and the gunzipped object.
func (e *e2e) backup(t *testing.T, svc *core.Service) (*store.Backup, []byte) {
	ctx := e.ctx
	rec, err := e.m.Run(ctx, e.orgID, svc.ID, backups.RunOptions{By: "usr_e2e"})
	if err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	got, _ := e.os.Backup(ctx, rec.ID)
	k, _ := databases.Lookup(svc.Source.DatabaseKind)
	if got.Status != store.BackupSucceeded || got.SizeBytes == 0 || !strings.HasPrefix(got.ObjectKey, "berth/"+e.orgID+"/"+svc.ID+"/") ||
		!strings.HasSuffix(got.ObjectKey, "."+k.Ext+".gz") {
		t.Fatalf("backup record %+v", got)
	}
	obj, err := e.mcl.GetObject(ctx, e.bucket, got.ObjectKey, minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(obj)
	if err != nil {
		t.Fatalf("object is not gzip: %v", err)
	}
	dump, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return got, dump
}

func TestDatabaseBackupEndToEnd(t *testing.T) {
	pgImage := env("BERTH_TEST_POSTGRES_IMAGE", "postgres:17.11-alpine")
	e := newE2E(t, pgImage)
	ctx, cli, os, prod := e.ctx, e.cli, e.os, e.prod
	svc, inst := e.deployDatabase(t, "postgres", "pg", pgImage)
	cid := inst.ContainerID

	creds, _, err := e.box.Resolve(ctx, os, prod.ID, svc.ID)
	if err != nil {
		t.Fatal(err)
	}
	marker := "berth-e2e-" + e.run
	deadline := time.Now().Add(60 * time.Second)
	for {
		out, code := execIn(t, cli, cid, []string{"PGPASSWORD=" + creds["POSTGRES_PASSWORD"]}, "psql", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1",
			"-U", creds["POSTGRES_USER"], "-d", creds["POSTGRES_DB"], "-c", "CREATE TABLE IF NOT EXISTS notes (body text); INSERT INTO notes VALUES ('"+marker+"')")
		if code == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("insert: %s", out)
		}
		time.Sleep(time.Second)
	}

	// Backup through the panel: target with the org-sealed secret, RunBackup to the node.
	got, dump := e.backup(t, svc)
	if !bytes.Contains(dump, []byte(marker)) || !bytes.Contains(dump, []byte("CREATE TABLE public.notes")) {
		t.Fatalf("dump lacks the row (%d bytes)", len(dump))
	}
	if bytes.Contains(dump, []byte(creds["POSTGRES_PASSWORD"])) {
		t.Fatal("dump contains the password")
	}
	t.Logf("backup %s: %d bytes gzip, %d bytes SQL", got.ObjectKey, got.SizeBytes, len(dump))
}

func netipLoopback() netip.Addr { return netip.MustParseAddr("127.0.0.1") }

// localBackup dials the test's MinIO on loopback, which the agent's dial guard refuses outside
// tests.
func localBackup(cli *client.Client) *backup.Runner {
	r := backup.NewWithClient(cli)
	r.Dial = netguard.Policy{AllowLocal: true}
	return r
}
