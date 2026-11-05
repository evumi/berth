//go:build docker

package eastwest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/dbcontrol"
	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// A D2 replica on another node reaches its primary only through that node's environment proxy:
// two networks stand in for two nodes, the members are started by the agent runtime with the
// replication port as an extra port, and the replica's network has a proxy built by Plan from
// the published addresses (what the panel's east-west computation sends). The replica must
// stream from the primary and forward a write to it, both over gRPC port 5001.
func TestD2ReplicationThroughEnvProxy(t *testing.T) {
	image := os.Getenv("BERTH_TEST_LIBSQL_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_LIBSQL_IMAGE to an already-cached ghcr.io/tursodatabase/libsql-server image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	defer cli.Close()
	// Published ports must be reachable from containers, as mesh addresses are between nodes:
	// the default bridge's gateway is such an address on Docker Desktop and on Linux.
	br, err := cli.NetworkInspect(ctx, "bridge", client.NetworkInspectOptions{})
	if err != nil || len(br.Network.IPAM.Config) == 0 {
		t.Skipf("no default bridge: %v", err)
	}
	gw := br.Network.IPAM.Config[0].Gateway.String()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	r, err := docker.New(ctx, docker.Options{BackendIP: gw, ExtraLabels: map[string]string{"berth.test.run": run}})
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		f := client.Filters{}.Add("label", "berth.test.run="+run)
		list, _ := cli.ContainerList(c, client.ContainerListOptions{All: true, Filters: f})
		for _, x := range list.Items {
			_, _ = cli.ContainerRemove(c, x.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		for _, n := range []string{"berth-d2a" + run, "berth-d2b" + run} {
			_, _ = cli.NetworkRemove(c, n, client.NetworkRemoveOptions{})
		}
		vols, _ := cli.VolumeList(c, client.VolumeListOptions{Filters: client.Filters{}.Add("name", "berth-test-"+run)})
		for _, v := range vols.Items {
			_, _ = cli.VolumeRemove(c, v.Name, client.VolumeRemoveOptions{Force: true})
		}
		r.Close()
	})
	pull(ctx, t, cli, DefaultImage)
	netA, netB := "berth-d2a"+run, "berth-d2b"+run
	for _, n := range []string{netA, netB} {
		if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: n, Labels: map[string]string{"berth.test.run": run}}); err != nil {
			t.Fatal(err)
		}
	}

	slug := "d2" + run
	_, signing, _ := ed25519.GenerateKey(rand.Reader)
	pub := base64.RawURLEncoding.EncodeToString(signing.Public().(ed25519.PublicKey))
	token := databases.MintToken(signing, "rw", time.Now(), 0)
	svc := &core.Service{Platform: core.PlatformD2, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}, Replicas: 2}
	cmd := databases.MemberCommandFor(svc)
	start := func(m int, role core.DBRole, netName string) *agentpb.RunContainerResult {
		t.Helper()
		alias := databases.MemberAlias(slug, m)
		ca, cert, key, err := databases.LibSQLReplicationTLS(signing, alias)
		if err != nil {
			t.Fatal(err)
		}
		file := func(name string, b []byte, mode int32) *agentpb.ContainerFile {
			return &agentpb.ContainerFile{Path: databases.ExternalTLSDir + name, Content: b, Mode: mode}
		}
		env := map[string]string{"SQLD_NODE": "standalone", "SQLD_AUTH_JWT_KEY": pub}
		maps.Copy(env, databases.MemberEnv(slug, m, role, 0, false))
		inst := fmt.Sprintf("d2-%s-%d", run, m)
		res, err := r.RunContainer(ctx, &agentpb.RunContainer{
			InstanceId: inst, Image: image, Name: "berth-test-" + inst, Network: netName, NetworkAliases: []string{alias},
			Labels: map[string]string{"berth.org": "o", "berth.service": "s", "berth.env": "e"},
			Env:    env, Command: cmd, ExecCommand: true, ContainerPort: 8080, ExtraPorts: []int32{databases.LibSQLReplicationPort},
			Volumes: []*agentpb.VolumeMount{{Name: fmt.Sprintf("berth-test-%s-m%d", run, m), MountPath: "/var/lib/sqld"}},
			Files: []*agentpb.ContainerFile{file(databases.LibSQLReplicationCA, ca, 0o644), file(databases.LibSQLReplicationCert, cert, 0o644),
				file(databases.LibSQLReplicationKey, key, 0o600)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.GetExtraBackendAddrs()) != 1 || res.GetExtraBackendAddrs()[0] == res.GetBackendAddr() {
			t.Fatalf("member %d published %q and %v", m, res.GetBackendAddr(), res.GetExtraBackendAddrs())
		}
		return res
	}
	logs := func(id string) string {
		rc, err := cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "40"})
		if err != nil {
			return err.Error()
		}
		defer rc.Close()
		var out bytes.Buffer
		_, _ = stdcopy.StdCopy(&out, &out, rc)
		return out.String()
	}
	ctl := &dbcontrol.Runner{Docker: cli}
	waitStatus := func(m int, id, role string) {
		t.Helper()
		var last string
		for range 120 {
			st, err := ctl.Control(ctx, &agentpb.DatabaseControl{ContainerId: id, InstanceId: fmt.Sprintf("d2-%s-%d", run, m),
				OrgId: "o", ServiceId: "s", EnvironmentId: "e", Kind: "libsql", Op: "status"})
			if err == nil && st.GetRole() == role && st.GetReady() {
				return
			}
			last = fmt.Sprint(st, err)
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("%s never ready as %s: %s\n%s", id[:12], role, last, logs(id))
	}

	p := start(0, core.DBPrimary, netA)
	waitStatus(0, p.GetContainerId(), "primary")

	// Node B's proxy for the primary's member alias, as the panel would describe it.
	ps, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{{
		EnvId: "d2b" + run, Network: netB,
		Services: []*agentpb.ProxiedService{{Alias: databases.MemberAlias(slug, 0), Port: 8080, Backends: []string{p.GetBackendAddr()},
			ExtraPorts: []*agentpb.ProxiedPort{{Port: databases.LibSQLReplicationPort, Backends: p.GetExtraBackendAddrs()}}}},
	}}})
	if err != nil || len(ps) != 1 {
		t.Fatalf("plan %v %v", ps, err)
	}
	if _, err := (DockerAPI{Client: cli}).CreateProxy(ctx, ProxySpec{Name: "berth-test-envproxy-" + run, Image: DefaultImage, Network: netB,
		Aliases: ps[0].Aliases(), Labels: map[string]string{"berth.test.run": run}, Config: ps[0].Config()}); err != nil {
		t.Fatal(err)
	}

	rep := start(1, core.DBReplica, netB)
	waitStatus(1, rep.GetContainerId(), "replica")

	sql := func(id string, stmts ...string) string {
		t.Helper()
		var reqs []string
		for _, s := range stmts {
			reqs = append(reqs, fmt.Sprintf(`{"type":"execute","stmt":{"sql":%q}}`, s))
		}
		body := `{"requests":[` + strings.Join(reqs, ",") + `,{"type":"close"}]}`
		script := `exec 3<>/dev/tcp/127.0.0.1/8080; printf 'POST /v2/pipeline HTTP/1.0\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s' "$T" "${#B}" "$B" >&3; cat <&3`
		ex, err := cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: []string{"bash", "-c", script}, Env: []string{"T=" + token, "B=" + body}, AttachStdout: true, AttachStderr: true})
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
	if resp := sql(p.GetContainerId(), "CREATE TABLE t (v TEXT)", "INSERT INTO t VALUES ('on-primary')"); !ok(resp) {
		t.Fatalf("write on the primary: %s", resp)
	}
	if resp := sql(rep.GetContainerId(), "INSERT INTO t VALUES ('via-replica')"); !ok(resp) {
		t.Fatalf("write forwarded across nodes: %s\n%s", resp, logs(rep.GetContainerId()))
	}
	var resp string
	for range 60 {
		if resp = sql(rep.GetContainerId(), "SELECT group_concat(v) FROM t"); strings.Contains(resp, "on-primary,via-replica") {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("replica never caught up: %s\n%s", resp, logs(rep.GetContainerId()))
}
