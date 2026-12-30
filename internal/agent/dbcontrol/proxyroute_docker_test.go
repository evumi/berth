//go:build docker

package dbcontrol

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// A real proxy container is stopped and started again with the same ID. Under gVisor
// (BERTH_TEST_RUNTIME=runsc) that rebuilds its root file system, so its write route names the
// member of its creation again, which does not exist. Two independent databases stand in for
// the primary and a replica: this checks routing, not replication.
func TestDockerProxyRouteAfterRestart(t *testing.T) {
	pgImage, proxyImage := os.Getenv("BERTH_TEST_POSTGRES_IMAGE"), os.Getenv("BERTH_TEST_PGBOUNCER_IMAGE")
	if pgImage == "" || proxyImage == "" {
		t.Skip("set BERTH_TEST_POSTGRES_IMAGE and BERTH_TEST_PGBOUNCER_IMAGE to cached images")
	}
	runtime := os.Getenv("BERTH_TEST_RUNTIME") // empty: the engine's default
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	netName := "berth-test-route-" + databases.Password(10)
	if _, err := cli.NetworkCreate(ctx, netName, client.NetworkCreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := cli.NetworkRemove(cleanup, netName, client.NetworkRemoveOptions{}); err != nil {
			t.Error(err)
		}
	})
	password := databases.Password(32)
	port := network.MustParsePort("5432/tcp")
	create := func(image, alias, runtime string, command, hosts []string, env ...string) string {
		t.Helper()
		config := &container.Config{Image: image, ExposedPorts: network.PortSet{port: {}},
			Env:    append([]string{"POSTGRES_USER=app", "POSTGRES_DB=app", "POSTGRES_PASSWORD=" + password}, env...),
			Labels: map[string]string{"berth.org": "o", "berth.service": "s", "berth.env": "e", "berth.instance": alias}}
		if len(command) > 0 {
			config.Entrypoint, config.Cmd = command[:1], command[1:]
		}
		created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: config,
			HostConfig: &container.HostConfig{Runtime: runtime, ExtraHosts: hosts,
				PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1")}}}},
			NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: {Aliases: []string{alias}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := cli.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
				t.Error(err)
			}
		})
		if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	inspect := func(id string) (address, hostPort string) {
		t.Helper()
		info, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return info.Container.NetworkSettings.Networks[netName].IPAddress.String(), info.Container.NetworkSettings.Ports[port][0].HostPort
	}
	// ask connects to database db of the container as an application does.
	ask := func(id, db, sql string) (string, error) {
		_, hostPort := inspect(id)
		u := url.URL{Scheme: "postgres", User: url.UserPassword("app", password), Host: net.JoinHostPort("127.0.0.1", hostPort), Path: "/" + db, RawQuery: "sslmode=disable"}
		actx, done := context.WithTimeout(ctx, 3*time.Second)
		defer done()
		conn, err := pgx.Connect(actx, u.String())
		if err != nil {
			return "", err
		}
		defer conn.Close(context.Background())
		var out string
		err = conn.QueryRow(actx, sql).Scan(&out)
		return out, err
	}
	eventually := func(id, db, sql, want string) {
		t.Helper()
		var got string
		var err error
		for range 60 {
			if got, err = ask(id, db, sql); err == nil && got == want {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("%s: got %q, want %q: %v", db, got, want, err)
	}
	mark := map[string]string{"db--m1": "1001", "db--m2": "1002"}
	var hosts []string
	for _, member := range []string{"db--m1", "db--m2"} {
		id := create(pgImage, member, "", nil, nil)
		// One large object marks each member; its number tells them apart.
		var err error
		for range 60 {
			if _, err = ask(id, "app", "SELECT lo_create("+mark[member]+")::text"); err == nil {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("%s did not become ready: %v", member, err)
		}
		address, _ := inspect(id)
		hosts = append(hosts, member+":"+address) // Docker's DNS is not reachable from gVisor
	}
	const who = "SELECT oid::text FROM pg_largeobject_metadata WHERE oid IN (1001, 1002)"

	proxyID := create(proxyImage, "db", runtime, databases.ProxyCommand("postgres"), hosts, databases.EnvPrimaryHost+"=db--m0")
	runner := &Runner{Docker: cli}
	control := func(op, target, position string, members ...string) *agentpb.DatabaseControlResult {
		t.Helper()
		var res *agentpb.DatabaseControlResult
		var err error
		for range 20 { // PgBouncer may still be starting: the panel retries as well
			res, err = runner.Control(ctx, &agentpb.DatabaseControl{ContainerId: proxyID, InstanceId: "db", OrgId: "o", ServiceId: "s", EnvironmentId: "e",
				Kind: "postgres", Op: op, Target: target, Position: position, Members: members})
			if err == nil {
				return res
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("%s: %v", op, err)
		return nil
	}
	file := func() string {
		t.Helper()
		out, err := runner.exec(ctx, proxyID, step{argv: []string{"cat", pgbouncerPrimaryFile}, timeout: 5 * time.Second, fileOp: true})
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	repaired := func() {
		t.Helper()
		control("proxy_read", "db--m1", "app", "db--m2")
		eventually(proxyID, "app_ro", who, "1002")
		if out, err := ask(proxyID, "app", who); err == nil {
			t.Fatalf("the stale write route worked: %q", out)
		}
		// The first attempt may correct the route and fail to verify it, so "changed" is not asserted.
		control("proxy_route", "db--m1", proxyRouteQuick, "db--m1", "db--m2")
		eventually(proxyID, "app", who, "1001")
		eventually(proxyID, "app_ro", who, "1002")
		if got := control("proxy_route", "db--m1", "", "db--m1", "db--m2").GetPosition(); got != "" {
			t.Fatalf("an unchanged route was reported %q", got)
		}
	}
	repaired()

	stop := 5
	if _, err := cli.ContainerStop(ctx, proxyID, client.ContainerStopOptions{Timeout: &stop}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, proxyID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	switch lost := strings.Contains(file(), "db--m0"); {
	case lost:
		t.Log("the restart rebuilt the file system: the write route named db--m0 again")
		repaired()
	case runtime == "runsc":
		t.Fatal("the restart kept the file: this runsc does not reproduce the incident (check its overlay2 setting)")
	default:
		t.Log("the restart kept the file system: only the steady state was checked")
		eventually(proxyID, "app", who, "1001")
	}
}
