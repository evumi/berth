//go:build docker

package dbcontrol

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// TestDockerLibSQLMembers runs a D2 database's members the way the panel starts them (member
// script, replication TLS files, member environment) and drives them through DatabaseControl:
// replication over mutual TLS, fencing, a switchover by restart, a former primary rejoining as
// a replica, a reseed, and a member of another database being refused.
func TestDockerLibSQLMembers(t *testing.T) {
	image := os.Getenv("BERTH_TEST_LIBSQL_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_LIBSQL_IMAGE to an already-cached ghcr.io/tursodatabase/libsql-server image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	suffix := strings.ToLower(rand.Text()[:8])
	slug := "d2" + suffix
	netName := "berth-test-libsql-" + suffix
	if _, err := cli.NetworkCreate(ctx, netName, client.NetworkCreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var cleanup []func(context.Context)
	t.Cleanup(func() {
		cctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()
		for i := len(cleanup) - 1; i >= 0; i-- {
			cleanup[i](cctx)
		}
		_, _ = cli.NetworkRemove(cctx, netName, client.NetworkRemoveOptions{})
	})
	vols := map[int]string{}
	for _, m := range []int{0, 1, 2} {
		vols[m] = "berth-test-libsql-" + suffix + fmt.Sprint(m)
		name := vols[m]
		cleanup = append(cleanup, func(c context.Context) { _, _ = cli.VolumeRemove(c, name, client.VolumeRemoveOptions{Force: true}) })
	}

	_, signing, _ := ed25519.GenerateKey(rand.Reader)
	pub := base64.RawURLEncoding.EncodeToString(signing.Public().(ed25519.PublicKey))
	token := databases.MintToken(signing, "rw", time.Now(), 0)
	svc := &core.Service{Platform: core.PlatformD2, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}, Replicas: 3}
	cmd := databases.MemberCommandFor(svc)
	if len(cmd) != 3 || cmd[0] != "sh" {
		t.Fatalf("member command = %q", cmd)
	}
	r := &Runner{Docker: cli}

	// start runs member m (role, primary) with key's certificates; reseed discards its data.
	start := func(m int, role core.DBRole, primary int, key ed25519.PrivateKey, reseed bool) string {
		t.Helper()
		alias := databases.MemberAlias(slug, m)
		ca, cert, k, err := databases.LibSQLReplicationTLS(key, alias)
		if err != nil {
			t.Fatal(err)
		}
		file := func(name string, b []byte, mode int32) *agentpb.ContainerFile {
			return &agentpb.ContainerFile{Path: databases.ExternalTLSDir + name, Content: b, Mode: mode}
		}
		files := []*agentpb.ContainerFile{file(databases.LibSQLReplicationCA, ca, 0o644), file(databases.LibSQLReplicationCert, cert, 0o644), file(databases.LibSQLReplicationKey, k, 0o600)}
		env := map[string]string{"SQLD_NODE": "standalone", "SQLD_AUTH_JWT_KEY": pub}
		maps.Copy(env, databases.MemberEnv(slug, m, role, primary, reseed))
		var envList []string
		for k, v := range env {
			envList = append(envList, k+"="+v)
		}
		res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config: &container.Config{Image: image, Entrypoint: []string{cmd[0]}, Cmd: cmd[1:], Env: envList,
				Labels: map[string]string{"berth.org": "o", "berth.service": "s", "berth.env": "e", "berth.instance": "i"}},
			HostConfig: &container.HostConfig{CapDrop: []string{"NET_RAW", "MKNOD"}, SecurityOpt: []string{"no-new-privileges:true"},
				Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: vols[m], Target: "/var/lib/sqld"}}},
			NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
				netName: {Aliases: []string{alias, slug}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		id := res.ID
		cleanup = append(cleanup, func(c context.Context) { _, _ = cli.ContainerRemove(c, id, client.ContainerRemoveOptions{Force: true}) })
		tarball, err := docker.FilesArchive(files)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: "/", Content: tarball, CopyUIDGID: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stop := func(id string) {
		t.Helper()
		if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true}); err != nil {
			t.Fatal(err)
		}
	}
	control := func(id, op string) (*agentpb.DatabaseControlResult, error) {
		return r.Control(ctx, &agentpb.DatabaseControl{ContainerId: id, InstanceId: "i", OrgId: "o", ServiceId: "s", EnvironmentId: "e", Kind: "libsql", Op: op})
	}
	// waitStatus polls until status reports role and ready.
	waitStatus := func(id, role string) *agentpb.DatabaseControlResult {
		t.Helper()
		var last any
		for range 120 {
			st, err := control(id, "status")
			if err == nil && st.GetRole() == role && st.GetReady() {
				return st
			}
			last = fmt.Sprint(st, err)
			time.Sleep(500 * time.Millisecond)
		}
		logs, _ := cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "30"})
		var out bytes.Buffer
		if logs != nil {
			_, _ = stdcopy.StdCopy(&out, &out, logs)
		}
		t.Fatalf("member %s never ready as %s: %v\n%s", id[:12], role, last, out.String())
		return nil
	}
	// sql runs statements through the member's HTTP API and returns the response.
	sql := func(id, auth string, stmts ...string) string {
		t.Helper()
		var reqs []string
		for _, s := range stmts {
			reqs = append(reqs, fmt.Sprintf(`{"type":"execute","stmt":{"sql":%q}}`, s))
		}
		body := `{"requests":[` + strings.Join(reqs, ",") + `,{"type":"close"}]}`
		script := `exec 3<>/dev/tcp/127.0.0.1/8080; printf 'POST /v2/pipeline HTTP/1.0\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s' "$T" "${#B}" "$B" >&3; cat <&3`
		ex, err := cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: []string{"bash", "-c", script}, Env: []string{"T=" + auth, "B=" + body}, AttachStdout: true, AttachStderr: true})
		if err != nil {
			t.Fatal(err)
		}
		att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer att.Close()
		var out, errb bytes.Buffer
		_, _ = stdcopy.StdCopy(&out, &errb, att.Reader)
		return out.String()
	}
	ok := func(resp string) bool {
		return strings.Contains(resp, " 200 ") && !strings.Contains(resp, `"type":"error"`)
	}
	// eventually retries a read until it contains want (replication is asynchronous).
	eventually := func(id, q, want string) {
		t.Helper()
		var resp string
		for range 60 {
			if resp = sql(id, token, q); strings.Contains(resp, want) {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		t.Fatalf("%s never returned %q: %s", q, want, resp)
	}

	p0 := start(0, core.DBPrimary, 0, signing, false)
	waitStatus(p0, "primary")
	r1 := start(1, core.DBReplica, 0, signing, false)
	waitStatus(r1, "replica")
	if resp := sql(p0, token, "CREATE TABLE t (v TEXT)", "INSERT INTO t VALUES ('on-primary')"); !ok(resp) {
		t.Fatalf("write on the primary: %s", resp)
	}
	if resp := sql(r1, token, "INSERT INTO t VALUES ('via-replica')"); !ok(resp) {
		t.Fatalf("write forwarded by the replica: %s", resp)
	}
	eventually(r1, "SELECT group_concat(v) FROM t", "on-primary,via-replica")
	if resp := sql(r1, "", "SELECT 1"); ok(resp) {
		t.Fatalf("a request without a token was served: %s", resp)
	}

	// A member with another database's certificates is never served the log.
	rogue := start(2, core.DBReplica, 0, func() ed25519.PrivateKey { _, k, _ := ed25519.GenerateKey(rand.Reader); return k }(), false)
	time.Sleep(3 * time.Second)
	if resp := sql(rogue, token, "SELECT count(*) FROM t"); ok(resp) {
		t.Fatalf("a member with another database's certificate read the data: %s", resp)
	}
	stop(rogue)

	// Fence: writes are refused on the primary and through the replica, reads go on.
	fence, err := control(p0, "fence")
	if err != nil {
		t.Fatal(err)
	}
	if resp := sql(p0, token, "INSERT INTO t VALUES ('fenced')"); ok(resp) {
		t.Fatalf("the fenced primary took a write: %s", resp)
	}
	if resp := sql(r1, token, "INSERT INTO t VALUES ('fenced')"); ok(resp) {
		t.Fatalf("the replica forwarded a write to the fenced primary: %s", resp)
	}
	if resp := sql(p0, token, "SELECT count(*) FROM t"); !ok(resp) {
		t.Fatalf("read on the fenced primary: %s", resp)
	}
	if st := waitStatus(r1, "replica"); st.GetPosition() != fence.GetPosition() {
		t.Fatalf("replica position %s, fenced primary %s", st.GetPosition(), fence.GetPosition())
	}
	if _, err := control(p0, "unfence"); err != nil {
		t.Fatal(err)
	}
	if resp := sql(p0, token, "INSERT INTO t VALUES ('after-unfence')"); !ok(resp) {
		t.Fatalf("write after unfence: %s", resp)
	}
	if resp := sql(p0, "", "SELECT 1"); ok(resp) {
		t.Fatalf("unfencing dropped authentication: %s", resp)
	}

	// Switchover as libsqlEngine does it: fence, catch up, restart the replica as the primary,
	// and the old primary rejoins as its replica on its own data.
	fence, err = control(p0, "fence")
	if err != nil {
		t.Fatal(err)
	}
	for range 60 {
		if st, err := control(r1, "status"); err == nil && st.GetPosition() == fence.GetPosition() {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	stop(p0)
	stop(r1)
	p1 := start(1, core.DBPrimary, 1, signing, false)
	waitStatus(p1, "primary")
	r0 := start(0, core.DBReplica, 1, signing, false)
	waitStatus(r0, "replica")
	if resp := sql(r0, token, "INSERT INTO t VALUES ('after-switch')"); !ok(resp) {
		t.Fatalf("write through the former primary after the switchover: %s", resp)
	}
	eventually(r0, "SELECT group_concat(v) FROM t", "on-primary,via-replica,after-unfence,after-switch")
	eventually(p1, "SELECT count(*) FROM t", "4")

	// A new member copies the primary from nothing, and a reseeded member copies it again.
	r2 := start(2, core.DBReplica, 1, signing, false)
	waitStatus(r2, "replica")
	eventually(r2, "SELECT count(*) FROM t", "4")
	stop(r0)
	r0 = start(0, core.DBReplica, 1, signing, true)
	waitStatus(r0, "replica")
	eventually(r0, "SELECT count(*) FROM t", "4")

	// probe is the failover's check: the replica reaches the primary, also while it is fenced,
	// and stops reaching it once the primary is cut off or gone.
	probeToken := databases.MintToken(signing, "ro", time.Now(), time.Minute)
	probe := func(id string) bool {
		t.Helper()
		st, err := r.Control(ctx, &agentpb.DatabaseControl{ContainerId: id, InstanceId: "i", OrgId: "o", ServiceId: "s", EnvironmentId: "e", Kind: "libsql", Op: "probe", Position: probeToken})
		if err != nil {
			t.Fatal(err)
		}
		return st.GetReady()
	}
	if !probe(r2) {
		t.Fatal("a replica with a running primary does not reach it")
	}
	if _, err := control(p1, "fence"); err != nil {
		t.Fatal(err)
	}
	if !probe(r2) {
		t.Fatal("a replica does not reach a fenced primary")
	}
	if _, err := control(p1, "unfence"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.NetworkDisconnect(ctx, netName, client.NetworkDisconnectOptions{Container: p1, Force: true}); err != nil {
		t.Fatal(err)
	}
	if probe(r2) {
		t.Fatal("a replica reported reaching a primary cut off from the network")
	}
	if st, err := control(r2, "status"); err != nil || st.GetPosition() == "" {
		t.Fatalf("status of a replica without its primary: %v, %v", st, err)
	}
	stop(p1)
	if probe(r2) {
		t.Fatal("a replica reported reaching a stopped primary")
	}
}
