//go:build docker

package dbcontrol

import (
	"context"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// Uses disposable databases and the actual proxy command and agent control operations.
// The second database stands in for the promoted primary. Replication/fencing ordering
// is covered by the deployment tests; this checks clients and locks at the wire level.
func TestDockerPostgresSessionLocksAndSwitch(t *testing.T) {
	for _, op := range []string{"proxy_kill", "proxy_pause"} {
		t.Run(op, func(t *testing.T) { testDockerPostgresSessionSwitch(t, op) })
	}
}

func testDockerPostgresSessionSwitch(t *testing.T, holdOp string) {
	pgImage := os.Getenv("BERTH_TEST_POSTGRES_IMAGE")
	proxyImage := os.Getenv("BERTH_TEST_PGBOUNCER_IMAGE")
	if pgImage == "" || proxyImage == "" {
		t.Skip("set BERTH_TEST_POSTGRES_IMAGE and BERTH_TEST_PGBOUNCER_IMAGE to cached images")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	netName := "berth-test-session-" + databases.Password(10)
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
	start := func(image, alias string, command []string, extra map[string]string) (string, string) {
		t.Helper()
		env := map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": password, "POSTGRES_DB": "app"}
		maps.Copy(env, extra)
		config := &container.Config{Image: image, ExposedPorts: network.PortSet{port: {}},
			Labels: map[string]string{"berth.org": "o", "berth.service": "s", "berth.env": "e", "berth.instance": alias}}
		for key, value := range env {
			config.Env = append(config.Env, key+"="+value)
		}
		if len(command) > 0 {
			config.Entrypoint, config.Cmd = command[:1], command[1:]
		}
		created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: config,
			HostConfig:       &container.HostConfig{PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1")}}}},
			NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: {Aliases: []string{alias}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := cli.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
				t.Error(err)
			}
		})
		if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		info, err := cli.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		hostPort := info.Container.NetworkSettings.Ports[port][0].HostPort
		u := url.URL{Scheme: "postgres", User: url.UserPassword("app", password), Host: net.JoinHostPort("127.0.0.1", hostPort), Path: "/app", RawQuery: "sslmode=disable"}
		return created.ID, u.String()
	}
	connect := func(dsn string) *pgx.Conn {
		t.Helper()
		for {
			attempt, done := context.WithTimeout(ctx, time.Second)
			conn, err := pgx.Connect(attempt, dsn)
			done()
			if err == nil {
				t.Cleanup(func() { _ = conn.Close(context.Background()) })
				return conn
			}
			if ctx.Err() != nil {
				t.Fatalf("database did not become ready: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	_, oldDSN := start(pgImage, "pg--m0", nil, nil)
	_, newDSN := start(pgImage, "pg--m1", nil, nil)
	oldPrimary, newPrimary := connect(oldDSN), connect(newDSN)
	for ordinal, conn := range []*pgx.Conn{oldPrimary, newPrimary} {
		if _, err := conn.Exec(ctx, "CREATE DATABASE untouched"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, "CREATE TABLE identity (member integer)"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, "INSERT INTO identity VALUES ($1)", ordinal); err != nil {
			t.Fatal(err)
		}
	}
	proxyID, dsn := start(proxyImage, "pg", databases.ProxyCommand("postgres"), map[string]string{
		databases.EnvPrimaryHost: "pg--m0", databases.PostgresPoolModeEnv: "session",
	})
	one, two := connect(dsn), connect(dsn)
	runner := &Runner{Docker: cli}
	control := func(op, target string) *agentpb.DatabaseControlResult {
		t.Helper()
		result, err := runner.Control(ctx, &agentpb.DatabaseControl{ContainerId: proxyID, InstanceId: "pg", OrgId: "o", ServiceId: "s", EnvironmentId: "e", Kind: "postgres", Op: op, Target: target})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	svc := &core.Service{Source: core.Source{DatabaseKind: "postgres", DatabasePoolMode: "session"}}
	if got := control("proxy_config", "").GetPosition(); got != databases.ServiceProxyConfigVersion(svc) {
		t.Fatalf("proxy mode = %q", got)
	}
	const key = int64(0x511CE0001) // Sluice's migration lock, held across transactions.
	tryLock := func(conn *pgx.Conn, want bool) {
		t.Helper()
		var locked bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&locked); err != nil || locked != want {
			t.Fatalf("try lock = %v, want %v: %v", locked, want, err)
		}
	}
	tryLock(one, true)
	// Force independent transactions while the migration connection retains its lock.
	for range 5 {
		if _, err := one.Exec(ctx, "SELECT 1"); err != nil {
			t.Fatal(err)
		}
		tryLock(two, false)
	}
	var unlocked bool
	if err := one.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", key).Scan(&unlocked); err != nil || !unlocked {
		t.Fatalf("unlock on original session = %v: %v", unlocked, err)
	}
	tryLock(two, true)
	control(holdOp, "")
	control(holdOp, "") // A retried hold must also verify the drain.
	if err := two.Ping(ctx); err == nil {
		t.Fatal("switch must tell the lock holder its session was lost")
	}
	tryLock(oldPrimary, true)
	if _, err := oldPrimary.Exec(ctx, "SELECT pg_advisory_unlock_all()"); err != nil {
		t.Fatal(err)
	}
	assertHeld := func(dsn string) {
		t.Helper()
		paused, done := context.WithTimeout(ctx, 500*time.Millisecond)
		defer done()
		blocked, err := pgx.Connect(paused, dsn)
		if err == nil {
			// PAUSE may finish authentication from cached parameters; queries
			// must still wait without acquiring a server on the old primary.
			err = blocked.Ping(paused)
			_ = blocked.Close(ctx)
		}
		if err == nil {
			t.Fatal("new client queried before primary rewrite and resume")
		}
	}
	assertHeld(dsn)
	// A database first requested during the switch must also remain held.
	untouched, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	untouched.Path = "/untouched"
	assertHeld(untouched.String())
	control("proxy_primary", "pg--m1")
	control("proxy_resume", "")
	_ = connect(untouched.String())
	after := connect(dsn)
	var member int
	if err := after.QueryRow(ctx, "SELECT member FROM identity").Scan(&member); err != nil || member != 1 {
		t.Fatalf("reconnected to member %d: %v", member, err)
	}
	tryLock(after, true)
	t.Logf("session lock excluded competitors, unlocked correctly, and was reacquired on member %d after disconnect", member)

	// Force the former admission gap: request a previously unseen wildcard
	// database after the global hold is installed but before sessions are killed.
	for _, primary := range []*pgx.Conn{oldPrimary, newPrimary} {
		if _, err := primary.Exec(ctx, "CREATE DATABASE concurrent"); err != nil {
			t.Fatal(err)
		}
	}
	concurrent := *untouched
	concurrent.Path = "/concurrent"
	adminEnv := map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": password}
	injected := false
	if err := holdPostgresSessions(ctx, adminEnv, func(ctx context.Context, s step) ([]byte, error) {
		out, err := runner.exec(ctx, proxyID, s)
		if err == nil && s.argv[len(s.argv)-1] == "SHOW CLIENTS" {
			injected = true
			assertHeld(concurrent.String())
		}
		return out, err
	}); err != nil {
		t.Fatal(err)
	}
	if !injected {
		t.Fatal("wildcard race was not exercised")
	}
	control("proxy_resume", "")
	if err := connect(concurrent.String()).Ping(ctx); err != nil {
		t.Fatal(err)
	}

	// The desired setting can be session while the deployed container is still
	// transaction mode. Older agents used KILL, leaving per-database holds.
	transactionID, transactionDSN := start(proxyImage, "pg-transaction", databases.ProxyCommand("postgres"), map[string]string{
		databases.EnvPrimaryHost: "pg--m1", databases.PostgresPoolModeEnv: "transaction",
	})
	transactionClient := connect(transactionDSN)
	if err := transactionClient.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"KILL", "PAUSE"} {
		if _, err := runner.exec(ctx, transactionID, pgbouncerAdmin(adminEnv, command, 10*time.Second, nil)); err != nil {
			t.Fatal(err)
		}
	}
	request := &agentpb.DatabaseControl{ContainerId: transactionID, InstanceId: "pg-transaction", OrgId: "o", ServiceId: "s", EnvironmentId: "e", Kind: "postgres", Op: "proxy_resume"}
	if _, err := runner.Control(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := connect(transactionDSN).Ping(ctx); err != nil {
		t.Fatal(err)
	}
	request.Op = "proxy_kill"
	if _, err := runner.Control(ctx, request); err != nil {
		t.Fatal(err)
	}
	assertHeld(transactionDSN)
	request.Op = "proxy_resume"
	if _, err := runner.Control(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := connect(transactionDSN).Ping(ctx); err != nil {
		t.Fatal(err)
	}
}
